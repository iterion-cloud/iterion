package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/runview"
)

// takenReply posts with the administrator's bearer and reports the status
// without asserting it: the caller states what a closed path must answer.
func takenReply(t *testing.T, q *humanLaunchFixture, peer int, bearer, path, key string, body any) (int, humanReply) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal("request encoding")
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, q.peer[peer].URL+path, strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal("request setup")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set(tenantScopeHeader, "tx")
	req.Header.Set("Idempotency-Key", key)
	res, err := q.peer[peer].Client().Do(req)
	if err != nil {
		t.Fatal("HTTP transport failed")
	}
	defer res.Body.Close()
	var reply humanReply
	_ = json.NewDecoder(res.Body).Decode(&reply)
	return res.StatusCode, reply
}

// demoteAdmin withdraws the platform role through the live identity store.
// The account keeps its team administration.
func demoteAdmin(t *testing.T, q *humanLaunchFixture) {
	t.Helper()
	no := false
	if _, err := q.b.authStore().PatchUser(t.Context(), q.admin.User.ID, identity.UserPatch{IsSuperAdmin: &no}); err != nil {
		t.Fatal("role change")
	}
}

func regrantAdmin(t *testing.T, q *humanLaunchFixture) {
	t.Helper()
	yes := true
	if _, err := q.b.authStore().PatchUser(t.Context(), q.admin.User.ID, identity.UserPatch{IsSuperAdmin: &yes}); err != nil {
		t.Fatal("role change")
	}
}

// closedPath asserts the answer of a path closed to a taken act id and that
// nothing reached the queue.
func closedPath(t *testing.T, q *humanLaunchFixture, status int, reply humanReply) {
	t.Helper()
	if status != http.StatusConflict || reply.RunID != "" || reply.ID != "" {
		t.Fatalf("status %d (%s), want 409 without a run", status, reply.Code)
	}
	if n := q.pub.calls.Load(); n != 1 {
		t.Fatalf("launch published %d times, want 1", n)
	}
}

type resumeCountingPublisher struct{ *humanPublisher }

func (p *resumeCountingPublisher) SubmitResume(ctx context.Context, spec runview.ResumeSpec, _ *ir.Workflow, _ *runview.CompiledSource) error {
	p.resumes.Add(1)
	return p.submit(ctx)
}

// resumeFixture counts resume publications separately from launches.
func resumeFixture(t *testing.T, mongoBackend bool) *humanLaunchFixture {
	t.Helper()
	q := newHumanLaunchFixture(t, mongoBackend)
	for _, s := range []*Server{q.a, q.b} {
		s.runs = newTestRunviewService(t, "", runview.WithRecoveryPassive(), runview.WithStore(q.observed), runview.WithLaunchPublisher(&resumeCountingPublisher{q.pub}))
	}
	return q
}

