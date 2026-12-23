package gateway

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NoelKhan/llm-gateway/internal/fakeollama"
	"github.com/prometheus/client_golang/prometheus"
)

type harness struct {
	t     *testing.T
	fake  *fakeollama.Server
	store *Store
	gw    *Gateway
	srv   *httptest.Server
	key   string
}

func baseConfig(fakeURL string) Config {
	return Config{
		Backends:           map[string]string{"fake": fakeURL, "dead": deadURL()},
		DefaultBackend:     "fake",
		DefaultTTFTTimeout: 2 * time.Second,
		Routes: []Route{
			{Model: "chat", Targets: []Target{
				{Backend: "fake", Model: "primary", TTFTTimeout: 150 * time.Millisecond},
				{Backend: "fake", Model: "backup", TTFTTimeout: 2 * time.Second},
			}},
			{Model: "dead-first", Targets: []Target{
				{Backend: "dead", Model: "primary"},
				{Backend: "fake", Model: "backup"},
			}},
		},
		Breaker: BreakerConfig{Failures: 2, Cooldown: time.Minute},
		Cache:   CacheConfig{MaxEntries: 100, TTL: time.Hour, MaxBytes: 1 << 20},
	}
}

// deadURL returns a URL whose port refuses connections.
func deadURL() string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return "http://" + addr
}

func newHarness(t *testing.T, mutate func(*Config)) *harness {
	t.Helper()
	fake := fakeollama.New()
	fsrv := httptest.NewServer(fake)
	t.Cleanup(fsrv.Close)
	cfg := baseConfig(fsrv.URL)
	if mutate != nil {
		mutate(&cfg)
	}
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	key, err := store.CreateKey("test-app", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	gw, err := New(cfg, store, prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	return &harness{t: t, fake: fake, store: store, gw: gw, srv: srv, key: key}
}

func (h *harness) post(path, body string) (*http.Response, string) {
	h.t.Helper()
	return h.postKey(h.key, path, body)
}

func (h *harness) postKey(key, path, body string) (*http.Response, string) {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body) // a truncated stream ends with an error; keep what arrived
	return resp, string(b)
}

func (h *harness) metrics() string {
	h.t.Helper()
	resp, err := http.Get(h.srv.URL + "/metrics")
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

const streamBody = `{"model":"chat","stream":true,"messages":[{"role":"user","content":"hi there"}]}`

func contents(t *testing.T, sse string) string {
	t.Helper()
	var out strings.Builder
	sc := bufio.NewScanner(strings.NewReader(sse))
	for sc.Scan() {
		line := sc.Text()
		if i := strings.Index(line, `"content":"`); i >= 0 {
			rest := line[i+len(`"content":"`):]
			out.WriteString(rest[:strings.Index(rest, `"`)])
		}
	}
	return out.String()
}

func TestStreamPassThrough(t *testing.T) {
	h := newHarness(t, nil)
	resp, body := h.post("/v1/chat/completions", streamBody)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type %q", ct)
	}
	if got := contents(t, body); got != "Hello world" {
		t.Fatalf("content %q", got)
	}
	if !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("stream did not end with [DONE]: %q", body)
	}
	if resp.Header.Get("X-Gateway-Fallback") != "" {
		t.Fatal("unexpected fallback")
	}
	if h.fake.CallsFor("backup") != 0 {
		t.Fatal("backup should not be called")
	}
}

func TestFallbackOnTTFTTimeout(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.Set("primary", fakeollama.Behaviour{FirstDelay: time.Second, Tokens: []string{"slow"}})
	h.fake.Set("backup", fakeollama.Behaviour{Tokens: []string{"fast"}})
	start := time.Now()
	resp, body := h.post("/v1/chat/completions", streamBody)
	if resp.StatusCode != 200 || contents(t, body) != "fast" {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
	if time.Since(start) > 900*time.Millisecond {
		t.Fatal("fallback waited for the slow backend")
	}
	if resp.Header.Get("X-Gateway-Fallback") != "1" || resp.Header.Get("X-Gateway-Target") != "fake/backup" {
		t.Fatalf("headers %v", resp.Header)
	}
}

func TestFallbackOnSlowHeaders(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.Set("primary", fakeollama.Behaviour{HeaderDelay: time.Second})
	resp, _ := h.post("/v1/chat/completions", streamBody)
	if resp.Header.Get("X-Gateway-Target") != "fake/backup" {
		t.Fatalf("target %q", resp.Header.Get("X-Gateway-Target"))
	}
}

func TestFallbackOnConnectError(t *testing.T) {
	h := newHarness(t, nil)
	resp, body := h.post("/v1/chat/completions", strings.Replace(streamBody, `"chat"`, `"dead-first"`, 1))
	if resp.StatusCode != 200 || contents(t, body) != "Hello world" {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Gateway-Target") != "fake/backup" {
		t.Fatalf("target %q", resp.Header.Get("X-Gateway-Target"))
	}
}

func TestFallbackOn5xx(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.Set("primary", fakeollama.Behaviour{Status: 500})
	resp, body := h.post("/v1/chat/completions", streamBody)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Target") != "fake/backup" {
		t.Fatalf("status %d target %q body %q", resp.StatusCode, resp.Header.Get("X-Gateway-Target"), body)
	}
}

