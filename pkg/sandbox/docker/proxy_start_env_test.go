package docker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/sandbox"
)

func TestStartProxyEnvironmentStaysOffArgvAndClientEnv(t *testing.T) {
	for _, mode := range []string{"", "once", "always"} {
		t.Run("conflict="+mode, func(t *testing.T) {
			cli, log := fakeDaemon(t)
			t.Setenv("FAKE_DAEMON_CONFLICT", mode)
			t.Setenv("HTTP_PROXY", "http://host-original.invalid:3128")
			t.Setenv("TMPDIR", t.TempDir())
			evidence := filepath.Join(t.TempDir(), "env-file")
			t.Setenv("PROXY_ENV_EVIDENCE", evidence)
			raw, err := os.ReadFile(cli.path)
			if err != nil {
				t.Fatal(err)
			}
			probe := `    envfile=""
    prev=""
    for arg do
      if [ "$prev" = --env-file ]; then envfile="$arg"; fi
      prev="$arg"
    done
    [ -n "$envfile" ] || exit 81
    [ "$(stat -c %a "$envfile")" = 600 ] || exit 82
    [ "$HTTP_PROXY" = http://host-original.invalid:3128 ] || exit 83
    cat "$envfile" > "$PROXY_ENV_EVIDENCE"
`
			script := strings.Replace(string(raw), "  run)\n", "  run)\n"+probe, 1)
			if err := os.WriteFile(cli.path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			const endpoint = "http://t:synthetic-proxy-secret-2923@host.docker.internal:18080"
			spec := lifecycleSpec()
			spec.Env["HTTPS_PROXY"] = endpoint
			d := fakeDriver(t, cli)
			prepared, err := d.Prepare(context.Background(), spec)
			if err != nil {
				t.Fatal(err)
			}
			run, err := d.Start(context.Background(), prepared, sandbox.RunInfo{RunID: "proxy-file", WorkspacePath: t.TempDir(), ProxyEndpoint: endpoint})
			if mode == "always" {
				if err == nil {
					t.Fatal("conflict did not fail")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = run.Cleanup(context.Background()) })
			}
			contents, readErr := os.ReadFile(evidence)
			if readErr != nil {
				t.Fatal(readErr)
			}
			for _, name := range proxyEnvNames {
				if !strings.Contains(string(contents), name+"="+endpoint+"\n") {
					t.Errorf("missing effective proxy %s", name)
				}
			}
			runCount := 0
			for _, inv := range invocations(t, log) {
				for i, a := range inv {
					if strings.Contains(a, "synthetic-proxy-secret-2923") {
						t.Fatalf("proxy credential on argv: %q", inv)
					}
					if a == "--env-file" {
						if _, e := os.Stat(inv[i+1]); !os.IsNotExist(e) {
							t.Fatalf("private file survives Start: %v", e)
						}
					}
				}
				if inv[0] == "run" {
					runCount++
				}
			}
			want := 1
			if mode != "" {
				want = 2
			}
			if runCount != want {
				t.Fatalf("create attempts %d, want%d", runCount, want)
			}
		})
	}
}

func TestProxyStartEnvFileRefusesLineInjection(t *testing.T) {
	for _, suffix := range []string{"\nINJECTED=yes", "\r", "\x00"} {
		dir := t.TempDir()
		t.Setenv("TMPDIR", dir)
		file, err := proxyStartEnvFile("http://synthetic-token@proxy" + suffix)
		if err == nil || file != "" {
			t.Fatalf("invalid endpoint accepted: path%q err%v", file, err)
		}
		entries, e := os.ReadDir(dir)
		if e != nil || len(entries) != 0 {
			t.Fatalf("refusal left files: %v %v", entries, e)
		}
		if strings.Contains(err.Error(), "synthetic-token") {
			t.Fatal("refusal leaked token")
		}
	}
}

// The run's git configuration through the environment carries the git
// gateway's bearer (`http.<gateway>/.extraHeader`): Start hands the
// GIT_CONFIG_* entries to the container through a private env file, never
// the `docker run` argv any host user can read, and removes the file.
func TestStartGitConfigEnvironmentStaysOffArgv(t *testing.T) {
	cli, log := fakeDaemon(t)
	t.Setenv("TMPDIR", t.TempDir())
	evidence := filepath.Join(t.TempDir(), "env-files")
	t.Setenv("GITCFG_ENV_EVIDENCE", evidence)
	raw, err := os.ReadFile(cli.path)
	if err != nil {
		t.Fatal(err)
	}
	probe := `    prev=""
    for arg do
      if [ "$prev" = --env-file ]; then
        [ "$(stat -c %a "$arg")" = 600 ] || exit 82
        cat "$arg" >> "$GITCFG_ENV_EVIDENCE"
      fi
      prev="$arg"
    done
`
	script := strings.Replace(string(raw), "  run)\n", "  run)\n"+probe, 1)
	if err := os.WriteFile(cli.path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	const bearer = "synthetic-gateway-bearer-3141592653"
	spec := lifecycleSpec()
	spec.Env["GIT_CONFIG_COUNT"] = "2"
	spec.Env["GIT_CONFIG_KEY_0"] = "commit.gpgsign"
	spec.Env["GIT_CONFIG_VALUE_0"] = "false"
	spec.Env["GIT_CONFIG_KEY_1"] = "http.http://host.docker.internal:41234/.extraHeader"
	spec.Env["GIT_CONFIG_VALUE_1"] = "Authorization: Bearer " + bearer
	d := fakeDriver(t, cli)
	prepared, err := d.Prepare(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	run, err := d.Start(context.Background(), prepared, sandbox.RunInfo{RunID: "gitcfg-file", WorkspacePath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = run.Cleanup(context.Background()) })
	sawRun := false
	for _, inv := range invocations(t, log) {
		for i, a := range inv {
			if strings.Contains(a, bearer) {
				t.Fatalf("the git gateway bearer is on the runtime client's argv: %q", inv)
			}
			if a == "--env-file" {
				if _, e := os.Stat(inv[i+1]); !os.IsNotExist(e) {
					t.Fatalf("private env file survives Start: %v", e)
				}
			}
		}
		if inv[0] == "run" {
			sawRun = true
			if !slices.Contains(inv, "ITERION_TEST_MARKER=hello") {
				t.Fatalf("control: an ordinary spec env pair left the argv too: %q", inv)
			}
		}
	}
	if !sawRun {
		t.Fatal("no `run` invocation reached the stand-in daemon")
	}
	contents, err := os.ReadFile(evidence)
	if err != nil {
		t.Fatalf("no private env file reached the create: %v", err)
	}
	for _, want := range []string{
		"GIT_CONFIG_COUNT=2\n",
		"GIT_CONFIG_KEY_0=commit.gpgsign\n",
		"GIT_CONFIG_VALUE_1=Authorization: Bearer " + bearer + "\n",
	} {
		if !strings.Contains(string(contents), want) {
			t.Fatalf("private env file lacks %q:\n%s", want, contents)
		}
	}
}