// An act id admitted to a dispatch belongs to that dispatch for good. When
// the same intent comes back on a path that does not take the dispatch
// protocol, because the authority changed, it is refused: never sent a
// second time, never answered from a stored result.
func TestDispatchTakenActNeverTakesOrdinaryPath(t *testing.T) {
	uncertain := func(t *testing.T, q *humanLaunchFixture, path, key string, body any) {
		t.Helper()
		hook := func() error { return queueLandedError() }
		q.pub.sent.Store(&hook)
		q.post(t, 0, q.admin.AccessToken, path, key, body, http.StatusServiceUnavailable)
		q.pub.sent.Store(nil)
		if q.post(t, 1, q.admin.AccessToken, path, key, body, http.StatusConflict).Phase != "uncertain" {
			t.Fatal("setup: the first attempt is not uncertain")
		}
	}
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			t.Run("launch", func(t *testing.T) {
				q := newHumanLaunchFixture(t, backend == "mongo")
				key, path := strings.Repeat("a", 32), "/api/runs"
				body := launchRunRequest{Source: aWorkflow}
				uncertain(t, q, path, key, body)
				demoteAdmin(t, q)
				status, reply := takenReply(t, q, 1, q.admin.AccessToken, path, key, body)
				closedPath(t, q, status, reply)
				// A fresh act id is a new intent under the authority held now.
				q.post(t, 1, q.admin.AccessToken, path, strings.Repeat("b", 32), body, http.StatusAccepted)
				if q.pub.calls.Load() != 2 {
					t.Fatal("a fresh ordinary act was refused")
				}
			})
			t.Run("resume", func(t *testing.T) {
				q := resumeFixture(t, backend == "mongo")
				key, path := strings.Repeat("d", 32), "/api/runs/paused/resume"
				body := resumeRunRequest{Source: aWorkflow, Answers: map[string]any{"q": "yes"}}
				hook := func() error { return queueLandedError() }
				q.pub.sent.Store(&hook)
				q.post(t, 0, q.admin.AccessToken, path, key, body, http.StatusServiceUnavailable)
				q.pub.sent.Store(nil)
				if q.post(t, 1, q.admin.AccessToken, path, key, body, http.StatusConflict).Phase != "uncertain" || q.pub.resumes.Load() != 1 {
					t.Fatal("setup: the first attempt is not uncertain")
				}
				demoteAdmin(t, q)
				status, reply := takenReply(t, q, 1, q.admin.AccessToken, path, key, body)
				if status != http.StatusConflict || reply.RunID != "" || q.pub.resumes.Load() != 1 {
					t.Fatalf("status %d (%s), want 409 and one resume, got %d", status, reply.Code, q.pub.resumes.Load())
				}
				q.post(t, 1, q.admin.AccessToken, path, strings.Repeat("e", 32), body, http.StatusAccepted)
				if q.pub.resumes.Load() != 2 {
					t.Fatal("a fresh ordinary act was refused")
				}
			})
			t.Run("socket", func(t *testing.T) {
				q := resumeFixture(t, backend == "mongo")
				key := strings.Repeat("f", 32)
				hook := func() error { return queueLandedError() }
				q.pub.sent.Store(&hook)
				conn := q.socket(t, 0, q.admin.AccessToken)
				submitHumanAnswer(t, conn, key, "yes", wsTypeError)
				q.pub.sent.Store(nil)
				if reply := submitHumanAnswer(t, conn, key, "yes", wsTypeAck); reply.Phase != "uncertain" || q.pub.resumes.Load() != 1 {
					t.Fatal("setup: the first attempt is not uncertain")
				}
				demoteAdmin(t, q)
				other := q.socket(t, 1, q.admin.AccessToken)
				if reply := submitHumanAnswer(t, other, key, "yes", wsTypeError); reply.Code != "dispatch_held" {
					t.Fatalf("socket answer code %q, want dispatch_held", reply.Code)
				}
				if q.pub.resumes.Load() != 1 {
					t.Fatalf("socket published %d resumes, want 1", q.pub.resumes.Load())
				}
				submitHumanAnswer(t, other, strings.Repeat("0", 32), "yes", wsTypeAck)
				if q.pub.resumes.Load() != 2 {
					t.Fatal("a fresh ordinary socket act was refused")
				}
			})
			t.Run("board", func(t *testing.T) {
				q := newHumanLaunchFixture(t, backend == "mongo")
				issue, err := q.board.Create(native.Issue{Title: "review", State: native.StateInbox, Bot: "probe"})
				if err != nil {
					t.Fatal("board setup")
				}
				key, path := strings.Repeat("1", 32), "/api/v1/pipeline-board/tasks/"+issue.ID+"/launch"
				hook := func() error { return queueLandedError() }
				q.pub.sent.Store(&hook)
				q.post(t, 0, q.admin.AccessToken, path, key, nil, http.StatusConflict)
				q.pub.sent.Store(nil)
				// The board moved with the first attempt, so the privileged
				// retry answers the receipt mismatch rather than its phase.
				if status, _ := takenReply(t, q, 1, q.admin.AccessToken, path, key, nil); (status != http.StatusConflict && status != http.StatusUnprocessableEntity) || q.pub.calls.Load() != 1 {
					t.Fatalf("setup: status %d with %d publications, want a refused retry", status, q.pub.calls.Load())
				}
				demoteAdmin(t, q)
				status, reply := takenReply(t, q, 1, q.admin.AccessToken, path, key, nil)
				closedPath(t, q, status, reply)
				q.post(t, 1, q.admin.AccessToken, path, strings.Repeat("2", 32), nil, http.StatusAccepted)
				if q.pub.calls.Load() != 2 {
					t.Fatal("a fresh ordinary act was refused")
				}
			})
			t.Run("event", func(t *testing.T) {
				q := newHumanLaunchFixture(t, backend == "mongo")
				bus := &dispatchBus{}
				for _, s := range []*Server{q.a, q.b} {
					s.cfg.EventsBus = bus
					s.registerTriggerRoutes()
				}
				key, path := strings.Repeat("3", 32), "/api/v1/triggers/emit"
				body := map[string]any{"kind": "review", "subject": map[string]string{"id": "one"}}
				bus.publish = func() error { return errors.New("publication outcome unknown") }
				q.post(t, 0, q.admin.AccessToken, path, key, body, http.StatusInternalServerError)
				if q.post(t, 1, q.admin.AccessToken, path, key, body, http.StatusConflict).Phase != "uncertain" || len(bus.events) != 1 {
					t.Fatal("setup: the first attempt is not uncertain")
				}
				demoteAdmin(t, q)
				bus.publish = func() error { return nil }
				if status, _ := takenReply(t, q, 1, q.admin.AccessToken, path, key, body); status != http.StatusConflict {
					t.Fatalf("status %d, want 409", status)
				}
				if len(bus.events) != 1 {
					t.Fatalf("event published %d times, want 1", len(bus.events))
				}
			})
			// A completed dispatch replays as its phase. The ordinary path
			// would answer the stored run instead.
			t.Run("editorial", func(t *testing.T) {
				q := newHumanLaunchFixture(t, backend == "mongo")
				key, path := strings.Repeat("4", 32), "/api/teams/tx/config-editor/shares/first/editorial"
				body := editorialInput{Operation: "propose", SHA: "before", Draft: "old", Message: "example", RequestID: "editorial-0001"}
				sent := q.post(t, 0, q.admin.AccessToken, path, key, body, http.StatusOK)
				if sent.ID == "" || q.post(t, 1, q.admin.AccessToken, path, key, body, http.StatusOK).Phase != "complete" || q.pub.calls.Load() != 1 {
					t.Fatal("setup: the dispatch is not complete")
				}
				demoteAdmin(t, q)
				status, reply := takenReply(t, q, 1, q.admin.AccessToken, path, key, body)
				closedPath(t, q, status, reply)
				if reply.ID == sent.ID {
					t.Fatal("the stored run of the dispatch was disclosed")
				}
			})
		})
	}
}