func TestClientErrorIsNotRetried(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.Set("primary", fakeollama.Behaviour{Status: 400})
	resp, _ := h.post("/v1/chat/completions", streamBody)
	if resp.StatusCode != 400 || h.fake.CallsFor("backup") != 0 {
		t.Fatalf("status %d backup calls %d", resp.StatusCode, h.fake.CallsFor("backup"))
	}
}

func TestNoFallbackAfterFirstByte(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.Set("primary", fakeollama.Behaviour{Tokens: []string{"one", " two", " three"}, DropAfter: 1})
	resp, body := h.post("/v1/chat/completions", streamBody)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := contents(t, body); got != "one" {
		t.Fatalf("client should see only the first chunk, got %q", got)
	}
	if strings.Contains(body, "[DONE]") {
		t.Fatal("truncated stream must not be completed by the gateway")
	}
	if h.fake.CallsFor("backup") != 0 {
		t.Fatal("must not fall back after the first byte was sent")
	}
}

// Prometheus cannot see an increase in a series that has just appeared, so a counter that starts at
// its first failure hides that failure from the alerts. Found by llm-gameday (its finding 12).
func TestErrorCountersStartAtZero(t *testing.T) {
	h := newHarness(t, nil)
	series := func(target, reason string, v int) string {
		return fmt.Sprintf("gateway_upstream_errors_total{reason=%q,target=%q} %d\n", reason, target, v)
	}
	m := h.metrics() // before any request, as after a restart
	for _, target := range []string{"fake/primary", "fake/backup", "dead/primary"} {
		for _, reason := range []string{"connect", "ttft_timeout", "mid_stream", "status_429", "status_500", "status_502", "status_503", "status_504"} {
			if want := series(target, reason, 0); !strings.Contains(m, want) {
				t.Errorf("missing before the first request: %s", want)
			}
		}
	}

	h.fake.Set("primary", fakeollama.Behaviour{Tokens: []string{"a", "b", "c"}, DropAfter: 1})
	h.post("/v1/chat/completions", streamBody)
	if want := series("fake/primary", "mid_stream", 1); !strings.Contains(h.metrics(), want) {
		t.Errorf("after one cut stream, want %s", want)
	}

	// A model with no route gets its target from the request, so its counter can only start then.
	h.fake.Set("unrouted", fakeollama.Behaviour{Tokens: []string{"ok"}})
	h.post("/v1/chat/completions", strings.Replace(streamBody, `"chat"`, `"unrouted"`, 1))
	if want := series("fake/unrouted", "mid_stream", 0); !strings.Contains(h.metrics(), want) {
		t.Errorf("after one good stream from an unrouted model, want %s", want)
	}
}

// A client that hangs up mid-stream cancels the upstream read. Found by llm-gameday's first
// drill: it was counted as a mid_stream break and, three times over, opened the circuit.
func TestClientHangupIsNotAnUpstreamFailure(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.Set("primary", fakeollama.Behaviour{Tokens: []string{"a", "b", "c", "d"}, ChunkDelay: 200 * time.Millisecond})
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.srv.URL+"/v1/chat/completions", strings.NewReader(streamBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+h.key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 64)
		_, _ = resp.Body.Read(buf) // the first chunk arrived; now hang up
		cancel()
		_ = resp.Body.Close()
	}
	metrics := h.metrics
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(metrics(), "gateway_in_flight_requests 0") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if m := metrics(); !strings.Contains(m, `gateway_upstream_errors_total{reason="mid_stream",target="fake/primary"} 0`) {
		t.Fatal("a client hang-up was counted as a mid_stream break: the client left, the backend did not fail")
	}
	h.fake.Set("primary", fakeollama.Behaviour{Tokens: []string{"ok"}})
	resp, _ := h.post("/v1/chat/completions", streamBody)
	if got := resp.Header.Get("X-Gateway-Target"); got != "fake/primary" {
		t.Fatalf("served by %q: hang-ups must not open the primary's circuit", got)
	}
}

