package dslv8

import (
	"fmt"
	"slices"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/botsource"
)

// report is the census notes: a summary line, then each row's lines in
// the order the rows were read, then each row's history still in profile
// 1. Every line opens with its kind; docs/migrations/v8.md documents them.
// A row to rewrite whose bot has runs waiting on a human or a resume
// names them (stranded, by bot).
func (sv survey) report(history []snapshot, stranded map[botKey][]strandedRun) []string {
	var rewrite, held, refused, unchanged, left, profileOne, strands int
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
			if runs := stranded[botKey{tenant: p.row.TenantID, slug: p.row.Slug}]; len(runs) > 0 {
				strands += len(runs)
				names := make([]string, len(runs))
				for i, r := range runs {
					names[i] = fmt.Sprintf("%s (%s)", r.id, r.status)
				}
				lines = append(lines, fmt.Sprintf("%s %s: %d run(s) launched from the source as it stands — %s — are refused on resume once it is rewritten (the workflow source changed) unless the resume is forced; answer or resume them before --apply",
					strandsKind, src, len(runs), strings.Join(names, ", ")))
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
		left += len(p.left)
		lines = append(lines, leftLines(src, p.left)...)
		if len(p.profileOne) > 0 {
			profileOne++
			lines = append(lines, fmt.Sprintf("profile-1 %s: v8 reads profile 2 only, and these stay in profile 1: %s", src, strings.Join(p.profileOne, ", ")))
		}
	}
	past := historyLines(sv.plans, history)
	summary := fmt.Sprintf("%d source(s): %d to rewrite, %d held, %d refused, %d unchanged; %d construct(s) left to their author; %d source(s) keep a .bot in profile 1; %d past version(s) hold one; %d run(s) of a source to rewrite resume only forced once it is",
		len(sv.plans), rewrite, held, refused, unchanged, left, profileOne, past.versions, strands)
	return append(append([]string{summary}, lines...), past.lines...)
}

// leftLines names what the fixer leaves to the author in one row: one
// line per construct, in the order each first appears, its remedy and
// link said once, then every place it is left at with why.
func leftLines(src string, left []leftover) []string {
	var order []string
	byConstruct := map[string][]leftover{}
	for _, l := range left {
		if _, ok := byConstruct[l.Construct]; !ok {
			order = append(order, l.Construct)
		}
		byConstruct[l.Construct] = append(byConstruct[l.Construct], l)
	}
	lines := make([]string, 0, len(order))
	for _, c := range order {
		ls := byConstruct[c]
		places := make([]string, len(ls))
		for i, l := range ls {
			where := l.file
			if l.Line > 0 {
				where = fmt.Sprintf("%s:%d", l.file, l.Line)
			}
			if l.Node != "" {
				where += " node " + l.Node
			}
			places[i] = where + " " + l.Why
		}
		lines = append(lines, fmt.Sprintf("left %s: [%s] remedy: %s (%s) — at %d place(s): %s", src, c, ls[0].Remedy, ls[0].Link, len(ls), strings.Join(places, "; ")))
	}
	return lines
}

// snapshot is what the report keeps of one retained version of a row:
// whose it is and whether a `.bot` of it is in profile 1, never its files.
type snapshot struct {
	rowID, tenant, slug string
	version             int
	profileOne          bool
}

// snapshotOf is what the report keeps of the retained version v, whose ID
// is its row's.
func snapshotOf(v botsource.BotSource) snapshot {
	return snapshot{rowID: v.ID, tenant: v.TenantID, slug: v.Slug, version: v.Version, profileOne: len(profileOneFiles(v.Files)) > 0}
}

// historyReport is the snapshots still in profile 1: one line per row.
type historyReport struct {
	lines    []string
	versions int
}

// historyLines names, per row, the retained snapshots that hold a `.bot`
// in profile 1, by row id then version. They are the history a pin
// certified, never rewritten: each expires BotSourceVersionTTLDays after
// its write.
func historyLines(plans []rowPlan, history []snapshot) historyReport {
	live := map[string]bool{}
	for _, p := range plans {
		live[p.row.ID] = true
	}
	snaps := slices.Clone(history)
	slices.SortStableFunc(snaps, func(a, b snapshot) int {
		if c := strings.Compare(a.rowID, b.rowID); c != 0 {
			return c
		}
		return a.version - b.version
	})
	var out historyReport
	for i := 0; i < len(snaps); {
		j := i
		var held []string
		for ; j < len(snaps) && snaps[j].rowID == snaps[i].rowID; j++ {
			if snaps[j].profileOne {
				held = append(held, fmt.Sprintf("v%d", snaps[j].version))
			}
		}
		if len(held) > 0 {
			last := snaps[j-1]
			name := fmt.Sprintf("%s/%s (%s)", last.tenant, last.slug, last.rowID)
			if !live[last.rowID] {
				name = fmt.Sprintf("%s/%s (%s, deleted)", last.tenant, last.slug, last.rowID)
			}
			out.versions += len(held)
			out.lines = append(out.lines, fmt.Sprintf("history %s: %s hold a .bot in profile 1; history is never rewritten and each version expires %d days after its write",
				name, strings.Join(held, ", "), botsource.BotSourceVersionTTLDays))
		}
		i = j
	}
	return out
}
