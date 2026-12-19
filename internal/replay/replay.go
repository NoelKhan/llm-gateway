// Package replay is the gateway's recorded request set and answer-quality gate.
//
// A suite (replay/suite.json) lists prompts, the endpoint each is sent to and checks on the
// answer (the same check kinds as edge-model-lab's suites). Recording sends every prompt through
// a live gateway to each routed model and stores the answers as cassettes, one JSONL file per
// upstream model. Replaying sends the same requests through a gateway again, either to a live
// Ollama or to fake-ollama serving the cassettes, scores each answer and reports where it
// differs from the recording.
package replay

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Case is one recorded request.
type Case struct {
	ID       string           `json:"id"`
	Endpoint string           `json:"endpoint"` // /v1/chat/completions, /api/chat or /api/generate
	Stream   bool             `json:"stream"`
	Prompt   string           `json:"prompt"`
	Checks   []map[string]any `json:"checks"`
}

// Suite is the request set.
type Suite struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Cases       []Case `json:"cases"`
}

var endpoints = map[string]bool{"/v1/chat/completions": true, "/api/chat": true, "/api/generate": true}

// LoadSuite reads and validates a suite file.
func LoadSuite(path string) (*Suite, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s Suite
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	seen := map[string]bool{}
	prompts := map[string]bool{}
	for _, c := range s.Cases {
		switch {
		case c.ID == "" || c.Prompt == "":
			return nil, fmt.Errorf("%s: every case needs an id and a prompt", path)
		case seen[c.ID]:
			return nil, fmt.Errorf("%s: duplicate case id %q", path, c.ID)
		case prompts[c.Prompt]:
			return nil, fmt.Errorf("%s: case %q repeats another prompt (cassettes are keyed by prompt)", path, c.ID)
		case !endpoints[c.Endpoint]:
			return nil, fmt.Errorf("%s: case %q: unknown endpoint %q", path, c.ID, c.Endpoint)
		case len(c.Checks) == 0:
			return nil, fmt.Errorf("%s: case %q has no checks", path, c.ID)
		}
		for _, ch := range c.Checks {
			if err := validCheck(ch); err != nil {
				return nil, fmt.Errorf("%s: case %q: %w", path, c.ID, err)
			}
		}
		seen[c.ID], prompts[c.Prompt] = true, true
	}
	if len(s.Cases) == 0 {
		return nil, fmt.Errorf("%s: no cases", path)
	}
	return &s, nil
}

func validCheck(ch map[string]any) error {
	if len(ch) != 1 {
		return fmt.Errorf("a check has exactly one key, got %v", ch)
	}
	for k, v := range ch {
		switch k {
		case "contains_any", "contains_all", "not_contains":
			if len(strs(v)) == 0 {
				return fmt.Errorf("%s wants a list of strings", k)
			}
		case "regex":
			s, ok := v.(string)
			if !ok {
				return errors.New("regex wants a string")
			}
			if _, err := regexp.Compile("(?im)" + s); err != nil {
				return fmt.Errorf("bad regex: %w", err)
			}
		case "max_words":
			if n, ok := v.(float64); !ok || n < 1 {
				return errors.New("max_words wants a positive number")
			}
		case "json_valid":
			if _, ok := v.(bool); !ok {
				return errors.New("json_valid wants true or false")
			}
		default:
			return fmt.Errorf("unknown check %q", k)
		}
	}
	return nil
}

func strs(v any) []string {
	l, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(l))
	for _, x := range l {
		s, ok := x.(string)
		if !ok {
			return nil
		}
		out = append(out, s)
	}
	return out
}

var fence = regexp.MustCompile("(?s)^```(?:json)?\\s*(.*?)\\s*```$")

func jsonOK(text string) bool {
	t := strings.TrimSpace(text)
	if m := fence.FindStringSubmatch(t); m != nil {
		t = m[1]
	}
	return json.Valid([]byte(t))
}

// Score returns the share of checks the answer passes and the names of the failed ones.
func Score(answer string, checks []map[string]any) (float64, []string) {
	low := strings.ToLower(answer)
	var failed []string
	for _, ch := range checks {
		for k, v := range ch {
			ok := false
			switch k {
			case "contains_any":
				for _, s := range strs(v) {
					ok = ok || strings.Contains(low, strings.ToLower(s))
				}
			case "contains_all":
				ok = true
				for _, s := range strs(v) {
					ok = ok && strings.Contains(low, strings.ToLower(s))
				}
			case "not_contains":
				ok = true
				for _, s := range strs(v) {
					ok = ok && !strings.Contains(low, strings.ToLower(s))
				}
			case "regex":
				ok = regexp.MustCompile("(?im)" + v.(string)).MatchString(answer)
			case "max_words":
				ok = len(strings.Fields(answer)) <= int(v.(float64))
			case "json_valid":
				ok = jsonOK(answer) == v.(bool)
			}
			if !ok {
				failed = append(failed, k)
			}
		}
	}
	return float64(len(checks)-len(failed)) / float64(len(checks)), failed
}

