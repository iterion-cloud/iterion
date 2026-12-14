package ciguard

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// exactHermeticFixture is a main package whose behaviour depends on the tag:
// exact.go compiles only under iterion_exact, as exact births do, so a
// binary that prints "exact" holds code the tag selected.
var exactHermeticFixture = map[string]string{
	"go.mod":  "module hermeticfixture\n\ngo 1.22\n",
	"main.go": "package main\n\nimport \"fmt\"\n\nvar mode = \"plain\"\n\nfunc main() { fmt.Println(mode) }\n",
	"exact.go": "//go:build iterion_exact\n\npackage main\n\n" +
		"func init() { mode = \"exact\" }\n",
}

// exactHermeticBuild is one way a build step hands the tag to `go build`.
// script runs under bash from the fixture module, with $OUT naming the
// binary it must write; files are written into the module first. tool is a
// command the spelling needs beyond bash and go.
type exactHermeticBuild struct {
	name   string
	script string
	files  map[string]string
	tool   string
}

// exactHermeticSpellings are the spellings exact_release_source_test.go's
// header names as ones its lexical guard does not follow, each handing
// iterion_exact to a build whose `go build` line shows no tag.
var exactHermeticSpellings = []exactHermeticBuild{
	{
		name:   "declare -x",
		script: "declare -x GOFLAGS=-tags=iterion_exact\ngo build -buildvcs=false -o \"$OUT\" .\n",
	},
	{
		name:   "set -a",
		script: "set -a\nGOFLAGS=-tags=iterion_exact\nset +a\ngo build -buildvcs=false -o \"$OUT\" .\n",
	},
	{
		name:   "eval",
		script: "eval 'export GOFLAGS=-tags=iterion_exact'\ngo build -buildvcs=false -o \"$OUT\" .\n",
	},
	{
		name: "alias",
		script: "shopt -s expand_aliases\nalias go='GOFLAGS=-tags=iterion_exact command go'\n" +
			"go build -buildvcs=false -o \"$OUT\" .\n",
	},
	{
		name:   "xargs",
		script: "printf '%s\\n' -tags=iterion_exact | xargs -I{} go build -buildvcs=false {} -o \"$OUT\" .\n",
		tool:   "xargs",
	},
	{
		name:   "find -exec",
		script: "find tags -type f -name 'iterion_*' -exec sh -c 'go build -buildvcs=false -tags=\"${1##*/}\" -o \"$OUT\" .' _ {} \\;\n",
		files:  map[string]string{"tags/iterion_exact": ""},
		tool:   "find",
	},
	{
		name:   "make",
		script: "make -s -f build.mk\n",
		files: map[string]string{"build.mk": "export GOFLAGS := -tags=iterion_exact\n\n" +
			"all:\n\tgo build -buildvcs=false -o \"$(OUT)\" .\n"},
		tool: "make",
	},
	{
		name:   "BASH_ENV",
		script: "BASH_ENV=\"$PWD/env.sh\" bash -c 'go build -buildvcs=false -o \"$OUT\" .'\n",
		files:  map[string]string{"env.sh": "export GOFLAGS=-tags=iterion_exact\n"},
	},
	{
		name:   "source",
		script: ". ./env.sh\ngo build -buildvcs=false -o \"$OUT\" .\n",
		files:  map[string]string{"env.sh": "export GOFLAGS=-tags=iterion_exact\n"},
	},
	{
		name:   "go env -w",
		script: "go env -w GOFLAGS=-tags=iterion_exact\ngo build -buildvcs=false -o \"$OUT\" .\n",
	},
	{
		name:   "Taskfile env",
		script: "task --silent --taskfile build.yml\n",
		files: map[string]string{"build.yml": "version: '3'\n\nenv:\n  GOFLAGS: -tags=iterion_exact\n\n" +
			"tasks:\n  default:\n    cmds:\n      - go build -buildvcs=false -o \"$OUT\" .\n"},
		tool: "task",
	},
	{
		name:   "Taskfile var",
		script: "task --silent --taskfile build.yml\n",
		files: map[string]string{"build.yml": "version: '3'\n\nvars:\n  LDFLAGS: -s -w\n  BUILDFLAGS: -tags=iterion_exact\n\n" +
			"tasks:\n  default:\n    cmds:\n      - go build -buildvcs=false {{.BUILDFLAGS}} -ldflags=\"{{.LDFLAGS}}\" -o \"$OUT\" .\n"},
		tool: "task",
	},
	{
		name:   "a value built at run time",
		script: "flags=$(printf -- '-tags=%s_%s' iterion exact)\ngo build -buildvcs=false \"$flags\" -o \"$OUT\" .\n",
	},
}

// exactBuildTags returns the -tags build setting `go version -m` reads from
// bin's buildinfo, and whether it records one.
func exactBuildTags(t *testing.T, env []string, bin string) (string, bool) {
	t.Helper()
	cmd := exec.Command("go", "version", "-m", bin)
	cmd.Dir = t.TempDir()
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go version -m %s: %v\n%s", bin, err, out)
	}
	m := regexp.MustCompile(`(?m)^\tbuild\t-tags=(.*)$`).FindStringSubmatch(string(out))
	if m == nil {
		return "", false
	}
	return strings.Trim(m[1], `"`), true
}

