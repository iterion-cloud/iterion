package main

import (
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/iterion-cloud/iterion/pkg/cli"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/usage"
)

func newRemoteGatewayUsageCmd() *cobra.Command {
	var platform, mine, file bool
	var org, team, from, to, by string
	cmd := &cobra.Command{
		Use:   "usage (--platform | --org ID | --team ID [--mine]) [--from DAY] [--to DAY] [--by WHAT,…] [--csv]",
		Short: "Who used the LLM gateway, by day, person, key or model: calls, tokens and cost",
		Long: `What was used in some days, this month if none is named: the calls, their tokens
and what they cost, in euros before tax. With --mine, what you used in the team
with your own keys.

--by tells the lines apart: day, org, team, member, key, model, provider, one or
more. A line says its team with its member, and its organization with its team.
Without it, a platform is told by organization, an organization by team, a team by
member and yourself by key.

--csv writes a file for a spreadsheet. The calls are counted every few minutes: the
answer says when. A limit applies at once, whatever is counted here.`,
		Example: `  iterion remote gateway usage --team ID --by member,model
  iterion remote gateway usage --platform --from 2026-12-01 --to 2026-12-31 --by key --csv > december.csv`,
		Args: cobra.NoArgs,
		RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
			ask := url.Values{}
			var path string
			var told usage.Dimension
			switch {
			case platform && org == "" && team == "" && !mine:
				path, told = "/api/gateway/usage", usage.ByOrg
			case org != "" && !platform && team == "" && !mine:
				path, told = "/api/orgs/"+url.PathEscape(org)+"/gateway/usage", usage.ByTeam
			case team != "" && !platform && org == "" && !mine:
				path, told = "/api/teams/"+url.PathEscape(team)+"/gateway/usage", usage.ByMember
			case team != "" && !platform && org == "" && mine:
				path, told = "/api/me/gateway/usage", usage.ByKey
				ask.Set("team_id", team)
			default:
				return errors.New("name exactly one level: --platform, --org ID, or --team ID, with --mine for what you used in it")
			}
			if by == "" {
				by = string(told)
			}
			ask.Set("by", by)
			if from != "" || to != "" {
				ask.Set("from", from)
				ask.Set("to", to)
			}
			if file {
				ask.Set("format", "csv")
				raw, err := c.Call(cmd.Context(), "GET", path+"?"+ask.Encode(), nil, nil)
				if err != nil {
					return err
				}
				p.Raw(raw)
				return nil
			}
			return showGateway(cmd, c, p, path+"?"+ask.Encode(), func(v gatewayadmin.GatewayUsageView) { printGatewayUsage(p, v) })
		}),
	}
	cmd.Flags().BoolVar(&platform, "platform", false, "The whole platform, with what the certifications cost")
	cmd.Flags().StringVar(&org, "org", "", "An organization, by ID")
	cmd.Flags().StringVar(&team, "team", "", "A team, by ID")
	cmd.Flags().BoolVar(&mine, "mine", false, "What you used in --team, with your own keys")
	cmd.Flags().StringVar(&from, "from", "", "The first day, such as 2026-12-01; with --to")
	cmd.Flags().StringVar(&to, "to", "", "The last day, included; with --from")
	cmd.Flags().StringVar(&by, "by", "", "What tells the lines apart: day, org, team, member, key, model, provider")
	cmd.Flags().BoolVar(&file, "csv", false, "Write a file for a spreadsheet")
	cmd.MarkFlagsRequiredTogether("from", "to")
	return cmd
}

// usageNames are the headers of what a report tells apart, and what a line says of it.
var usageNames = map[usage.Dimension]struct {
	header string
	of     func(gatewayadmin.GatewayUsageLine) string
}{
	usage.ByDay:  {"DAY", func(l gatewayadmin.GatewayUsageLine) string { return l.Day }},
	usage.ByOrg:  {"ORGANIZATION", func(l gatewayadmin.GatewayUsageLine) string { return named(l.OrgName, l.OrgID) }},
	usage.ByTeam: {"TEAM", func(l gatewayadmin.GatewayUsageLine) string { return named(l.TeamName, l.TeamID) }},
	usage.ByMember: {"PERSON", func(l gatewayadmin.GatewayUsageLine) string {
		if l.UserID == "" {
			return "(team and bot keys)"
		}
		return named(l.UserName, l.UserID)
	}},
	usage.ByKey:      {"KEY", func(l gatewayadmin.GatewayUsageLine) string { return named(l.KeyName, l.KeyID) }},
	usage.ByModel:    {"MODEL", func(l gatewayadmin.GatewayUsageLine) string { return l.Model }},
	usage.ByProvider: {"PROVIDER", func(l gatewayadmin.GatewayUsageLine) string { return l.Provider }},
}

func named(name, id string) string {
	if name == "" {
		return id
	}
	return name
}

func printGatewayUsage(p *cli.Printer, v gatewayadmin.GatewayUsageView) {
	p.Header("LLM gateway: used from " + v.From + " to " + v.To + " (" + v.Zone + ")")
	if v.TeamID != "" {
		p.KV("Only the team", v.TeamID+": this token reaches no other")
	}
	if v.CountedAt == nil {
		p.KV("Counted", "not yet: try again in a few minutes")
		return
	}
	p.KV("Counted", v.CountedAt.Local().Format("2006-01-02 15:04")+": the calls that ended since are not here")
	p.KV("Spent", euros(v.Total.Amount)+", "+strconv.FormatInt(v.Total.Calls, 10)+" calls")
	if v.Total.EstimatedCalls > 0 {
		p.KV("  estimated", euros(v.Total.EstimatedAmount)+", "+strconv.FormatInt(v.Total.EstimatedCalls, 10)+" calls whose cost nobody reported: they count the most they could cost")
	}
	if v.Total.Corrected != 0 {
		p.KV("  known later", euros(v.Total.Corrected)+", which the budgets did not count")
	}
	// A level says its own organization and team once, in the command.
	var by []usage.Dimension
	for i, d := range v.By {
		above := d == usage.ByOrg || d == usage.ByTeam
		same := !slices.ContainsFunc(v.Lines, func(l gatewayadmin.GatewayUsageLine) bool {
			return usageNames[d].of(l) != usageNames[d].of(v.Lines[0])
		})
		if above && same && i < len(v.By)-1 {
			continue
		}
		by = append(by, d)
	}
	var header []string
	for _, d := range by {
		header = append(header, usageNames[d].header)
	}
	var rows [][]string
	for _, l := range v.Lines {
		var row []string
		for _, d := range by {
			row = append(row, usageNames[d].of(l))
		}
		rows = append(rows, append(row, strconv.FormatInt(l.Calls, 10), strconv.FormatInt(l.InputTokens, 10), strconv.FormatInt(l.CachedTokens, 10), strconv.FormatInt(l.OutputTokens, 10), euros(l.Amount)))
	}
	if len(rows) > 0 {
		p.Table(append(header, "CALLS", "INPUT TOKENS", "OF THEM CACHED", "OUTPUT TOKENS", "SPENT"), rows)
	}
	if v.More > 0 {
		where := "--csv has them"
		if len(v.Lines)+v.More > gatewayadmin.UsageFileLines {
			where = "ask for fewer days, or tell fewer things apart"
		}
		p.Line("%d more lines, which cost less, are in the total alone: %s.", v.More, where)
	}
	for _, t := range v.Certifications {
		state := ""
		if !t.Ended {
			state = ", or more: it did not end"
		}
		p.KV("Certification of "+t.Model, strings.TrimSpace(t.Day+" "+euros(t.Amount)+", which no budget counts"+state))
	}
}
