package main

import (
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/iterion-cloud/iterion/pkg/cli"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/operatormcp"
)

// remote gateway — the administration of the LLM gateway (ADR-196): what each
// budget may still spend, its limits, its pauses and its keys. Its providers and
// models are in remote_gateway_catalog.go. The instance judges
// who may do what; bot credentials are sealed by the instance.

// gatewayBudgetFlags name one budget.
type gatewayBudgetFlags struct {
	platform               bool
	org, team, member, key string
}

func (f *gatewayBudgetFlags) bind(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&f.platform, "platform", false, "The budget of the whole platform")
	cmd.Flags().StringVar(&f.org, "org", "", "The budget of an organization, by ID")
	cmd.Flags().StringVar(&f.team, "team", "", "The budget of a team, by ID; with --member or --key, one of its own")
	cmd.Flags().StringVar(&f.member, "member", "", "The budget of a member of --team, by user ID")
	cmd.Flags().StringVar(&f.key, "key", "", "The budget of a key of --team, by key ID")
}

const gatewayBudgetUse = "(--platform | --org ID | --team ID [--member ID | --key ID])"

var errGatewayBudget = errors.New("name exactly one budget: --platform, --org ID, or --team ID, with --member ID or --key ID for one of that team's")

// find reads the budget, and returns the path its gestures are under.
func (f *gatewayBudgetFlags) find(cmd *cobra.Command, c *cli.RemoteClient) (base string, b gatewayadmin.GatewayBudgetView, err error) {
	named := 0
	for _, on := range []bool{f.platform, f.org != "", f.team != ""} {
		if on {
			named++
		}
	}
	if named != 1 || f.member != "" && f.key != "" || f.team == "" && (f.member != "" || f.key != "") {
		return "", b, errGatewayBudget
	}
	get := func(path string, out any) error {
		_, err := c.Call(cmd.Context(), "GET", path, nil, out)
		return err
	}
	switch {
	case f.platform:
		var v gatewayadmin.GatewayPlatformView
		err = get("/api/gateway", &v)
		return "/api/gateway", v.Budget, err
	case f.org != "":
		var v gatewayadmin.GatewayOrgView
		err = get("/api/orgs/"+url.PathEscape(f.org)+"/gateway", &v)
		return "/api/gateway/orgs/" + url.PathEscape(f.org), v.Budget, err
	}
	team := "/api/teams/" + url.PathEscape(f.team) + "/gateway"
	if f.key != "" {
		keys, err := gatewayKeys(cmd, c, f.team)
		if err != nil {
			return "", b, err
		}
		i := slices.IndexFunc(keys, func(k gatewayadmin.GatewayKeyView) bool { return k.ID == f.key })
		if i < 0 {
			return "", b, fmt.Errorf("team %s has no gateway key %s", f.team, f.key)
		}
		return team + "/keys/" + url.PathEscape(f.key), keys[i].Budget, nil
	}
	var v gatewayadmin.GatewayTeamView
	if err := get(team, &v); err != nil {
		return "", b, err
	}
	if f.member == "" {
		// The organization decides on the budgets of its teams.
		return "/api/orgs/" + url.PathEscape(v.OrgID) + "/gateway/teams/" + url.PathEscape(f.team), v.Budget, nil
	}
	i := slices.IndexFunc(v.Members, func(m gatewayadmin.GatewayMemberLine) bool { return m.UserID == f.member })
	if i < 0 {
		return "", b, fmt.Errorf("account %s is not a member of team %s", f.member, f.team)
	}
	return team + "/members/" + url.PathEscape(f.member), v.Members[i].Budget, nil
}

// gatewayKeys reads every key of a team.
func gatewayKeys(cmd *cobra.Command, c *cli.RemoteClient, team string) ([]gatewayadmin.GatewayKeyView, error) {
	var all []gatewayadmin.GatewayKeyView
	for after := ""; ; {
		var page gatewayadmin.GatewayKeysView
		if _, err := c.Call(cmd.Context(), "GET", "/api/teams/"+url.PathEscape(team)+"/gateway/keys?after="+url.QueryEscape(after), nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Keys...)
		if after = page.Next; after == "" {
			return all, nil
		}
	}
}

const microsPerEuro = 1_000_000

