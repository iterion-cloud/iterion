package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/wsticket"
	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/configshare"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/boardmongo"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Only the queue is synthetic. Compile the actual program, pass admission
// and use both replicas' normal authentication, act and socket handlers.
type humanPublisher struct {
	landingPublishStub
	calls   atomic.Int32
	resumes atomic.Int32
	sent    atomic.Pointer[func() error]
	runs    *store.FilesystemRunStore
	t       *testing.T
}

func (p *humanPublisher) submit(ctx context.Context) error {
	if credentialtx.InTransaction(ctx) {
		p.t.Error("run handed off inside a retried transaction")
	}
	if team, _ := store.TenantFromContext(ctx); team != "tx" {
		p.t.Error("wrong run destination")
	}
	p.calls.Add(1)
	if hook := p.sent.Load(); hook != nil {
		return (*hook)()
	}
	return nil
}

func (p *humanPublisher) SubmitLaunch(ctx context.Context, id string, spec runview.LaunchSpec, wf *ir.Workflow, cs *runview.CompiledSource) (runview.LaunchSubmission, error) {
	if spec.PipelineTicketID != "" {
		if owner, _ := store.OwnerFromContext(ctx); owner != pipelineBoardLaunchActor {
			p.t.Error("board launch spent a personal credential")
		}
	}
	if err := p.submit(ctx); err != nil {
		return runview.LaunchSubmission{}, err
	}
	if spec.BotID == editorialAssistantBot {
		pub := editorialTestPublisher{t: p.t, runs: p.runs}
		return pub.SubmitLaunch(ctx, id, spec, wf, cs)
	}
	return runview.LaunchSubmission{Status: store.RunStatusQueued}, nil
}

func (p *humanPublisher) SubmitResume(ctx context.Context, spec runview.ResumeSpec, _ *ir.Workflow, _ *runview.CompiledSource) error {
	p.resumes.Add(1)
	if !spec.ExpectOrigin.Checked() {
		p.t.Error("unbound privileged resume")
	}
	return p.submit(ctx)
}

// Simulate a change on the designated read. The run service and all
// other reads are real.
type humanRunStore struct {
	*store.FilesystemRunStore
	observe atomic.Pointer[func(*store.Run, bool)]
}

func (s *humanRunStore) CheckBoundObservationStore(actual store.RunStore) error {
	if actual != s {
		return store.ErrRunDataCapability
	}
	return store.RequireBoundObservationStore(s.FilesystemRunStore)
}

func (s *humanRunStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	r, err := s.FilesystemRunStore.LoadRun(ctx, id)
	if h := s.observe.Load(); err == nil && h != nil {
		(*h)(r, credentialtx.InTransaction(ctx))
	}
	return r, err
}

type humanBoard struct {
	native.BoardStore
	observe atomic.Pointer[func(*native.Issue)]
}

func (b *humanBoard) Get(id string) (*native.Issue, error) {
	issue, err := b.BoardStore.Get(id)
	if h := b.observe.Load(); err == nil && h != nil {
		(*h)(issue)
	}
	return issue, err
}

type humanForge struct {
	connection.ForgeStore
	read atomic.Pointer[func() error]
}

func (f *humanForge) Get(ctx context.Context, team, id string) (connection.ForgeConnection, error) {
	c, err := f.ForgeStore.Get(ctx, team, id)
	if err == nil && !credentialtx.InTransaction(ctx) {
		if hook := f.read.Swap(nil); hook != nil {
			err = (*hook)()
		}
	}
	return c, err
}

type humanLaunchFixture struct {
	forge    *humanForge
	observed *humanRunStore
	*policyFixture
	pub      *humanPublisher
	board    *humanBoard
	shares   configshare.Store
	peer     [2]*httptest.Server
	personal string
}

