// Command llm-replay records the replay set through a live gateway and replays it as an
// answer-quality gate.
//
//	llm-replay record -gateway URL -key KEY -models m1,m2 [-suite replay/suite.json] [-out replay/cassettes]
//	llm-replay run    -gateway URL -key KEY -models r1,r2 [-suite ...] [-cassettes DIR] [-min-score 0.9] [-report FILE]
//
// record sends every case to each model with no fallback allowed and saves the answers, one
// cassette per model. run sends every case to each route, scores the answers with the suite's
// checks, and exits 1 when any route scores under -min-score. With -cassettes it also says
// which answers differ from the recording of the model that answered.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/NoelKhan/llm-gateway/internal/replay"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "llm-replay:", err)
		os.Exit(1)
	}
}

type common struct {
	gateway, key, suite, models string
}

func flags(name string, c *common) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.StringVar(&c.gateway, "gateway", "http://127.0.0.1:8088", "gateway base URL")
	fs.StringVar(&c.key, "key", os.Getenv("LLM_GATEWAY_KEY"), "gateway API key (default $LLM_GATEWAY_KEY)")
	fs.StringVar(&c.suite, "suite", "replay/suite.json", "request set")
	fs.StringVar(&c.models, "models", "", "comma-separated model or route names")
	return fs
}

func split(s string) []string {
	var out []string
	for _, m := range strings.Split(s, ",") {
		if m = strings.TrimSpace(m); m != "" {
			out = append(out, m)
		}
	}
	return out
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("want record or run")
	}
	var c common
	switch args[0] {
	case "record":
		fs := flags("record", &c)
		dir := fs.String("out", "replay/cassettes", "cassette directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return record(c, *dir, out)
	case "run":
		fs := flags("run", &c)
		dir := fs.String("cassettes", "", "compare answers with these recordings")
		min := fs.Float64("min-score", 0.9, "fail when a route's mean score is lower")
		report := fs.String("report", "", "also write the result as Markdown to this file")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return gate(c, *dir, *min, *report, out)
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func record(c common, dir string, out io.Writer) error {
	s, err := replay.LoadSuite(c.suite)
	if err != nil {
		return err
	}
	models := split(c.models)
	if len(models) == 0 {
		return errors.New("record: -models is required")
	}
	cl := &replay.Client{Base: c.gateway, Key: c.key}
	day := time.Now().UTC().Format("2006-01-02")
	for _, m := range models {
		var recs []replay.Recording
		for _, cs := range s.Cases {
			a := cl.Ask(cs, m)
			if a.Err != nil {
				return fmt.Errorf("%s / %s: %w", m, cs.ID, a.Err)
			}
			// A recording must come from the model it is filed under, never from a fallback.
			if a.Fallback || (a.Target != "" && !strings.HasSuffix(a.Target, "/"+m)) {
				return fmt.Errorf("%s / %s: answered by %s (fallback=%v); fix the backend and record again", m, cs.ID, a.Target, a.Fallback)
			}
			sc, failed := replay.Score(a.Text, cs.Checks)
			fmt.Fprintf(out, "%-50s %-12s %.2f %v\n", m, cs.ID, sc, failed)
			recs = append(recs, replay.Recording{Case: cs.ID, Model: m, Prompt: cs.Prompt, Answer: a.Text, Recorded: day})
		}
		if err := replay.SaveCassette(dir, m, recs); err != nil {
			return err
		}
		fmt.Fprintf(out, "wrote %s\n", replay.CassetteFile(dir, m))
	}
	return nil
}

type row struct {
	route, id, target, drift, failed string
	score                            float64
}

func gate(c common, dir string, min float64, report string, out io.Writer) error {
	s, err := replay.LoadSuite(c.suite)
	if err != nil {
		return err
	}
	routes := split(c.models)
	if len(routes) == 0 {
		return errors.New("run: -models is required")
	}
	recorded := map[string]string{}
	if dir != "" {
		recs, err := replay.LoadCassettes(dir)
		if err != nil {
			return err
		}
		for _, r := range recs {
			recorded[r.Model+"\x00"+r.Prompt] = r.Answer
		}
	}
	cl := &replay.Client{Base: c.gateway, Key: c.key}
	var rows []row
	means := map[string]float64{}
	for _, rt := range routes {
		total := 0.0
		for _, cs := range s.Cases {
			a := cl.Ask(cs, rt)
			r := row{route: rt, id: cs.ID, target: a.Target}
			if a.Err != nil {
				r.failed, r.drift = "request: "+a.Err.Error(), "-"
			} else {
				var failed []string
				r.score, failed = replay.Score(a.Text, cs.Checks)
				r.failed = strings.Join(failed, ", ")
				if dir != "" {
					model := a.Target
					if i := strings.Index(model, "/"); i >= 0 {
						model = model[i+1:]
					}
					switch want, ok := recorded[model+"\x00"+cs.Prompt]; {
					case !ok:
						r.drift = "no recording"
					case strings.TrimSpace(want) == strings.TrimSpace(a.Text):
						r.drift = "same"
					default:
						r.drift = "differs"
					}
				}
			}
			total += r.score
			rows = append(rows, r)
		}
		means[rt] = total / float64(len(s.Cases))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Replay set: %s\n\n%d cases per route, gate: mean score >= %.2f\n\n", s.Name, len(s.Cases), min)
	b.WriteString("| Route | Case | Answered by | Score | Failed checks | vs recording |\n|---|---|---|---|---|---|\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "| %s | %s | %s | %.2f | %s | %s |\n", r.route, r.id, r.target, r.score, strings.ReplaceAll(r.failed, "|", "/"), r.drift)
	}
	b.WriteString("\n| Route | Mean score | Gate |\n|---|---|---|\n")
	var low []string
	for _, rt := range routes {
		verdict := "pass"
		if means[rt] < min {
			verdict, low = "FAIL", append(low, fmt.Sprintf("%s %.2f", rt, means[rt]))
		}
		fmt.Fprintf(&b, "| %s | %.2f | %s |\n", rt, means[rt], verdict)
	}
	fmt.Fprint(out, b.String())
	if report != "" {
		if err := os.WriteFile(report, []byte(b.String()), 0o644); err != nil {
			return err
		}
	}
	if len(low) > 0 {
		return fmt.Errorf("eval gate: under %.2f: %s", min, strings.Join(low, "; "))
	}
	return nil
}