// TestHermeticBuildProbeRefusesEveryTagSpelling is the test of the
// guarantee exact_release_source_test.go's lexical guard leans on: the
// probe every shipping step runs (scripts/ci/exact-tag-probe.sh --payload)
// reads what the binary records, so it refuses a tagged build however the
// tag reached `go build`, through each spelling that guard does not follow.
// Every build is hermetic: a fixture module, a scratch HOME, GOPATH, GOENV
// file and GOCACHE, GOWORK off, GOTOOLCHAIN local, GOPROXY off.
//
// Each tainted binary is checked three ways: its buildinfo records the tag
// in its tag list (so a spelling that fails to hand it over is red here, not
// vacuously green at the probe), it runs the code only the tag compiles, and
// the probe refuses it naming the tag.
//
// Mutations seen red: the probe's `case $pb_tags in *"$forbidden_tag"*)`
// arm made to read the binary's file name instead of its buildinfo — every
// spelling's subtest went red on the probe assertion, the clean build stayed
// green; the probe's refusal reworded to drop the tag — every spelling's
// subtest went red on the names-the-tag assertion; the declare -x
// spelling's `-x` dropped, then its tag renamed iterion_exactx — its
// subtest went red on the buildinfo assertion, both times.
func TestHermeticBuildProbeRefusesEveryTagSpelling(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Fatalf("bash is not on PATH: the spellings under test are bash: %v", err)
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Fatalf("go is not on PATH: the hermetic builds need the toolchain go test runs under: %v", err)
	}
	cache := t.TempDir()

	// build runs script from a fresh copy of the fixture module and returns
	// the binary it wrote and the environment it built under.
	build := func(t *testing.T, script string, files map[string]string) (string, []string) {
		t.Helper()
		src := t.TempDir()
		writeFiles(t, src, exactHermeticFixture)
		writeFiles(t, src, files)
		goenv := filepath.Join(t.TempDir(), "go.env")
		if err := os.WriteFile(goenv, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		bin := filepath.Join(t.TempDir(), "iterion")
		// The environment is built from nothing, so no GOFLAGS is inherited;
		// none is set either, as a runner sets none: a Taskfile's env does
		// not override a variable the process environment already holds,
		// even an empty one.
		env := []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + exactGoHome(t),
			"TMPDIR=" + t.TempDir(),
			"GOPATH=" + t.TempDir(),
			"GOCACHE=" + cache,
			"GOENV=" + goenv,
			"GOWORK=off",
			"GOTOOLCHAIN=local",
			"GOPROXY=off",
			"GONOSUMDB=*",
			"CGO_ENABLED=0",
			"LC_ALL=C",
			"OUT=" + bin,
		}
		cmd := exec.Command("bash", "--noprofile", "--norc", "-euo", "pipefail", "-c", script)
		cmd.Dir = src
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build script failed: %v\nscript:\n%s\noutput:\n%s", err, script, out)
		}
		if _, err := os.Stat(bin); err != nil {
			t.Fatalf("the build script wrote no binary at $OUT: %v\nscript:\n%s", err, script)
		}
		return bin, env
	}
	runs := func(t *testing.T, bin string) string {
		t.Helper()
		cmd := exec.Command(bin)
		cmd.Dir = t.TempDir()
		cmd.Env = []string{}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("run %s: %v\n%s", bin, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	t.Run("a clean build passes", func(t *testing.T) {
		bin, env := build(t, "go build -buildvcs=false -o \"$OUT\" .\n", nil)
		if got := runs(t, bin); got != "plain" {
			t.Fatalf("the clean binary prints %q, want plain: the fixture compiled exact code without the tag", got)
		}
		if tags, ok := exactBuildTags(t, env, bin); ok {
			t.Fatalf("the clean binary records -tags=%s", tags)
		}
		out, stderr, code := runExactProbe(t, t.TempDir(), "--payload", bin)
		if code != 0 || !strings.Contains(out, bin+": ") || !strings.Contains(out, "no "+exactTag) {
			t.Fatalf("the probe refused a clean build (exit %d)\nstdout: %s\nstderr: %s", code, out, stderr)
		}
	})

	for _, s := range exactHermeticSpellings {
		t.Run(s.name, func(t *testing.T) {
			if s.tool != "" {
				if _, err := exec.LookPath(s.tool); err != nil {
					t.Skipf("%s is not on PATH, so the %s spelling cannot be built here (run under `devbox run --` to cover it): %v", s.tool, s.name, err)
				}
			}
			bin, env := build(t, s.script, s.files)
			tags, ok := exactBuildTags(t, env, bin)
			if !ok || !slices.Contains(strings.Split(tags, ","), exactTag) {
				t.Fatalf("the %s build's buildinfo records -tags=%q (recorded: %v), not %s: the spelling did not hand over the tag", s.name, tags, ok, exactTag)
			}
			if got := runs(t, bin); got != "exact" {
				t.Fatalf("the %s build prints %q, want exact: the tag is recorded but its code is not compiled in", s.name, got)
			}
			out, stderr, code := runExactProbe(t, t.TempDir(), "--payload", bin)
			if code != 1 {
				t.Fatalf("the probe exited %d on the %s build, want 1 (refused)\nstdout: %s\nstderr: %s", code, s.name, out, stderr)
			}
			want := bin + ": refused — built with -tags=" + tags + ", which contains " + exactTag
			if !strings.Contains(stderr, want) {
				t.Fatalf("the probe refused the %s build without naming the tag\nwant: %s\nstderr: %s", s.name, want, stderr)
			}
		})
	}
}
