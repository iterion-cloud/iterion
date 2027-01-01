package server

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/usage"
)

// gatewayUsageLines is how many lines an answer has at most.
const gatewayUsageLines = 1000

// registerLLMGatewayUsageRoutes mounts what was used, at each level for who decides
// there, and for each member what they used themselves.
func (s *Server) registerLLMGatewayUsageRoutes() {
	s.mux.Handle("GET /api/gateway/usage", s.requireAuth(s.handleGatewayUsage(s.gatewayUsageOfPlatform)))
	s.mux.Handle("GET /api/orgs/{id}/gateway/usage", s.requireAuth(s.handleGatewayUsage(s.gatewayUsageOfOrg)))
	s.mux.Handle("GET /api/teams/{id}/gateway/usage", s.requireAuth(s.handleGatewayUsage(s.gatewayUsageOfTeam)))
	s.mux.Handle("GET /api/me/gateway/usage", s.requireAuth(s.handleGatewayUsage(s.gatewayUsageOfMine)))
}

// gatewayUsageFinder says what the caller may read, or answers why nothing.
type gatewayUsageFinder func(w http.ResponseWriter, r *http.Request) (*gatewayadmin.Admin, gatewayBudget, usage.Query, bool)

func (s *Server) gatewayUsageOfPlatform(w http.ResponseWriter, r *http.Request) (*gatewayadmin.Admin, gatewayBudget, usage.Query, bool) {
	a, b, ok := s.gatewayPlatform(w, r)
	return a, b, usage.Query{}, ok
}

func (s *Server) gatewayUsageOfOrg(w http.ResponseWriter, r *http.Request) (*gatewayadmin.Admin, gatewayBudget, usage.Query, bool) {
	org := r.PathValue("id")
	b := gatewayBudget{holder: ledger.Org(org), by: mfa.ScopeForOrg(org), org: org}
	a := s.enterGateway(w, r, b.by)
	// A token bound to a team of the organization reads no other through it.
	id, _ := auth.FromContext(r.Context())
	return a, b, usage.Query{Org: org, Team: id.OnlyTeam()}, a != nil
}

// gatewayUsageOfTeam is what a team used in the organization it is in: what it used
// in another one is that one's to read.
func (s *Server) gatewayUsageOfTeam(w http.ResponseWriter, r *http.Request) (*gatewayadmin.Admin, gatewayBudget, usage.Query, bool) {
	a, t, ok := s.enterTeamGateway(w, r)
	return a, gatewayBudget{holder: ledger.Team(t.ID), by: mfa.ScopeForTeam(t.OrgID, t.ID), org: t.OrgID, team: t.ID}, usage.Query{Org: t.OrgID, Team: t.ID}, ok
}

func (s *Server) gatewayUsageOfMine(w http.ResponseWriter, r *http.Request) (*gatewayadmin.Admin, gatewayBudget, usage.Query, bool) {
	fail := func() (*gatewayadmin.Admin, gatewayBudget, usage.Query, bool) {
		return nil, gatewayBudget{}, usage.Query{}, false
	}
	a := s.gateway(w, r)
	if a == nil {
		return fail()
	}
	ctx, team := r.Context(), r.URL.Query().Get("team_id")
	id, _ := auth.FromContext(ctx)
	mine, err := s.authStore().ListMembershipsByUser(ctx, id.UserID)
	if err != nil {
		s.identityFailure(w, r, err)
		return fail()
	}
	if id.PinRefusesTeam(team) || !slices.ContainsFunc(mine, func(m identity.Membership) bool { return m.TeamID == team }) {
		s.gatewayMissing(w, r)
		return fail()
	}
	t, err := s.authStore().GetTeam(ctx, team)
	if err != nil {
		s.authError(w, r, err)
		return fail()
	}
	return a, gatewayBudget{holder: ledger.Member(team, id.UserID), by: mfa.ScopeForTeam(t.OrgID, team), org: t.OrgID, team: team},
		usage.Query{Org: t.OrgID, Team: team, Member: id.UserID}, true
}