// parseEuros reads an amount as somebody types it, "12.50", to the micro-euro.
func parseEuros(s string) (ledger.Micros, error) {
	amount, ok := new(big.Rat).SetString(s)
	if !ok || strings.ContainsAny(s, "/eExXpP_") {
		return 0, fmt.Errorf("%q is not an amount in euros, such as 12.50", s)
	}
	amount.Mul(amount, big.NewRat(microsPerEuro, 1))
	if !amount.IsInt() || amount.Sign() < 0 || !amount.Num().IsInt64() || ledger.Micros(amount.Num().Int64()) > ledger.MaxLimit {
		return 0, fmt.Errorf("%q: an amount in euros has six decimals at most, and is between 0 and %d", s, ledger.MaxLimit/microsPerEuro)
	}
	return ledger.Micros(amount.Num().Int64()), nil
}

// euros writes an amount with two decimals, and more only if it has them.
func euros(m ledger.Micros) string {
	s := new(big.Rat).SetFrac64(int64(m), microsPerEuro).FloatString(6)
	for strings.HasSuffix(s, "0") && len(s)-strings.IndexByte(s, '.') > 3 {
		s = s[:len(s)-1]
	}
	return s + " €"
}

func printGatewayBudget(p *cli.Printer, b gatewayadmin.GatewayBudgetView) {
	p.KV("State", b.State)
	for _, s := range b.Stops {
		p.KV("  "+s.Stop, strings.TrimSpace(s.At.Local().Format("2006-01-02 15:04")+" "+s.By))
	}
	if b.State == gatewayadmin.StateUnopened && len(b.Limits)+len(b.Quotas) > 0 {
		p.KV("Starts with", limitsText(b.Limits)+quotasText(quotasIn(b)))
	}
	if len(b.Models) > 0 {
		p.KV("Models", strings.Join(b.Models, ", "))
	}
	var rows [][]string
	for _, w := range b.Windows {
		limit, left, ends := "none", "", ""
		if w.Limit != nil {
			limit, left = euros(*w.Limit), euros(*w.Available)
			if w.TopUp > 0 {
				limit += " (" + euros(w.TopUp) + " topped up)"
			}
		}
		if w.ResetsAt != nil {
			ends = w.ResetsAt.Local().Format("2006-01-02 15:04")
		}
		rows = append(rows, []string{string(w.Period), limit, euros(w.Spent), euros(w.Held), left, ends})
	}
	p.Table([]string{"PERIOD", "LIMIT", "SPENT", "HELD", "LEFT", "STARTS AGAIN"}, rows)
	for _, q := range b.Quotas {
		switch {
		case b.State == gatewayadmin.StateUnopened:
		case q.Most == 0:
			p.KV(quotaName(q.Quota), "0: none leaves")
		default:
			p.KV(quotaName(q.Quota), fmt.Sprintf("%d of %d, starts again at %s", q.Made, q.Most, q.ResetsAt.Local().Format("2006-01-02 15:04")))
		}
	}
}

// quotaName says a quota to a person.
func quotaName(q ledger.Quota) string {
	switch q {
	case ledger.CallsPerMinute:
		return "Calls per minute"
	case ledger.SearchesPerDay:
		return "Web searches per day"
	}
	return string(q)
}

// gatewayLine is one budget among others: its state, what its month spent, and what
// bounds it.
func gatewayLine(b gatewayadmin.GatewayBudgetView) []string {
	spent, left := "", "no limit"
	for _, w := range b.Windows {
		if w.Period == ledger.Month {
			spent = euros(w.Spent)
		}
		if w.Available != nil {
			if left == "no limit" {
				left = ""
			} else {
				left += ", "
			}
			left += euros(*w.Available) + " this " + strings.Replace(string(w.Period), "total", "whole budget", 1)
		}
	}
	quotas := quotasText(quotasIn(b))
	switch {
	case b.State == gatewayadmin.StateUnopened:
		if left = ""; len(b.Limits) > 0 || quotas != "" {
			left = "starts with " + limitsText(b.Limits) + quotas
		}
	case left == "no limit" && quotas != "":
		left = strings.TrimPrefix(quotas, "; ")
	default:
		left += quotas
	}
	return []string{b.State, spent, left}
}

// decideRemoteGateway sends one gesture on a budget, and shows it as it is then.
func decideRemoteGateway(cmd *cobra.Command, c *cli.RemoteClient, p *cli.Printer, method, path string, body any) error {
	var now gatewayadmin.GatewayBudgetView
	raw, err := c.Call(cmd.Context(), method, path, body, &now)
	if err != nil {
		return err
	}
	if p.Format == cli.OutputJSON {
		cli.PrintRemoteJSON(p, raw)
		return nil
	}
	printGatewayBudget(p, now)
	return nil
}

func newRemoteGatewayCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gateway",
		Short: "Administer the LLM gateway: budgets, limits, keys, providers and models (ADR-196)",
		Long: `Administer the LLM gateway of the remote instance: what each budget may still
spend, its limits, its pauses and its keys, who used it, and the providers and models
it serves.

Three levels decide, each on what is under it: the platform on its own budget and
on the organizations', an organization on its teams', a team on its members' and
its keys'. The platform alone decides on the providers and the models. Amounts are
in euros before tax.

Use keys provision to seal a bot credential on the instance without receiving
its secret. Issuing a visible key, rotating a secret and naming an administrator
require a Studio session.`,
	}
	cmd.AddCommand(newRemoteGatewayShowCmd(), newRemoteGatewayLimitsCmd(), newRemoteGatewayPauseCmd(true), newRemoteGatewayPauseCmd(false),
		newRemoteGatewayTopUpCmd(), newRemoteGatewayUsageCmd(), newRemoteGatewayReopenCmd(), newRemoteGatewayMemberKeysCmd(), newRemoteGatewayMemberLimitsCmd(), newRemoteGatewayKeysCmd(), newRemoteGatewayRemoveCmd(),
		newRemoteGatewayCatalogCmd(), newRemoteGatewayRateCmd(), newRemoteGatewayProviderCmd(), newRemoteGatewayModelCmd())
	return cmd
}

func init() { remoteCmd.AddCommand(newRemoteGatewayCmd()) }

func newRemoteGatewayShowCmd() *cobra.Command {
	var platform bool
	var org, team string
	cmd := &cobra.Command{
		Use:   "show [--platform | --org ID | --team ID]",
		Short: "What a level and what is under it may still spend; without a flag, what is yours",
		Args:  cobra.NoArgs,
		RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
			named := 0
			for _, on := range []bool{platform, org != "", team != ""} {
				if on {
					named++
				}
			}
			if named > 1 {
				return errors.New("name one level at most: --platform, --org ID or --team ID")
			}
			switch {
			case platform:
				return showGatewayPlatform(cmd, c, p)
			case org != "":
				return showGateway(cmd, c, p, "/api/orgs/"+url.PathEscape(org)+"/gateway", func(v gatewayadmin.GatewayOrgView) {
					p.Header("LLM gateway: organization " + org)
					printGatewayAbove(p, v.Above)
					printGatewayBudget(p, v.Budget)
					var rows [][]string
					for _, t := range v.Teams {
						rows = append(rows, append([]string{t.TeamID, t.Name}, gatewayLine(t.Budget)...))
					}
					p.Table([]string{"TEAM", "NAME", "STATE", "SPENT THIS MONTH", "LEFT"}, rows)
				})
			case team != "":
				return showGateway(cmd, c, p, "/api/teams/"+url.PathEscape(team)+"/gateway", func(v gatewayadmin.GatewayTeamView) {
					p.Header("LLM gateway: team " + team)
					printGatewayAbove(p, v.Above)
					p.KV("Members' own keys", onOff(v.MemberKeys))
					p.KV("New members start with", limitsText(v.MemberLimits)+quotasText(v.MemberQuotas))
					printGatewayBudget(p, v.Budget)
					var rows [][]string
					for _, m := range v.Members {
						rows = append(rows, append([]string{m.UserID, m.Email}, gatewayLine(m.Budget)...))
					}
					p.Table([]string{"MEMBER", "EMAIL", "STATE", "SPENT THIS MONTH", "LEFT"}, rows)
				})
			}
			return showGatewayMine(cmd, c, p)
		}),
	}
	cmd.Flags().BoolVar(&platform, "platform", false, "The whole platform and its organizations")
	cmd.Flags().StringVar(&org, "org", "", "An organization and its teams, by ID")
	cmd.Flags().StringVar(&team, "team", "", "A team and its members, by ID")
	return cmd
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func printGatewayAbove(p *cli.Printer, a gatewayadmin.GatewayAbove) {
	for _, level := range []struct{ name, state string }{{"The platform", a.Platform}, {"The organization", a.Org}, {"The team", a.Team}} {
		switch level.state {
		case "", gatewayadmin.StateOpen:
		case gatewayadmin.StateExhausted:
			p.KV(level.name, level.state+": only free calls leave")
		default:
			p.KV(level.name, level.state+": no call leaves")
		}
	}
}

