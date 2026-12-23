// Package gateway is an OpenAI-compatible reverse proxy for local model
// servers: API keys, daily budgets, pre-first-byte fallback, per-target
// circuit breakers, an exact-match cache and Prometheus/OTel telemetry.
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Gateway is the HTTP handler.
type Gateway struct {
	cfg     Config
	store   *Store
	cache   *Cache
	breaker *Breaker
	m       *Metrics
	client  *http.Client
	mux     *http.ServeMux
	tracer  trace.Tracer
	Log     *slog.Logger
}

const maxBody = 16 << 20

// New builds a gateway. reg receives the metrics and backs /metrics.
func New(cfg Config, store *Store, reg *prometheus.Registry) (*Gateway, error) {
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableCompression = true // relay bytes exactly as the backend sent them
	tr.MaxIdleConnsPerHost = 32
	tr.DialContext = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	g := &Gateway{
		cfg:     cfg,
		store:   store,
		cache:   NewCache(cfg.Cache),
		breaker: NewBreaker(cfg.Breaker),
		m:       NewMetrics(reg),
		client:  &http.Client{Transport: tr},
		mux:     http.NewServeMux(),
		tracer:  otel.Tracer("llm-gateway"),
		Log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}
	for _, r := range cfg.Routes {
		for _, t := range r.Targets {
			g.m.startErrorsAtZero(t.Name(), "connect", "ttft_timeout", "mid_stream")
		}
	}
	g.mux.HandleFunc("POST /v1/chat/completions", g.handleLLM("chat", "/v1/chat/completions"))
	g.mux.HandleFunc("POST /v1/embeddings", g.handleLLM("embeddings", "/v1/embeddings"))
	g.mux.HandleFunc("GET /v1/models", g.handleModels)
	// Ollama's native API, so apps written against Ollama work unchanged.
	g.mux.HandleFunc("POST /api/chat", g.handleLLM("ollama_chat", "/api/chat"))
	g.mux.HandleFunc("POST /api/generate", g.handleLLM("ollama_generate", "/api/generate"))
	g.mux.HandleFunc("POST /api/embed", g.handleLLM("ollama_embed", "/api/embed"))
	g.mux.HandleFunc("POST /api/embeddings", g.handleLLM("ollama_embed", "/api/embeddings"))
	for _, p := range []string{"GET /api/tags", "GET /api/version", "GET /api/ps", "POST /api/show"} {
		g.mux.HandleFunc(p, g.handlePassThrough)
	}
	g.mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	g.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	return g, nil
}

// ServeHTTP routes requests. A path that starts with /k/<api-key>/ carries
// the key in the URL, so apps that only let you set a base URL (and send no
// Authorization header) can still be given a key through one setting.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if rest, ok := strings.CutPrefix(r.URL.Path, "/k/"); ok {
		key, path, _ := strings.Cut(rest, "/")
		r2 := r.Clone(r.Context())
		r2.URL.Path, r2.URL.RawPath = "/"+path, ""
		r2.Header.Set("Authorization", "Bearer "+key)
		r = r2
	}
	g.mux.ServeHTTP(w, r)
}

// handlePassThrough relays Ollama's read-only endpoints (model list,
// version) to the default backend for authenticated callers.
func (g *Gateway) handlePassThrough(w http.ResponseWriter, r *http.Request) {
	if _, ok := g.authenticate(w, r); !ok {
		return
	}
	base, ok := g.cfg.Backends[g.cfg.DefaultBackend]
	if !ok {
		writeError(w, http.StatusNotFound, "no_default_backend", "no default backend configured")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, strings.TrimRight(base, "/")+r.URL.Path, r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.client.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": msg, "type": code, "code": code}})
}

func (g *Gateway) authenticate(w http.ResponseWriter, r *http.Request) (Key, bool) {
	plain := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	k, err := g.store.Authenticate(plain)
	switch {
	case errors.Is(err, ErrBadKey):
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "invalid or missing API key")
		return k, false
	case err != nil:
		writeError(w, http.StatusInternalServerError, "store_error", err.Error())
		return k, false
	}
	return k, true
}

