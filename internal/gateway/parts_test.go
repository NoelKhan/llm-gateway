package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"gopkg.in/yaml.v3"
)

func TestBreakerLifecycle(t *testing.T) {
	now := time.Unix(0, 0)
	b := NewBreaker(BreakerConfig{Failures: 2, Cooldown: 10 * time.Second})
	b.Now = func() time.Time { return now }
	b.Failure("x")
	if !b.Allow("x") || b.State("x") != StateClosed {
		t.Fatal("one failure should not open")
	}
	b.Failure("x")
	if b.Allow("x") || b.State("x") != StateOpen {
		t.Fatal("two failures should open")
	}
	now = now.Add(11 * time.Second)
	if b.State("x") != StateHalfOpen || !b.Allow("x") {
		t.Fatal("after cooldown one trial is allowed")
	}
	if b.Allow("x") {
		t.Fatal("only one trial at a time")
	}
	b.Failure("x")
	if b.Allow("x") {
		t.Fatal("failed trial reopens")
	}
	now = now.Add(11 * time.Second)
	b.Allow("x")
	b.Success("x")
	if b.State("x") != StateClosed || !b.Allow("x") || !b.Allow("x") {
		t.Fatal("successful trial closes")
	}
}

func TestCacheLRUAndTTL(t *testing.T) {
	now := time.Unix(0, 0)
	c := NewCache(CacheConfig{MaxEntries: 2, TTL: time.Minute, MaxBytes: 10})
	c.Now = func() time.Time { return now }
	c.Put("a", CachedResponse{Body: []byte("1")})
	c.Put("b", CachedResponse{Body: []byte("2")})
	c.Get("a") // a is now most recent
	c.Put("c", CachedResponse{Body: []byte("3")})
	if _, ok := c.Get("b"); ok {
		t.Fatal("b should be evicted")
	}
	if _, ok := c.Get("a"); !ok {
		t.Fatal("a should stay")
	}
	c.Put("big", CachedResponse{Body: []byte("01234567890")})
	if _, ok := c.Get("big"); ok {
		t.Fatal("oversized body cached")
	}
	now = now.Add(2 * time.Minute)
	if _, ok := c.Get("a"); ok || c.Len() != 1 {
		t.Fatalf("expired entry served (len %d)", c.Len())
	}
	if CacheKey("/x", []byte("{}")) == CacheKey("/y", []byte("{}")) {
		t.Fatal("endpoint must be part of the key")
	}
}

func TestStoreBudgetsRollOverAtUTCMidnight(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "g.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 12, 12, 23, 59, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	plain, err := s.CreateKey("app", 10, 0)
	if err != nil || !strings.HasPrefix(plain, "lgw_") {
		t.Fatalf("key %q err %v", plain, err)
	}
	if _, err := s.CreateKey("app", 0, 0); err == nil {
		t.Fatal("duplicate name accepted")
	}
	k, err := s.Authenticate(plain)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Admit(k); err != nil {
		t.Fatal(err)
	}
	_ = s.Add(k.ID, 10, 0)
	var be *BudgetError
	if err := s.Admit(k); !errors.As(err, &be) || be.Kind != "token" || be.RetryAfter != time.Minute {
		t.Fatalf("err %v", err)
	}
	now = now.Add(2 * time.Minute)
	if err := s.Admit(k); err != nil {
		t.Fatalf("new day should reset: %v", err)
	}
	if err := s.SetBudget("app", 0, 1); err != nil {
		t.Fatal(err)
	}
	k, _ = s.Authenticate(plain)
	if err := s.Admit(k); !errors.As(err, &be) || be.Kind != "request" {
		t.Fatalf("err %v", err)
	}
	if err := s.SetBudget("nope", 1, 1); err == nil {
		t.Fatal("unknown key accepted")
	}
	keys, _ := s.Keys()
	if len(keys) != 1 || keys[0].DailyRequests != 1 {
		t.Fatalf("keys %+v", keys)
	}
}

