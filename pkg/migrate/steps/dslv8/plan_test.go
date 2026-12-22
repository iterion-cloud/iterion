package dslv8

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/fix"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser"
	"github.com/iterion-cloud/iterion/pkg/internal/appinfo"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/removed"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func planOf(t *testing.T, s *Step, row botsource.BotSource) rowPlan {
	t.Helper()
	p, err := s.plan(row, engineFloor())
	if err != nil {
		t.Fatalf("plan %s: %v", row.Slug, err)
	}
	return p
}

func profileOf(src string) int { return parser.ReadPreamble(src).Profile }

// scanSlice visits rows as the store's scan would, in the order given.
func scanSlice(rows []botsource.BotSource) rowScan {
	return func(_ context.Context, visit func(botsource.BotSource) error) error {
		for _, r := range rows {
			if err := visit(r); err != nil {
				return err
			}
		}
		return nil
	}
}

// The stored bundle carrying every construct v8 removes is rewritten with
// the fixer's remedies, every file of its unit included: both files move
// to profile 2 with their aliases spelled anew, the preset moves to its
// file, the manifest sheds compat: and gains the floor the server's write
// admission asks of the result. What only the author can settle stays in
// the source, reported; a file no remedy touches stays byte for byte. The
// rewritten row plans to nothing: a second pass rewrites nothing.
func TestARowCarryingEveryConstructIsRewrittenWithTheFixersRemedies(t *testing.T) {
	s := &Step{}
	row := everyConstructRow()
	p := planOf(t, s, row)
	if p.verdict != verdictRewrite {
		t.Fatalf("verdict %v (%s), want a rewrite", p.verdict, p.why)
	}
	main, tools := p.files["main.bot"], p.files["lib/tools.bot"]
	if profileOf(main) != 2 || profileOf(tools) != 2 {
		t.Fatalf("profiles after the rewrite: main.bot %d, lib/tools.bot %d, want 2 and 2", profileOf(main), profileOf(tools))
	}
	for _, want := range []string{"language: js\n", "permission: ask\n", "deliverables: [\"report.md\"]\n", "tool_policy: [\"read_file\"]\n", `command: "printf 'a\\nb'"`} {
		if !strings.Contains(main, want) {
			t.Errorf("main.bot lacks %q:\n%s", want, main)
		}
	}
	for _, gone := range []string{"presets:", "project_root", "language: node"} {
		if strings.Contains(main, gone) {
			t.Errorf("main.bot still carries %q:\n%s", gone, main)
		}
	}
	if !strings.Contains(tools, "language: py\n") {
		t.Errorf("lib/tools.bot keeps its alias:\n%s", tools)
	}
	if preset := p.files["presets/staging.md"]; !strings.Contains(preset, `target: "staging.example.com"`) {
		t.Errorf("presets/staging.md = %q, want the moved preset", preset)
	}
	manifest := p.files["manifest.yaml"]
	m, err := bundle.DecodeManifest([]byte(manifest), bundle.ManifestFile)
	if err != nil || strings.Contains(manifest, "compat") || m.Requires == nil || !strings.HasPrefix(m.Requires.Iterion, ">= ") {
		t.Fatalf("manifest.yaml = %q (%v), want compat dropped and requires.iterion raised", manifest, err)
	}
	if gap := floorGap(p.files); gap != "" {
		t.Fatalf("the server's syntax-floor admission refuses the rewritten bundle: %s", gap)
	}
	if p.files["skills/note.md"] != row.Files["skills/note.md"] {
		t.Fatal("a file no remedy touches was rewritten")
	}
	if len(p.profileOne) != 0 {
		t.Fatalf("files left in profile 1: %v", p.profileOne)
	}
	left := map[string]int{}
	for _, l := range p.left {
		left[l.Construct]++
	}
	for _, c := range []string{"tool.permission", "deliverables", "tool_policy", "C246"} {
		if left[c] != 1 {
			t.Errorf("%s left %d time(s), want once: %+v", c, left[c], left)
		}
	}

	again := row
	again.Files, again.Version = p.files, row.Version+1
	q := planOf(t, s, again)
	if q.verdict != verdictUnchanged || q.files != nil || len(q.changes) != 0 || len(q.profileOne) != 0 {
		t.Fatalf("the rewritten row plans %v %v %q, want nothing to rewrite", q.verdict, q.changes, q.why)
	}
	if len(q.left) != len(p.left) {
		t.Fatalf("the rewritten row reports %d constructs left, want the same %d", len(q.left), len(p.left))
	}
}

