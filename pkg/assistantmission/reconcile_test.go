package assistantmission

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestMissionReconcileCandidates(t *testing.T) {
	for _, backend := range []struct {
		name string
		open func(*testing.T) Store
	}{
		{"fs", func(t *testing.T) Store { return NewFSStore(t.TempDir()) }},
		{"mongo", func(t *testing.T) Store { return newTestMongoMissionStore(t) }},
	} {
		t.Run(backend.name, func(t *testing.T) {
			t.Run("backlog progresses past unavailable leases", func(t *testing.T) {
				st := backend.open(t)
				ctx := t.Context()
				now := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
				// Exercise two complete sweeps through the public store API. Both
				// queues exceed a page, even with the smaller page used here.
				backlog := reconcileBacklog(now, 10, 8)
				for _, m := range backlog {
					createReconcileMission(t, st, m)
				}
				// The receipt updates move 000 behind the other claims. The
				// second sweep must reach all untouched work before renewals.
				// Like 250, page size 7 starts that sweep in StateWaitingHuman.
				for page, want := range [][7]int{
					{0, 1, 2, 3, 4, 5, 6},
					{7, 8, 9, 1, 2, 3, 4},
				} {
					at := now.Add(time.Duration(page) * time.Second)
					rows, err := st.ListReconcileCandidates(ctx, "worker", at, len(want))
					if err != nil || len(rows) != len(want) {
						t.Fatalf("page %d: count=%d err=%v", page, len(rows), err)
					}
					for j, m := range rows {
						if id := fmt.Sprintf("eligible-%03d", want[j]); m.ID != id {
							t.Fatalf("page %d row %d = %s, want %s", page, j, m.ID, id)
						}
						attemptReconcileMission(t, st, m.ID, at, j == 0)
					}
				}
				checkReconcileHistory(t, st, len(backlog))
			})
			t.Run("full coordinator page and operator history", func(t *testing.T) {
				st := backend.open(t)
				ctx := t.Context()
				now := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
				// Keep the coordinator's real page size and multi-batch reads.
				// Seed the backlog in bulk, avoiding a full FS rewrite per row.
				const pageSize, eligible = 250, 270
				backlog := reconcileBacklog(now, eligible, 260)
				switch s := st.(type) {
				case *FSStore:
					if err := s.withState(ctx, true, func(state *fsState) error {
						for _, m := range backlog {
							state.Missions[m.ID] = m
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				case *MongoStore:
					for i, m := range backlog {
						backlog[i].ActiveTargetKey = m.TenantID + "\x00" + m.TargetRunID
					}
					if _, err := s.missions.InsertMany(ctx, backlog); err != nil {
						t.Fatal(err)
					}
				}
				checkPage := func(limit, count, first int) {
					t.Helper()
					rows, err := st.ListReconcileCandidates(ctx, "worker", now, limit)
					if err != nil || len(rows) != count {
						t.Fatalf("limit %d: count=%d err=%v", limit, len(rows), err)
					}
					for i, m := range rows {
						if want := fmt.Sprintf("eligible-%03d", (first+i)%eligible); m.ID != want {
							t.Fatalf("row %d = %s, want %s", i, m.ID, want)
						}
					}
				}
				// Claiming 000 must bring 250 onto the page, with 000
				// still claimable by its owner at the very end of the backlog.
				checkPage(pageSize, pageSize, 0)
				attemptReconcileMission(t, st, "eligible-000", now, true)
				checkPage(pageSize, pageSize, 1)
				checkPage(0, eligible, 1)
				checkReconcileHistory(t, st, len(backlog))
			})
			t.Run("lease boundary and terminal states", func(t *testing.T) {
				st := backend.open(t)
				ctx := t.Context()
				now := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
				until := now.Add(30 * time.Second)
				for _, id := range []string{"own", "foreign", "ttl"} {
					m := reconcileMission(now, id)
					if id != "ttl" {
						m.LeaseOwner, m.LeaseUntil = id, &until
					} else {
						m.Policy.ExpiresAt = now.Add(-time.Second)
					}
					createReconcileMission(t, st, m)
				}
				for _, state := range []State{StateCompleted, StateExpired, StateStopped, StateExhausted} {
					m := reconcileMission(now, string(state))
					m.State = state
					createReconcileMission(t, st, m)
				}
				for _, tc := range []struct {
					at   time.Time
					want string
				}{{now, "own,ttl"}, {until.Add(-time.Millisecond), "own,ttl"}, {until, "foreign,own,ttl"}} {
					rows, err := st.ListReconcileCandidates(ctx, "own", tc.at, 0)
					if err != nil {
						t.Fatal(err)
					}
					var ids []string
					for _, m := range rows {
						ids = append(ids, m.ID)
					}
					if got := strings.Join(ids, ","); got != tc.want {
						t.Fatalf("at %s: candidates %s, want %s", tc.at, got, tc.want)
					}
				}
				// A candidate can lose ownership after listing: only Claim is
				// authoritative, even if the earlier snapshot was eligible.
				if _, won, err := st.Claim(ctx, "ttl", "rival", now, time.Minute); err != nil || !won {
					t.Fatalf("rival claim: won=%v err=%v", won, err)
				}
				if _, won, err := st.Claim(ctx, "ttl", "own", now, time.Minute); err != nil || won {
					t.Fatalf("stale candidate bypassed lease: won=%v err=%v", won, err)
				}
			})
		})
	}
}

func attemptReconcileMission(t *testing.T, st Store, id string, at time.Time, persistStages bool) {
	t.Helper()
	ctx := t.Context()
	claimed, won, err := st.Claim(ctx, id, "worker", at, 30*time.Second)
	if err != nil || !won {
		t.Fatalf("claim %s: won=%v err=%v", id, won, err)
	}
	if !persistStages {
		return
	}
	// One attempt can persist multiple receipt stages. Each update
	// stays fenced and moves behind older work.
	for stage := 1; stage <= 2; stage++ {
		claimed.UpdatedAt = at.Add(time.Duration(stage) * time.Millisecond)
		claimed, err = st.UpdateClaimed(ctx, claimed, "worker")
		if err != nil {
			t.Fatalf("update %s stage %d: %v", id, stage, err)
		}
	}
}

func checkReconcileHistory(t *testing.T, st Store, count int) {
	t.Helper()
	rows, err := st.List(t.Context(), Scope{TenantID: "t", OperatorID: "o"}, 0)
	if err != nil || len(rows) != count {
		t.Fatalf("operator history: count=%d err=%v", len(rows), err)
	}
	for i := 1; i < len(rows); i++ {
		if !rows[i-1].CreatedAt.After(rows[i].CreatedAt) {
			t.Fatal("operator history no longer newest-first")
		}
	}
}

func reconcileBacklog(now time.Time, eligible, leased int) []Mission {
	until := now.Add(time.Hour)
	missions := make([]Mission, 0, eligible+leased)
	// Insert backwards and give ID 000 the latest creation time so neither
	// insertion nor creation order can stand in for the ID tie-break.
	for i := eligible + leased - 1; i >= 0; i-- {
		m := reconcileMission(now, fmt.Sprintf("eligible-%03d", i))
		m.State = []State{StateActive, StateWaitingHuman, StateCapabilityBlocked}[i%3]
		if i >= eligible {
			m = reconcileMission(now, fmt.Sprintf("leased-%03d", i))
			m.UpdatedAt = now.Add(-2 * time.Hour)
			m.LeaseOwner, m.LeaseUntil = "other-worker", &until
		}
		m.Policy = m.Policy.Canonical()
		rank := i
		if i == 0 {
			rank = eligible + leased
		}
		m.CreatedAt = now.Add(-3*time.Hour + time.Duration(rank)*time.Second)
		missions = append(missions, m)
	}
	return missions
}

func reconcileMission(now time.Time, id string) Mission {
	m := testMission(now)
	m.ID, m.InvocationKey, m.TargetRunID = id, "invocation:"+id, "target:"+id
	m.UpdatedAt = now.Add(-time.Hour)
	return m
}

func createReconcileMission(t *testing.T, st Store, m Mission) {
	t.Helper()
	if _, fresh, err := st.CreateOrGet(t.Context(), m); err != nil || !fresh {
		t.Fatalf("create %s: fresh=%v err=%v", m.ID, fresh, err)
	}
}