func TestConfigLoadAndValidate(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	_ = os.WriteFile(p, []byte(`
backends: {ollama: "http://127.0.0.1:11434"}
routes:
  - model: fast
    targets:
      - {backend: ollama, model: "qwen2.5:1.5b", ttft_timeout: 3s}
      - {backend: ollama, model: "qwen2.5:0.5b"}
`), 0o644)
	t.Setenv("LLM_GATEWAY_OLLAMA_URL", "")
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	ts := c.Resolve("fast")
	if len(ts) != 2 || ts[0].TTFTTimeout != 3*time.Second || ts[1].TTFTTimeout != c.DefaultTTFTTimeout {
		t.Fatalf("targets %+v", ts)
	}
	if d := c.Resolve("other"); len(d) != 1 || d[0].Model != "other" || d[0].Backend != "ollama" {
		t.Fatalf("default route %+v", d)
	}
	t.Setenv("LLM_GATEWAY_OLLAMA_URL", "http://10.0.0.2:11434")
	c, _ = LoadConfig(p)
	if c.Backends["ollama"] != "http://10.0.0.2:11434" {
		t.Fatal("env override ignored")
	}
	t.Setenv("LLM_GATEWAY_OLLAMA_URL", "")
	for _, bad := range []string{
		`backends: {}`,
		`backends: {a: "ftp://x"}`,
		"backends: {a: \"http://x\"}\nroutes: [{model: m, targets: [{backend: b, model: m}]}]",
		"backends: {a: \"http://x\"}\nroutes: [{model: m, targets: []}]",
	} {
		_ = os.WriteFile(p, []byte(bad), 0o644)
		if _, err := LoadConfig(p); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestShippedConfigsLoad(t *testing.T) {
	for _, p := range []string{"../../config/gateway.yaml", "../../config/e2e.yaml"} {
		if _, err := LoadConfig(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}

func TestSeedRoutesFromBench(t *testing.T) {
	p := filepath.Join(t.TempDir(), "leaderboard.sqlite")
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`create table runs(id integer primary key, backend text, model text, tok_s_median real, ttft_ms_median real, score real);
      insert into runs(backend, model, tok_s_median, ttft_ms_median, score) values
        ('ollama','big',25,60,1.0), ('ollama','small',100,50,1.0), ('ollama','tiny',150,3000,0.5), ('llamacpp','skip',1,1,1)`)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	models, err := ReadBench(p)
	if err != nil || len(models) != 3 {
		t.Fatalf("models %+v err %v", models, err)
	}
	routes := SeedRoutes(models, 1, 5*time.Second)
	if len(routes) != 3 || routes[0].Model != "small" || routes[0].Targets[1].Model != "big" {
		t.Fatalf("routes %+v", routes)
	}
	if routes[2].Model != "tiny" || routes[2].Targets[0].TTFTTimeout != 12*time.Second || routes[0].Targets[0].TTFTTimeout != 5*time.Second {
		t.Fatalf("timeouts %+v", routes[2])
	}
	out, err := RoutesYAML(routes, models, "test")
	if err != nil {
		t.Fatal(err)
	}
	var parsed Config
	if err := yaml.Unmarshal(out, &parsed); err != nil || len(parsed.Routes) != 3 || parsed.Routes[2].Targets[0].TTFTTimeout != 12*time.Second {
		t.Fatalf("yaml %s err %v", out, err)
	}
}

// The dashboard must only query series the gateway exports.
func TestDashboardUsesRealMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	NewMetrics(reg)
	known := map[string]bool{}
	mfs, _ := reg.Gather()
	for _, mf := range mfs {
		known[mf.GetName()] = true
	}
	// Histograms and vectors with no samples yet are not gathered; add them by name.
	for _, n := range []string{"gateway_requests_total", "gateway_request_duration_seconds", "gateway_ttft_seconds",
		"gateway_tokens_per_second", "gateway_tokens_total", "gateway_cache_requests_total", "gateway_fallbacks_total",
		"gateway_upstream_errors_total", "gateway_budget_rejections_total", "gateway_breaker_state"} {
		known[n] = true
	}
	b, err := os.ReadFile("../../deploy/grafana/dashboards/llm-gateway.json")
	if err != nil {
		t.Fatal(err)
	}
	var dash struct {
		Panels []struct {
			Title   string `json:"title"`
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(b, &dash); err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`gateway_[a-z_]+`)
	n := 0
	for _, p := range dash.Panels {
		for _, tg := range p.Targets {
			for _, name := range re.FindAllString(tg.Expr, -1) {
				n++
				base := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(name, "_bucket"), "_sum"), "_count")
				if !known[base] {
					t.Errorf("panel %q uses unknown metric %s", p.Title, name)
				}
			}
		}
	}
	if n < 8 {
		t.Fatalf("dashboard references only %d gateway series", n)
	}
}