func (g *Gateway) handleModels(w http.ResponseWriter, r *http.Request) {
	if _, ok := g.authenticate(w, r); !ok {
		return
	}
	data := []map[string]any{}
	for _, rt := range g.cfg.Routes {
		data = append(data, map[string]any{"id": rt.Model, "object": "model", "owned_by": "llm-gateway"})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

// outcome collects the labels for the request counter.
type outcome struct {
	model, key, cache, target string
	code                      int
	tokens                    int64
}

func labelModel(m string) string {
	if len(m) > 80 {
		return m[:80]
	}
	return m
}

func (g *Gateway) handleLLM(endpoint, path string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		g.m.InFlight.Inc()
		defer g.m.InFlight.Dec()
		ctx, span := g.tracer.Start(r.Context(), "gateway."+endpoint, trace.WithSpanKind(trace.SpanKindServer))
		defer span.End()
		rec := &outcome{model: "unknown", key: "anonymous", cache: "BYPASS"}
		defer func() {
			g.m.Requests.WithLabelValues(endpoint, rec.model, rec.key, strconv.Itoa(rec.code), rec.cache).Inc()
			g.m.Duration.WithLabelValues(endpoint, rec.model).Observe(time.Since(start).Seconds())
			span.SetAttributes(attribute.String("llm.model", rec.model), attribute.String("gateway.key", rec.key),
				attribute.String("gateway.cache", rec.cache), attribute.String("gateway.target", rec.target),
				attribute.Int("http.status_code", rec.code), attribute.Int64("llm.tokens", rec.tokens))
			if rec.code >= 500 {
				span.SetStatus(codes.Error, http.StatusText(rec.code))
			}
			g.Log.Info("request", "endpoint", endpoint, "key", rec.key, "model", rec.model, "target", rec.target,
				"status", rec.code, "cache", rec.cache, "tokens", rec.tokens, "ms", time.Since(start).Milliseconds())
		}()

		key, ok := g.authenticate(w, r)
		if !ok {
			rec.code = http.StatusUnauthorized
			return
		}
		rec.key = key.Name

		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		var req map[string]any
		if err == nil {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber() // keep numbers exactly as sent
			err = dec.Decode(&req)
		}
		model, _ := req["model"].(string)
		if err != nil || model == "" {
			rec.code = http.StatusBadRequest
			writeError(w, rec.code, "invalid_request_error", "body must be JSON with a \"model\" field")
			return
		}
		rec.model = labelModel(model)
		native := strings.HasPrefix(path, "/api/")
		embed := strings.Contains(endpoint, "embed")
		// Ollama's native chat and generate stream unless told not to.
		stream := !embed && (req["stream"] == true || (native && req["stream"] == nil))
		temp := req["temperature"]
		if opts, ok := req["options"].(map[string]any); ok && native {
			temp = opts["temperature"]
		}
		temp0 := false
		if n, ok := temp.(json.Number); ok {
			f, _ := n.Float64()
			temp0 = f == 0
		}

		if err := g.store.Admit(key); err != nil {
			var be *BudgetError
			if errors.As(err, &be) {
				rec.code = http.StatusTooManyRequests
				g.m.BudgetRejects.WithLabelValues(key.Name, be.Kind).Inc()
				w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(be.RetryAfter.Seconds()))))
				writeError(w, rec.code, "budget_exceeded", be.Error())
				return
			}
			rec.code = http.StatusInternalServerError
			writeError(w, rec.code, "store_error", err.Error())
			return
		}

		// Exact-match cache: embeddings, non-streamed requests, and streamed
		// requests at temperature 0. Streams are replayed byte for byte.
		cacheable := g.cache.Enabled() && (embed || !stream || temp0)
		var ckey string
		if cacheable {
			canon, _ := json.Marshal(req) // map keys marshal sorted
			ckey = CacheKey(path, canon)
			if e, hit := g.cache.Get(ckey); hit {
				rec.cache, rec.code, rec.target = "HIT", e.Status, e.Target
				g.m.Cache.WithLabelValues("HIT").Inc()
				w.Header().Set("Content-Type", e.ContentType)
				w.Header().Set("X-Cache", "HIT")
				w.Header().Set("X-Gateway-Target", e.Target)
				w.WriteHeader(e.Status)
				_, _ = w.Write(e.Body)
				return
			}
			rec.cache = "MISS"
		}
		g.m.Cache.WithLabelValues(rec.cache).Inc()

		targets := g.cfg.Resolve(model)
		if len(targets) == 0 {
			rec.code = http.StatusNotFound
			writeError(w, rec.code, "model_not_found", fmt.Sprintf("no route for model %q and no default backend", model))
			return
		}
		var lastErr error
		tried := 0
		for i, t := range targets {
			name := t.Name()
			if !g.breaker.Allow(name) {
				g.m.Fallbacks.WithLabelValues(name, "breaker_open").Inc()
				continue
			}
			tried++
			req["model"] = t.Model
			body, _ := json.Marshal(req)
			timeout := t.TTFTTimeout
			if !stream && g.cfg.NonStreamTimeout > timeout {
				timeout = g.cfg.NonStreamTimeout
			}
			att, err := g.try(ctx, t, path, body, timeout)
			if err != nil {
				if ctx.Err() != nil { // the client left; not the backend's fault
					g.breaker.Abandon(name)
					rec.code = 499
					return
				}
				reason := reasonOf(err)
				g.breaker.Failure(name)
				g.m.BreakerState.WithLabelValues(name).Set(float64(g.breaker.State(name)))
				g.m.UpstreamErrors.WithLabelValues(name, reason).Inc()
				g.m.Fallbacks.WithLabelValues(name, reason).Inc()
				g.Log.Warn("target failed before first byte", "target", name, "reason", reason, "err", err)
				lastErr = err
				continue
			}
			rec.target = name
			g.relay(w, att, relayInfo{
				ctx: ctx, target: t, fallback: i > 0, cacheable: cacheable, ckey: ckey,
				reqBytes: len(raw), key: key, start: start, rec: rec,
			})
			return
		}
		switch {
		case tried == 0:
			rec.code = http.StatusServiceUnavailable
			writeError(w, rec.code, "circuit_open", fmt.Sprintf("every target for %q has an open circuit", model))
		case errors.Is(lastErr, errTTFT):
			rec.code = http.StatusGatewayTimeout
			writeError(w, rec.code, "upstream_timeout", "no target produced a first byte in time: "+lastErr.Error())
		default:
			rec.code = http.StatusBadGateway
			writeError(w, rec.code, "upstream_error", "every target failed: "+lastErr.Error())
		}
	}
}

