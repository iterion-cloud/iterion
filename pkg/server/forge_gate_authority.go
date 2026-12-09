package server

import (
	"context"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/SocialGouv/iterion/pkg/forge"
)

// Every pull-request grant of a connection writes as that connection's
// identity (the App on GitHub), so the forge cannot tell one bot's merge-gate
// verdict from another's: a status in a gating bot's context, posted by any
// grant, reads as that bot's verdict to every reader of the forge. Two rules
// keep a verdict the bot's own:
//
//   - only a grant minted for a bot that declares a gate (publishCapGateStatus)
//     posts a gate status, and only under the context stamped on it at the
//     mint (ForgePublishGrant.GateContext) — an inline workflow's grant, or a
//     bot's grant aimed at another bot's check, posts none;
//   - the server records which bot and run published each verdict, per
//     repository, head and check (gateMark.Publisher), and a green verdict
//     that derives from an earlier one — a re-publication, a carry — posts
//     only when that record shows the original green and the same bot's.

// gatePublisher is the bot and run a verdict is published for.
type gatePublisher struct {
	Bot   string `json:"bot,omitempty"`
	RunID string `json:"run_id,omitempty"`
}

// gatePublisherRecord is a gatePublisher as a verdict-order mark records it.
type gatePublisherRecord struct {
	Bot   string `json:"bot"`
	RunID string `json:"run_id,omitempty"`
}

// record is p as a mark records it; nil for a publish no bot made.
func (p gatePublisher) record() *gatePublisherRecord {
	if strings.TrimSpace(p.Bot) == "" {
		return nil
	}
	return &gatePublisherRecord{Bot: strings.TrimSpace(p.Bot), RunID: strings.TrimSpace(p.RunID)}
}

// grantGateContext is the context a pull-request launch's grant may post its
// gate status under: the gate_context the launch's vars stamp on the run,
// else the bot's declared default for it. "" when neither names one: the
// grant posts no gate status.
func (s *Server) grantGateContext(ctx context.Context, teamID, botID string, vars map[string]string) string {
	if v := strings.TrimSpace(vars[gateContextVar]); v != "" {
		return v
	}
	if strings.TrimSpace(botID) == "" {
		return ""
	}
	return strings.TrimSpace(s.botVarDefault(ctx, teamID, strings.TrimSpace(botID), gateContextVar))
}

// postAuthorizedGateStatus posts the gate publish-review requested, once
// gateAuthorityRefusal admits it for the grant and the run presenting it.
// A refused gate is reported forbidden: nothing is claimed, posted, deferred
// or recorded.
func (s *Server) postAuthorizedGateStatus(ctx context.Context, conn forge.Connection, call securityAlertsCall, number int, gate *publishReviewGate, summary, reviewURL string, decision gateDecision) gateOutcome {
	if gate == nil || !gate.Enabled {
		return gateOutcome{}
	}
	if why := s.gateAuthorityRefusal(ctx, conn, call.grant, gate, summary); why != "" {
		runID := ""
		if call.run != nil {
			runID = call.run.ID
		}
		s.logWarn("forge gate: %s on %s#%d by run %q (bot %q) refused: %s", gateContextOf(gate), call.grant.Repo, number, runID, call.grant.Bot, why)
		return gateOutcome{requested: true, context: gateContextOf(gate), errText: why, forbidden: true}
	}
	pub := gatePublisher{Bot: call.grant.Bot}
	if call.run != nil {
		pub.RunID = call.run.ID
	}
	return s.postGateStatus(ctx, conn, call.grant.Repo, number, gate, reviewURL, decision, pub)
}

// gateAuthorityRefusal says why grant may not post gate, "" when it may: the
// grant names a bot, carries publishCapGateStatus, the gate's context is the
// one stamped on the grant, and a green verdict deriving from an earlier one
// derives from the same bot's green (derivedVerdictRefusal).
func (s *Server) gateAuthorityRefusal(ctx context.Context, conn forge.Connection, grant ForgePublishGrant, gate *publishReviewGate, summary string) string {
	if why := grantGateRefusal(grant, gateContextOf(gate)); why != "" {
		return why
	}
	return s.derivedVerdictRefusal(ctx, conn, grant, gate, summary)
}

// grantGateRefusal says why grant may not post a gate status under check,
// "" when it may.
func grantGateRefusal(grant ForgePublishGrant, check string) string {
	switch {
	case strings.TrimSpace(grant.Bot) == "":
		return "this grant was minted for no bot (an inline workflow's launch), and only a bot that declares a gate posts a merge-gate status — no status posted on " + check
	case !slices.Contains(grant.Capabilities, publishCapGateStatus):
		return "bot " + grant.Bot + "'s grant carries no " + publishCapGateStatus + " capability (its manifest declares no statuses scope at write) — no status posted on " + check
	case strings.TrimSpace(grant.GateContext) == "":
		return "bot " + grant.Bot + "'s run names no gate_context, so its grant posts no merge-gate status — no status posted on " + check
	case check != strings.TrimSpace(grant.GateContext):
		return "bot " + grant.Bot + "'s grant posts under " + grant.GateContext + " only, the gate_context stamped on its run — no status posted on " + check
	}
	return ""
}

