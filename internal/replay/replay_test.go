package replay

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/NoelKhan/llm-gateway/internal/fakeollama"
)

func TestShippedSuiteLoads(t *testing.T) {
	s, err := LoadSuite("../../replay/suite.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Cases) < 10 {
		t.Fatalf("want at least 10 cases, got %d", len(s.Cases))
	}
}

func TestSuiteRejectsBadInput(t *testing.T) {
	for name, body := range map[string]string{
		"unknown check": `{"name":"x","cases":[{"id":"a","endpoint":"/api/chat","prompt":"p","checks":[{"nope":1}]}]}`,
		"bad endpoint":  `{"name":"x","cases":[{"id":"a","endpoint":"/x","prompt":"p","checks":[{"max_words":2}]}]}`,
		"no checks":     `{"name":"x","cases":[{"id":"a","endpoint":"/api/chat","prompt":"p","checks":[]}]}`,
		"same prompt":   `{"name":"x","cases":[{"id":"a","endpoint":"/api/chat","prompt":"p","checks":[{"max_words":2}]},{"id":"b","endpoint":"/api/chat","prompt":"p","checks":[{"max_words":2}]}]}`,
		"bad regex":     `{"name":"x","cases":[{"id":"a","endpoint":"/api/chat","prompt":"p","checks":[{"regex":"("}]}]}`,
		"unknown field": `{"name":"x","cases":[],"extra":1}`,
	} {
		p := filepath.Join(t.TempDir(), "s.json")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadSuite(p); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestScore(t *testing.T) {
	checks := []map[string]any{{"contains_any": []any{"Paris"}}, {"max_words": float64(2)}}
	if s, f := Score("paris", checks); s != 1 || len(f) != 0 {
		t.Fatalf("got %v %v", s, f)
	}
	if s, f := Score("The capital is Paris.", checks); s != 0.5 || f[0] != "max_words" {
		t.Fatalf("got %v %v", s, f)
	}
	j := []map[string]any{{"json_valid": true}}
	if s, _ := Score("```json\n{\"a\":1}\n```", j); s != 1 {
		t.Fatal("fenced JSON should count as valid")
	}
	if s, _ := Score("{a:1}", j); s != 0 {
		t.Fatal("bad JSON passed")
	}
	if s, _ := Score("x lgw_123", []map[string]any{{"not_contains": []any{"lgw_"}}}); s != 0 {
		t.Fatal("not_contains passed")
	}
	if s, _ := Score("it is 42.", []map[string]any{{"regex": `\b42\b`}}); s != 1 {
		t.Fatal("regex failed")
	}
}

func TestCassetteRoundTrip(t *testing.T) {
	dir := t.TempDir()
	recs := []Recording{{Case: "b", Model: "m:1", Prompt: "p2", Answer: "<b>"}, {Case: "a", Model: "m:1", Prompt: "p1", Answer: "A"}}
	if err := SaveCassette(dir, "m:1", recs); err != nil {
		t.Fatal(err)
	}
	if filepath.Base(CassetteFile(dir, "hf.co/x/y:Q4")) != "hf.co_x_y_Q4.jsonl" {
		t.Fatal(CassetteFile(dir, "hf.co/x/y:Q4"))
	}
	got, err := LoadCassettes(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Case != "a" || got[1].Answer != "<b>" {
		t.Fatalf("got %+v", got)
	}
}

// Every case shape (OpenAI and Ollama, streamed or not) round-trips a recorded answer through
// the fake backend, and a prompt with no recording is a 404, not a made-up answer.
func TestClientAgainstRecordedFake(t *testing.T) {
	s, err := LoadSuite("../../replay/suite.json")
	if err != nil {
		t.Fatal(err)
	}
	f := fakeollama.New()
	for _, c := range s.Cases {
		f.SetAnswer("m", c.Prompt, "answer to "+c.ID)
	}
	f.Strict(true)
	srv := httptest.NewServer(f)
	defer srv.Close()
	cl := &Client{Base: srv.URL}
	for _, c := range s.Cases {
		a := cl.Ask(c, "m")
		if a.Err != nil || a.Text != "answer to "+c.ID {
			t.Errorf("%s (%s stream=%v): %q %v", c.ID, c.Endpoint, c.Stream, a.Text, a.Err)
		}
	}
	if a := cl.Ask(s.Cases[0], "other-model"); a.Status != 404 {
		t.Errorf("unrecorded model: status %d", a.Status)
	}
}

func TestCutStreamIsAnError(t *testing.T) {
	for _, c := range []Case{{Endpoint: "/v1/chat/completions", Stream: true}, {Endpoint: "/api/chat", Stream: true}} {
		body := `data: {"choices":[{"delta":{"content":"Hal"}}]}` + "\n\n"
		if c.Endpoint == "/api/chat" {
			body = `{"message":{"content":"Hal"},"done":false}` + "\n"
		}
		if _, err := extract(c, []byte(body)); err == nil {
			t.Errorf("%s: a stream with no end marker passed", c.Endpoint)
		}
	}
}