// handleGatewayUsage answers with the days ?from= to ?to=, this month without them,
// told apart by ?by=, as JSON or as a file.
func (s *Server) handleGatewayUsage(find gatewayUsageFinder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, b, q, ok := find(w, r)
		if !ok {
			return
		}
		ctx, ask := r.Context(), r.URL.Query()
		now, err := a.Books.Now()
		if err != nil {
			s.gatewayError(w, r, err)
			return
		}
		today := usage.DayOf(now, a.Books.Zone())
		q.From, q.To, q.Most = ask.Get("from"), ask.Get("to"), gatewayUsageLines
		if q.From == "" && q.To == "" {
			q.From, q.To = today[:len("2006-01-")]+"01", today
		}
		for d := range strings.SplitSeq(ask.Get("by"), ",") {
			if d != "" {
				q.By = append(q.By, usage.Dimension(d))
			}
		}
		file := false
		switch format := ask.Get("format"); format {
		case "", "json":
		case "csv":
			file, q.Most = true, gatewayadmin.UsageFileLines
		default:
			s.httpErrorCode(w, r, http.StatusBadRequest, "gateway_invalid", "%q is neither json nor csv", format)
			return
		}
		found, err := a.Usage.Report(ctx, q)
		if err != nil {
			s.gatewayError(w, r, err)
			return
		}
		if file && found.More > 0 {
			s.httpErrorCode(w, r, http.StatusBadRequest, "gateway_invalid", "%d lines, more than the %d of a file: ask for fewer days, or tell fewer things apart", len(found.Lines)+found.More, gatewayadmin.UsageFileLines)
			return
		}
		lines, err := s.nameGatewayUsage(ctx, a, q, found.Lines, !file)
		if err != nil {
			s.gatewayError(w, r, err)
			return
		}
		if file {
			meta := map[string]any{"from": q.From, "to": q.To, "by": ask.Get("by"), "lines": len(lines)}
			kind, target := b.target()
			switch b.by.Kind {
			case mfa.ScopePlatform:
				s.auditPlatform(r, "", "llm_gateway.usage_export", kind, target, meta)
			case mfa.ScopeOrg:
				s.auditOrg(r, b.org, "llm_gateway.usage_export", kind, target, meta)
			default:
				s.auditTenant(r, b.team, "llm_gateway.usage_export", kind, target, meta)
			}
			s.writeGatewayUsageFile(w, r, q, found.By, lines)
			return
		}
		v := gatewayadmin.GatewayUsageView{
			From: q.From, To: q.To, Today: today, Zone: a.Books.Zone().String(), By: append([]usage.Dimension{}, found.By...),
			Total: gatewayadmin.UsageSumsOf(found.Total), Lines: lines, More: found.More,
		}
		if q.Team != b.team {
			v.TeamID = q.Team
		}
		if !found.Counted.IsZero() {
			v.CountedAt = &found.Counted
		}
		if b.by.Kind == mfa.ScopePlatform {
			trials, err := a.Usage.Trials(ctx, q.From, q.To)
			if err != nil {
				s.gatewayError(w, r, err)
				return
			}
			for _, t := range trials {
				v.Certifications = append(v.Certifications, gatewayadmin.GatewayUsageTrial{Day: t.Day, Model: t.Model, Provider: t.Provider, Calls: t.Calls, Amount: t.Spent, Ended: t.Over})
			}
		}
		writeJSON(w, v)
	}
}

