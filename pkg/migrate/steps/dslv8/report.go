package dslv8

import (
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/botsource"
)

// report is the census notes: a summary line, then each row's lines in
// the order the rows were read, then each row's history still in profile
// 1. Every line opens with its kind; docs/migrations/v8.md documents them.
func (sv survey) report(versions []botsource.BotSource) []string {
	var rewrite, held, refused, unchanged, left, profileOne int
	var lines []string
	for _, p := range sv.plans {
		src := p.source()
		switch p.verdict {
		case verdictRewrite:
			rewrite++
			lines = append(lines, fmt.Sprintf("rewrite %s: %s", src, strings.Join(p.changes, "; ")))
			for _, pr := range p.prompts {
				lines = append(lines, fmt.Sprintf("prompt %s: %s", src, pr))
			}
		case verdictHeld:
			held++
			lines = append(lines, fmt.Sprintf("held %s: %s; nothing is written", src, p.why))
		case verdictRefused:
			refused++
			lines = append(lines, fmt.Sprintf("refused %s: %s", src, p.why))
		default:
			unchanged++
		}
		for _, n := range p.notes {
			lines = append(lines, fmt.Sprintf("note %s: %s", src, n))
		}
		for _, l := range p.left {
			left++
			where := l.file
			if l.Line > 0 {
				where = fmt.Sprintf("%s:%d", l.file, l.Line)
			}
			if l.Node != "" {
				where += " node " + l.Node
			}
			lines = append(lines, fmt.Sprintf("left %s: %s [%s] %s — remedy: %s (%s)", src, where, l.Construct, l.Why, l.Remedy, l.Link))
		}
		if len(p.profileOne) > 0 {
			profileOne++
			lines = append(lines, fmt.Sprintf("profile-1 %s: v8 reads profile 2 only, and these stay in profile 1: %s", src, strings.Join(p.profileOne, ", ")))
		}
	}
	history := historyLines(sv.plans, versions)
	summary := fmt.Sprintf("%d source(s): %d to rewrite, %d held, %d refused, %d unchanged; %d construct(s) left to their author; %d source(s) keep a .bot in profile 1; %d past version(s) hold one",
		len(sv.plans), rewrite, held, refused, unchanged, left, profileOne, history.versions)
	return append(append([]string{summary}, lines...), history.lines...)
}

// historyReport is the snapshots still in profile 1: one line per row.
type historyReport struct {
	lines    []string
	versions int
}

// historyLines names, per row, the retained snapshots that hold a `.bot`
// in profile 1. They are the history a pin certified, never rewritten:
// each expires BotSourceVersionTTLDays after its write.
func historyLines(plans []rowPlan, versions []botsource.BotSource) historyReport {
	live := map[string]bool{}
	for _, p := range plans {
		live[p.row.ID] = true
	}
	var out historyReport
	for i := 0; i < len(versions); {
		j := i
		var held []string
		for ; j < len(versions) && versions[j].ID == versions[i].ID; j++ {
			if len(profileOneFiles(versions[j].Files)) > 0 {
				held = append(held, fmt.Sprintf("v%d", versions[j].Version))
			}
		}
		if len(held) > 0 {
			row := versions[j-1]
			name := fmt.Sprintf("%s/%s (%s)", row.TenantID, row.Slug, row.ID)
			if !live[row.ID] {
				name = fmt.Sprintf("%s/%s (%s, deleted)", row.TenantID, row.Slug, row.ID)
			}
			out.versions += len(held)
			out.lines = append(out.lines, fmt.Sprintf("history %s: %s hold a .bot in profile 1; history is never rewritten and each version expires %d days after its write",
				name, strings.Join(held, ", "), botsource.BotSourceVersionTTLDays))
		}
		i = j
	}
	return out
}
