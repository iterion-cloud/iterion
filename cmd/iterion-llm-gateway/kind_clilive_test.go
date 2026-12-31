//go:build clilive

package main

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/fakeprovider"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// TestKind_ARolloutCutsNoCall runs in a pod beside the gateway the chart
// deploys (scripts/test-llm-gateway-kind.sh), which replaces every replica once
// the word STREAMING is printed. The answer under way ends, no other call fails
// meanwhile, and the budget counts what the provider billed.
func TestKind_ARolloutCutsNoCall(t *testing.T) {
	gateway, me := os.Getenv("WITNESS_GATEWAY_URL"), os.Getenv("WITNESS_POD_IP")
	if gateway == "" || me == "" {
		t.Skip("run by scripts/test-llm-gateway-kind.sh")
	}
	fake := fakeprovider.New(t, fakeprovider.Options{Key: "k", Window: 20_000, Strict: true, OutputField: "max_tokens"})
	fake.Answer(func(c fakeprovider.Call) fakeprovider.Reply {
		if c.Stream {
			return fakeprovider.Reply{Text: strings.Repeat("slowly ", 170), Every: 750 * time.Millisecond}
		}
		return fakeprovider.Text("ok")
	})
	// The provider listens on the pod's address, where the replicas reach it.
	target, err := url.Parse(fake.URL)
	if err != nil {
		t.Fatal(err)
	}
	relay := httputil.NewSingleHostReverseProxy(target)
	relay.FlushInterval = -1
	front := &http.Server{Addr: ":8088", Handler: relay, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = front.ListenAndServe() }()
	defer front.Close()

	environment := map[string]string{}
	for _, pair := range os.Environ() {
		if name, value, _ := strings.Cut(pair, "="); strings.HasPrefix(name, "ITERION_LLM_GATEWAY_") {
			environment[name] = value
		}
	}
	d := stock(t, environment, "http://"+me+":8088", "k")
	// A new connection each time, as from many clients: a kept one would stay on
	// its replica.
	http.DefaultTransport.(*http.Transport).DisableKeepAlives = true

	resp, err := d.call(gateway, `,"stream":true`)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := bufio.NewScanner(resp.Body)
	if resp.StatusCode != http.StatusOK || !lines.Scan() {
		t.Fatalf("answer %d, no stream", resp.StatusCode)
	}
	fmt.Println("STREAMING")
	end := make(chan string, 1)
	go func() {
		last := ""
		for lines.Scan() {
			if lines.Text() != "" {
				last = lines.Text()
			}
		}
		end <- last
	}()

	served := 0
	for last := ""; last == ""; {
		select {
		case last = <-end:
			if last != "data: [DONE]" {
				t.Fatalf("the stream ends with %q", last)
			}
		case <-time.After(100 * time.Millisecond):
			resp, err := d.call(gateway, "")
			if err != nil {
				t.Errorf("a call after %d others: %v", served, err)
				continue
			}
			text, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("a call after %d others: %d %s", served, resp.StatusCode, text)
			}
			served++
		}
	}
	if served < 50 {
		t.Errorf("%d calls during the rollout: it proves little", served)
	}

	var billed ledger.Micros
	for _, b := range fake.WaitBills(served + 1) {
		// A euro per million tokens, whatever their kind, is a micro each.
		billed += ledger.Micros(b.Used.Input + b.Used.Output)
	}
	found, err := d.store.Holders(t.Context(), []ledger.HolderID{ledger.Global})
	if err != nil {
		t.Fatal(err)
	}
	if h := found[ledger.Global]; len(h.Holds) != 0 || h.Windows["t"].Spent != billed {
		t.Errorf("counted %d, billed %d, still held %v", h.Windows["t"].Spent, billed, h.Holds)
	}
	fmt.Printf("SERVED %d calls beside the stream\n", served)
}