func TestSlowChunksAfterFirstTokenDoNotFallBack(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.Set("primary", fakeollama.Behaviour{Tokens: []string{"a", "b", "c"}, ChunkDelay: 300 * time.Millisecond})
	resp, body := h.post("/v1/chat/completions", streamBody)
	if contents(t, body) != "abc" || resp.Header.Get("X-Gateway-Target") != "fake/primary" {
		t.Fatalf("target %q body %q", resp.Header.Get("X-Gateway-Target"), body)
	}
	if h.fake.CallsFor("backup") != 0 {
		t.Fatal("backup called")
	}
}

func TestBreakerOpensAndSkipsTarget(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.Set("primary", fakeollama.Behaviour{Status: 503})
	for i := 0; i < 4; i++ {
		resp, _ := h.post("/v1/chat/completions", streamBody)
		if resp.StatusCode != 200 {
			t.Fatalf("request %d status %d", i, resp.StatusCode)
		}
	}
	if n := h.fake.CallsFor("primary"); n != 2 {
		t.Fatalf("primary called %d times, want 2 (breaker opens after 2 failures)", n)
	}
}

func TestAllTargetsFail(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.Set("primary", fakeollama.Behaviour{Status: 500})
	h.fake.Set("backup", fakeollama.Behaviour{Status: 502})
	resp, body := h.post("/v1/chat/completions", streamBody)
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, `"error"`) {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
}

func TestCacheTemperatureZeroStream(t *testing.T) {
	h := newHarness(t, nil)
	body := `{"model":"chat","stream":true,"temperature":0,"messages":[{"role":"user","content":"same"}]}`
	r1, b1 := h.post("/v1/chat/completions", body)
	r2, b2 := h.post("/v1/chat/completions", body)
	if r1.Header.Get("X-Cache") != "MISS" || r2.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("x-cache %q then %q", r1.Header.Get("X-Cache"), r2.Header.Get("X-Cache"))
	}
	if b1 != b2 {
		t.Fatalf("cached stream differs:\n%q\n%q", b1, b2)
	}
	if r2.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal("cached stream lost its content type")
	}
	if h.fake.CallsFor("primary") != 1 {
		t.Fatalf("backend called %d times", h.fake.CallsFor("primary"))
	}
}

func TestStreamWithTemperatureIsNotCached(t *testing.T) {
	h := newHarness(t, nil)
	r1, _ := h.post("/v1/chat/completions", streamBody)
	h.post("/v1/chat/completions", streamBody)
	if r1.Header.Get("X-Cache") != "BYPASS" || h.fake.CallsFor("primary") != 2 {
		t.Fatalf("x-cache %q calls %d", r1.Header.Get("X-Cache"), h.fake.CallsFor("primary"))
	}
}

func TestCacheNonStream(t *testing.T) {
	h := newHarness(t, nil)
	body := `{"model":"chat","messages":[{"role":"user","content":"same"}]}`
	_, b1 := h.post("/v1/chat/completions", body)
	r2, b2 := h.post("/v1/chat/completions", body)
	if r2.Header.Get("X-Cache") != "HIT" || b1 != b2 || !strings.Contains(b1, `"content":"Hello world"`) {
		t.Fatalf("x-cache %q b1 %q b2 %q", r2.Header.Get("X-Cache"), b1, b2)
	}
}

func TestTruncatedStreamIsNotCached(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.Set("primary", fakeollama.Behaviour{Tokens: []string{"a", "b"}, DropAfter: 1})
	body := `{"model":"chat","stream":true,"temperature":0,"messages":[{"role":"user","content":"x"}]}`
	h.post("/v1/chat/completions", body)
	h.fake.Set("primary", fakeollama.Behaviour{Tokens: []string{"full"}})
	r2, b2 := h.post("/v1/chat/completions", body)
	if r2.Header.Get("X-Cache") != "MISS" || contents(t, b2) != "full" {
		t.Fatalf("x-cache %q body %q", r2.Header.Get("X-Cache"), b2)
	}
}

