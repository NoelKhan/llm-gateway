package gateway

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
)

// Body formats the observer understands.
const (
	fmtJSON   = iota // one JSON document (non-streamed)
	fmtSSE           // OpenAI server-sent events
	fmtNDJSON        // Ollama native streaming: one JSON object per line
)

func formatOf(contentType string) int {
	switch {
	case strings.HasPrefix(contentType, "text/event-stream"):
		return fmtSSE
	case strings.HasPrefix(contentType, "application/x-ndjson"):
		return fmtNDJSON
	}
	return fmtJSON
}

// observer sees every byte sent to the client. It is the tee: it keeps a
// copy for the cache (up to a limit) and reads stream events as they pass to
// find the first token, count chunks and pick up token counts.
type observer struct {
	format int
	max    int
	keep   bool // buffer the body (for the cache or for non-SSE usage parsing)

	buf      bytes.Buffer
	overflow bool
	line     []byte

	sawDone      bool  // the stream's own end marker arrived
	chunks       int64 // SSE chunks carrying content
	usage        *usageBlock
	firstToken   time.Time
	onFirstToken func(time.Time)
}

type usageBlock struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
}

// nativeEvent covers Ollama's /api/chat, /api/generate and /api/embed bodies.
type nativeEvent struct {
	Message *struct {
		Content  string `json:"content"`
		Thinking string `json:"thinking"`
	} `json:"message"`
	Response        string `json:"response"`
	Done            bool   `json:"done"`
	PromptEvalCount int64  `json:"prompt_eval_count"`
	EvalCount       int64  `json:"eval_count"`
}

func (e nativeEvent) hasContent() bool {
	return e.Response != "" || (e.Message != nil && (e.Message.Content != "" || e.Message.Thinking != ""))
}

type sseEvent struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			Reasoning string `json:"reasoning"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *usageBlock `json:"usage"`
}

func newObserver(format int, keep bool, max int) *observer {
	return &observer{format: format, keep: keep || format == fmtJSON, max: max}
}

func (o *observer) Write(p []byte) {
	if o.keep && !o.overflow {
		if o.buf.Len()+len(p) > o.max {
			o.overflow = true
			o.buf = bytes.Buffer{}
		} else {
			o.buf.Write(p)
		}
	}
	if o.format == fmtJSON {
		return
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			if len(o.line) < 1<<20 {
				o.line = append(o.line, p...)
			}
			return
		}
		o.line = append(o.line, p[:i]...)
		o.event(bytes.TrimRight(o.line, "\r"))
		o.line = o.line[:0]
		p = p[i+1:]
	}
}

func (o *observer) token() {
	o.chunks++
	if o.firstToken.IsZero() {
		o.firstToken = time.Now()
		if o.onFirstToken != nil {
			o.onFirstToken(o.firstToken)
		}
	}
}

func (o *observer) native(data []byte) {
	var ev nativeEvent
	if json.Unmarshal(data, &ev) != nil {
		return
	}
	if ev.hasContent() {
		o.token()
	}
	if ev.Done || ev.PromptEvalCount > 0 || ev.EvalCount > 0 {
		o.sawDone = o.sawDone || ev.Done
		o.usage = &usageBlock{PromptTokens: ev.PromptEvalCount, CompletionTokens: ev.EvalCount}
	}
}

func (o *observer) event(line []byte) {
	if o.format == fmtNDJSON {
		if len(bytes.TrimSpace(line)) > 0 {
			o.native(line)
		}
		return
	}
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return
	}
	data = bytes.TrimSpace(data)
	if string(data) == "[DONE]" {
		o.sawDone = true
		return
	}
	var ev sseEvent
	if json.Unmarshal(data, &ev) != nil {
		return
	}
	if ev.Usage != nil {
		o.usage = ev.Usage
	}
	for _, c := range ev.Choices {
		if c.Delta.Content != "" || c.Delta.Reasoning != "" {
			o.token()
			break
		}
	}
}

// finish reads a non-streamed body's token counts (OpenAI usage block or
// Ollama's eval counts) and handles a stream's last line without a newline.
func (o *observer) finish() {
	if o.format != fmtJSON {
		if len(o.line) > 0 {
			o.event(o.line)
			o.line = o.line[:0]
		}
		return
	}
	if o.overflow {
		return
	}
	var body struct {
		Usage *usageBlock `json:"usage"`
	}
	if json.Unmarshal(o.buf.Bytes(), &body) == nil && body.Usage != nil {
		o.usage = body.Usage
		return
	}
	// Ollama native: counts only. A non-streamed body is not a first token,
	// so it must not reach token() and the TTFT histogram.
	var ev nativeEvent
	if json.Unmarshal(o.buf.Bytes(), &ev) == nil && (ev.PromptEvalCount > 0 || ev.EvalCount > 0) {
		o.usage = &usageBlock{PromptTokens: ev.PromptEvalCount, CompletionTokens: ev.EvalCount}
	}
}

// complete reports whether a streamed body reached its end marker.
func (o *observer) complete() bool { return o.format == fmtJSON || o.sawDone }

// tokens returns prompt and completion tokens: the upstream's usage block
// when there is one, otherwise an estimate (one token per streamed chunk,
// four bytes of request per prompt token).
func (o *observer) tokens(requestBytes int) (prompt, completion int64, estimated bool) {
	if o.usage != nil {
		prompt, completion = o.usage.PromptTokens, o.usage.CompletionTokens
		if prompt == 0 && completion == 0 {
			prompt = o.usage.TotalTokens
		}
		return prompt, completion, false
	}
	return int64(requestBytes / 4), o.chunks, true
}