// nameGatewayUsage gives their names to what the lines tell apart. For who reads one
// organization, a team that is in another one since has its id alone, and so do its
// people and its keys. An account without a name has its address, if mail lets it, while
// it is in the team: who reads the line sees it there.
func (s *Server) nameGatewayUsage(ctx context.Context, a *gatewayadmin.Admin, q usage.Query, lines []usage.Line, mail bool) ([]gatewayadmin.GatewayUsageLine, error) {
	ids := func(of func(usage.Line) string) []string {
		all := make([]string, 0, len(lines))
		for _, l := range lines {
			if id := of(l); id != "" {
				all = append(all, id)
			}
		}
		slices.Sort(all)
		return slices.Compact(all)
	}
	// A row that does not read has no name, and hides no other.
	readable := func(err error) error {
		var corrupt *identity.BulkDecodeError
		if errors.As(err, &corrupt) {
			return nil
		}
		return err
	}
	orgs, err1 := s.authStore().GetOrgsByIDs(ctx, ids(func(l usage.Line) string { return l.Org }))
	teams, err2 := s.authStore().GetTeamsByIDs(ctx, ids(func(l usage.Line) string { return l.Team }))
	users, err3 := s.authStore().GetUsersByIDs(ctx, ids(func(l usage.Line) string { return l.Member }))
	keys, err4 := a.Catalog.KeysByID(ctx, ids(func(l usage.Line) string { return l.Key }))
	if err := errors.Join(readable(err1), readable(err2), readable(err3), err4); err != nil {
		return nil, fmt.Errorf("name what was used: %w", err)
	}
	members := map[string][]identity.Membership{}
	in := func(team, user string) (bool, error) {
		if _, read := members[team]; !read {
			all, err := s.authStore().ListMembershipsByTeam(ctx, team)
			if err != nil {
				return false, fmt.Errorf("name what was used: %w", err)
			}
			members[team] = all
		}
		return slices.ContainsFunc(members[team], func(m identity.Membership) bool { return m.UserID == user }), nil
	}
	out := make([]gatewayadmin.GatewayUsageLine, 0, len(lines))
	for _, l := range lines {
		v := gatewayadmin.GatewayUsageLine{
			Day: l.Day, OrgID: l.Org, OrgName: orgs[l.Org].Name, TeamID: l.Team, UserID: l.Member, KeyID: l.Key, Model: l.Model, Provider: l.Provider,
			GatewayUsageSums: gatewayadmin.UsageSumsOf(l.Sums),
		}
		if t := teams[l.Team]; q.Org == "" || t.OrgID == q.Org {
			u, k := users[l.Member], keys[l.Key]
			v.TeamName, v.UserName, v.KeyName, v.KeyLast4, v.Bot = t.Name, u.Name, k.Name, k.Last4, k.Bot
			if u.Name == "" && u.Email != "" && mail {
				there, err := in(l.Team, l.Member)
				if err != nil {
					return nil, err
				}
				if there {
					v.UserName = u.Email
				}
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// writeGatewayUsageFile writes the lines for a spreadsheet: amounts in euros, to the
// micro-euro.
func (s *Server) writeGatewayUsageFile(w http.ResponseWriter, r *http.Request, q usage.Query, by []usage.Dimension, lines []gatewayadmin.GatewayUsageLine) {
	type column struct {
		name string
		of   func(gatewayadmin.GatewayUsageLine) string
	}
	// Whoever names a key does not write a formula in somebody else's spreadsheet.
	text := func(name string, of func(gatewayadmin.GatewayUsageLine) string) column {
		return column{name, func(l gatewayadmin.GatewayUsageLine) string {
			v := of(l)
			if strings.IndexAny(v, "=+-@\t\r\n") == 0 {
				v = "'" + v
			}
			return v
		}}
	}
	number := func(name string, of func(gatewayadmin.GatewayUsageLine) int64) column {
		return column{name, func(l gatewayadmin.GatewayUsageLine) string { return strconv.FormatInt(of(l), 10) }}
	}
	amount := func(name string, of func(gatewayadmin.GatewayUsageLine) ledger.Micros) column {
		return column{name, func(l gatewayadmin.GatewayUsageLine) string { return decimalEuros(of(l)) }}
	}
	type line = gatewayadmin.GatewayUsageLine
	told := map[usage.Dimension][]column{
		usage.ByDay:      {text("day", func(l line) string { return l.Day })},
		usage.ByOrg:      {text("organization_id", func(l line) string { return l.OrgID }), text("organization", func(l line) string { return l.OrgName })},
		usage.ByTeam:     {text("team_id", func(l line) string { return l.TeamID }), text("team", func(l line) string { return l.TeamName })},
		usage.ByMember:   {text("person_id", func(l line) string { return l.UserID }), text("person", func(l line) string { return l.UserName })},
		usage.ByKey:      {text("key_id", func(l line) string { return l.KeyID }), text("key", func(l line) string { return l.KeyName }), text("bot", func(l line) string { return l.Bot })},
		usage.ByModel:    {text("model", func(l line) string { return l.Model })},
		usage.ByProvider: {text("provider", func(l line) string { return l.Provider })},
	}
	var columns []column
	for _, d := range by {
		columns = append(columns, told[d]...)
	}
	columns = append(columns,
		number("calls", func(l line) int64 { return l.Calls }),
		number("failed_calls", func(l line) int64 { return l.FailedCalls }),
		number("input_tokens", func(l line) int64 { return l.InputTokens }),
		number("cached_tokens", func(l line) int64 { return l.CachedTokens }),
		number("output_tokens", func(l line) int64 { return l.OutputTokens }),
		amount("euros_before_tax", func(l line) ledger.Micros { return l.Amount }),
		number("estimated_calls", func(l line) int64 { return l.EstimatedCalls }),
		amount("estimated_euros", func(l line) ledger.Micros { return l.EstimatedAmount }),
		amount("corrected_euros", func(l line) ledger.Micros { return l.Corrected }),
	)
	h := w.Header()
	h.Set("Content-Type", "text/csv; charset=utf-8")
	h.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="llm-gateway-usage-%s-%s.csv"`, q.From, q.To))
	h.Set("Cache-Control", "no-store")
	out := csv.NewWriter(w)
	row := make([]string, len(columns))
	for i, c := range columns {
		row[i] = c.name
	}
	_ = out.Write(row)
	for _, l := range lines {
		for i, c := range columns {
			row[i] = c.of(l)
		}
		_ = out.Write(row)
	}
	out.Flush()
	if err := out.Error(); err != nil {
		s.warnf("LLM gateway: %s: the file was cut: %v", r.URL.Path, err)
	}
}

// decimalEuros writes an amount with its six decimals.
func decimalEuros(m ledger.Micros) string {
	sign, v := "", int64(m)
	if v < 0 {
		sign, v = "-", -v
	}
	return fmt.Sprintf("%s%d.%06d", sign, v/1_000_000, v%1_000_000)
}