func showGateway[T any](cmd *cobra.Command, c *cli.RemoteClient, p *cli.Printer, path string, human func(T)) error {
	var v T
	raw, err := c.Call(cmd.Context(), "GET", path, nil, &v)
	if err != nil {
		return err
	}
	if p.Format == cli.OutputJSON {
		cli.PrintRemoteJSON(p, raw)
		return nil
	}
	human(v)
	return nil
}

func showGatewayMine(cmd *cobra.Command, c *cli.RemoteClient, p *cli.Printer) error {
	var all gatewayadmin.GatewayMyView
	if _, err := c.Call(cmd.Context(), "GET", "/api/me/gateway", nil, &all); err != nil {
		return err
	}
	for i := range all.Teams {
		for t := &all.Teams[i]; t.Next != ""; {
			var page gatewayadmin.GatewayMyView
			if _, err := c.Call(cmd.Context(), "GET", "/api/me/gateway?team_id="+url.QueryEscape(t.TeamID)+"&after="+url.QueryEscape(t.Next), nil, &page); err != nil {
				return err
			}
			if t.Next = ""; len(page.Teams) == 1 { // none once the gateway closed to the team
				t.Keys, t.Next = append(t.Keys, page.Teams[0].Keys...), page.Teams[0].Next
			}
		}
	}
	if p.Format == cli.OutputJSON {
		p.JSON(all)
		return nil
	}
	if len(all.Teams) == 0 {
		p.Line("The LLM gateway is not open to any of your teams.")
	}
	for _, t := range all.Teams {
		p.Header("LLM gateway: you in team " + t.Name + " (" + t.TeamID + ")")
		printGatewayAbove(p, t.Above)
		p.KV("Members' own keys", onOff(t.MemberKeys))
		printGatewayBudget(p, t.Budget)
		printGatewayKeys(p, t.Keys)
	}
	return nil
}

func showGatewayPlatform(cmd *cobra.Command, c *cli.RemoteClient, p *cli.Printer) error {
	var all gatewayadmin.GatewayPlatformView
	for after := ""; ; {
		var page gatewayadmin.GatewayPlatformView
		if _, err := c.Call(cmd.Context(), "GET", "/api/gateway?after="+url.QueryEscape(after), nil, &page); err != nil {
			return err
		}
		all.Budget, all.Orgs = page.Budget, append(all.Orgs, page.Orgs...)
		if after = page.Next; after == "" {
			break
		}
	}
	if p.Format == cli.OutputJSON {
		p.JSON(all)
		return nil
	}
	p.Header("LLM gateway: the platform")
	printGatewayBudget(p, all.Budget)
	var rows [][]string
	for _, o := range all.Orgs {
		rows = append(rows, append([]string{o.OrgID, o.Name}, gatewayLine(o.Budget)...))
	}
	p.Table([]string{"ORGANIZATION", "NAME", "STATE", "SPENT THIS MONTH", "LEFT"}, rows)
	return nil
}

// gatewayAmounts are the flags that set limits: --day, --week, --month and --total.
type gatewayAmounts map[ledger.Period]*string

func (a gatewayAmounts) bind(cmd *cobra.Command) {
	for _, period := range ledger.Periods {
		a[period] = cmd.Flags().String(string(period), "", "The limit per "+string(period)+", in euros before tax, or none")
	}
	cmd.Flags().Lookup("total").Usage = "The limit over the whole life of the budget, in euros before tax, or none"
}

// over returns now with what the flags say of it.
func (a gatewayAmounts) over(cmd *cobra.Command, now map[ledger.Period]ledger.Micros) (map[ledger.Period]ledger.Micros, error) {
	limits := gatewayadmin.LimitsOf(now)
	for period, amount := range a {
		switch {
		case !cmd.Flags().Changed(string(period)):
		case *amount == "none":
			delete(limits, period)
		default:
			limit, err := parseEuros(*amount)
			if err != nil {
				return nil, fmt.Errorf("--%s: %w", period, err)
			}
			limits[period] = limit
		}
	}
	return limits, nil
}

// gatewayQuotas are the flags that set quotas: --calls-per-minute and
// --searches-per-day.
type gatewayQuotas map[ledger.Quota]*string

var gatewayQuotaFlags = map[ledger.Quota]string{ledger.CallsPerMinute: "calls-per-minute", ledger.SearchesPerDay: "searches-per-day"}