var errTTFT = errors.New("no first byte before the ttft timeout")

type statusError struct{ code int }

func (e *statusError) Error() string { return fmt.Sprintf("upstream status %d", e.code) }

func reasonOf(err error) string {
	var se *statusError
	switch {
	case errors.Is(err, errTTFT):
		return "ttft_timeout"
	case errors.As(err, &se):
		return "status_" + strconv.Itoa(se.code)
	default:
		return "connect"
	}
}

// attempt is an upstream response whose first body byte has arrived. Until
// then nothing has been written to the client, so falling back is safe.
type attempt struct {
	resp      *http.Response
	first     []byte
	eof       bool
	firstByte time.Time
	cancel    context.CancelFunc
}

type attemptResult struct {
	att *attempt
	err error
}

// try sends the request and waits up to timeout for the first body byte.
// Connect errors, 5xx, 429 and timeouts return an error; the caller may
// then try the next target. Other statuses are relayed as they are.
func (g *Gateway) try(ctx context.Context, t Target, path string, body []byte, timeout time.Duration) (*attempt, error) {
	ctx, span := g.tracer.Start(ctx, "upstream.attempt", trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("gateway.target", t.Name())))
	defer span.End()
	actx, cancel := context.WithCancel(ctx)
	url := strings.TrimRight(g.cfg.Backends[t.Backend], "/") + path
	req, err := http.NewRequestWithContext(actx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	ch := make(chan attemptResult, 1)
	go func() {
		resp, err := g.client.Do(req)
		if err != nil {
			ch <- attemptResult{err: err}
			return
		}
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			ch <- attemptResult{err: &statusError{resp.StatusCode}}
			return
		}
		buf := make([]byte, 32<<10)
		var n int
		var rerr error
		for n == 0 && rerr == nil {
			n, rerr = resp.Body.Read(buf)
		}
		if rerr != nil && rerr != io.EOF {
			_ = resp.Body.Close()
			ch <- attemptResult{err: rerr}
			return
		}
		ch <- attemptResult{att: &attempt{resp: resp, first: buf[:n], eof: rerr == io.EOF, firstByte: time.Now()}}
	}()
	drain := func() {
		go func() {
			if res := <-ch; res.att != nil {
				_ = res.att.resp.Body.Close()
			}
		}()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		if res.err != nil {
			cancel()
			span.SetStatus(codes.Error, res.err.Error())
			return nil, res.err
		}
		res.att.cancel = cancel
		return res.att, nil
	case <-timer.C:
		cancel()
		drain()
		span.SetStatus(codes.Error, errTTFT.Error())
		return nil, fmt.Errorf("%s after %s: %w", t.Name(), timeout, errTTFT)
	case <-ctx.Done():
		cancel()
		drain()
		return nil, ctx.Err()
	}
}