func newHumanLaunchFixture(t *testing.T, mongoBackend bool) *humanLaunchFixture {
	t.Helper()
	var f *policyFixture
	var db *mongo.Database
	var err error
	if mongoBackend {
		f, db = stepUpMongoPods(t, matrixMongoURI(t), steadyActBudget)
	} else {
		f = &policyFixture{T: t, users: identity.NewMemoryStore(), known: true}
		pats := pat.NewMemoryStore()
		f.a, f.b, _, _ = platformTestPods(t, "", pats, platformTestConfig{users: f.users, authOnly: true})
		f.admin, err = f.b.authSvc.Login(t.Context(), fixtureEmail, fixturePassword, "ua", "ip")
		if err != nil {
			t.Fatal("administrator login")
		}
		f.member, err = f.a.authSvc.Register(t.Context(), policyMemberEmail, fixturePassword, "Member", "", "ua", "ip")
		if err != nil {
			t.Fatal("member login")
		}
		seedOrg(t, f.a, "ox", "org-x")
		seedTeamInOrg(t, f.a, "tx", "ox")
		seedOrgRow(t, f.a, f.member.User.ID, "ox", identity.OrgRoleMember)
		seedTeamGrant(t, f.a, f.member.User.ID, "tx", identity.RoleMember)
		for _, s := range []*Server{f.a, f.b} {
			s.pats = pats
			s.mux = newRecordingMux()
			s.registerAuthRoutes()
			s.registerPATRoutes()
			s.wirePATState()
			f.armRecords(s)
			observe := func() (time.Time, time.Time, bool) { return f.claim, f.armed, f.known }
			s.authSvc.SetEnforcementObserver(observe)
			s.authSvc.SetStepUpObserver(observe)
		}
	}
	// The ordinary grant also admits the user to this team. It cannot
	// authorize the separate unmetered administrator branch.
	seedOrgRow(t, f.a, f.admin.User.ID, "ox", identity.OrgRoleAdmin)
	seedTeamGrant(t, f.a, f.admin.User.ID, "tx", identity.RoleAdmin)
	f.admin = f.enrollAccount(f.admin, false)
	q := &humanLaunchFixture{policyFixture: f, board: &humanBoard{}}
	var bots botsource.Store
	q.personal = f.mint(f.admin.AccessToken, "tx").Token
	f.arm()
	if db != nil {
		if boardmongo.EnsureSchema(t.Context(), db) != nil || configshare.EnsureSchema(t.Context(), db) != nil {
			t.Fatal("participant schema")
		}
		bs := botsource.NewMongoStore(db)
		if bs.EnsureSchema(t.Context()) != nil {
			t.Fatal("bot schema")
		}
		bots = bs
		q.board.BoardStore = boardmongo.New(db, "tx")
		q.shares = configshare.NewMongoStore(db)
	} else {
		bots = botsource.NewMemoryStore()
		q.a.forgeConnections = connection.NewMemoryForgeStore()
		q.b.forgeConnections = q.a.forgeConnections
		q.board.BoardStore, err = native.NewStore(t.TempDir())
		if err != nil {
			t.Fatal("board setup")
		}
		q.shares = configshare.NewMemoryStore()
	}
	sh := &configshare.Share{ID: "first", TenantID: "tx", BotID: "probe", Category: "a11y", ConfigPath: "config.json", RepoURL: "https://github.com/pilot/fixture", RepoRef: "main", Enabled: true, AllowedPaths: []string{"categories.a11y.editorial"}, VisiblePaths: []string{"categories.a11y.editorial"}, CreatedAt: time.Now()}
	if q.shares.Create(t.Context(), sh) != nil {
		t.Fatal("share setup")
	}
	files, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal("run store")
	}
	q.pub = &humanPublisher{t: t, runs: files}
	q.observed = &humanRunStore{FilesystemRunStore: files}
	q.seed(t, "paused", store.RunTrustDefault)
	botsDir := t.TempDir()
	if os.WriteFile(filepath.Join(botsDir, "probe.bot"), []byte(aWorkflow), 0600) != nil {
		t.Fatal("bot setup")
	}
	q.forge = &humanForge{ForgeStore: q.a.forgeConnections}
	q.a.forgeConnections = q.forge
	tickets := wsticket.NewMemoryStore(wsTicketTTL)
	for i, s := range []*Server{q.a, q.b} {
		s.cfg.Mode = "cloud"
		s.cfg.WorkDir = t.TempDir()
		s.cfg.Bots.Paths = []string{botsDir}
		s.cfg.Store = files
		s.cfg.MaxUploadsPerRun = 4
		s.cfg.MaxUploadSize = 4096
		s.cfg.MaxTotalUploadSize = 4096
		s.cfg.AllowedUploadMIMEs = []string{"text/*"}
		s.runs = newTestRunviewService(t, "", runview.WithRecoveryPassive(), runview.WithStore(q.observed), runview.WithLaunchPublisher(q.pub))
		s.botSources = bots
		s.forgeOrchestrator = &forge.Orchestrator{}
		s.wsTickets = tickets
		s.cfg.CloudBoardFor = func(team string) native.BoardStore {
			if team != "tx" {
				return nil
			}
			return q.board
		}
		s.configShares = q.shares
		s.configShareSvc = configshare.NewService(q.shares)
		s.configShareFC = func(context.Context, *configshare.Share) (forge.FileClient, error) {
			return &fakeShareFC{content: []byte(shareTestConfig), sha: "before"}, nil
		}
		s.registerRunRoutes()
		s.registerEditorialRoutes()
		s.registerPipelineBoardRoutes()
		q.peer[i] = httptest.NewServer(s.authMiddleware(s.runOriginGate(s.mux)))
		t.Cleanup(q.peer[i].Close)
	}
	return q
}