func (f gatewayQuotas) bind(cmd *cobra.Command) {
	for quota, flag := range gatewayQuotaFlags {
		f[quota] = cmd.Flags().String(flag, "", quotaName(quota)+" at most, or none")
	}
}

// over returns what the flags say of the quotas now, nil when they say nothing:
// the server then keeps those there are. One that is older than the quotas would
// ignore them without a word, and known is false.
func (f gatewayQuotas) over(cmd *cobra.Command, now map[ledger.Quota]int64, known bool) (map[ledger.Quota]int64, error) {
	quotas, said := gatewayadmin.QuotasOf(now), false
	for quota, text := range f {
		flag := gatewayQuotaFlags[quota]
		if !cmd.Flags().Changed(flag) {
			continue
		}
		said = true
		if *text == "none" {
			delete(quotas, quota)
			continue
		}
		n, err := strconv.ParseInt(*text, 10, 64)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("--%s: %q is not a number of calls, nor none", flag, *text)
		}
		quotas[quota] = n
	}
	switch {
	case !said:
		return nil, nil
	case !known:
		return nil, errors.New("this instance does not know quotas: upgrade it first. Nothing was changed")
	}
	return quotas, nil
}

// quotasIn are the quotas that a view says.
func quotasIn(b gatewayadmin.GatewayBudgetView) map[ledger.Quota]int64 {
	out := map[ledger.Quota]int64{}
	for _, q := range b.Quotas {
		out[q.Quota] = q.Most
	}
	return out
}

func newRemoteGatewayLimitsCmd() *cobra.Command {
	var budget gatewayBudgetFlags
	var models []string
	amounts, quotas := gatewayAmounts{}, gatewayQuotas{}
	cmd := &cobra.Command{
		Use:   "limits " + gatewayBudgetUse + " [--day EUR] [--week EUR] [--month EUR] [--total EUR] [--calls-per-minute N] [--searches-per-day N] [--models NAME,…]",
		Short: "Set the limits of a budget, and open it if nobody did; what you do not name is kept",
		Long: `Set what a budget may spend per day, week and month, or in total, in euros before
tax: "none" removes a limit, 0 admits only free calls. --models are the only models
it may call; an empty value allows every one. What you do not name is kept.

A limit applies to the next call, and to what the period already spent. A quota, which
bounds a number of calls, counts from when it is set: 0 admits none.`,
		Args: cobra.NoArgs,
		RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
			base, now, err := budget.find(cmd, c)
			if err != nil {
				return err
			}
			req := gatewayadmin.GatewayLimitsRequest{Rev: now.Rev, Models: now.Models}
			if req.Limits, err = amounts.over(cmd, now.Limits); err != nil {
				return err
			}
			if req.Quotas, err = quotas.over(cmd, quotasIn(now), now.Quotas != nil); err != nil {
				return err
			}
			if cmd.Flags().Changed("models") {
				req.Models = models
			}
			return decideRemoteGateway(cmd, c, p, "PUT", base+"/limits", req)
		}),
	}
	budget.bind(cmd)
	amounts.bind(cmd)
	quotas.bind(cmd)
	cmd.Flags().StringSliceVar(&models, "models", nil, "The only models it may call; empty allows every one")
	return cmd
}

func newRemoteGatewayPauseCmd(paused bool) *cobra.Command {
	var budget gatewayBudgetFlags
	verb, short := "resume", "Let the calls of a budget leave again"
	if paused {
		verb, short = "pause", "Refuse every call of a budget from now on, and of what is under it"
	}
	cmd := &cobra.Command{
		Use: verb + " " + gatewayBudgetUse, Short: short, Args: cobra.NoArgs,
		RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
			base, now, err := budget.find(cmd, c)
			if err != nil {
				return err
			}
			return decideRemoteGateway(cmd, c, p, "PUT", base+"/pause", gatewayadmin.GatewayPauseRequest{Paused: paused, Rev: now.Rev})
		}),
	}
	budget.bind(cmd)
	return cmd
}