// The census report names, per source, what changes and what is left to
// the author with the remedy and the anchor of its section on the
// migration page, and why a source is held or refused; it counts only the
// rows to rewrite.
func TestTheReportNamesWhatChangesAndWhatIsLeftToTheAuthor(t *testing.T) {
	sv, err := (&Step{}).survey(context.Background(), scanSlice([]botsource.BotSource{everyConstructRow(), cleanRow(), looseRow(), brokenRow()}))
	if err != nil {
		t.Fatal(err)
	}
	if sv.count != 1 {
		t.Fatalf("count %d, want the one row to rewrite", sv.count)
	}
	notes := sv.report(nil, nil)
	if !strings.HasPrefix(notes[0], "4 source(s): 1 to rewrite, 1 held, 1 refused, 1 unchanged; 5 construct(s) left to their author; 2 source(s) keep a .bot in profile 1") {
		t.Fatalf("summary = %q", notes[0])
	}
	has := func(prefix string, parts ...string) {
		t.Helper()
		for _, n := range notes {
			if !strings.HasPrefix(n, prefix) {
				continue
			}
			ok := true
			for _, part := range parts {
				ok = ok && strings.Contains(n, part)
			}
			if ok {
				return
			}
		}
		t.Errorf("no note %q carrying %q in:\n%s", prefix, parts, strings.Join(notes, "\n"))
	}
	has("rewrite team-a/every (row-every v3): ", "main.bot [", "dsl:1", "language:node", "presets", "lib/tools.bot [", "writes presets/staging.md [presets]", "rewrites manifest.yaml [compat]", `manifest.yaml requires.iterion "" → ">= `)
	has("prompt team-a/every (row-every v3): ", "prompt sys", "paragraph breaks")
	for _, c := range []struct{ src, construct string }{
		{"team-a/every (row-every v3)", "tool.permission"},
		{"team-a/every (row-every v3)", "deliverables"},
		{"team-a/every (row-every v3)", "tool_policy"},
		{"team-a/every (row-every v3)", "C246"},
		{"team-b/clean (row-clean v1)", "tool.permission"},
	} {
		e, ok := removed.Lookup(removed.KindDSL, c.construct)
		if !ok {
			t.Fatalf("%s is no DSL entry of the removal registry", c.construct)
		}
		has("left "+c.src+": ["+c.construct+"] ", "remedy: "+e.Remedy, "("+e.Link()+")", "docs/migrations/v8.md#"+e.Anchor, "at 1 place(s): main.bot:")
	}
	has("held team-b/loose (row-loose v2): ", "requires.iterion", "nothing is written")
	has("refused team-c/broken (row-broken v1): ", "does not parse")
	has("profile-1 team-b/loose (row-loose v2): ", "main.bot")
	has("profile-1 team-c/broken (row-broken v1): ", "main.bot")
	for _, n := range notes {
		if strings.Contains(n, os.TempDir()) {
			t.Errorf("a note names the scratch directory: %q", n)
		}
	}
}

// A rewrite the fixer hands over is written only once the whole bundle
// re-parses and compiles to the diagnostics it had minus the ones the
// fixer says its rewrites remove: one that compiles otherwise, or does not
// parse, is held and nothing of the row is written.
func TestTheStepsProofHoldsARewriteThatDoesNotCompileAsItDid(t *testing.T) {
	for name, damage := range map[string]func([]byte) []byte{
		"an edge to no node": func(b []byte) []byte { return bytes.Replace(b, []byte("gen -> done"), []byte("gen -> nowhere"), 1) },
		"no parse":           func(b []byte) []byte { return append(b, []byte("\nworkflow :\n  -> ->\n")...) },
	} {
		t.Run(name, func(t *testing.T) {
			s := &Step{fixFile: func(n string, src []byte, opts fix.Options) (*fix.TargetResult, error) {
				res, err := fix.ToV8(n, src, opts)
				if err != nil {
					return nil, err
				}
				res.Fixed = damage(bytes.Clone(res.Fixed))
				res.Changed = true
				return res, nil
			}}
			p := planOf(t, s, cleanRow())
			if p.verdict != verdictHeld || p.files != nil {
				t.Fatalf("verdict %v, files %v: a rewrite that compiles otherwise was kept", p.verdict, p.files != nil)
			}
			want := "compiles to other diagnostics"
			if name == "no parse" {
				want = "does not re-parse"
			}
			if !strings.Contains(p.why, want) {
				t.Fatalf("held for %q, want %q", p.why, want)
			}
		})
	}
}