func (q humanLaunchFixture) reopen(t *testing.T) *humanLaunchFixture {
	t.Helper()
	s := &Server{mux: newRecordingMux(), logger: q.b.logger, signer: q.b.signer, authSvc: q.b.authSvc, pats: q.b.pats}
	s.cfg.Mode = "cloud"
	s.cfg.WorkDir = t.TempDir()
	s.cfg.Store = q.pub.runs
	s.runs = newTestRunviewService(t, "", runview.WithRecoveryPassive(), runview.WithStore(q.observed), runview.WithLaunchPublisher(q.pub))
	s.registerRunRoutes()
	q.peer[1] = httptest.NewServer(s.authMiddleware(s.runOriginGate(s.mux)))
	t.Cleanup(q.peer[1].Close)
	return &q
}

func (q *humanLaunchFixture) seed(t *testing.T, id string, trust store.RunTrust) {
	t.Helper()
	ctx := store.WithIdentity(t.Context(), "tx", q.admin.User.ID)
	run, err := q.pub.runs.CreateRun(ctx, id, "probe", nil)
	if err != nil {
		t.Fatal("new run")
	}
	_, hash, err := runview.CompileWorkflowFromSource("probe.bot", aWorkflow, "", "")
	if err != nil {
		t.Fatal("workflow hash")
	}
	run.FilePath, run.WorkflowSource, run.WorkflowHash = "probe.bot", aWorkflow, hash
	run.TenantID, run.OwnerID, run.Status, run.Trust = "tx", q.admin.User.ID, store.RunStatusCancelled, trust
	if q.pub.runs.SaveRun(ctx, run) != nil || q.pub.runs.SaveCheckpoint(ctx, id, &store.Checkpoint{NodeID: "noop"}) != nil {
		t.Fatal("run setup")
	}
}

type humanReply struct {
	RunID  string `json:"run_id"`
	ID     string `json:"id"`
	Phase  string `json:"dispatch"`
	Act    string `json:"act_id"`
	Code   string `json:"error_code"`
	Ticket string `json:"ticket"`
}

func (q *humanLaunchFixture) post(t *testing.T, peer int, bearer, path, key string, body any, want int) humanReply {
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
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := q.peer[peer].Client().Do(req)
	if err != nil {
		t.Fatal("HTTP transport failed")
	}
	defer res.Body.Close()
	var reply humanReply
	_ = json.NewDecoder(res.Body).Decode(&reply)
	if res.StatusCode != want {
		t.Fatalf("HTTP status %d (%s), want %d", res.StatusCode, reply.Code, want)
	}
	if want >= 400 && (reply.RunID != "" || reply.ID != "") {
		t.Fatal("disclosed protected run")
	}
	return reply
}