func newRemoteGatewayTopUpCmd() *cobra.Command {
	var budget gatewayBudgetFlags
	var period, amount string
	cmd := &cobra.Command{
		Use:   "top-up " + gatewayBudgetUse + " --period day|week|month|total --amount EUR",
		Short: "Let a budget spend more in the current period alone; its limit is not changed",
		Long: `Let a budget spend --amount euros before tax on top of its limit, in the current
day, week or month, or in total. It is the whole top-up of that period, not an
addition to the one it has: 0 takes it back.`,
		Args: cobra.NoArgs,
		RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
			more, err := parseEuros(amount)
			if err != nil {
				return fmt.Errorf("--amount: %w", err)
			}
			base, now, err := budget.find(cmd, c)
			if err != nil {
				return err
			}
			i := slices.IndexFunc(now.Windows, func(w gatewayadmin.GatewayWindowView) bool { return string(w.Period) == period })
			if i < 0 || now.Windows[i].Limit == nil {
				return fmt.Errorf("this budget has no limit per %q to top up", period)
			}
			return decideRemoteGateway(cmd, c, p, "PUT", base+"/top-up", gatewayadmin.GatewayTopUpRequest{Rev: now.Rev, Period: now.Windows[i].Period, Window: now.Windows[i].Window, Amount: more})
		}),
	}
	budget.bind(cmd)
	cmd.Flags().StringVar(&period, "period", "month", "The period to top up: day, week, month or total")
	cmd.Flags().StringVar(&amount, "amount", "", "The top-up, in euros before tax")
	_ = cmd.MarkFlagRequired("amount")
	return cmd
}

func newRemoteGatewayReopenCmd() *cobra.Command {
	var team, member string
	cmd := &cobra.Command{
		Use:   "reopen --team ID --member ID",
		Short: "Open again the access of a member who left the team and came back",
		Args:  cobra.NoArgs,
		RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
			base, now, err := (&gatewayBudgetFlags{team: team, member: member}).find(cmd, c)
			if err != nil {
				return err
			}
			return decideRemoteGateway(cmd, c, p, "POST", base+"/reopen", gatewayadmin.GatewayRevRequest{Rev: now.Rev})
		}),
	}
	cmd.Flags().StringVar(&team, "team", "", "The team, by ID")
	cmd.Flags().StringVar(&member, "member", "", "The member, by user ID")
	_ = cmd.MarkFlagRequired("team")
	_ = cmd.MarkFlagRequired("member")
	return cmd
}

func newRemoteGatewayMemberKeysCmd() *cobra.Command {
	var team string
	cmd := &cobra.Command{
		Use:       "member-keys on|off --team ID",
		Short:     "Whether the members of a team may issue keys of their own; those they have are kept",
		Args:      cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
		ValidArgs: []string{"on", "off"},
		RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
			_, now, err := (&gatewayBudgetFlags{team: team}).find(cmd, c)
			if err != nil {
				return err
			}
			return decideRemoteGateway(cmd, c, p, "PUT", "/api/teams/"+url.PathEscape(team)+"/gateway/member-keys", gatewayadmin.GatewayMemberKeysRequest{Rev: now.Rev, MemberKeys: args[0] == "on"})
		}),
	}
	cmd.Flags().StringVar(&team, "team", "", "The team, by ID")
	_ = cmd.MarkFlagRequired("team")
	return cmd
}

func newRemoteGatewayMemberLimitsCmd() *cobra.Command {
	var team string
	amounts, quotas := gatewayAmounts{}, gatewayQuotas{}
	cmd := &cobra.Command{
		Use:   "member-limits --team ID [--day EUR] [--week EUR] [--month EUR] [--total EUR] [--calls-per-minute N] [--searches-per-day N]",
		Short: "Set the limits that a new member of a team starts with; what you do not name is kept",
		Long: `Set the limits that a member of the team starts with when they get their first key,
in euros before tax: "none" removes a limit, 0 admits only free calls; a quota of 0
admits none. What you do not name is kept. A member who has a budget already keeps
theirs: change it with "limits --team ID --member ID".`,
		Args: cobra.NoArgs,
		RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
			path := "/api/teams/" + url.PathEscape(team) + "/gateway"
			var v gatewayadmin.GatewayTeamView
			if _, err := c.Call(cmd.Context(), "GET", path, nil, &v); err != nil {
				return err
			}
			limits, err := amounts.over(cmd, v.MemberLimits)
			if err != nil {
				return err
			}
			paces, err := quotas.over(cmd, v.MemberQuotas, v.MemberQuotas != nil)
			if err != nil {
				return err
			}
			raw, err := c.Call(cmd.Context(), "PUT", path+"/member-limits", gatewayadmin.GatewayMemberLimitsRequest{Rev: v.Budget.Rev, MemberLimits: limits, MemberQuotas: paces}, nil)
			if err != nil {
				return err
			}
			if p.Format == cli.OutputJSON {
				cli.PrintRemoteJSON(p, raw)
				return nil
			}
			if paces == nil {
				paces = v.MemberQuotas
			}
			p.KV("New members start with", limitsText(limits)+quotasText(paces))
			return nil
		}),
	}
	cmd.Flags().StringVar(&team, "team", "", "The team, by ID")
	_ = cmd.MarkFlagRequired("team")
	amounts.bind(cmd)
	quotas.bind(cmd)
	cmd.MarkFlagsOneRequired("day", "week", "month", "total", "calls-per-minute", "searches-per-day")
	return cmd
}