// gateMarkerOpening is the opening of a verdict marker a gating bot writes
// into its review (`<!-- <bot>-gate/v<N> …`).
var gateMarkerOpening = regexp.MustCompile(`<!--(\s*)([A-Za-z0-9_.-]+-gate/v[0-9]+)`)

// neutraliseVerdictMarkers renders inert every verdict marker in text when
// authorised is false. The review lands under the connection's identity, the
// same one a gating bot's own review shows, and a reader of the forge takes
// a marker found there for that bot's verdict. An inert marker keeps its
// text, prefixed "refused:", and no longer opens as one.
//
// A marker stays live only in the summary of a publish that posts the gate
// it speaks for (publishMayCarryVerdictMarkers). Inline comments and their
// suggestions are neutralised always: no bot writes its verdict there, they
// carry model-written findings, and a summary-mode publish or the forge's
// fallback folds them into the review body, whose last line is where a
// reader looks for the marker.
func neutraliseVerdictMarkers(text string, authorised bool) string {
	if authorised {
		return text
	}
	return gateMarkerOpening.ReplaceAllString(text, "<!--${1}refused:${2}")
}

// publishMayCarryVerdictMarkers reports whether a publish-review request's
// summary may carry live verdict markers: the request posts a gate, and its
// grant may post that gate (gateAuthorityRefusal). A publish with no gate
// speaks for no verdict, whatever its grant may post elsewhere.
//
// The server cannot tell which bot a marker family belongs to — no manifest
// declares one — so a gating bot's grant may write another gating bot's
// marker in its own summary. A reader of the markers takes one for a verdict
// only together with that bot's status: dep-update-guard's gate history
// counts a marker when the status its context holds current on the commit
// links that very review, is stamped with the change, and is recorded by
// this server as published by the reading grant's bot (gatePublishersFor) —
// a status only that bot's grant posts under its context (grantGateRefusal).
func (s *Server) publishMayCarryVerdictMarkers(ctx context.Context, conn forge.Connection, grant ForgePublishGrant, gate *publishReviewGate, summary string) bool {
	if gate == nil || !gate.Enabled {
		return false
	}
	return s.gateAuthorityRefusal(ctx, conn, grant, gate, summary) == ""
}

// gateMarkerOrigin reads a verdict marker's head and origin out of a review
// summary: `<!-- <bot>-gate/v<N> sha=<head> … origin=<original head> … -->`.
var gateMarkerOrigin = regexp.MustCompile(`<!--\s*[A-Za-z0-9_.-]+-gate/v[0-9]+\s+sha=([0-9a-fA-F]{40})\b[^>]*?\borigin=([0-9a-fA-F]{40})\b`)

// derivedVerdictOrigin is the head the verdict claims to derive from: the
// gate's derived_from, else a summary marker naming an origin other than its
// own head. claimed is false for a verdict that claims no derivation. The
// summary is the only place a live marker can stand: the comments a publish
// folds into the review body are neutralised before the fold.
func derivedVerdictOrigin(gate *publishReviewGate, summary string) (origin string, claimed bool) {
	if d := strings.TrimSpace(gate.DerivedFrom); d != "" {
		return strings.ToLower(d), true
	}
	for _, m := range gateMarkerOrigin.FindAllStringSubmatch(summary, -1) {
		if !strings.EqualFold(m[1], m[2]) {
			return strings.ToLower(m[2]), true
		}
	}
	return "", false
}

// derivedVerdictRefusal says why a green verdict that derives from an earlier
// one may not post, "" when it may or claims no derivation. The original must
// be on this server's record (the verdict-order mark of the origin head and
// this context on this forge and repository), green, and published by the
// grant's own bot: a verdict another bot — or no bot — published is never
// re-published, whatever identity the forge shows it under. A red verdict is
// never refused here: it merges nothing.
func (s *Server) derivedVerdictRefusal(ctx context.Context, conn forge.Connection, grant ForgePublishGrant, gate *publishReviewGate, summary string) string {
	if gate.BlockingCount > 0 {
		return ""
	}
	origin, claimed := derivedVerdictOrigin(gate, summary)
	if !claimed {
		return ""
	}
	check := gateContextOf(gate)
	if !gateHistorySHA.MatchString(origin) {
		return "the verdict derives from " + strconv.Quote(origin) + ", which is no full commit id — a re-published verdict names the head its original was published on"
	}
	if s.gateDecisions == nil {
		return "the verdict derives from the one on " + shortSHA(origin) + ", and this server keeps no record of who published it — a re-publication is refused"
	}
	m, found, err := s.gateDecisions.newest(ctx, gateDecisionKey(conn, grant.Repo, origin, check))
	switch {
	case err != nil:
		return "the verdict derives from the one on " + shortSHA(origin) + ", whose record could not be read (" + err.Error() + ") — a re-publication is refused"
	case !found:
		return "the verdict derives from the one on " + shortSHA(origin) + ", and this server holds no record of a " + check + " verdict published there — a re-publication is refused"
	case m.Publisher == nil:
		return "the " + check + " verdict on " + shortSHA(origin) + " was not published by a bot (an operator's or the reconciler's) — bot " + grant.Bot + " does not re-publish it"
	case m.Publisher.Bot != strings.TrimSpace(grant.Bot):
		return "the " + check + " verdict on " + shortSHA(origin) + " was published by bot " + m.Publisher.Bot + ", not " + grant.Bot + " — a bot re-publishes only its own verdict"
	case m.Status.State != string(forge.CommitStateSuccess):
		return "the " + check + " verdict on " + shortSHA(origin) + " that bot " + grant.Bot + " published is " + m.Status.State + ", not success — a green is not derived from it"
	}
	return ""
}

