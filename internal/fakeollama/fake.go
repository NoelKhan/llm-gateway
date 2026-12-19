// Package fakeollama is a scriptable stand-in for Ollama's OpenAI-compatible API.
// Tests and the e2e stage use it so no model or network is needed.
package fakeollama

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Behaviour controls how the fake answers one model.
type Behaviour struct {
	HeaderDelay time.Duration // wait before sending response headers
	FirstDelay  time.Duration // wait after headers, before the first body byte
	ChunkDelay  time.Duration // wait between SSE chunks
	Status      int           // non-zero: reply with this status and an error body
	Tokens      []string      // content tokens to stream (default: "Hello", " world")
	DropAfter   int           // >0: cut the connection after this many chunks
	SendUsage   bool          // add a usage chunk (as with stream_options.include_usage)
}

// Server serves /v1/chat/completions, /v1/embeddings and /v1/models.
type Server struct {
	mu         sync.Mutex
	behaviours map[string]Behaviour
	answers    map[string]string // model + "\x00" + prompt -> recorded answer
	strict     bool
	Calls      atomic.Int64
	perModel   map[string]int
}

// New returns a fake with default behaviour for every model.
func New() *Server {
	return &Server{behaviours: map[string]Behaviour{}, answers: map[string]string{}, perModel: map[string]int{}}
}

// SetAnswer serves a recorded answer when this model gets this prompt (the last user message,
// or the prompt of /api/generate). Used to replay the cassettes in replay/.
func (s *Server) SetAnswer(model, prompt, answer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers[model+"\x00"+prompt] = answer
}

// Strict makes chat and generate requests with no recorded answer (and no scripted behaviour)
// fail with 404, as Ollama does for a model it does not have, instead of saying "Hello world".
func (s *Server) Strict(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.strict = on
}

var words = regexp.MustCompile(`\s*\S+`)

// Set scripts the behaviour for a model name.
func (s *Server) Set(model string, b Behaviour) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.behaviours[model] = b
}

// CallsFor reports how many requests named this model.
func (s *Server) CallsFor(model string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.perModel[model]
}

func (s *Server) behaviour(model string) Behaviour {
	return s.behaviourFor(request{Model: model})
}

func (s *Server) behaviourFor(req request) Behaviour {
	model := req.Model
	s.mu.Lock()
	defer s.mu.Unlock()
	s.perModel[model]++
	b, scripted := s.behaviours[model]
	if a, ok := s.answers[model+"\x00"+req.prompt()]; ok && len(b.Tokens) == 0 && b.Status == 0 {
		b.Tokens = words.FindAllString(a, -1)
		if len(b.Tokens) == 0 {
			b.Tokens = []string{""}
		}
	} else if s.strict && !scripted && (req.Prompt != "" || len(req.Messages) > 0) {
		b.Status = http.StatusNotFound
	}
	if len(b.Tokens) == 0 {
		b.Tokens = []string{"Hello", " world"}
	}
	return b
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/chat/completions":
		s.chat(w, r)
	case "/v1/embeddings":
		s.embeddings(w, r)
	case "/api/chat", "/api/generate":
		s.native(w, r)
	case "/api/embed":
		s.Calls.Add(1)
		var req request
		_ = json.NewDecoder(r.Body).Decode(&req)
		if b := s.behaviour(req.Model); b.Status != 0 {
			w.WriteHeader(b.Status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"model":%q,"embeddings":[[0.1,0.2,0.3]],"prompt_eval_count":3}`, req.Model)
	case "/api/tags":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"name":"fake"}]}`))
	case "/api/version":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"0.0.0-fake"}`))
	case "/v1/models":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"fake","object":"model"}]}`))
	default:
		http.NotFound(w, r)
	}
}

type request struct {
	Model    string `json:"model"`
	Stream   *bool  `json:"stream"`
	Prompt   string `json:"prompt"`
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
	Input any `json:"input"`
}

// prompt is what a recorded answer is keyed by: the last user message, or /api/generate's prompt.
func (r request) prompt() string {
	for i := len(r.Messages) - 1; i >= 0; i-- {
		if r.Messages[i].Role == "user" || r.Messages[i].Role == "" {
			return r.Messages[i].Content
		}
	}
	return r.Prompt
}

