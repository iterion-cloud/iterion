package ledger

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// BenchmarkMongoReplicas measures what more replicas of the gateway bring, when
// every call holds on the same global document: each replica has its own client,
// store and sweeps. An operation is one call admitted, then settled; a busy
// replica is asked again, as a client would.
//
//	ITERION_TEST_MONGO_URI=… go test -run '^$' -bench MongoReplicas -benchtime 2000x ./pkg/llmgateway/ledger
func BenchmarkMongoReplicas(b *testing.B) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		b.Skip("ITERION_TEST_MONGO_URI not set")
	}
	const orgs, teams, keys = 10, 50, 500
	for _, callers := range []int{64, 512} {
		for _, replicas := range []int{1, 4, 8} {
			b.Run(fmt.Sprintf("callers=%d/replicas=%d", callers, replicas), func(b *testing.B) {
				name := "iterion_llmgateway_bench_" + newID()[:8]
				ledgers := make([]*Ledger, replicas)
				for i := range ledgers {
					client, err := mongo.Connect(options.Client().ApplyURI(uri))
					if err != nil {
						b.Fatal(err)
					}
					m, err := NewMongo(b.Context(), client.Database(name), MongoOptions{})
					if err != nil {
						b.Fatal(err)
					}
					if i == 0 {
						all := []HolderID{Global}
						for n := range orgs {
							all = append(all, Org(fmt.Sprint(n)))
						}
						for n := range teams {
							all = append(all, Team(fmt.Sprint(n)), Member(fmt.Sprint(n), "u"))
						}
						for n := range keys {
							all = append(all, Key(fmt.Sprint(n)))
						}
						for _, h := range all {
							if err := m.Configure(b.Context(), h, 0, Settings{Limits: map[Period]Micros{Month: 1e15}}); err != nil {
								b.Fatal(err)
							}
						}
						b.Cleanup(func() { _ = client.Database(name).Drop(b.Context()) })
					}
					l, err := New(m, Options{Location: time.UTC})
					if err != nil {
						b.Fatal(err)
					}
					go m.Run(b.Context())
					go l.Run(b.Context())
					ledgers[i] = l
				}
				var next, busy atomic.Int64
				waits := make([][]time.Duration, callers)
				var wg sync.WaitGroup
				b.ResetTimer()
				for c := range callers {
					wg.Go(func() {
						l := ledgers[c%replicas]
						for {
							n := int(next.Add(1))
							if n > b.N {
								return
							}
							key := n % keys
							team := key % teams
							call := Call{Model: "m", Held: 100, Holders: []HolderID{Global, Org(fmt.Sprint(team % orgs)), Team(fmt.Sprint(team)), Member(fmt.Sprint(team), "u"), Key(fmt.Sprint(key))}}
							start := time.Now()
							a, err := l.Admit(b.Context(), call)
							for errors.Is(err, ErrBusy) {
								busy.Add(1)
								time.Sleep(100 * time.Millisecond)
								start = time.Now()
								a, err = l.Admit(b.Context(), call)
							}
							if err != nil {
								b.Error(err)
								return
							}
							waits[c] = append(waits[c], time.Since(start))
							if err := l.Settle(b.Context(), a, Outcome{Amount: 40}); err != nil {
								b.Error(err)
								return
							}
						}
					})
				}
				wg.Wait()
				b.StopTimer()
				all := slices.Concat(waits...)
				slices.Sort(all)
				if len(all) == 0 {
					return
				}
				b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "calls/s")
				b.ReportMetric(float64(busy.Load())/float64(b.N), "busy/call")
				b.ReportMetric(float64(all[len(all)/2].Milliseconds()), "p50-ms")
				b.ReportMetric(float64(all[len(all)*99/100].Milliseconds()), "p99-ms")
			})
		}
	}
}
