// Command fake-ollama serves the scriptable fake backend for the e2e stage
// and demos. Model "slow" waits 5s before its first byte and "broken"
// returns 500, so fallback can be shown without a real model. Model "cut" sends
// two tokens and then drops the connection, a stream that breaks after its
// first byte (llm-gameday's e2e stage uses it). With -cassettes DIR it also serves the answers
// recorded in replay/cassettes and answers 404 for any other chat or generate request, so the
// replay set and the eval gate run without a model (ci/eval.sh).
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/NoelKhan/llm-gateway/internal/fakeollama"
	"github.com/NoelKhan/llm-gateway/internal/replay"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:18434", "listen address")
	cassettes := flag.String("cassettes", "", "serve the recorded answers in this directory (strict: anything else is 404)")
	flag.Parse()
	f := fakeollama.New()
	if *cassettes != "" {
		recs, err := replay.LoadCassettes(*cassettes)
		if err != nil {
			log.Fatal(err)
		}
		if len(recs) == 0 {
			log.Fatalf("no recordings in %s", *cassettes)
		}
		for _, r := range recs {
			f.SetAnswer(r.Model, r.Prompt, r.Answer)
		}
		f.Strict(true)
		log.Printf("serving %d recorded answers from %s", len(recs), *cassettes)
	}
	f.Set("slow", fakeollama.Behaviour{FirstDelay: 5 * time.Second, Tokens: []string{"slow"}})
	f.Set("broken", fakeollama.Behaviour{Status: 500})
	f.Set("cut", fakeollama.Behaviour{Tokens: []string{"Half", " an", " answer", " and", " then"}, DropAfter: 2})
	f.Set("fast", fakeollama.Behaviour{Tokens: []string{"Hello", " from", " fast"}, ChunkDelay: 20 * time.Millisecond, SendUsage: true})
	log.Printf("fake-ollama on %s", *addr)
	srv := &http.Server{Addr: *addr, Handler: f, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