// A rewrite whose engine floor no manifest can carry would be refused by
// the server at the row's next write: the row is held, said so, and stays
// in profile 1. A row with no version to write under as an if-match is
// held too: a concurrent edit could be overwritten. A bundle the fixer
// refuses is reported and nothing of it is rewritten.
func TestARowTheStepCannotProveIsHeldOrRefusedAndNeverRewritten(t *testing.T) {
	s := &Step{}
	loose := planOf(t, s, looseRow())
	if loose.verdict != verdictHeld || !strings.Contains(loose.why, "declares no requires.iterion") || loose.files != nil ||
		len(loose.profileOne) != 1 || len(loose.notes) != 1 || !strings.Contains(loose.notes[0], "belongs to no bundle") {
		t.Fatalf("loose row: %+v", loose)
	}
	unversioned := everyConstructRow()
	unversioned.Version = 0
	if p := planOf(t, s, unversioned); p.verdict != verdictHeld || !strings.Contains(p.why, "no version") || p.files != nil {
		t.Fatalf("unversioned row: verdict %v why %q", p.verdict, p.why)
	}
	broken := planOf(t, s, brokenRow())
	if broken.verdict != verdictRefused || !strings.Contains(broken.why, "does not parse") || broken.files != nil {
		t.Fatalf("broken row: verdict %v why %q", broken.verdict, broken.why)
	}
}