func (q *humanLaunchFixture) socket(t *testing.T, peer int, bearer string) *websocket.Conn {
	t.Helper()
	ticket := q.post(t, 1-peer, bearer, "/api/ws/ticket", "", nil, 200).Ticket
	if ticket == "" {
		t.Fatal("missing ticket")
	}
	endpoint := "ws" + strings.TrimPrefix(q.peer[peer].URL, "http") + "/api/ws/runs/paused?ticket=" + url.QueryEscape(ticket)
	conn, response, err := websocket.DefaultDialer.DialContext(t.Context(), endpoint, nil)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		t.Fatal("run socket upgrade failed")
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func submitHumanAnswer(t *testing.T, conn *websocket.Conn, key, answer, kind string) humanReply {
	t.Helper()
	body, _ := json.Marshal(wsAnswerRequest{ActID: key, Source: aWorkflow, Answers: map[string]any{"q": answer}})
	if conn.WriteJSON(runWSEnvelope{Type: wsTypeAnswer, AckID: "answer", Payload: body}) != nil {
		t.Fatal("answer request")
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var env runWSEnvelope
	if conn.ReadJSON(&env) != nil || env.AckID != "answer" || env.Type != kind {
		t.Fatal("wrong response to socket answer")
	}
	var parsed struct {
		humanReply
		Error string `json:"code"`
	}
	if json.Unmarshal(env.Payload, &parsed) != nil {
		t.Fatal("answer receipt")
	}
	parsed.Code = parsed.Error
	return parsed.humanReply
}

func TestHumanLaunch(t *testing.T) {
	for i, name := range []string{"proofAge", "expiryBefore", "expiryAfter"} {
		policyWitness(t, name, func(f *policyFixture) {
			f.admin = f.enrollAccount(f.admin, false)
			armStoredRoutes(f)
			actor, err := f.a.signer.Verify(f.admin.AccessToken)
			if err != nil {
				f.Fatal("missing actor")
			}
			if i != 0 {
				actor.ExpiresAt = time.Now().Add(time.Minute)
			}
			ctx, err := auth.WithActID(auth.WithIdentity(f.Context(), actor), "")
			if err != nil {
				f.Fatal("action id")
			}
			var calls int
			h := humanEffect{kind: auth.LaunchRun, team: "tx", target: "manual"}
			want := auth.ErrTokenExpired
			if i == 0 {
				time.Sleep(11 * time.Minute)
				want = auth.ErrStepUp
			}
			if i == 1 {
				time.Sleep(time.Minute)
			}
			_, handled, err := f.b.sendLaunchEffect(ctx, actor, h, func() error {
				calls++
				if i == 2 {
					time.Sleep(time.Minute)
				}
				return nil
			})
			if !handled || !errors.Is(err, want) || (calls == 1) != (i == 2) {
				f.Fatalf("launch age or expiry check failed, sends %d", calls)
			}
		})
	}
	t.Run("memory", func(t *testing.T) { humanLaunchCases(t, false) })
	t.Run("mongo", func(t *testing.T) { humanLaunchCases(t, true) })
}

func humanLaunchCases(t *testing.T, mongoBackend bool) {
	q := newHumanLaunchFixture(t, mongoBackend)
	actor := q.admin.AccessToken
	const direct = "/api/runs"
	const resume = "/api/runs/paused/resume"
	const editorial = "/api/teams/tx/config-editor/shares/first/editorial"
	directRequest := launchRunRequest{Source: aWorkflow}
	resumeRequest := resumeRunRequest{Source: aWorkflow, Answers: map[string]any{"q": "yes"}}
	edit := editorialInput{Operation: "propose", SHA: "before", Draft: "old", Message: "example", RequestID: "editorial-0001"}
	for i, name := range []string{"direct", "resume", "editorial", "board", "socket"} {
		t.Run(name, func(t *testing.T) {
			key := fmt.Sprintf("%032x", i+1)
			calls, resumes := q.pub.calls.Load(), q.pub.resumes.Load()
			switch name {
			case "socket":
				conn := q.socket(t, 0, actor)
				denied := q.socket(t, 1, q.personal)
				if submitHumanAnswer(t, denied, key, "yes", wsTypeError).Code != "pat_policy_not_met" {
					t.Fatal("aged category accepted personal access")
				}
				if r := submitHumanAnswer(t, conn, key, "yes", wsTypeAck); r.Act != key || r.Phase != "" {
					t.Fatal("missing socket act id")
				}
				second := q.socket(t, 1, actor)
				if r := submitHumanAnswer(t, second, key, "yes", wsTypeAck); r.Act != key || r.Phase != "complete" {
					t.Fatal("missing socket receipt")
				}
				if submitHumanAnswer(t, second, key, "no", wsTypeError).Code != "idempotency_key_mismatch" {
					t.Fatal("changed socket answers accepted")
				}
			case "board":
				issue, err := q.board.Create(native.Issue{Title: "now", State: native.StateInbox, Bot: "probe"})
				if err != nil {
					t.Fatal("board issue")
				}
				path := "/api/v1/pipeline-board/tasks/" + issue.ID + "/launch"
				q.post(t, 0, q.personal, path, key, nil, 403)
				r := q.post(t, 0, actor, path, key, nil, 202)
				current, err := q.board.Get(issue.ID)
				if err != nil || r.RunID == "" || current.LastRunID != r.RunID {
					t.Fatal("board dispatch did not link its run")
				}
				q.post(t, 1, actor, path, key, nil, 422)
			default:
				var body, changed any
				var path string
				want := 202
				switch name {
				case "direct":
					path, body = direct, directRequest
					changed = launchRunRequest{Source: aWorkflow + "\n"}
				case "resume":
					path, body = resume, resumeRequest
					changed = resumeRunRequest{Source: aWorkflow, Answers: map[string]any{"q": "changed"}}
				case "editorial":
					path, body, want = editorial, edit, 200
					next := edit
					next.Message = "changed"
					changed = next
				}
				q.post(t, 0, q.personal, path, key, body, 403)
				sent := q.post(t, 0, actor, path, key, body, want)
				if sent.RunID == "" && sent.ID == "" {
					t.Fatal("missing accepted run")
				}
				if replay := q.post(t, 1, actor, path, key, body, 200); replay.Phase != "complete" || replay.Act != key || replay.ID != "" || replay.RunID != "" {
					t.Fatal("replay disclosed protected result")
				}
				q.post(t, 1, actor, path, key, changed, 422)
				if name == "direct" {
					opts := directRequest
					opts.AllowUnknownInputs = true
					q.post(t, 1, actor, path, key, opts, 422)
				}
				if name == "resume" {
					implicit := resumeRequest
					implicit.Source = ""
					q.post(t, 1, actor, path, key, implicit, 422)
				}
			}
			if q.pub.calls.Load() != calls+1 || ((name == "socket" || name == "resume") && q.pub.resumes.Load() != resumes+1) {
				t.Fatal("dispatch count")
			}
		})
	}
	t.Run("member", func(t *testing.T) {
		key := strings.Repeat("6", 32)
		calls := q.pub.calls.Load()
		for i := range q.peer {
			q.post(t, i, q.member.AccessToken, direct, key, directRequest, 202)
		}
		if q.pub.calls.Load() != calls+2 {
			t.Fatal("ordinary metered launches took the platform path")
		}
	})
	for i, attempt := range []struct {
		name, path string
		body       any
	}{{"Launch", direct, directRequest}, {"Resume", resume, resumeRequest}} {
		t.Run("uncertain"+attempt.name, func(t *testing.T) {
			key := fmt.Sprintf("%032x", i+100)
			calls := q.pub.calls.Load()
			hook := func() error { return queueLandedError() }
			q.pub.sent.Store(&hook)
			defer q.pub.sent.Store(nil)
			q.post(t, 0, actor, attempt.path, key, attempt.body, 503)
			// Recreate the gateway and run service with no state from the
			// original server. The other authority and the backing stores
			// must still exclude a second publication.
			restarted := q.reopen(t)
			prior := restarted.post(t, 1, actor, attempt.path, key, attempt.body, 409)
			if prior.Phase != "uncertain" || q.pub.calls.Load() != calls+1 {
				t.Fatal("ambiguous handoff repeated or forgotten")
			}
		})
		t.Run("concurrent"+attempt.name, func(t *testing.T) {
			key := fmt.Sprintf("%032x", i+110)
			calls := q.pub.calls.Load()
			var phase atomic.Value
			var attempted atomic.Bool
			// Keep the first request inside the publisher until the second
			// service has answered the duplicate.
			hook := func() error {
				if !attempted.CompareAndSwap(false, true) {
					return nil
				}
				raw, _ := json.Marshal(attempt.body)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, q.peer[1].URL+attempt.path, strings.NewReader(string(raw)))
				if err != nil {
					return err
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+actor)
				req.Header.Set(tenantScopeHeader, "tx")
				req.Header.Set("Idempotency-Key", key)
				resp, err := q.peer[1].Client().Do(req)
				if err != nil {
					return err
				}
				defer resp.Body.Close()
				var reply humanReply
				if resp.StatusCode == 409 && json.NewDecoder(resp.Body).Decode(&reply) == nil {
					phase.Store(reply.Phase)
				}
				return nil
			}
			q.pub.sent.Store(&hook)
			defer q.pub.sent.Store(nil)
			q.post(t, 0, actor, attempt.path, key, attempt.body, 202)
			if phase.Load() != "attempted" || q.pub.calls.Load() != calls+1 {
				t.Fatal("duplicate did not stop at attempted receipt")
			}
		})
	}
	t.Run("uploads", func(t *testing.T) {
		key := strings.Repeat("9", 32)
		upload := stageOne(t, q.a, "fixture.txt", "text/plain", []byte("fixture"))
		request := resumeRequest
		request.Attachments = []string{upload}
		calls := q.pub.calls.Load()
		q.post(t, 0, q.personal, resume, key, request, 403)
		list, err := q.a.runs.ListAttachments(t.Context(), "paused")
		if err != nil || len(list) != 0 || q.pub.calls.Load() != calls {
			t.Fatal("a denied resume consumed its upload")
		}
		q.post(t, 0, actor, resume, key, request, 202)
		list, err = q.a.runs.ListAttachments(t.Context(), "paused")
		if err != nil || len(list) != 1 || q.pub.calls.Load() != calls+1 {
			t.Fatal("winning resume did not promote exactly once")
		}
	})
	t.Run("originReplay", func(t *testing.T) {
		key := strings.Repeat("e", 32)
		calls := q.pub.calls.Load()
		q.post(t, 0, actor, resume, key, resumeRequest, 202)
		// Historical records can lack a birth id. Change only the
		// creation time, leaving the revision and the body untouched.
		hook := func(r *store.Run, _ bool) { r.CreatedAt = r.CreatedAt.Add(time.Second) }
		q.observed.observe.Store(&hook)
		defer q.observed.observe.Store(nil)
		q.post(t, 1, actor, resume, key, resumeRequest, 422)
		if q.pub.calls.Load() != calls+1 {
			t.Fatal("receipt crossed a run replacement")
		}
	})
	t.Run("admittedBirth", func(t *testing.T) {
		id, err := q.a.signer.Verify(actor)
		if err != nil {
			t.Fatal("missing actor")
		}
		meta, err := q.a.runs.LoadRunCtx(t.Context(), "paused")
		if err != nil {
			t.Fatal("missing run")
		}
		original := *meta
		original.BirthID = "previous"
		src, err := captureLaunchSource(&original)
		if err != nil {
			t.Fatal("missing prior origin")
		}
		spec := runview.ResumeSpec{RunID: meta.ID, ExpectOrigin: src.origin}
		h := q.a.resumeEffect(id, meta, &spec, resumeRequest)
		if h.check == nil || !errors.Is(h.check(t.Context()), errPlatformCAS) {
			t.Fatal("prior expectation adopted a new birth")
		}
	})
	t.Run("socketAfter", func(t *testing.T) {
		calls := q.pub.calls.Load()
		conn := q.socket(t, 0, actor)
		hook := func(r *store.Run, tx bool) {
			if tx && q.pub.calls.Load() > calls {
				r.CreatedAt = r.CreatedAt.Add(time.Second)
			}
		}
		q.observed.observe.Store(&hook)
		defer q.observed.observe.Store(nil)
		if result := submitHumanAnswer(t, conn, strings.Repeat("f", 32), "yes", wsTypeError); result.Code != "standing_unavailable" || q.pub.calls.Load() != calls+1 {
			t.Fatal("socket revealed a protected result after target change")
		}
	})
	t.Run("fork", func(t *testing.T) {
		q.seed(t, "fork", store.RunTrustFork)
		calls := q.pub.calls.Load()
		key := strings.Repeat("a", 32)
		q.post(t, 0, actor, "/api/runs/fork/resume", key, resumeRequest, 503)
		child := directRequest
		child.ParentRunID = "fork"
		q.post(t, 0, actor, direct, key, child, 503)
		if q.pub.calls.Load() != calls {
			t.Fatal("untrusted unmetered launch")
		}
	})
	for i, test := range []struct {
		name         string
		move         func(*store.Run)
		after, child bool
	}{
		{"revision", func(r *store.Run) { r.UpdatedAt = r.UpdatedAt.Add(time.Millisecond) }, false, false},
		{"state", func(r *store.Run) { r.Status = store.RunStatusFinished }, false, false},
		{"tenant", func(r *store.Run) { r.TenantID = "another" }, false, false},
		{"birth", func(r *store.Run) { r.BirthID = "successor" }, false, false},
		{"created", func(r *store.Run) { r.CreatedAt = r.CreatedAt.Add(time.Second) }, false, false},
		{"trust", func(r *store.Run) { r.Trust = store.RunTrustFork }, false, false},
		{"after", func(r *store.Run) { r.TenantID = "another" }, true, false},
		{"parent", func(r *store.Run) { r.TenantID = "another" }, false, true},
		{"parentAfter", func(r *store.Run) { r.TenantID = "another" }, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			key := fmt.Sprintf("%032x", i+50)
			calls := q.pub.calls.Load()
			var reads atomic.Int32
			hook := func(r *store.Run, tx bool) {
				if tx && r.ID == "paused" && reads.Add(1) >= 3 && (q.pub.calls.Load() > calls) == test.after {
					test.move(r)
				}
			}
			q.observed.observe.Store(&hook)
			defer q.observed.observe.Store(nil)
			if test.child {
				child := directRequest
				child.ParentRunID = "paused"
				q.post(t, 0, actor, direct, key, child, 409)
			} else {
				q.post(t, 0, actor, resume, key, resumeRequest, 409)
			}
			if test.after {
				calls++
			}
			if reads.Load() < 3 || q.pub.calls.Load() != calls {
				t.Fatal("target change on wrong side of publication")
			}
			if !test.after && !test.child {
				q.observed.observe.Store(nil)
				if prior := q.post(t, 1, actor, resume, key, resumeRequest, 409); prior.Phase != "cancelled" {
					t.Fatal("refusal did not close the unsent operation")
				}
			}
		})
	}
	for i, test := range []struct {
		name   string
		after  bool
		change func(*native.Issue)
	}{
		{"boardBefore", false, func(c *native.Issue) { c.BotArgs = map[string]string{"selection": "changed"} }},
		{"boardAfter", true, func(c *native.Issue) { c.BotArgs = map[string]string{"selection": "changed"} }},
		{"boardClaim", false, func(c *native.Issue) { c.ClaimEpoch++ }},
		{"boardLink", true, func(c *native.Issue) { c.LastRunID = "another" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			issue, err := q.board.Create(native.Issue{Title: test.name, State: native.StateInbox, Bot: "probe"})
			if err != nil {
				t.Fatal("board issue")
			}
			calls := q.pub.calls.Load()
			var reads atomic.Int32
			hook := func(card *native.Issue) {
				// Leave the timestamp untouched. A second edit can alias it.
				if reads.Add(1) >= 2 && (q.pub.calls.Load() > calls) == test.after {
					test.change(card)
				}
			}
			q.board.observe.Store(&hook)
			defer q.board.observe.Store(nil)
			key := fmt.Sprintf("%032x", i+70)
			q.post(t, 0, actor, "/api/v1/pipeline-board/tasks/"+issue.ID+"/launch", key, nil, 409)
			if test.after {
				calls++
			}
			if q.pub.calls.Load() != calls {
				t.Fatal("wrong board dispatch count")
			}
		})
	}
	for i, name := range []string{"version", "recreated"} {
		t.Run(name, func(t *testing.T) {
			ctx := store.WithTenant(t.Context(), "tx")
			source := botsource.BotSource{TenantID: "tx", Slug: name, Files: map[string]string{botsource.MainBotFile: aWorkflow}}
			row, err := q.a.botSources.Create(ctx, source)
			if err != nil {
				t.Fatal("bot source")
			}
			key := fmt.Sprintf("%032x", i+80)
			calls := q.pub.calls.Load()
			var changed atomic.Bool
			hook := func() error {
				var changeErr error
				if i == 0 {
					_, changeErr = q.b.botSources.Update(ctx, row)
				} else if changeErr = q.b.botSources.Delete(ctx, row.ID, row.Version); changeErr == nil {
					_, changeErr = q.b.botSources.Create(ctx, source)
				}
				changed.Store(changeErr == nil)
				return changeErr
			}
			q.pub.sent.Store(&hook)
			defer q.pub.sent.Store(nil)
			q.post(t, 0, actor, direct, key, launchRunRequest{BotID: name}, 409)
			if !changed.Load() || q.pub.calls.Load() != calls+1 {
				t.Fatal("missing publication before bot change")
			}
		})
	}
	for i, name := range []string{"forgeBefore", "forgeAfter", "forgeReplay"} {
		t.Run(name, func(t *testing.T) {
			ctx := store.WithTenant(t.Context(), "tx")
			c := forge.Connection{ID: name, TenantID: "tx", Provider: forge.ProviderForgejo, ForgeBaseURL: "https://forge.example.test", Kind: forge.KindPAT, AccountID: "first", ManagedSecretID: "fixture"}
			if q.b.forgeConnections.Create(ctx, c) != nil {
				t.Fatal("connection setup")
			}
			request := directRequest
			request.ConnectionID = c.ID
			request.RepoURL = c.ForgeBaseURL + "/pilot/widget"
			key := fmt.Sprintf("%032x", i+120)
			calls := q.pub.calls.Load()
			var changed atomic.Bool
			replace := func() error {
				if err := q.b.forgeConnections.Delete(ctx, c.TenantID, c.ID); err != nil {
					return err
				}
				next := c
				next.AccountID = "second"
				err := q.b.forgeConnections.Create(ctx, next)
				changed.Store(err == nil)
				return err
			}
			switch i {
			case 0:
				q.forge.read.Store(&replace)
				defer q.forge.read.Store(nil)
				q.post(t, 0, actor, direct, key, request, 409)
			case 1:
				q.pub.sent.Store(&replace)
				defer q.pub.sent.Store(nil)
				q.post(t, 0, actor, direct, key, request, 409)
				calls++
			default:
				q.post(t, 0, actor, direct, key, request, 202)
				if replace() != nil {
					t.Fatal("connection replacement")
				}
				q.post(t, 1, actor, direct, key, request, 422)
				calls++
			}
			if !changed.Load() || q.pub.calls.Load() != calls {
				t.Fatal("wrong publication count across connection change")
			}
		})
	}
	t.Run("shareAfter", func(t *testing.T) {
		key := strings.Repeat("b", 32)
		e := edit
		e.RequestID = "editorial-0002"
		calls := q.pub.calls.Load()
		hook := func() error {
			sh, err := q.shares.GetByID(t.Context(), "first")
			if err != nil {
				return err
			}
			sh.ReadOnly = true
			return q.shares.Update(t.Context(), sh)
		}
		q.pub.sent.Store(&hook)
		defer q.pub.sent.Store(nil)
		q.post(t, 0, actor, editorial, key, e, 409)
		if q.pub.calls.Load() != calls+1 {
			t.Fatal("missing publication before share withdrawal")
		}
	})
	t.Run("logout", func(t *testing.T) {
		key := strings.Repeat("c", 32)
		calls := q.pub.calls.Load()
		hook := func() error { return q.b.authSvc.Logout(t.Context(), q.admin.RefreshToken) }
		q.pub.sent.Store(&hook)
		defer q.pub.sent.Store(nil)
		q.post(t, 0, actor, direct, key, directRequest, 401)
		q.post(t, 1, actor, direct, key, directRequest, 401)
		if q.pub.calls.Load() != calls+1 {
			t.Fatal("unexpected sends across revocation")
		}
	})

	for i, name := range []string{"demotedBefore", "demotedAfter"} {
		t.Run(name, func(t *testing.T) {
			f := newHumanLaunchFixture(t, mongoBackend)
			issue, err := f.board.Create(native.Issue{Title: "role", State: native.StateInbox, Bot: "probe"})
			if err != nil {
				t.Fatal("board issue")
			}
			var changed atomic.Bool
			demote := func() error {
				no := false
				_, err := f.b.authStore().PatchUser(t.Context(), f.admin.User.ID, identity.UserPatch{IsSuperAdmin: &no})
				changed.Store(err == nil)
				return err
			}
			var reads atomic.Int32
			hook := func(*native.Issue) {
				// During preparation, after admission, outside any callback.
				if reads.Add(1) == 2 {
					_ = demote()
				}
			}
			var want int32
			if i == 1 {
				f.pub.sent.Store(&demote)
				want = 1
			} else {
				f.board.observe.Store(&hook)
			}
			f.post(t, 0, f.admin.AccessToken, "/api/v1/pipeline-board/tasks/"+issue.ID+"/launch", strings.Repeat("d", 32), nil, 403)
			if !changed.Load() || f.pub.calls.Load() != want {
				t.Fatal("wrong dispatch count across demotion")
			}
		})
	}
}
