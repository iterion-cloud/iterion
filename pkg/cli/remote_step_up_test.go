package cli_test

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/mfaclient"
	"github.com/iterion-cloud/iterion/pkg/cli"
)

func TestRemoteStepUp(t *testing.T) {
	for _, name := range []string{"resume", "chained", "cancel", "PAT", "PAT policy", "noninteractive", "unsupported", "different act", "different header", "different reply", "different profile", "same lineage", "different team", "different answer", "receipt", "replay", "ambiguous", "lost proof", "lost result", "already retried"} {
		t.Run(name, func(t *testing.T) {
			var writes, proofs, prompts, confirmed atomic.Int32
			var first, intent atomic.Value
			client := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
				id := r.Header.Get(mfaclient.ActHeader)
				challenge := func(kind string) {
					w.WriteHeader(403)
					ref := first.Load().(string)
					if name == "different act" {
						ref = "different"
					}
					fmt.Fprintf(w, `{"error_code":"step_up_required","act_id":%q,"challenge":{"ticket":"private","expires_at":"2099-01-01T00:00:00Z","methods":[%q],"factors":[{"id":%q,"kind":%q}]}}`, ref, kind, kind, kind)
				}
				switch r.URL.Path {
				case "/api/auth/login":
					fmt.Fprint(w, `{"access_token":"original"}`)
				case "/api/auth/me":
					root, actor, team := "old", "member", "one"
					if r.Header.Get("Authorization") == "Bearer replacement" {
						root = "new"
						if name == "same lineage" {
							root = "old"
						}
						if name == "different profile" {
							actor = "other"
						}
						if name == "different team" {
							team = "other"
						}
					}
					fmt.Fprintf(w, `{"user":{"id":%q},"active_team_id":%q,"session_lineage":%q}`, actor, team, root)
				case "/api/me/tokens":
					data, _ := io.ReadAll(r.Body)
					if writes.Add(1) == 1 {
						first.Store(id)
						intent.Store(string(data))
						switch name {
						case "PAT policy":
							w.WriteHeader(403)
							fmt.Fprint(w, `{"error_code":"mfa_pat_refused"}`)
						case "unsupported":
							challenge("link")
						case "chained":
							challenge("password")
						case "already retried":
							w.WriteHeader(503)
							fmt.Fprint(w, `{"error_code":"credential_not_durable"}`)
						default:
							challenge("totp")
						}
						return
					}
					if first.Load() != id || intent.Load() != string(data) {
						t.Error("original operation changed")
					}
					if name == "already retried" {
						challenge("totp")
						return
					}
					if confirmed.Load() != 1 || r.Header.Get("Authorization") != "Bearer replacement" {
						t.Error("unverified resumption")
					}
					if name == "lost result" {
						w.Header().Set("Content-Length", "2000")
					}
					fmt.Fprint(w, `{"token":"minted"}`)
				case mfaclient.StepUpPath:
					if r.Header.Get("Authorization") != "Bearer original" || first.Load() == id {
						t.Error("proof used unrelated session or action id")
					}
					if proofs.Add(1) == 1 && name == "chained" {
						challenge("totp")
						return
					}
					actor, lineage := "member", "new"
					switch name {
					case "different answer":
						id = "different"
					case "lost proof":
						w.Header().Set("Content-Length", "2000")
					case "different header":
						w.Header().Set("act_id", "unrelated")
					case "different reply":
						actor = "other"
					case "same lineage":
						lineage = "old"
					case "ambiguous":
						w.WriteHeader(503)
						fmt.Fprint(w, `{"error_code":"credential_not_durable"}`)
						return
					}
					fmt.Fprintf(w, `{"user":{"id":%q},"session_lineage":%q,"act_id":%q,"access_token":"replacement","done":%t,"replayed":%t}`, actor, lineage, id, name == "receipt", name == "replay")
				default:
					t.Error("unexpected route")
				}
			})
			if name != "noninteractive" {
				client.SetMFAResponder(func(fs []cli.MFAFactor) (int, string, error) {
					prompts.Add(1)
					if len(fs) != 1 || fs[0].Kind == "link" {
						t.Fatal("unsupported choice")
					}
					return 0, "private", nil
				})
				client.SetStepUpConfirmation(func() error {
					confirmed.Add(1)
					if name == "cancel" {
						return errors.New("cancelled")
					}
					return nil
				})
			}
			if name == "PAT" || name == "PAT policy" {
				want := cli.ErrStepUp
				if name == "PAT policy" {
					want = cli.ErrPATRefused
				}
				_, body, err := client.API(t.Context(), http.MethodPost, "/api/me/tokens", nil)
				if !errors.Is(err, want) || len(body) > 0 || prompts.Load() != 0 || writes.Load() != 1 {
					t.Fatal("PAT was challenged or disclosed an answer")
				}
				return
			}
			result, _, err := client.LoginWithPassword(t.Context(), "member", "private", "new", "")
			if name == "lost result" {
				if result != "" || err == nil || !strings.Contains(err.Error(), first.Load().(string)) || proofs.Load() != 1 || confirmed.Load() != 1 || writes.Load() != 2 {
					t.Fatal("result loss repeated the request or lost its reference")
				}
				return
			}
			if name == "lost proof" && (err == nil || !strings.Contains(err.Error(), "act_id=")) {
				t.Fatal("proof loss without reference")
			}
			if name == "resume" || name == "chained" {
				expected := int32(1)
				if name == "chained" {
					expected = 2
				}
				if err != nil || result != "minted" || proofs.Load() != expected || confirmed.Load() != 1 || writes.Load() != 2 {
					t.Fatal("missing verified resumption")
				}
				return
			}
			want := cli.ErrStepUp
			count := int32(1)
			if name == "already retried" {
				count = 2
				want = cli.ErrNotDurable
			}
			if name == "ambiguous" {
				want = cli.ErrNotDurable
			}
			if result != "" || !errors.Is(err, want) || strings.Contains(err.Error(), "private") || writes.Load() != count || proofs.Load() > 1 {
				t.Fatal("unsafe or unclear refusal")
			}
			if name != "cancel" && confirmed.Load() != 0 {
				t.Fatal("offered an unverified resumption")
			}
			if (name == "different act" || name == "already retried" || name == "noninteractive" || name == "unsupported") && prompts.Load() != 0 {
				t.Fatal("unexpected proof prompt")
			}
		})
	}
}

