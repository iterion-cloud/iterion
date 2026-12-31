package pairorder

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
)

// observed is what the census reads beside the seats, for its report.
type observed struct {
	// manifestLines and undecodable are the bot-source lines, in the
	// order the sources were read; manifests and undecodable count the
	// sources each names.
	manifestLines []string
	manifests     int
	undecodable   int
	runs          []frozenRun
	// both are the scopes holding an OpenAI key and a ChatGPT forfait,
	// sorted.
	both []string
	env  []string
}

// observe reads what the report names beside the seats: the bot sources'
// manifests, the runs that froze a codex pair, the credential owners and
// the env.
func (s *Step) observe(ctx context.Context, src source) (observed, error) {
	var o observed
	err := src.manifests(ctx, func(row botsource.BotSource) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		lines, named, broken := manifestLines(row)
		o.manifestLines = append(o.manifestLines, lines...)
		if named {
			o.manifests++
		}
		if broken {
			o.undecodable++
		}
		return nil
	})
	if err != nil {
		return o, err
	}
	if o.runs, err = src.frozenRuns(ctx); err != nil {
		return o, err
	}
	forfaits, keys, err := src.owners(ctx)
	if err != nil {
		return o, err
	}
	for _, f := range sortedSet(forfaits) {
		if slices.Contains(keys, f) {
			o.both = append(o.both, f)
		}
	}
	o.env = s.envOrder()
	return o, nil
}

// manifestLines are the report lines of one bot source: each manifest
// file that does not decode, and the pair order of the one that does when
// it names a codex pair or no gateway pair. named reports a codex pair,
// broken an undecodable file. The manifest is decoded as the bundle
// loader decodes it (bundle.DecodeManifest), its error kept.
func manifestLines(row botsource.BotSource) (lines []string, named, broken bool) {
	src := fmt.Sprintf("%s/%s (%s v%d)", row.TenantID, row.Slug, row.ID, row.Version)
	for _, f := range []string{bundle.ManifestFile, bundle.ManifestFileAlt} {
		body, ok := row.Files[f]
		if !ok {
			continue
		}
		m, err := bundle.DecodeManifest([]byte(body), f)
		if err != nil {
			broken = true
			lines = append(lines, fmt.Sprintf("undecodable %s %s: %v", src, f, err))
			continue
		}
		if m.Routing == nil || len(m.Routing.PairOrder) == 0 {
			continue
		}
		order := m.Routing.PairOrder
		next, _ := rewrite(order)
		if codex := codexPairs(order); len(codex) > 0 {
			named = true
			line := fmt.Sprintf("manifest %s %s: pair_order names %s; the step rewrites no bot source: a new version of the bot is its author's", src, f, list(codex))
			if rw := rewritten(order); len(rw) > 0 {
				line += fmt.Sprintf(", naming %s", list(next))
			}
			lines = append(lines, line)
		}
		if !slices.Contains(order, gatewayPair) {
			lines = append(lines, fmt.Sprintf("no-gateway %s %s: the pair order names no %s", src, f, gatewayPair))
		}
	}
	return lines, named, broken
}