func TestFallbackResultIsCachedUnderRequestedModel(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.Set("primary", fakeollama.Behaviour{Status: 500})
	body := `{"model":"chat","temperature":0,"messages":[{"role":"user","content":"x"}]}`
	h.post("/v1/chat/completions", body)
	r2, _ := h.post("/v1/chat/completions", body)
	if r2.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("x-cache %q", r2.Header.Get("X-Cache"))
	}
}

func TestAuth(t *testing.T) {
	h := newHarness(t, nil)
	for _, key := range []string{"", "lgw_wrong"} {
		resp, body := h.postKey(key, "/v1/chat/completions", streamBody)
		if resp.StatusCode != 401 || !strings.Contains(body, "invalid_api_key") {
			t.Fatalf("key %q: status %d body %q", key, resp.StatusCode, body)
		}
	}
	if h.fake.Calls.Load() != 0 {
		t.Fatal("unauthenticated request reached the backend")
	}
}

func TestDisabledKey(t *testing.T) {
	h := newHarness(t, nil)
	if err := h.store.DisableKey("test-app"); err != nil {
		t.Fatal(err)
	}
	resp, _ := h.post("/v1/chat/completions", streamBody)
	if resp.StatusCode != 401 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestTokenBudget(t *testing.T) {
	h := newHarness(t, nil)
	key, err := h.store.CreateKey("tight", 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	h.fake.Set("primary", fakeollama.Behaviour{Tokens: []string{"a", "b", "c", "d"}, SendUsage: true})
	r1, _ := h.postKey(key, "/v1/chat/completions", streamBody)
	if r1.StatusCode != 200 {
		t.Fatalf("first request status %d", r1.StatusCode)
	}
	r2, body := h.postKey(key, "/v1/chat/completions", streamBody)
	if r2.StatusCode != 429 || !strings.Contains(body, "token budget") {
		t.Fatalf("second request status %d body %q", r2.StatusCode, body)
	}
	ra, err := strconv.Atoi(r2.Header.Get("Retry-After"))
	if err != nil || ra <= 0 || ra > 86400 {
		t.Fatalf("Retry-After %q", r2.Header.Get("Retry-After"))
	}
	u, _ := h.store.UsageToday("tight")
	if u.Tokens != 4+2 { // usage chunk: 2 prompt words + 4 completion tokens
		t.Fatalf("tokens recorded %d", u.Tokens)
	}
	// Other keys are unaffected.
	if r, _ := h.post("/v1/chat/completions", streamBody); r.StatusCode != 200 {
		t.Fatalf("other key status %d", r.StatusCode)
	}
}

func TestRequestBudget(t *testing.T) {
	h := newHarness(t, nil)
	key, _ := h.store.CreateKey("two-calls", 0, 2)
	for i, want := range []int{200, 200, 429} {
		r, _ := h.postKey(key, "/v1/chat/completions", streamBody)
		if r.StatusCode != want {
			t.Fatalf("request %d status %d want %d", i, r.StatusCode, want)
		}
	}
}

func TestStreamTokensEstimatedWithoutUsage(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.Set("primary", fakeollama.Behaviour{Tokens: []string{"a", "b", "c"}})
	h.post("/v1/chat/completions", streamBody)
	u, _ := h.store.UsageToday("test-app")
	if u.Requests != 1 || u.Tokens < 3 {
		t.Fatalf("usage %+v", u)
	}
}

func TestEmbeddings(t *testing.T) {
	h := newHarness(t, nil)
	body := `{"model":"nomic-embed-text","input":"hello"}`
	r1, b1 := h.post("/v1/embeddings", body)
	r2, _ := h.post("/v1/embeddings", body)
	if r1.StatusCode != 200 || !strings.Contains(b1, `"embedding"`) {
		t.Fatalf("status %d body %q", r1.StatusCode, b1)
	}
	if r2.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("embeddings not cached: %q", r2.Header.Get("X-Cache"))
	}
	u, _ := h.store.UsageToday("test-app")
	if u.Tokens != 3 || u.Requests != 2 {
		t.Fatalf("usage %+v", u)
	}
}

func TestBadRequests(t *testing.T) {
	h := newHarness(t, nil)
	for _, body := range []string{`not json`, `{"messages":[]}`} {
		r, _ := h.post("/v1/chat/completions", body)
		if r.StatusCode != 400 {
			t.Fatalf("body %q status %d", body, r.StatusCode)
		}
	}
}

func TestModelsAndMetrics(t *testing.T) {
	h := newHarness(t, nil)
	h.post("/v1/chat/completions", streamBody)
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+h.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), `"chat"`) {
		t.Fatalf("models %s", b)
	}
	resp, err = http.Get(h.srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{
		`gateway_requests_total{cache="BYPASS",code="200",endpoint="chat",key="test-app",model="chat"} 1`,
		`gateway_ttft_seconds_count{target="fake/primary"} 1`,
		`gateway_tokens_total{key="test-app",kind="completion",model="chat"} 2`,
		`gateway_request_duration_seconds_count`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("metrics missing %s", want)
		}
	}
}