func sleep(r *http.Request, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	select {
	case <-time.After(d):
		return true
	case <-r.Context().Done():
		return false
	}
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	s.Calls.Add(1)
	var req request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	b := s.behaviourFor(req)
	if !sleep(r, b.HeaderDelay) {
		return
	}
	if b.Status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(b.Status)
		fmt.Fprintf(w, `{"error":{"message":"fake status %d"}}`, b.Status)
		return
	}
	prompt := 0
	for _, m := range req.Messages {
		prompt += len(strings.Fields(m.Content))
	}
	if req.Stream == nil || !*req.Stream {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if !sleep(r, b.FirstDelay) {
			return
		}
		out := map[string]any{
			"id": "chatcmpl-fake", "object": "chat.completion", "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": strings.Join(b.Tokens, "")}}},
			"usage": map[string]any{"prompt_tokens": prompt, "completion_tokens": len(b.Tokens), "total_tokens": prompt + len(b.Tokens)},
		}
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	f, _ := w.(http.Flusher)
	if f != nil {
		f.Flush()
	}
	if !sleep(r, b.FirstDelay) {
		return
	}
	for i, tok := range b.Tokens {
		if b.DropAfter > 0 && i == b.DropAfter {
			// Abort the connection mid-stream, as a crashed backend would.
			panic(http.ErrAbortHandler)
		}
		if i > 0 && !sleep(r, b.ChunkDelay) {
			return
		}
		chunk := map[string]any{"id": "chatcmpl-fake", "object": "chat.completion.chunk", "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": tok}}}}
		data, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", data)
		if f != nil {
			f.Flush()
		}
	}
	if b.SendUsage {
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-fake\",\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d,\"total_tokens\":%d}}\n\n",
			prompt, len(b.Tokens), prompt+len(b.Tokens))
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	if f != nil {
		f.Flush()
	}
}

func (s *Server) embeddings(w http.ResponseWriter, r *http.Request) {
	s.Calls.Add(1)
	var req request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	b := s.behaviour(req.Model)
	if !sleep(r, b.HeaderDelay) {
		return
	}
	if b.Status != 0 {
		w.WriteHeader(b.Status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"object":"list","model":%q,"data":[{"object":"embedding","index":0,"embedding":[0.1,0.2,0.3]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`, req.Model)
}

// native serves Ollama's own /api/chat and /api/generate: NDJSON lines when
// streaming (the default), one JSON object otherwise.
func (s *Server) native(w http.ResponseWriter, r *http.Request) {
	s.Calls.Add(1)
	var req request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	b := s.behaviourFor(req)
	if !sleep(r, b.HeaderDelay) {
		return
	}
	if b.Status != 0 {
		w.WriteHeader(b.Status)
		fmt.Fprintf(w, `{"error":"fake status %d"}`, b.Status)
		return
	}
	gen := r.URL.Path == "/api/generate"
	piece := func(tok string) map[string]any {
		if gen {
			return map[string]any{"model": req.Model, "response": tok, "done": false}
		}
		return map[string]any{"model": req.Model, "message": map[string]any{"role": "assistant", "content": tok}, "done": false}
	}
	stream := req.Stream == nil || *req.Stream
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		out := piece(strings.Join(b.Tokens, ""))
		out["done"], out["prompt_eval_count"], out["eval_count"] = true, 2, len(b.Tokens)
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	f, _ := w.(http.Flusher)
	if !sleep(r, b.FirstDelay) {
		return
	}
	enc := json.NewEncoder(w)
	for i, tok := range b.Tokens {
		if b.DropAfter > 0 && i == b.DropAfter {
			panic(http.ErrAbortHandler)
		}
		_ = enc.Encode(piece(tok))
		if f != nil {
			f.Flush()
		}
	}
	last := piece("")
	last["done"], last["prompt_eval_count"], last["eval_count"] = true, 2, len(b.Tokens)
	_ = enc.Encode(last)
}