// report is the census notes: a summary line, then each seat document's
// lines in the order read, then the bot sources', the runs', the scopes'
// and the env's. Every line opens with its kind (the package doc lists
// them).
func (sv survey) report(o observed) []string {
	rewrites := map[string]map[string]bool{}
	for _, p := range sv.plans {
		if p.verdict == verdictRewrite {
			name := seats[p.seat].name
			if rewrites[name] == nil {
				rewrites[name] = map[string]bool{}
			}
			rewrites[name][p.row.label] = true
		}
	}
	bySeat := make([]int, len(seats))
	var orders, sealed, left, noGateway, overrides, approvals int
	var lines []string
	for _, p := range sv.plans {
		st := seats[p.seat]
		at := where(st, p.row)
		order := p.row.policy.PairOrder
		final := order
		switch p.verdict {
		case verdictRewrite:
			bySeat[p.seat]++
			final = p.next
			lines = append(lines, fmt.Sprintf("rewrite %s: %s → %s", at, list(order), list(p.next)))
		case verdictSealed:
			sealed++
			lines = append(lines, sealedLine(st, at, p.row))
		}
		if len(order) > 0 {
			orders++
			if codex := codexLeft(final); len(codex) > 0 {
				left++
				lines = append(lines, fmt.Sprintf("codex %s: %s name the codex harness and no rule rewrites them: left as they are", at, list(codex)))
			}
			if !slices.Contains(final, gatewayPair) {
				noGateway++
				lines = append(lines, fmt.Sprintf("no-gateway %s: the pair order names no %s", at, gatewayPair))
			}
		}
		for _, c := range p.row.policy.Overrides {
			if c.Backend == llmroute.HarnessCodex {
				overrides++
				lines = append(lines, fmt.Sprintf("override %s: the cell %q pins backend codex: left as it is", at, c.Selector))
			}
		}
		if e := p.row.expected; e != nil {
			var hit []string
			if rewrites[forge.RepoIntegrationsCollectionName][e.IntegrationID] {
				hit = append(hit, fmt.Sprintf("integration %s (reviewed at version %d)", e.IntegrationID, e.Version))
			}
			if rewrites[webhookConfigsCollection][e.WebhookID] {
				hit = append(hit, fmt.Sprintf("webhook config %s (reviewed at version %d)", e.WebhookID, e.WebhookVersion))
			}
			if len(hit) > 0 {
				approvals++
				lines = append(lines, fmt.Sprintf("approval %s: the apply rewrites its %s, which bumps the version it reviewed: approving it afterwards is refused (the reviewed installation changed); request it again", at, strings.Join(hit, " and its ")))
			}
		}
	}
	lines = append(lines, o.manifestLines...)
	for _, r := range o.runs {
		lines = append(lines, fmt.Sprintf("run %s (%s, tenant %s): it froze %s at its launch, and a resume replays that pair order", r.id, r.status, r.tenant, list(codexPairs(r.order))))
	}
	for _, sc := range o.both {
		lines = append(lines, fmt.Sprintf("key-and-forfait %s: holds an OpenAI key and a ChatGPT forfait: where the codex pair spent the forfait first, the claw pair spends the key", sc))
	}
	envState := envLines(o.env, &lines)
	var counts []string
	for i, n := range bySeat {
		if n > 0 {
			counts = append(counts, fmt.Sprintf("%s %d", seats[i].name, n))
		}
	}
	if len(counts) == 0 {
		counts = []string{"none"}
	}
	summary := fmt.Sprintf("%d policy document(s) in the %d seats, %d with a pair order: %d to rewrite (%s), %d sealed, %d keep a codex pair no rule rewrites, %d name no gateway pair; %d Override cell(s) pin backend codex; %d parked approval(s) reviewed what the apply rewrites; %d bot source(s) name a codex pair, %d hold an undecodable manifest; %d run(s) that may run again froze a codex pair; %d scope(s) hold an OpenAI key and a ChatGPT forfait; %s %s",
		len(sv.plans), len(seats), orders, sv.count, strings.Join(counts, ", "), sealed, left, noGateway, overrides, approvals, o.manifests, o.undecodable, len(o.runs), len(o.both), llmroute.EnvPairOrder, envState)
	return append([]string{summary}, lines...)
}

// sealedLine is the report line of a sealed seat document a rule
// rewrites: the step never writes it, no writer unsets the seal, and
// Verify counts it. The repo integration whose migration sealed it is
// named when the document records it: while that integration still names
// the sealed config as its webhook config, the forge refuses its silent
// re-provision once the apply rewrote it.
func sealedLine(st seat, at string, r row) string {
	line := fmt.Sprintf("sealed %s: %s is left as it is: %s is set by a forge webhook migration", at, list(r.policy.PairOrder), st.sealed)
	if r.sealedBy != "" {
		line += " (repo integration " + r.sealedBy + ")"
	}
	line += " and no writer unsets it, so the step never writes it and Verify counts it: the step does not reach applied while it remains"
	if r.sealedBy != "" {
		line += fmt.Sprintf("; while %s still names it as its webhook config, a re-provision of %s that restates no routing is refused as diverged once the apply rewrote %s: restate its routing block", r.sealedBy, r.sealedBy, r.sealedBy)
	}
	return line
}

// envLines adds the env's lines to lines and says what it names.
func envLines(env []string, lines *[]string) string {
	if len(env) == 0 {
		return "is unset in this process"
	}
	state := "names no codex pair"
	if codex := codexPairs(env); len(codex) > 0 {
		state = "names a codex pair"
		next, _ := rewrite(env)
		line := fmt.Sprintf("env %s: this process reads %s, naming %s; the step rewrites no env: the deployment's value is its operator's", llmroute.EnvPairOrder, list(env), list(codex))
		if len(rewritten(env)) > 0 {
			line += fmt.Sprintf(", rewritten %s", list(next))
		}
		*lines = append(*lines, line)
	}
	if !slices.Contains(env, gatewayPair) {
		*lines = append(*lines, fmt.Sprintf("no-gateway env %s: the pair order names no %s", llmroute.EnvPairOrder, gatewayPair))
	}
	return state
}

// codexPairs are the pairs of order naming the codex harness.
func codexPairs(order []string) []string {
	var out []string
	for _, p := range order {
		if h, _, err := llmroute.ParsePair(p); err == nil && h == llmroute.HarnessCodex {
			out = append(out, p)
		}
	}
	return out
}

// list says a pair order.
func list(order []string) string { return "[" + strings.Join(order, ", ") + "]" }

// sortedSet is in sorted and without repeats.
func sortedSet(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}
