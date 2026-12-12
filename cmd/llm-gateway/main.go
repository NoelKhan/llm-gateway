// Command llm-gateway runs the gateway and manages its keys and routes.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/NoelKhan/llm-gateway/internal/gateway"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

const usage = `llm-gateway: an OpenAI-compatible gateway for local Ollama

usage:
  llm-gateway serve  [-config config/gateway.yaml]
  llm-gateway keys add    -name APP [-tokens N] [-requests N]   prints the key once
  llm-gateway keys budget -name APP -tokens N -requests N       0 = unlimited
  llm-gateway keys disable -name APP
  llm-gateway keys list
  llm-gateway routes seed -bench PATH [-fallbacks 2] [-min-timeout 10s] [-out FILE]

keys and routes commands take -config too (for the database path).
OTEL_EXPORTER_OTLP_ENDPOINT turns on tracing (e.g. http://localhost:4318).
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "llm-gateway:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Print(usage)
		return errors.New("no command")
	}
	switch args[0] {
	case "serve":
		return serve(args[1:])
	case "keys":
		return keys(args[1:])
	case "routes":
		return routes(args[1:])
	case "-h", "--help", "help":
		fmt.Print(usage)
		return nil
	}
	return fmt.Errorf("unknown command %q", args[0])
}

func loadConfig(fs *flag.FlagSet, args []string) (gateway.Config, error) {
	path := fs.String("config", envOr("LLM_GATEWAY_CONFIG", "config/gateway.yaml"), "config file")
	if err := fs.Parse(args); err != nil {
		return gateway.Config{}, err
	}
	return gateway.LoadConfig(*path)
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfg, err := loadConfig(fs, args)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	shutdownTracing, err := setupTracing(ctx)
	if err != nil {
		return err
	}
	defer shutdownTracing()

	store, err := gateway.OpenStore(cfg.DB)
	if err != nil {
		return err
	}
	defer store.Close()
	gw, err := gateway.New(cfg, store, prometheus.NewRegistry())
	if err != nil {
		return err
	}
	gw.Log = log
	srv := &http.Server{Addr: cfg.Listen, Handler: gw, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("listening", "addr", cfg.Listen, "backends", cfg.Backends, "routes", len(cfg.Routes))
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(sctx) // lets in-flight streams finish
}

func setupTracing(ctx context.Context) (func(), error) {
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" && os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") == "" {
		return func() {}, nil
	}
	exp, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	res, _ := resource.Merge(resource.Default(), resource.NewSchemaless(semconv.ServiceName("llm-gateway")))
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp), sdktrace.WithResource(res))
	otel.SetTracerProvider(tp)
	return func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tp.Shutdown(c)
	}, nil
}

func keys(args []string) error {
	if len(args) == 0 {
		return errors.New("keys: want add, budget, disable or list")
	}
	fs := flag.NewFlagSet("keys "+args[0], flag.ExitOnError)
	name := fs.String("name", "", "key name (one per app)")
	tokens := fs.Int64("tokens", 0, "daily token budget, 0 = unlimited")
	requests := fs.Int64("requests", 0, "daily request budget, 0 = unlimited")
	cfg, err := loadConfig(fs, args[1:])
	if err != nil {
		return err
	}
	store, err := gateway.OpenStore(cfg.DB)
	if err != nil {
		return err
	}
	defer store.Close()
	switch args[0] {
	case "add":
		k, err := store.CreateKey(*name, *tokens, *requests)
		if err != nil {
			return err
		}
		fmt.Println(k)
	case "budget":
		return store.SetBudget(*name, *tokens, *requests)
	case "disable":
		return store.DisableKey(*name)
	case "list":
		ks, err := store.Keys()
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tTOKENS/DAY\tREQUESTS/DAY\tUSED TOKENS\tUSED REQUESTS\tDISABLED")
		for _, k := range ks {
			u, _ := store.UsageToday(k.Name)
			fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%v\n", k.Name, k.DailyTokens, k.DailyRequests, u.Tokens, u.Requests, k.Disabled)
		}
		return tw.Flush()
	default:
		return fmt.Errorf("keys: unknown subcommand %q", args[0])
	}
	return nil
}

func routes(args []string) error {
	if len(args) == 0 || args[0] != "seed" {
		return errors.New("routes: want seed")
	}
	fs := flag.NewFlagSet("routes seed", flag.ExitOnError)
	bench := fs.String("bench", "", "edge-model-lab leaderboard.sqlite")
	fallbacks := fs.Int("fallbacks", 2, "fallback targets per route")
	minTimeout := fs.Duration("min-timeout", 10*time.Second, "lowest TTFT timeout (cold model loads are slow)")
	out := fs.String("out", "", "write here instead of stdout")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *bench == "" {
		return errors.New("routes seed: -bench is required")
	}
	models, err := gateway.ReadBench(*bench)
	if err != nil {
		return err
	}
	if len(models) == 0 {
		return fmt.Errorf("%s has no Ollama runs", *bench)
	}
	b, err := gateway.RoutesYAML(gateway.SeedRoutes(models, *fallbacks, *minTimeout), models, "edge-model-lab Edge Bench")
	if err != nil {
		return err
	}
	if *out == "" {
		_, err = os.Stdout.Write(b)
		return err
	}
	return os.WriteFile(*out, b, 0o644)
}
