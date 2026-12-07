package ciguard

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/gittest"
)

// Exercise the shipped member and real workflow, substituting only its external
// services. Capture argv at the Go boundary: a timeout is one argument even
// when the operator supplies shell syntax, and every original selector survives.
func TestMongoMemberTimeoutOverride(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("yq"); err != nil {
		t.Skip("yq is required to derive the real workflow; devbox and CI provide it")
	}
	baseline := runMongoTimeoutMember(t, nil, false)
	if len(baseline) < 2 {
		t.Fatal("expected multiple workflow invocations, including targeted tests")
	}
	for _, tc := range []struct {
		name   string
		value  string
		failGo bool
	}{
		{name: "empty keeps defaults"},
		{name: "extended budget", value: "40m"},
		{name: "explicit zero", value: "0"},
		{name: "shell syntax is data", value: "40m; touch INJECTION; $(touch INJECTION)\n\t`touch INJECTION`"},
		{name: "failed invocation stays red", value: "40m", failGo: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runMongoTimeoutMember(t, &tc.value, tc.failGo)
			if len(got) != len(baseline) {
				t.Fatalf("ran %d invocations, want all %d", len(got), len(baseline))
			}
			for i, args := range got {
				want := slices.Clone(baseline[i])
				if tc.value != "" {
					want = append(want, "-timeout="+tc.value)
				}
				if !slices.Equal(args, want) {
					t.Errorf("invocation %d argv = %q, want %q", i+1, args, want)
				}
			}
		})
	}
}

func runMongoTimeoutMember(t *testing.T, override *string, failGo bool) [][]string {
	t.Helper()
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q")
	bin := filepath.Join(root, "bin")
	evidence := filepath.Join(root, "evidence")
	mustMkdir(t, bin)
	mustMkdir(t, filepath.Join(root, ".github", "workflows"))
	mustWrite(t, filepath.Join(root, ".github", "workflows", "tests.yml"), string(mustRead(t, workflowPaths[0])), 0o644)
	script := filepath.Join(root, "member.sh")
	mustWrite(t, script, string(mustRead(t, scriptUnderTest(t, "../../scripts/ci/mongo-conformance.sh"))), 0o755)
	mustWrite(t, filepath.Join(bin, "docker"), `#!/bin/sh
case "$1" in
  exec) echo PRIMARY ;;
esac
exit 0
`, 0o755)
	// The port is pinned below; python3 is only the member's TCP probe.
	mustWrite(t, filepath.Join(bin, "python3"), "#!/bin/sh\nexit 0\n", 0o755)
	mustWrite(t, filepath.Join(bin, "go"), `#!/bin/sh
n=0
if [ -f "$ITERION_CI_GATE_EVIDENCE/count" ]; then
  read -r n < "$ITERION_CI_GATE_EVIDENCE/count"
fi
n=$((n + 1))
printf '%s\n' "$n" > "$ITERION_CI_GATE_EVIDENCE/count"
printf '%s\0' "$@" > "$ITERION_CI_GATE_EVIDENCE/args.$n"
printf '%s' "$GOFLAGS" > "$ITERION_CI_GATE_EVIDENCE/flags.$n"
printf '%s\n' '{"Action":"pass","Package":"stub"}'
if [ "$n" = 2 ] && [ "$FAIL_GO" = yes ]; then exit 7; fi
`, 0o755)
	cmd := exec.Command("bash", script)
	cmd.Dir = root
	cmd.Env = append(scriptEnv(t),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"ITERION_CI_GATE_EVIDENCE="+evidence,
		"ITERION_MONGO_CONF_PORT=29999", "ITERION_MONGO_CONF_CONTAINER=stub",
		"GOFLAGS=-tags=iterion_exact -json", "FAIL_GO=no")
	if override != nil {
		cmd.Env = append(cmd.Env, "ITERION_TEST_TIMEOUT="+*override)
	}
	wantCode := 0
	if failGo {
		cmd.Env = append(cmd.Env, "FAIL_GO=yes")
		wantCode = 1
	}
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run member: %v", err)
		}
		code = exit.ExitCode()
	}
	if code != wantCode {
		t.Errorf("member exit = %d, want %d\n%s", code, wantCode, out)
	}
	if _, err := os.Stat(filepath.Join(root, "INJECTION")); !os.IsNotExist(err) {
		t.Errorf("timeout was executed as shell syntax: marker stat = %v", err)
	}
	rows := strings.Split(strings.TrimSpace(string(mustRead(t, filepath.Join(evidence, "mongo-conformance.matrix")))), "\n")
	derived := derivedCount.FindSubmatch(out)
	if derived == nil || string(derived[1]) != strconv.Itoa(len(rows)) {
		t.Fatalf("matrix does not cover every derived invocation: %d rows\n%s", len(rows), out)
	}
	var allArgs [][]string
	for i, row := range rows {
		fields := strings.Split(row, "\t")
		if len(fields) != 4 {
			t.Fatalf("matrix row must remain one TSV record: %q", row)
		}
		wantStatus := "0"
		if failGo && i == 1 {
			wantStatus = "7"
		}
		if fields[1] != wantStatus {
			t.Errorf("invocation %d status = %s, want %s", i+1, fields[1], wantStatus)
		}
		args := strings.TrimSuffix(string(mustRead(t, filepath.Join(evidence, fmt.Sprintf("args.%d", i+1)))), "\x00")
		allArgs = append(allArgs, strings.Split(args, "\x00"))
		flags := string(mustRead(t, filepath.Join(evidence, fmt.Sprintf("flags.%d", i+1))))
		if flags != "-tags=iterion_exact -json" {
			t.Errorf("invocation %d changed GOFLAGS: %q", i+1, flags)
		}
		log := mustRead(t, fields[2])
		if !json.Valid(log) {
			t.Errorf("invocation %d polluted the JSON stream: %s", i+1, log)
		}
	}
	return allArgs
}
