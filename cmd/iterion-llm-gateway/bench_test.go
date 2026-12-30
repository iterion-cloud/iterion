package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// BenchmarkGateway measures what the gateway adds to a call, and how many calls
// several replicas start together. An operation is one streamed call of a fifth
// of a second at a provider that answers at once.
//
//	ITERION_TEST_MONGO_URI=… go test -run '^$' -bench Gateway -benchtime 2000x ./cmd/iterion-llm-gateway
func BenchmarkGateway(b *testing.B) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		flush := http.NewResponseController(w)
		for range 10 {
			_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"word "}}]}`+"\n\n")
			_ = flush.Flush()
			time.Sleep(20 * time.Millisecond)
		}
		_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
			`data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":10,"total_tokens":20}}`+"\n\ndata: [DONE]\n\n")
	}))
	defer provider.Close()
	http.DefaultTransport.(*http.Transport).MaxIdleConnsPerHost = 1024
	for _, c := range []struct{ callers, replicas int }{{8, 1}, {64, 1}, {64, 4}, {512, 1}, {512, 4}} {
		b.Run(fmt.Sprintf("callers=%d/replicas=%d", c.callers, c.replicas), func(b *testing.B) {
			d := deploy(b, provider.URL, "k")
			urls := make([]string, c.replicas)
			for i := range urls {
				urls[i], _, _, _ = d.start(b, 0)
			}
			var next, busy atomic.Int64
			first, whole := make([][]time.Duration, c.callers), make([][]time.Duration, c.callers)
			var wg sync.WaitGroup
			b.ResetTimer()
			for n := range c.callers {
				wg.Go(func() {
					for next.Add(1) <= int64(b.N) {
						for {
							start := time.Now()
							resp, err := d.call(urls[n%len(urls)], `,"stream":true`)
							if err != nil {
								b.Error(err)
								return
							}
							if resp.StatusCode == http.StatusOK {
								_, _ = resp.Body.Read(make([]byte, 1))
								first[n] = append(first[n], time.Since(start))
								_, _ = io.Copy(io.Discard, resp.Body)
								resp.Body.Close()
								whole[n] = append(whole[n], time.Since(start))
								break
							}
							text, _ := io.ReadAll(resp.Body)
							resp.Body.Close()
							if resp.StatusCode != http.StatusServiceUnavailable {
								b.Errorf("%d: %s", resp.StatusCode, text)
								return
							}
							busy.Add(1)
							time.Sleep(200 * time.Millisecond)
						}
					}
				})
			}
			wg.Wait()
			b.StopTimer()
			quantile := func(all [][]time.Duration, q int) float64 {
				flat := slices.Concat(all...)
				if len(flat) == 0 {
					return 0
				}
				slices.Sort(flat)
				return float64(flat[(len(flat)-1)*q/100].Milliseconds())
			}
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "calls/s")
			b.ReportMetric(quantile(first, 50), "first-p50-ms")
			b.ReportMetric(quantile(first, 99), "first-p99-ms")
			b.ReportMetric(quantile(whole, 50)-200, "added-p50-ms")
			b.ReportMetric(float64(busy.Load())/float64(b.N), "busy/call")
		})
	}
}