func TestRemoteStepUpExternalResult(t *testing.T) {
	for _, path := range []string{
		"/api/runs", "/api/runs/run/resume", "/api/v1/triggers/emit", "/api/v1/pipeline-board/tasks/task/launch",
		"/api/teams/one/config-editor/shares/share/editorial", "/api/teams/one/forge/repos", "/api/teams/one/forge/connections/forge/avatar",
		"/api/me/oauth/provider/refresh", "/api/teams/one/oauth/provider/refresh", "/api/orgs/one/oauth/provider/refresh", "/api/admin/llm/oauth/provider/refresh",
	} {
		t.Run(path, func(t *testing.T) {
			var calls atomic.Int32
			client := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprint(w, `{"error_code":"credential_not_durable"}`)
					return
				}
				if strings.HasSuffix(path, "/refresh") {
					w.WriteHeader(http.StatusAccepted)
					fmt.Fprintf(w, `{"request_accepted":true,"replayed":true,"act_id":%q}`, r.Header.Get(mfaclient.ActHeader))
					return
				}
				fmt.Fprintf(w, `{"dispatch":"complete","act_id":%q}`, r.Header.Get(mfaclient.ActHeader))
			})
			if _, _, err := client.API(t.Context(), http.MethodPost, path, []byte("{}")); !errors.Is(err, cli.ErrNotDurable) || calls.Load() != 1 {
				t.Fatal("repeated an uncertain effect")
			}
			if _, body, err := client.API(t.Context(), http.MethodPost, path, []byte("{}")); !errors.Is(err, cli.ErrDispatchReceipt) || len(body) != 0 {
				t.Fatal("reported a dispatch receipt as a delivered result")
			}
		})
	}
}