// Authority granted back does not reopen an act id that was already used on
// the ordinary path: the dispatch binding names the authority it admitted.
func TestDispatchRegrantDoesNotReopenOrdinaryAct(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			q := newHumanLaunchFixture(t, backend == "mongo")
			key, path := strings.Repeat("a", 32), "/api/runs"
			body := launchRunRequest{Source: aWorkflow}
			hook := func() error { return queueLandedError() }
			q.pub.sent.Store(&hook)
			q.post(t, 0, q.admin.AccessToken, path, key, body, http.StatusServiceUnavailable)
			q.pub.sent.Store(nil)
			if q.post(t, 1, q.admin.AccessToken, path, key, body, http.StatusConflict).Phase != "uncertain" || q.pub.calls.Load() != 1 {
				t.Fatal("setup: the first attempt is not uncertain")
			}
			demoteAdmin(t, q)
			q.post(t, 1, q.admin.AccessToken, path, strings.Repeat("b", 32), body, http.StatusAccepted)
			if q.pub.calls.Load() != 2 {
				t.Fatal("fresh ordinary act denied")
			}
			regrantAdmin(t, q)
			q.post(t, 1, q.admin.AccessToken, path, key, body, http.StatusUnprocessableEntity)
			if q.pub.calls.Load() != 2 {
				t.Fatal("regranted authority repeated an old act")
			}
		})
	}
}