// Recording is one cassette line: what a model answered to a case's prompt.
type Recording struct {
	Case     string `json:"case"`
	Model    string `json:"model"`
	Prompt   string `json:"prompt"`
	Answer   string `json:"answer"`
	Recorded string `json:"recorded"`
}

// CassetteFile names a model's cassette inside dir.
func CassetteFile(dir, model string) string {
	slug := regexp.MustCompile(`[^A-Za-z0-9._-]+`).ReplaceAllString(model, "_")
	return filepath.Join(dir, slug+".jsonl")
}

// LoadCassettes reads every *.jsonl file in dir.
func LoadCassettes(dir string) ([]Recording, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	var out []Recording
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(fh)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for n := 1; sc.Scan(); n++ {
			if strings.TrimSpace(sc.Text()) == "" {
				continue
			}
			var r Recording
			if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
				_ = fh.Close()
				return nil, fmt.Errorf("%s:%d: %w", f, n, err)
			}
			out = append(out, r)
		}
		_ = fh.Close()
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SaveCassette writes one model's recordings, sorted by case id so diffs stay small.
func SaveCassette(dir, model string, recs []Recording) error {
	sort.Slice(recs, func(i, j int) bool { return recs[i].Case < recs[j].Case })
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, r := range recs {
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(CassetteFile(dir, model), buf.Bytes(), 0o644)
}

// Answer is what one request through the gateway returned.
type Answer struct {
	Text     string
	Status   int
	Target   string // X-Gateway-Target: backend/model that answered
	Fallback bool
	Err      error
}

// Client sends suite cases to a gateway.
type Client struct {
	Base string // e.g. http://127.0.0.1:8088
	Key  string
	HTTP *http.Client
}

func (c *Client) body(cs Case, model string) map[string]any {
	opts := map[string]any{"temperature": 0, "seed": 1}
	switch cs.Endpoint {
	case "/api/generate":
		return map[string]any{"model": model, "prompt": cs.Prompt, "stream": cs.Stream, "options": opts}
	case "/api/chat":
		return map[string]any{"model": model, "stream": cs.Stream, "options": opts,
			"messages": []any{map[string]any{"role": "user", "content": cs.Prompt}}}
	default:
		return map[string]any{"model": model, "stream": cs.Stream, "temperature": 0, "seed": 1,
			"messages": []any{map[string]any{"role": "user", "content": cs.Prompt}}}
	}
}

// Ask sends one case for one model and collects the whole answer text.
func (c *Client) Ask(cs Case, model string) Answer {
	raw, _ := json.Marshal(c.body(cs, model))
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(c.Base, "/")+cs.Endpoint, bytes.NewReader(raw))
	if err != nil {
		return Answer{Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Key != "" {
		req.Header.Set("Authorization", "Bearer "+c.Key)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return Answer{Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	a := Answer{Status: resp.StatusCode, Target: resp.Header.Get("X-Gateway-Target"), Fallback: resp.Header.Get("X-Gateway-Fallback") == "1"}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		a.Err = fmt.Errorf("reading the answer: %w", err)
		return a
	}
	if resp.StatusCode != http.StatusOK {
		a.Err = fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
		return a
	}
	a.Text, a.Err = extract(cs, data)
	return a
}

// extract pulls the answer text out of an OpenAI or Ollama body, streamed or not. A stream must
// end properly ([DONE] or "done": true); a cut one is an error, not a short answer.
func extract(cs Case, data []byte) (string, error) {
	var sb strings.Builder
	if cs.Endpoint == "/v1/chat/completions" {
		if !cs.Stream {
			var r struct {
				Choices []struct {
					Message struct{ Content string } `json:"message"`
				} `json:"choices"`
			}
			if err := json.Unmarshal(data, &r); err != nil || len(r.Choices) == 0 {
				return "", fmt.Errorf("not a chat completion: %.200s", data)
			}
			return r.Choices[0].Message.Content, nil
		}
		done := false
		for _, line := range strings.Split(string(data), "\n") {
			p, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
			if !ok {
				continue
			}
			if p == "[DONE]" {
				done = true
				break
			}
			var ch struct {
				Choices []struct {
					Delta struct{ Content string } `json:"delta"`
				} `json:"choices"`
			}
			if json.Unmarshal([]byte(p), &ch) == nil && len(ch.Choices) > 0 {
				sb.WriteString(ch.Choices[0].Delta.Content)
			}
		}
		if !done {
			return sb.String(), errors.New("stream ended without [DONE]")
		}
		return sb.String(), nil
	}
	done := false
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m struct {
			Response string                   `json:"response"`
			Message  struct{ Content string } `json:"message"`
			Done     bool                     `json:"done"`
		}
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			return sb.String(), fmt.Errorf("bad NDJSON line: %.200s", line)
		}
		sb.WriteString(m.Response)
		sb.WriteString(m.Message.Content)
		done = done || m.Done
	}
	if !done {
		return sb.String(), errors.New(`answer ended without "done": true`)
	}
	return sb.String(), nil
}