// quotasText is quotas after the limits of the same line, empty when there is none.
func quotasText(quotas map[ledger.Quota]int64) string {
	said := ""
	for _, q := range ledger.Quotas {
		if most, ok := quotas[q]; ok {
			said += fmt.Sprintf("; %s: %d", strings.ToLower(quotaName(q)), most)
		}
	}
	return said
}

// limitsText is limits on one line, the shortest period first.
func limitsText(limits map[ledger.Period]ledger.Micros) string {
	var said []string
	for _, period := range ledger.Periods {
		if limit, ok := limits[period]; ok {
			said = append(said, euros(limit)+" per "+string(period))
		}
	}
	if len(said) == 0 {
		return "no limit of their own"
	}
	return strings.Replace(strings.Join(said, ", "), "per total", "in total", 1)
}

func printGatewayKeys(p *cli.Printer, keys []gatewayadmin.GatewayKeyView) {
	var rows [][]string
	for _, k := range keys {
		user, ends := "the team", "never"
		switch {
		case k.Member != "":
			user = "member " + k.Member
		case k.Bot != "":
			user = "bot " + k.Bot
		}
		if k.ExpiresAt != nil {
			ends = k.ExpiresAt.Local().Format("2006-01-02 15:04")
		}
		rows = append(rows, append([]string{k.ID, k.Name, "…" + k.Last4, user, k.State, ends}, gatewayLine(k.Budget)...))
	}
	p.Table([]string{"KEY", "NAME", "SECRET", "USED BY", "STATE", "EXPIRES", "BUDGET", "SPENT THIS MONTH", "LEFT"}, rows)
}

func newRemoteGatewayKeysCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "keys", Short: "Manage team gateway keys and provision sealed bot credentials"}
	var team string
	cmd.PersistentFlags().StringVar(&team, "team", "", "The team, by ID")
	_ = cmd.MarkPersistentFlagRequired("team")
	cmd.AddCommand(newRemoteGatewayProvisionCmd(&team))
	// one makes a gesture on a key at the revision it has now.
	one := func(cmd *cobra.Command, c *cli.RemoteClient, p *cli.Printer, id, method, suffix string, body func(gatewayadmin.GatewayKeyView) any) error {
		keys, err := gatewayKeys(cmd, c, team)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(keys, func(k gatewayadmin.GatewayKeyView) bool { return k.ID == id })
		if i < 0 {
			return fmt.Errorf("team %s has no gateway key %s", team, id)
		}
		var now gatewayadmin.GatewayKeyView
		raw, err := c.Call(cmd.Context(), method, "/api/teams/"+url.PathEscape(team)+"/gateway/keys/"+url.PathEscape(id)+suffix, body(keys[i]), &now)
		if err != nil {
			return err
		}
		if p.Format == cli.OutputJSON {
			cli.PrintRemoteJSON(p, raw)
		} else {
			printGatewayKeys(p, []gatewayadmin.GatewayKeyView{now})
		}
		return nil
	}
	var name, expires string
	edit := &cobra.Command{
		Use: "edit KEY_ID [--name NAME] [--expires TIME|never]", Short: "Name a key, or say when it stops working", Args: cobra.ExactArgs(1),
		RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
			var until *time.Time
			if cmd.Flags().Changed("expires") && expires != "never" {
				t, err := time.Parse(time.RFC3339, expires)
				if err != nil {
					return fmt.Errorf("--expires: %q is neither never nor a time such as 2027-01-31T18:00:00+01:00", expires)
				}
				until = &t
			}
			return one(cmd, c, p, args[0], "PATCH", "", func(k gatewayadmin.GatewayKeyView) any {
				req := gatewayadmin.GatewayEditKeyRequest{Rev: k.Rev, Name: k.Name, ExpiresAt: k.ExpiresAt}
				if cmd.Flags().Changed("name") {
					req.Name = name
				}
				if cmd.Flags().Changed("expires") {
					req.ExpiresAt = until
				}
				return req
			})
		}),
	}
	edit.Flags().StringVar(&name, "name", "", "Its new name")
	edit.Flags().StringVar(&expires, "expires", "", "When it stops working, or never")
	cmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List the keys of a team, never their secrets", Args: cobra.NoArgs,
		RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
			keys, err := gatewayKeys(cmd, c, team)
			if err != nil {
				return err
			}
			if p.Format == cli.OutputJSON {
				p.JSON(gatewayadmin.GatewayKeysView{Keys: append([]gatewayadmin.GatewayKeyView{}, keys...)})
				return nil
			}
			printGatewayKeys(p, keys)
			return nil
		}),
	}, edit, &cobra.Command{
		Use: "revoke KEY_ID", Short: "Turn a key off for good; `pause --key` holds one back for a time", Args: cobra.ExactArgs(1),
		RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
			return one(cmd, c, p, args[0], "DELETE", "", func(gatewayadmin.GatewayKeyView) any { return nil })
		}),
	}, &cobra.Command{
		Use: "end-overlap KEY_ID", Short: "Stop now the former secret of a key that was given another one", Args: cobra.ExactArgs(1),
		RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
			return one(cmd, c, p, args[0], "POST", "/end-overlap", func(k gatewayadmin.GatewayKeyView) any { return gatewayadmin.GatewayRevRequest{Rev: k.Rev} })
		}),
	})
	return cmd
}

