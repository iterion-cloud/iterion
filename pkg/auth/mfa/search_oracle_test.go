package mfa

import (
	"slices"
	"strings"
)

// The oracle is the search the production one reduces: every set of
// allowed factors, by credential ID, of at most limit proofs, with no
// profile and no shared table. It is the reference the exactness tests
// compare the production searches with. Like the gate, it judges a factor
// that completes alone beside the answers already verified.

// oracleFurther is the ceremony length the exactness tests hold the
// production searches to. It is a literal, not MaxFurtherAnswers: a change
// of the constant must fail them.
const oracleFurther = 3

// oracleCandidates searches every superset of the verified proofs of at
// most limit proofs.
func oracleCandidates(g Gate, r Request, limit int) []string {
	e := evaluation{Request: r, gate: g}
	allowed := func(c Credential) bool {
		return !c.Unusable && !c.Unproven && !e.excluded(c.Proof(r.Now)) &&
			(c.Method != KindRecovery || r.Category == AccountSecurity) && c.Method != KindStandIn
	}
	project := func(proofs ...Proof) bool {
		trial := r
		trial.Verified = proofs
		trial.projection = true
		test := evaluation{Request: trial, gate: g}
		if !test.prepare() {
			return false
		}
		d := test.decide()
		return d.Outcome == Full || r.Use == Enroll && d.Outcome == Restricted && d.Verdict.Authority().Met
	}
	answered := func(proofs []Proof, c Credential) bool {
		return slices.ContainsFunc(proofs, func(p Proof) bool { return p.FactorID == c.ID })
	}
	// reaches reports whether further factors beside proofs complete in a
	// set that needs the answer need: without it the set would not
	// complete, so a continuation never asks an answer another one makes
	// superfluous. Each set is searched once.
	seen := map[string]bool{}
	var reaches func(proofs []Proof, need string) bool
	reaches = func(proofs []Proof, need string) bool {
		if len(proofs) >= limit {
			return false
		}
		ids := make([]string, len(proofs))
		for i, p := range proofs {
			ids[i] = p.FactorID
		}
		slices.Sort(ids)
		key := need + "\x01" + strings.Join(ids, "\x00")
		if found, ok := seen[key]; ok {
			return found
		}
		seen[key] = false // a search never re-enters its own set
		for _, c := range r.Account.Credentials {
			if !allowed(c) || c.Method.primary() || answered(proofs, c) {
				continue
			}
			next := append(slices.Clone(proofs), e.projected(c))
			if project(next...) {
				if !project(slices.DeleteFunc(slices.Clone(next), func(p Proof) bool { return p.FactorID == need })...) {
					seen[key] = true
					return true
				}
				continue
			}
			if reaches(next, need) {
				seen[key] = true
				return true
			}
		}
		return false
	}
	var choices []string
	var starts, completions []Proof
	for _, c := range r.Account.Credentials {
		// A credential already verified is never offered again: every trial
		// that names it twice fails prepare, which takes each proof once.
		if !allowed(c) || len(r.Verified) > 0 && c.Method.primary() {
			continue
		}
		proof := e.projected(c)
		if project(proof) {
			if len(r.Verified) == 0 {
				choices = append(choices, c.ID)
			}
			// When no binding applies, a factor that works alone needs no
			// primary. A different factor may still need Rule 5.
			if len(r.Verified) == 0 && (c.Method.primary() || r.Use == Enroll || len(r.Policy.Binding) == 0) {
				continue
			}
		}
		switch {
		case c.Method.primary():
			starts = append(starts, proof)
		case len(r.Verified) == 0:
			completions = append(completions, proof)
			if reaches([]Proof{proof}, c.ID) {
				choices = append(choices, c.ID)
			}
		default:
			next := append(slices.Clone(r.Verified), proof)
			if project(next...) || reaches(next, c.ID) {
				choices = append(choices, c.ID)
			}
		}
	}
	for _, primary := range starts {
		for _, factor := range completions {
			if project(primary, factor) || reaches([]Proof{primary, factor}, primary.FactorID) {
				choices = append(choices, primary.FactorID)
				break
			}
		}
	}
	slices.Sort(choices)
	return slices.Compact(choices)
}

// offerEvaluate is the gate's evaluation with the candidates its offer
// search computes: Evaluate leaves them to Answerable, whose search alone
// reads them.
func offerEvaluate(r Request) Decision { return newSearch(compiled, r, "").evaluate(r) }

// oracleEvaluate is the evaluation with the oracle's candidates, beside the
// proofs r verified and at most further more.
func oracleEvaluate(r Request, further int) Decision {
	return oracleEvaluateTo(r, len(r.Verified)+further)
}

func oracleEvaluateTo(r Request, limit int) Decision {
	d := compiled.decision(r)
	if d.Outcome == StepUpRequired && !r.PAT && r.Action.Operation != "" && (r.Use == StepUp || r.Use == Enroll) {
		d.Candidates = oracleCandidates(compiled, r, limit)
	}
	return d
}

// oracleAnswerable is Answerable over every continuation of at most
// further answers beside the proofs b verified, keyed by IDs.
func oracleAnswerable(s *Service, b Binding, r Request, further int) ([]string, bool) {
	return oracleAnswerableTo(s, b, r, map[string]bool{}, len(b.Verified())+further)
}

func oracleAnswerableTo(s *Service, b Binding, r Request, open map[string]bool, limit int) ([]string, bool) {
	r.Verified = b.Verified()
	d := oracleEvaluateTo(r, limit)
	if d.Outcome != asked(r.Use) {
		return nil, false
	}
	var ids []string
	for _, id := range d.Candidates {
		c, ok := r.Account.find(id)
		if !ok {
			continue
		}
		if _, ok := s.offer(b, c, slices.Contains(d.Alone, id)); !ok {
			continue
		}
		p := evaluation{Request: r, gate: compiled}.projected(c)
		trial := r
		trial.Verified = append(b.Verified(), p)
		trial.projection = true
		if completes(trial, compiled.decision(trial)) {
			ids = append(ids, id)
			continue
		}
		if len(trial.Verified) >= limit {
			continue
		}
		next, ok := b.With(p)
		if !ok {
			continue
		}
		var keys []string
		for _, p := range next.Verified() {
			keys = append(keys, p.FactorID)
		}
		slices.Sort(keys)
		key := strings.Join(keys, "\x00")
		more, seen := open[key]
		if !seen {
			open[key] = false
			trialRequest := r
			trialRequest.projection = true
			ids, _ := oracleAnswerableTo(s, next, trialRequest, open, limit)
			more = len(ids) > 0
			open[key] = more
		}
		if more {
			ids = append(ids, id)
		}
	}
	return ids, true
}