// The write goes through the store's versioned writer with the version the
// survey read as its if-match: a row an author edited after the write's
// own read is reported and keeps the author's edit, one the write reads at
// another version than the survey pinned is reported and left as it is,
// one deleted since is reported; an untouched one is written, its version
// bumped. Shown on the memory store, whose Update holds the guard the
// Mongo one does (TestMongoStore).
func TestTheWriteNeverOverwritesAConcurrentEdit(t *testing.T) {
	ctx := context.Background()
	s := &Step{}
	mem := botsource.NewMemoryStore()
	tenant := store.WithTenant(ctx, "team-a")
	seed := everyConstructRow()
	create := func(slug string) botsource.BotSource {
		t.Helper()
		row, err := mem.Create(tenant, botsource.BotSource{TenantID: seed.TenantID, Slug: slug, Files: seed.Files})
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	edited, quiet, bumped, gone := create("edited"), create("quiet"), create("bumped"), create("gone")
	read := []botsource.BotSource{edited, quiet, bumped, gone}
	sv, err := s.survey(ctx, scanSlice(read))
	if err != nil {
		t.Fatal(err)
	}
	if sv.count != 4 {
		t.Fatalf("count %d, want four rewrites", sv.count)
	}

	authored := func(row botsource.BotSource) botsource.BotSource {
		t.Helper()
		row.Files = map[string]string{"main.bot": seed.Files["main.bot"] + "\n## the author's edit\n", "lib/tools.bot": seed.Files["lib/tools.bot"], "manifest.yaml": seed.Files["manifest.yaml"]}
		out, err := mem.Update(tenant, row)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	// edited moves after the write's read (the read below is the one the
	// survey made); bumped moves before it.
	authored(edited)
	bumpedNow := authored(bumped)
	if err := mem.Delete(tenant, gone.ID, gone.Version); err != nil {
		t.Fatal(err)
	}
	second := []botsource.BotSource{edited, quiet, bumpedNow}

	before := time.Now().UTC()
	changed, wrote, err := s.write(ctx, mem, scanSlice(second), sv.pins)
	after := time.Now().UTC()
	if !errors.Is(err, botsource.ErrVersionConflict) || !errors.Is(err, botsource.ErrNotFound) || changed != 1 || !strings.Contains(err.Error(), "--resume") || !strings.Contains(err.Error(), "3 source(s) moved") {
		t.Fatalf("write over concurrent edits: changed %d, err %v; want the untouched row written and the three others reported", changed, err)
	}
	if len(wrote) != 1 || wrote[0].key != (botKey{tenant: quiet.TenantID, slug: quiet.Slug}) || wrote[0].source != "team-a/quiet ("+quiet.ID+" v1)" ||
		wrote[0].at.Before(before) || wrote[0].at.After(after) {
		t.Fatalf("the write names %+v as written, want the one row it wrote, at the instant it wrote it (between %s and %s)", wrote, before, after)
	}
	for _, row := range []botsource.BotSource{edited, bumped} {
		got, err := mem.Get(tenant, row.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Version != 2 || !strings.HasSuffix(got.Files["main.bot"], "## the author's edit\n") || profileOf(got.Files["main.bot"]) == 2 {
			t.Fatalf("the edited row %s = v%d %q: the author's edit was overwritten", row.Slug, got.Version, got.Files["main.bot"])
		}
	}
	written, err := mem.Get(tenant, quiet.ID)
	if err != nil {
		t.Fatal(err)
	}
	if written.Version != 2 || written.UpdatedBy != UpdatedBy || botsource.Digest(written.Files) != sv.pins[quiet.ID].planned {
		t.Fatalf("the untouched row = v%d by %q, want v2 by %q with the planned files", written.Version, written.UpdatedBy, UpdatedBy)
	}
}

// A survey holds what the report says of each row and none of its files:
// the row's files and its rewrite are released once it is planned, and
// the pins keep the version and the digest of what a rewrite writes.
func TestTheSurveyReleasesEachRowsFiles(t *testing.T) {
	sv, err := (&Step{}).survey(context.Background(), scanSlice([]botsource.BotSource{everyConstructRow(), cleanRow()}))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range sv.plans {
		if p.row.Files != nil || p.files != nil {
			t.Fatalf("the survey keeps the files of %s", p.source())
		}
	}
	want, _, err := PlanFiles(everyConstructRow())
	if err != nil {
		t.Fatal(err)
	}
	if got := sv.pins["row-every"]; got.version != 3 || got.planned != botsource.Digest(want) || len(sv.pins) != 1 {
		t.Fatalf("pins %+v, want row-every at v3 with the digest of its rewrite", sv.pins)
	}
}

// The floor a rewrite declares is the release its rewritten sources need
// — the floors table (bundle.RequiredRelease) read from the release that
// first reads profile 2 — and never the version of the build that runs
// the migration: a build below the migrating one that reads the sources
// keeps launching the rewritten bot, and the server's write admission
// checks the declared floor against such a fleet.
func TestTheFloorARewriteDeclaresIsWhatItsSourcesNeedNotTheMigratingBuild(t *testing.T) {
	saved := appinfo.Version
	t.Cleanup(func() { appinfo.Version = saved })
	appinfo.Version = "v7.99.0"
	p := planOf(t, &Step{}, everyConstructRow())
	if p.verdict != verdictRewrite {
		t.Fatalf("verdict %v (%s), want a rewrite", p.verdict, p.why)
	}
	m, err := bundle.DecodeManifest([]byte(p.files["manifest.yaml"]), bundle.ManifestFile)
	if err != nil || m.Requires == nil {
		t.Fatalf("manifest.yaml = %q (%v), want requires.iterion", p.files["manifest.yaml"], err)
	}
	need, reason := bundle.RequiredRelease(bundle.MaxSyntaxRequirements(p.files))
	if c, ok := bundle.CompareVersions(need, parser.ProfileSince[2]); !ok || c < 0 {
		t.Fatalf("the rewritten sources need %q (%s), want at least the release that reads profile 2", need, reason)
	}
	if m.Requires.Iterion != ">= "+need {
		t.Fatalf("requires.iterion %q, want %q: what the rewritten sources need (%s)", m.Requires.Iterion, ">= "+need, reason)
	}
	for _, build := range []string{"7.56.0", "7.0.0", need} {
		if v, why := bundle.CheckManifestEngine(m, build); v != bundle.EngineOK {
			t.Fatalf("a %s build refuses the rewritten bot (%v): %s", build, v, why)
		}
	}
}

// The census fingerprint is the rows read, the build that plans them and
// the floor a rewrite would declare: the same rows give the same
// fingerprint and report, a row written since gives another, and so does
// another build, whose fixer may rewrite otherwise — while the floor it
// writes stays what the sources need.
func TestTheSurveyFingerprintsTheRowsAndTheBuild(t *testing.T) {
	s := &Step{}
	ctx := context.Background()
	rows := scanSlice([]botsource.BotSource{everyConstructRow(), cleanRow()})
	a, err := s.survey(ctx, rows)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.survey(ctx, rows)
	if err != nil {
		t.Fatal(err)
	}
	if a.fingerprint != b.fingerprint || strings.Join(a.report(nil, nil), "\n") != strings.Join(b.report(nil, nil), "\n") {
		t.Fatal("two surveys of the same rows disagree")
	}
	moved := []botsource.BotSource{everyConstructRow(), cleanRow()}
	moved[1].Version++
	c, err := s.survey(ctx, scanSlice(moved))
	if err != nil {
		t.Fatal(err)
	}
	if c.fingerprint == a.fingerprint {
		t.Fatal("a row written since the census leaves the fingerprint as it was")
	}
	saved := appinfo.Version
	t.Cleanup(func() { appinfo.Version = saved })
	appinfo.Version = "v7.99.0"
	d, err := s.survey(ctx, rows)
	if err != nil {
		t.Fatal(err)
	}
	if d.fingerprint == a.fingerprint {
		t.Fatal("another build shares the census fingerprint")
	}
	if strings.Join(d.report(nil, nil), "\n") != strings.Join(a.report(nil, nil), "\n") {
		t.Fatalf("a v7.99.0 build reports another rewrite than the unversioned one:\n%s\n---\n%s", strings.Join(d.report(nil, nil), "\n"), strings.Join(a.report(nil, nil), "\n"))
	}
}

// The history a pin certified is read and never rewritten: its versions
// still in profile 1 are named per row, by version, a deleted row's
// included, whatever order the scan visits them in.
func TestTheReportNamesTheHistoryStillInProfileOne(t *testing.T) {
	sv, err := (&Step{}).survey(context.Background(), scanSlice([]botsource.BotSource{cleanRow()}))
	if err != nil {
		t.Fatal(err)
	}
	v1, v2, v3 := looseRow(), cleanRow(), looseRow()
	v1.ID, v1.Version, v2.ID, v2.Version, v3.ID, v3.Version = "row-clean", 1, "row-clean", 2, "row-clean", 3
	v1.Slug, v3.Slug = "clean", "clean"
	gone := looseRow()
	gone.ID, gone.Version = "row-gone", 4
	visited := []snapshot{snapshotOf(v1), snapshotOf(v2), snapshotOf(v3), snapshotOf(gone)}
	for _, order := range [][]int{{0, 1, 2, 3}, {3, 2, 1, 0}} {
		var history []snapshot
		for _, i := range order {
			history = append(history, visited[i])
		}
		notes := sv.report(history, nil)
		joined := strings.Join(notes, "\n")
		if !strings.Contains(notes[0], "3 past version(s) hold one") ||
			!strings.Contains(joined, "history team-b/clean (row-clean): v1, v3 hold a .bot in profile 1") ||
			!strings.Contains(joined, "history team-b/loose (row-gone, deleted): v4 hold") {
			t.Fatalf("history lines, visited in order %v:\n%s", order, joined)
		}
	}
}

// The step applies to the Mongo store only, and says where a local bot is
// rewritten instead.
func TestTheStepAppliesToTheMongoStoreOnly(t *testing.T) {
	s := &Step{}
	if ok, _ := s.AppliesTo(migrate.BackendMongo); !ok {
		t.Fatal("the step does not apply to the Mongo store")
	}
	if ok, why := s.AppliesTo(migrate.BackendFS); ok || !strings.Contains(why, "iterion fix --to v8") {
		t.Fatalf("on a filesystem store: applies %v, reason %q", ok, why)
	}
	if req := s.Requirements(); req.Boot || len(req.Capabilities) != 0 {
		t.Fatalf("requirements %+v: the boot floor must not wait for the step", req)
	}
}

// The scratch directory is removed only when it is one a plan created.
func TestTheScratchRemovalRefusesADirectoryItDidNotCreate(t *testing.T) {
	dir := t.TempDir()
	if err := removeScratch(dir); err == nil {
		t.Fatalf("removeScratch(%s) removed a directory no plan created", dir)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the refused directory is gone: %v", err)
	}
}

// A census pins what the fixer writes, not only the build's version: two
// builds of the same version whose fixers rewrite a row otherwise give two
// fingerprints, so a census by one does not authorise the other's apply
// (the runner refuses an apply whose live fingerprint is not the census's).
func TestACensusPinsTheFixersOutput(t *testing.T) {
	ctx := context.Background()
	rows := scanSlice([]botsource.BotSource{everyConstructRow(), cleanRow()})
	otherwise := &Step{fixFile: func(n string, src []byte, opts fix.Options) (*fix.TargetResult, error) {
		res, err := fix.ToV8(n, src, opts)
		if err != nil || !res.Changed {
			return res, err
		}
		res.Fixed = append(bytes.Clone(res.Fixed), []byte("\n## rewritten by another build\n")...)
		return res, nil
	}}
	a, err := (&Step{}).survey(ctx, rows)
	if err != nil {
		t.Fatal(err)
	}
	b, err := otherwise.survey(ctx, rows)
	if err != nil {
		t.Fatal(err)
	}
	if a.count != 1 || b.count != 1 || a.pins["row-every"].planned == b.pins["row-every"].planned {
		t.Fatalf("counts %d and %d, planned %q and %q: want one rewrite each, written otherwise", a.count, b.count, a.pins["row-every"].planned, b.pins["row-every"].planned)
	}
	if a.fingerprint == b.fingerprint {
		t.Fatalf("two fixers that rewrite the row otherwise share the census fingerprint %s", a.fingerprint)
	}
}

// The floor a rewrite writes is never below what the rewritten bundle
// asks for: a manifest key that asks for a later release than the sources
// (`category`, bundle.CatalogTaxonomySince) raises it to that release,
// whether the manifest declares no floor or one below it, and the server's
// admission then accepts the rewritten bundle (floorGap). A declared floor
// above it is kept.
func TestTheFloorARewriteWritesKeepsWhatTheManifestAsks(t *testing.T) {
	// floortest:exempt CatalogTaxonomySince — the key's floor is compared with the sources' own need, never assumed above it: the case holds whatever order the release cut gives the two.
	keyFloor := laterRelease(t, bundle.CatalogTaxonomySince, sourcesNeed(t, looseV7Bot))
	for name, c := range map[string]struct{ requires, want string }{
		"no requires":            {"", ">= " + keyFloor},
		"requires below the key": {"requires:\n  iterion: \">= 3.0.0\"\n", ">= " + keyFloor},
		"requires above the key": {"requires:\n  iterion: \">= 99.0.0\"\n", ">= 99.0.0"},
	} {
		t.Run(name, func(t *testing.T) {
			row := botsource.BotSource{ID: "row-cat", TenantID: "team-v", Slug: "cat", Version: 2, Origin: "tenant",
				Files: map[string]string{"main.bot": looseV7Bot, "manifest.yaml": "name: cat\nschema_version: 1\ncategory: verify\n" + c.requires}}
			p := planOf(t, &Step{}, row)
			if p.verdict != verdictRewrite {
				t.Fatalf("verdict %v (%s), want a rewrite", p.verdict, p.why)
			}
			m, err := bundle.DecodeManifest([]byte(p.files["manifest.yaml"]), bundle.ManifestFile)
			if err != nil || m.Requires == nil {
				t.Fatalf("manifest.yaml = %q (%v), want requires.iterion", p.files["manifest.yaml"], err)
			}
			if m.Requires.Iterion != c.want {
				t.Fatalf("requires.iterion %q, want %q", m.Requires.Iterion, c.want)
			}
			if gap := floorGap(p.files); gap != "" {
				t.Fatalf("the server's admission refuses the rewritten bundle: %s", gap)
			}
		})
	}
}

// The census names, under each row to rewrite, the runs of its bot that
// wait on a human or a resume — they are refused on resume once the source
// is rewritten unless forced — and counts them in its summary; a run of a
// row the census does not rewrite, or of another tenant's bot of the same
// slug, is named nowhere.
func TestTheCensusNamesTheRunsARewriteStrands(t *testing.T) {
	every, clean := everyConstructRow(), cleanRow()
	stranded := map[botKey][]strandedRun{
		{tenant: every.TenantID, slug: every.Slug}: {
			{id: "run-1", status: store.RunStatusPausedWaitingHuman},
			{id: "run-2", status: store.RunStatusFailedResumable},
		},
		{tenant: "team-z", slug: every.Slug}:       {{id: "run-other-tenant", status: store.RunStatusPausedWaitingHuman}},
		{tenant: clean.TenantID, slug: clean.Slug}: {{id: "run-clean", status: store.RunStatusPausedWaitingHuman}},
	}
	sv, err := (&Step{}).survey(context.Background(), scanSlice([]botsource.BotSource{every, clean}))
	if err != nil {
		t.Fatal(err)
	}
	notes := sv.report(nil, stranded)
	joined := strings.Join(notes, "\n")
	if !strings.HasSuffix(notes[0], "; 2 run(s) of a source to rewrite resume only forced once it is") {
		t.Fatalf("summary = %q, want the two stranded runs counted", notes[0])
	}
	want := "strands team-a/every (row-every v3): 2 run(s) launched from the source as it stands are refused on resume once it is rewritten (the workflow source changed) unless the resume is forced — waiting on an answer or a resume: run-1 (paused_waiting_human), run-2 (failed_resumable); answer or resume them before --apply"
	if !strings.Contains(joined, want) {
		t.Fatalf("no %q in:\n%s", want, joined)
	}
	for _, other := range []string{"run-other-tenant", "run-clean"} {
		if strings.Contains(joined, other) {
			t.Fatalf("the census names %s, a run no rewrite strands:\n%s", other, joined)
		}
	}
}

// The census reads the stranded runs through the read it is given, and a
// failure of that read fails the census rather than reporting no run.
func TestACensusWhoseRunReadFailsFails(t *testing.T) {
	boom := errors.New("runs unreadable")
	s := &Step{runs: func(context.Context, []botKey) (map[botKey][]strandedRun, error) { return nil, boom }}
	if _, err := s.readRuns(context.Background(), nil, []botKey{{tenant: "team-a", slug: "every"}}); !errors.Is(err, boom) {
		t.Fatalf("readRuns = %v, want the read's failure", err)
	}
}

// What the fixer leaves to the author is said once per construct per
// row: its remedy and link on one line, then every place it is left at.
func TestTheReportSaysEachRemedyOncePerConstruct(t *testing.T) {
	p := planOf(t, &Step{}, everyConstructRow())
	p.left = append(p.left, p.left[0], p.left[0])
	sv := survey{plans: []rowPlan{p}}
	var lines []string
	for _, n := range sv.report(nil, nil) {
		if strings.HasPrefix(n, "left ") {
			lines = append(lines, n)
		}
	}
	constructs := map[string]bool{}
	for _, l := range p.left {
		constructs[l.Construct] = true
	}
	if len(lines) != len(constructs) {
		t.Fatalf("%d left line(s) for %d construct(s):\n%s", len(lines), len(constructs), strings.Join(lines, "\n"))
	}
	first := p.left[0]
	for _, l := range lines {
		if strings.Contains(l, "["+first.Construct+"]") {
			if strings.Count(l, first.Remedy) != 1 || strings.Count(l, first.Link) != 1 || !strings.Contains(l, "at 3 place(s)") {
				t.Fatalf("the line of %s = %q, want its remedy and link once and its three places", first.Construct, l)
			}
			return
		}
	}
	t.Fatalf("no left line for %s", first.Construct)
}

// sourcesNeed is the release the rewrite of src alone needs, its manifest
// aside.
func sourcesNeed(t *testing.T, src string) string {
	t.Helper()
	p := planOf(t, &Step{}, botsource.BotSource{ID: "row-src", TenantID: "team-v", Slug: "src", Version: 2, Origin: "tenant",
		Files: map[string]string{"main.bot": src}})
	need, _ := bundle.RequiredRelease(bundle.MaxSyntaxRequirements(map[string]string{"main.bot": p.files["main.bot"]}))
	return need
}

// laterRelease is the later of two releases; an empty one (no floor) is
// below any.
func laterRelease(t *testing.T, a, b string) string {
	t.Helper()
	if a == "" || b == "" {
		return a + b
	}
	c, ok := bundle.CompareVersions(a, b)
	if !ok {
		t.Fatalf("releases %q and %q do not compare", a, b)
	}
	if c < 0 {
		return b
	}
	return a
}