func newRemoteGatewayRemoveCmd() *cobra.Command {
	var lost bool
	cmd := &cobra.Command{
		Use:   "remove",
		Short: "Forget that this instance has an LLM gateway (super-admin)",
		Long: `Forget that this instance has an LLM gateway, so that members, teams and
organizations are removed here without asking it. Turn its models off, so that
iterion forgets their prices, and pause the whole gateway first; run this, then take ITERION_LLM_GATEWAY_ADMIN_MONGO_URI away from the servers: a
server that still has it connects again when it restarts.

--lost is for a gateway whose database is gone: nothing is checked.`,
		Args: cobra.NoArgs,
		RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
			path := "/api/gateway"
			if lost {
				path += "?lost=true"
			}
			if _, err := c.Call(cmd.Context(), "DELETE", path, nil, nil); err != nil {
				return err
			}
			p.Line("This instance has no LLM gateway any more.")
			return nil
		}),
	}
	cmd.Flags().BoolVar(&lost, "lost", false, "The gateway's database is gone, and no call can leave through it")
	return cmd
}

func newRemoteGatewayProvisionCmd(team *string) *cobra.Command {
	var req operatormcp.GatewayProvisionRequest
	cmd := &cobra.Command{
		Use:   "provision --request-id ID --name NAME --bot BOT --repo REPO --model MODEL",
		Short: "Seal a gateway key for one bot on the remote instance; return only IDs",
		Long: `Seal a gateway key for one bot on the instance; return only IDs.
Have your secret manager inject ITERION_REMOTE_URL and the dedicated provisioning
token as ITERION_REMOTE_TOKEN for this invocation only. This leaves your normal
login untouched. Never pass the token as an argument. An ordinary PAT cannot
provision a key. Retry with the same request ID and identical arguments.`,
		Args: cobra.NoArgs,
		RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
			result, err := operatormcp.ProvisionGateway(cmd.Context(), c, *team, req)
			if err != nil {
				return err
			}
			if p.Format == cli.OutputJSON {
				p.JSON(result)
			} else {
				p.KV("Key ID", result.KeyID)
				p.KV("Credential ID", result.CredentialID)
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&req.RequestID, "request-id", "", "Unique request ID; reuse it only to retry this same request")
	cmd.Flags().StringVar(&req.Name, "name", "", "Key name")
	cmd.Flags().StringVar(&req.Bot, "bot", "", "Catalog bot ID")
	cmd.Flags().StringVar(&req.Repo, "repo", "", "Canonical lowercase repository path without .git or surrounding slashes (org/news)")
	cmd.Flags().StringVar(&req.Model, "model", "", "Gateway model name")
	for _, flag := range []string{"request-id", "name", "bot", "repo", "model"} {
		_ = cmd.MarkFlagRequired(flag)
	}
	return cmd
}
