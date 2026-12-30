package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/internal/fakeprovider"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func randomKey() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

func TestTheConfigurationIsReadWholeOrRefused(t *testing.T) {
	good := func() map[string]string {
		return map[string]string{
			"ITERION_LLM_GATEWAY_MONGO_URI": "mongodb://db", "ITERION_LLM_GATEWAY_SECRETS_KEY": randomKey(),
			"ITERION_LLM_GATEWAY_TIMEZONE": "Europe/Paris",
		}
	}
	c, err := readConfig(env(good()))
	if err != nil {
		t.Fatal(err)
	}
	if c.listen != ":8080" || c.internal != ":9090" || c.db != "iterion_llm_gateway" || c.callFor != 30*time.Minute || c.strict || c.allowPrivate || c.location.String() != "Europe/Paris" {
		t.Errorf("defaults: %+v", c)
	}
	for name, value := range map[string]string{
		"ITERION_LLM_GATEWAY_MONGO_URI": "", "ITERION_LLM_GATEWAY_SECRETS_KEY": "", "ITERION_LLM_GATEWAY_TIMEZONE": "",
		"ITERION_LLM_GATEWAY_STRICT": "maybe", "ITERION_LLM_GATEWAY_ALLOW_PRIVATE_PROVIDERS": "2",
		"ITERION_LLM_GATEWAY_MAX_CALLS": "many", "ITERION_LLM_GATEWAY_CALL_TIMEOUT": "30",
	} {
		m := good()
		m[name] = value
		if _, err := readConfig(env(m)); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s=%q: %v, want an error that names it", name, value, err)
		}
	}
}