type relayInfo struct {
	ctx       context.Context // the client's request; done when the client hangs up
	target    Target
	fallback  bool
	cacheable bool
	ckey      string
	reqBytes  int
	key       Key
	start     time.Time
	rec       *outcome
}

// relay commits to an attempt: from here on bytes go to the client and
// there is no fallback. A break mid-stream ends the client's stream as is.
func (g *Gateway) relay(w http.ResponseWriter, att *attempt, ri relayInfo) {
	defer att.cancel()
	defer func() { _ = att.resp.Body.Close() }()
	name := ri.target.Name()
	g.m.startErrorsAtZero(name, "mid_stream") // for a target New could not know: a model with no route
	status := att.resp.StatusCode
	ct := att.resp.Header.Get("Content-Type")
	format := formatOf(ct)

	h := w.Header()
	h.Set("Content-Type", ct)
	if v := att.resp.Header.Get("Cache-Control"); v != "" {
		h.Set("Cache-Control", v)
	}
	h.Set("X-Gateway-Target", name)
	h.Set("X-Cache", ri.rec.cache)
	if ri.fallback {
		h.Set("X-Gateway-Fallback", "1")
	}
	w.WriteHeader(status)
	ri.rec.code = status
	rc := http.NewResponseController(w)

	obs := newObserver(format, ri.cacheable && status == http.StatusOK, g.cfg.Cache.MaxBytes)
	obs.onFirstToken = func(ts time.Time) {
		g.m.TTFT.WithLabelValues(name).Observe(ts.Sub(ri.start).Seconds())
	}
	write := func(p []byte) bool {
		obs.Write(p)
		if _, err := w.Write(p); err != nil {
			return false
		}
		_ = rc.Flush()
		return true
	}

	clientOK := write(att.first)
	complete := att.eof
	var readErr error
	if clientOK && !complete {
		buf := make([]byte, 32<<10)
		for {
			n, err := att.resp.Body.Read(buf)
			if n > 0 && !write(buf[:n]) {
				clientOK = false
				break
			}
			if err == io.EOF {
				complete = true
				break
			}
			if err != nil {
				readErr = err
				break
			}
		}
	}
	obs.finish()
	end := time.Now()

	switch {
	case readErr != nil && ri.ctx != nil && ri.ctx.Err() != nil:
		// The client hung up, which cancels the upstream read. That says nothing about
		// the target, so it must neither count as a mid-stream break nor trip the breaker.
		g.breaker.Abandon(name)
		g.Log.Info("client left mid-stream", "target", name)
	case readErr != nil:
		g.breaker.Failure(name)
		g.m.UpstreamErrors.WithLabelValues(name, "mid_stream").Inc()
		g.Log.Warn("stream broke after first byte; no fallback possible", "target", name, "err", readErr)
	default:
		g.breaker.Success(name)
	}
	g.m.BreakerState.WithLabelValues(name).Set(float64(g.breaker.State(name)))

	if ri.cacheable && complete && clientOK && status == http.StatusOK && !obs.overflow && obs.complete() {
		g.cache.Put(ri.ckey, CachedResponse{
			Status: status, ContentType: ct, Target: name, Body: bytes.Clone(obs.buf.Bytes()),
		})
	}

	prompt, completion, _ := obs.tokens(ri.reqBytes)
	ri.rec.tokens = prompt + completion
	if err := g.store.Add(ri.key.ID, prompt+completion, 0); err != nil {
		g.Log.Error("record usage", "err", err)
	}
	g.m.Tokens.WithLabelValues(ri.key.Name, ri.rec.model, "prompt").Add(float64(prompt))
	g.m.Tokens.WithLabelValues(ri.key.Name, ri.rec.model, "completion").Add(float64(completion))
	switch {
	case format != fmtJSON && !obs.firstToken.IsZero() && completion > 1:
		if d := end.Sub(obs.firstToken).Seconds(); d > 0 {
			g.m.TokensPerSecond.WithLabelValues(name).Observe(float64(completion-1) / d)
		}
	case format == fmtJSON && completion > 0:
		if d := att.firstByte.Sub(ri.start).Seconds(); d > 0 {
			g.m.TokensPerSecond.WithLabelValues(name).Observe(float64(completion) / d)
		}
	}
}