// The last target read is the slowest step before the only send and before
// the disclosure. Authority and proof freshness are judged after it, on the
// same snapshot: nothing may expire or age while the target is being read.
func TestDispatchStandingIsJudgedAfterTheTargetRead(t *testing.T) {
	effect := func(actor auth.Identity, check, disclose func(context.Context) error) humanEffect {
		return humanEffect{kind: auth.LaunchRun, team: "tx", target: "manual", check: check, disclose: disclose}
	}
	admit := func(f *policyFixture, life time.Duration) (context.Context, auth.Identity) {
		f.Helper()
		actor, err := f.a.signer.Verify(f.admin.AccessToken)
		if err != nil {
			f.Fatal("missing actor")
		}
		actor.ExpiresAt = time.Now().Add(life)
		ctx, err := auth.WithActID(auth.WithIdentity(f.Context(), actor), "")
		if err != nil {
			f.Fatal("act id")
		}
		return ctx, actor
	}
	t.Run("access expires during the last target read", func(t *testing.T) {
		policyWitness(t, "boundary", func(f *policyFixture) {
			f.admin = f.enrollAccount(f.admin, false)
			armStoredRoutes(f)
			ctx, actor := admit(f, time.Second)
			calls, checks := 0, 0
			h := effect(actor, func(context.Context) error {
				checks++
				if checks == 3 {
					time.Sleep(time.Second)
				}
				return nil
			}, nil)
			_, handled, err := f.b.sendLaunchEffect(ctx, actor, h, func() error { calls++; return nil })
			if !handled || checks != 3 || !errors.Is(err, auth.ErrTokenExpired) {
				f.Fatalf("expiry during the read: handled %t, reads %d, err %v", handled, checks, err)
			}
			if calls != 0 {
				f.Fatal("sent after the access expired")
			}
		})
	})
	t.Run("proof ages during the last target read", func(t *testing.T) {
		policyWitness(t, "boundary", func(f *policyFixture) {
			f.admin = f.enrollAccount(f.admin, false)
			armStoredRoutes(f)
			ctx, actor := admit(f, time.Hour)
			time.Sleep(10 * time.Minute)
			calls, checks := 0, 0
			h := effect(actor, func(context.Context) error {
				checks++
				if checks == 3 {
					time.Sleep(time.Second)
				}
				return nil
			}, nil)
			_, handled, err := f.b.sendLaunchEffect(ctx, actor, h, func() error { calls++; return nil })
			if !handled || checks != 3 || !errors.Is(err, auth.ErrStepUp) {
				f.Fatalf("proof age during the read: handled %t, reads %d, err %v", handled, checks, err)
			}
			if calls != 0 {
				f.Fatal("sent after the proof aged")
			}
		})
	})
	t.Run("access expires during the disclosure read", func(t *testing.T) {
		policyWitness(t, "boundary", func(f *policyFixture) {
			f.admin = f.enrollAccount(f.admin, false)
			armStoredRoutes(f)
			ctx, actor := admit(f, time.Second)
			calls, reads := 0, 0
			h := effect(actor, nil, func(context.Context) error {
				reads++
				time.Sleep(time.Second)
				return nil
			})
			_, handled, err := f.b.sendLaunchEffect(ctx, actor, h, func() error { calls++; return nil })
			if calls != 1 || reads != 1 || time.Now().Before(actor.ExpiresAt) {
				f.Fatalf("expiry setup: sends %d, reads %d", calls, reads)
			}
			if !handled || err == nil {
				f.Fatal("protected result allowed after expiry")
			}
		})
	})
	// A disclosure read that ends before the expiry keeps its result.
	t.Run("disclosure inside the access lifetime", func(t *testing.T) {
		policyWitness(t, "boundary", func(f *policyFixture) {
			f.admin = f.enrollAccount(f.admin, false)
			armStoredRoutes(f)
			ctx, actor := admit(f, time.Hour)
			calls, reads := 0, 0
			h := effect(actor, nil, func(context.Context) error { reads++; return nil })
			_, handled, err := f.b.sendLaunchEffect(ctx, actor, h, func() error { calls++; return nil })
			if handled || err != nil || calls != 1 || reads != 1 {
				f.Fatalf("legitimate dispatch refused: handled %t, err %v, sends %d, reads %d", handled, err, calls, reads)
			}
		})
	})
}