// gatePublisherView is one check's verdict publisher on a commit, as the
// gate-history read reports it: the bot and run this server recorded for a
// verdict it posted there, that verdict's state, and the review its status
// links (TargetURL).
type gatePublisherView struct {
	Context   string `json:"context"`
	TargetURL string `json:"target_url,omitempty"`
	Bot       string `json:"bot,omitempty"`
	RunID     string `json:"run_id,omitempty"`
	State     string `json:"state"`
	// PublishedByBot is false when the newest verdict this server ordered on the
	// check was not a bot's publish (an operator's approval, the
	// reconciler's synthetic verdict): Bot and RunID are empty then.
	PublishedByBot bool `json:"published_by_bot"`
}

// gatePublishersFor reports, for each check named in contexts, the publisher
// this server recorded for the newest verdict on sha. A check with no record
// is absent: whoever wrote its status, this server did not order it.
func (s *Server) gatePublishersFor(ctx context.Context, conn forge.Connection, repo, sha string, contexts []string) ([]gatePublisherView, error) {
	out := []gatePublisherView{}
	if s.gateDecisions == nil {
		return out, nil
	}
	seen := map[string]bool{}
	sorted := append([]string(nil), contexts...)
	sort.Strings(sorted)
	for _, c := range sorted {
		c = strings.TrimSpace(c)
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		m, found, err := s.gateDecisions.newest(ctx, gateDecisionKey(conn, repo, sha, c))
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		out = append(out, publisherViewOf(c, m))
	}
	return out, nil
}

// publisherViewOf is mark m of check c as the gate-history read reports it.
func publisherViewOf(c string, m gateMark) gatePublisherView {
	v := gatePublisherView{Context: c, TargetURL: m.Status.TargetURL, State: m.Status.State}
	if m.Publisher != nil {
		v.Bot, v.RunID, v.PublishedByBot = m.Publisher.Bot, m.Publisher.RunID, true
	}
	return v
}

// gatePublicationsFor reports, for each status in statuses — a commit's
// status history —, the publication this server recorded for it: the newest
// verdict it posted on sha in the status's check linking the status's review
// (target_url). The newest verdict of a check says who holds it now; a
// publication says who posted one given status, whatever was posted on the
// check after it — what a reader needs to know whose verdict a review of the
// past was. A verdict that never posted (its claim abandoned) is no
// publication; a status with no record, or naming no review, is absent.
func (s *Server) gatePublicationsFor(ctx context.Context, conn forge.Connection, repo, sha string, statuses []forge.GateStatus) ([]gatePublisherView, error) {
	out := []gatePublisherView{}
	if s.gateDecisions == nil {
		return out, nil
	}
	type pub struct{ context, url string }
	wanted := map[pub]bool{}
	for _, st := range statuses {
		c, u := strings.TrimSpace(st.Context), strings.TrimSpace(st.TargetURL)
		if c != "" && u != "" {
			wanted[pub{c, u}] = true
		}
	}
	keys := make([]pub, 0, len(wanted))
	for k := range wanted {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].context != keys[j].context {
			return keys[i].context < keys[j].context
		}
		return keys[i].url < keys[j].url
	})
	chains := map[string]*gateMark{}
	for _, k := range keys {
		head, read := chains[k.context]
		if !read {
			m, found, err := s.gateDecisions.newest(ctx, gateDecisionKey(conn, repo, sha, k.context))
			if err != nil {
				return nil, err
			}
			if found {
				head = &m
			}
			chains[k.context] = head
		}
		// The mark chain holds every live decision claimed on the check,
		// newest first: a claim keeps the live mark it displaces as Prev,
		// and a live mark is never an abandoned one (gateMark.live).
		for m := head; m != nil; m = m.Prev {
			if m.Status.TargetURL != k.url {
				continue
			}
			out = append(out, publisherViewOf(k.context, *m))
			break
		}
	}
	return out, nil
}