// The gateway holds the providers' keys and faces the Internet: it must not
// carry the code that runs commands, reads repositories or serves the studio
// (ADR-196, decision 1).
func TestTheGatewayCarriesOnlyWhatItNeeds(t *testing.T) {
	out, err := exec.Command("go", "list", "-mod=vendor", "-deps", "-f", `{{if .Module}}{{if .Module.Main}}{{.ImportPath}} {{join .Imports ","}}{{end}}{{end}}`, ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	const module = "github.com/iterion-cloud/iterion/"
	want := []string{"cmd/iterion-llm-gateway", "pkg/llmgateway/catalog", "pkg/llmgateway/ledger", "pkg/llmgateway/proxy", "pkg/log", "pkg/secure/httpdial", "pkg/secure/seal"}
	var got []string
	for line := range strings.Lines(string(out)) {
		path, imports, _ := strings.Cut(strings.TrimSpace(line), " ")
		if path == "" {
			continue
		}
		got = append(got, strings.TrimPrefix(path, module))
		if slices.Contains(strings.Split(imports, ","), "os/exec") {
			t.Errorf("%s imports os/exec", path)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("the gateway links\n%q, want\n%q", got, want)
	}
}

// deployment is a database with one provider, one model named "deep" and one
// key, and the environment of a gateway that serves them.
type deployment struct {
	env    map[string]string
	secret string
	key    catalog.Key
	store  *ledger.Mongo
}

func deploy(t testing.TB, providerURL, providerKey string) deployment {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	d := deployment{secret: catalog.NewSecret(), env: map[string]string{
		"ITERION_LLM_GATEWAY_MONGO_URI": uri, "ITERION_LLM_GATEWAY_MONGO_DB": "iterion_llmgateway_" + hex.EncodeToString(nonce[:]),
		"ITERION_LLM_GATEWAY_SECRETS_KEY": randomKey(), "ITERION_LLM_GATEWAY_TIMEZONE": "Europe/Paris",
		"ITERION_LLM_GATEWAY_LISTEN": "127.0.0.1:0", "ITERION_LLM_GATEWAY_INTERNAL_LISTEN": "127.0.0.1:0",
		"ITERION_LLM_GATEWAY_ALLOW_PRIVATE_PROVIDERS": "true",
	}}
	c, err := readConfig(env(d.env))
	must(err)
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	must(err)
	db := client.Database(c.db)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = db.Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	d.store, err = ledger.NewMongo(t.Context(), db, ledger.MongoOptions{AckWithin: 30 * time.Second})
	must(err)
	cat, err := catalog.NewMongo(t.Context(), db, catalog.MongoOptions{})
	must(err)
	must(cat.Prepare(t.Context()))
	p := catalog.Provider{ID: "scw", Name: "Provider", BaseURL: providerURL, Enabled: true}
	must(p.Seal(c.sealer, providerKey))
	cheap := ledger.Micros(1_000_000)
	target := catalog.Target{
		Provider: "scw", Upstream: "m", Window: 20_000, MaxOutput: 1_000, Output: catalog.MaxTokens,
		Prices: catalog.Prices{Input: &cheap, Cached: &cheap, Output: &cheap},
	}
	// Certify is tested beside its code.
	target.Certified = target.Digest(p.BaseURL)
	sum, _ := catalog.SecretDigest(d.secret)
	d.key = catalog.Key{ID: "k1", Digests: []catalog.Digest{{Sum: sum}}, Org: "o", Team: "t", Member: "u", Created: time.Now()}
	must(cat.PutProvider(t.Context(), p))
	must(cat.PutKey(t.Context(), d.key))
	must(cat.PutModel(t.Context(), catalog.Model{Name: "deep", Enabled: true, Targets: []catalog.Target{target}}))
	for _, h := range d.key.Holders() {
		must(d.store.Configure(t.Context(), h, 0, ledger.Settings{}))
	}
	return d
}

// start runs a gateway until stop, then ended says how it stopped.
func (d deployment) start(t testing.TB, notice time.Duration) (public, internal string, stop func(), ended <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	addrs, end := make(chan [2]string, 1), make(chan error, 1)
	go func() {
		end <- run(ctx, env(d.env), iterlog.Nop(), notice, func(public, internal string) { addrs <- [2]string{public, internal} })
	}()
	select {
	case a := <-addrs:
		return "http://" + a[0], "http://" + a[1], cancel, end
	case err := <-end:
		t.Fatalf("it did not start: %v", err)
		return "", "", nil, nil
	}
}

func (d deployment) call(url, extra string) (*http.Response, error) {
	q, err := http.NewRequest("POST", url+"/v1/chat/completions", strings.NewReader(`{"model":"deep","messages":[{"role":"user","content":"x"}]`+extra+`}`))
	if err != nil {
		return nil, err
	}
	q.Header.Set("Authorization", "Bearer "+d.secret)
	return http.DefaultClient.Do(q)
}

// The whole program: it serves, says it is leaving, lets a stream end, settles
// it and stops.
func TestTheProgramServesAndLeavesWithoutCuttingAStream(t *testing.T) {
	fake := fakeprovider.New(t, fakeprovider.Options{Key: "k", Window: 20_000, Strict: true, OutputField: "max_tokens"},
		fakeprovider.Reply{Text: strings.Repeat("slowly ", 100), Every: 40 * time.Millisecond})
	d := deploy(t, fake.URL, "k")
	public, internal, stop, ended := d.start(t, 300*time.Millisecond)
	get := func(url string) (int, string) {
		resp, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, _ := get(public + "/healthz"); code != 200 {
		t.Errorf("healthz = %d", code)
	}
	if code, text := get(internal + "/metrics"); code != 200 || !strings.Contains(text, `iterion_llm_gateway_ledger_mode{mode="majority"} 1`) {
		t.Errorf("metrics = %d:\n%s", code, text)
	}
	if code, _ := get(public + "/metrics"); code != 404 {
		t.Errorf("the public port answers /metrics with %d", code)
	}

	resp, err := d.call(public, `,"stream":true`)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := bufio.NewScanner(resp.Body)
	if resp.StatusCode != 200 || !lines.Scan() {
		t.Fatalf("answer %d, no stream", resp.StatusCode)
	}
	stop()
	time.Sleep(50 * time.Millisecond)
	if code, _ := get(public + "/healthz"); code != 503 {
		t.Errorf("healthz while leaving = %d", code)
	}
	var end string
	for lines.Scan() {
		if lines.Text() != "" {
			end = lines.Text()
		}
	}
	if end != "data: [DONE]" {
		t.Errorf("the stream ends with %q", end)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("it stopped with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("it does not stop")
	}
	found, err := d.store.Holders(t.Context(), []ledger.HolderID{ledger.Global})
	if err != nil {
		t.Fatal(err)
	}
	bills := fake.WaitBills(1)
	if h := found[ledger.Global]; len(h.Holds) != 0 || h.Windows["t"].Spent == 0 || !bills[len(bills)-1].Completed {
		t.Errorf("the budget after the stop: %+v", h)
	}
}

// The driver quotes what it cannot read, and the address of a database holds a
// password.
func TestAnUnreadableAddressIsNotRepeated(t *testing.T) {
	for _, uri := range []string{
		"mongodb://user:abc123@db/?authMechanismProperties=AWS_SESSION_TOKEN%3Aabc123%ZZ",
		"mongodb://user:abc123%ZZ@db/", "mongo://user:abc123@db", "abc123",
	} {
		m := map[string]string{
			"ITERION_LLM_GATEWAY_MONGO_URI": uri, "ITERION_LLM_GATEWAY_SECRETS_KEY": randomKey(), "ITERION_LLM_GATEWAY_TIMEZONE": "UTC",
		}
		err := run(t.Context(), env(m), iterlog.Nop(), 0, nil)
		if err == nil || strings.Contains(err.Error(), "abc123") || !strings.Contains(err.Error(), "ITERION_LLM_GATEWAY_MONGO_URI") {
			t.Errorf("error %v, want one that names the variable and not its value", err)
		}
	}
}

// What a provider can make this process keep is bounded where the driver of the
// protocol keeps it.
func TestTheTransportKeepsLittle(t *testing.T) {
	tr := providerTransport(config{})
	if tr.MaxResponseHeaderBytes == 0 || tr.MaxResponseHeaderBytes > 1<<20 {
		t.Errorf("the headers of an answer may take %d bytes", tr.MaxResponseHeaderBytes)
	}
	if tr.HTTP2 == nil || tr.HTTP2.MaxReceiveBufferPerStream == 0 || tr.HTTP2.MaxReceiveBufferPerStream > 1<<20 {
		t.Errorf("an unread stream may take %+v", tr.HTTP2)
	}
	if tr.Proxy != nil || !tr.DisableCompression || tr.ResponseHeaderTimeout != 0 {
		t.Error("the transport follows a proxy, compresses, or gives up on a model that thinks")
	}
}