// --- Ollama native API, reached with the key in the URL path ---

func (h *harness) native(path, body string) (*http.Response, string) {
	h.t.Helper()
	resp, err := http.Post(h.srv.URL+"/k/"+h.key+path, "application/json", strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestNativeChatStreamsByDefaultAndFallsBack(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.Set("primary", fakeollama.Behaviour{FirstDelay: time.Second})
	resp, body := h.native("/api/chat", `{"model":"chat","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("status %d type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("X-Gateway-Target") != "fake/backup" || resp.Header.Get("X-Cache") != "BYPASS" {
		t.Fatalf("headers %v", resp.Header)
	}
	if !strings.Contains(body, `"done":true`) || strings.Count(body, "\n") != 3 {
		t.Fatalf("body %q", body)
	}
	u, _ := h.store.UsageToday("test-app")
	if u.Tokens != 4 { // prompt_eval_count 2 + eval_count 2
		t.Fatalf("usage %+v", u)
	}
}

func TestNativeGenerateNonStreamIsCached(t *testing.T) {
	h := newHarness(t, nil)
	body := `{"model":"chat","prompt":"x","stream":false}`
	_, b1 := h.native("/api/generate", body)
	r2, b2 := h.native("/api/generate", body)
	if r2.Header.Get("X-Cache") != "HIT" || b1 != b2 || !strings.Contains(b1, `"response":"Hello world"`) {
		t.Fatalf("x-cache %q body %q", r2.Header.Get("X-Cache"), b1)
	}
	resp, err := http.Get(h.srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	m, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(m), "gateway_ttft_seconds_count") {
		t.Fatal("a non-streamed response must not be recorded as time to first token")
	}
	if u, _ := h.store.UsageToday("test-app"); u.Tokens != 4 {
		t.Fatalf("native eval counts not recorded: %+v", u)
	}
}

func TestNativeStreamCachedAtTemperatureZero(t *testing.T) {
	h := newHarness(t, nil)
	body := `{"model":"chat","prompt":"x","options":{"temperature":0}}`
	h.native("/api/generate", body)
	r2, _ := h.native("/api/generate", body)
	if r2.Header.Get("X-Cache") != "HIT" || h.fake.CallsFor("primary") != 1 {
		t.Fatalf("x-cache %q calls %d", r2.Header.Get("X-Cache"), h.fake.CallsFor("primary"))
	}
}

func TestNativeTruncatedStreamNoFallbackNoCache(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.Set("primary", fakeollama.Behaviour{Tokens: []string{"a", "b", "c"}, DropAfter: 1})
	body := `{"model":"chat","prompt":"x","options":{"temperature":0}}`
	_, b1 := h.native("/api/generate", body)
	if strings.Contains(b1, `"done":true`) || h.fake.CallsFor("backup") != 0 {
		t.Fatalf("body %q backup calls %d", b1, h.fake.CallsFor("backup"))
	}
	r2, _ := h.native("/api/generate", body)
	if r2.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("truncated stream was cached: %q", r2.Header.Get("X-Cache"))
	}
}

func TestNativeEmbedTagsAndPathKeyAuth(t *testing.T) {
	h := newHarness(t, nil)
	r, b := h.native("/api/embed", `{"model":"nomic-embed-text","input":["a"]}`)
	if r.StatusCode != 200 || !strings.Contains(b, `"embeddings"`) {
		t.Fatalf("embed %d %q", r.StatusCode, b)
	}
	resp, err := http.Get(h.srv.URL + "/k/" + h.key + "/api/tags")
	if err != nil {
		t.Fatal(err)
	}
	tb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(tb), `"fake"`) {
		t.Fatalf("tags %d %q", resp.StatusCode, tb)
	}
	resp, _ = http.Get(h.srv.URL + "/k/lgw_nope/api/tags")
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("bad path key got %d", resp.StatusCode)
	}
}
