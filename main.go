// Command tensorust-exporter serves LLM API prices, LLM price change counts and FAA TFR counts
// as Prometheus metrics.
//
// Without a key it reads the free, signed llm-prices release table. With an llm-prices Pro key
// (LLM_PRICES_KEY) it reads the live table, refreshed hourly, and the price change log by
// provider and model: https://prices.tensorust.com/?channel=prometheus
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
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var version = "dev"

func env(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func split(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func main() {
	listen := flag.String("listen", env("LISTEN_ADDRESS", ":9877"), "address to serve /metrics on")
	sources := flag.String("sources", env("SOURCES", "prices,changes,tfr"), "comma-separated sources: prices, changes, tfr")
	providers := flag.String("providers", env("PROVIDERS", ""), "comma-separated providers to export prices for (default: all)")
	interval := flag.Duration("interval", 0, "refresh interval (default 1h, or the REFRESH_INTERVAL environment variable)")
	timeout := flag.Duration("timeout", 30*time.Second, "timeout of each fetch")
	once := flag.Bool("once", false, "load every source, print the metrics and exit")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	every := *interval
	if every == 0 {
		d, err := time.ParseDuration(env("REFRESH_INTERVAL", "1h"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "REFRESH_INTERVAL:", err)
			os.Exit(2)
		}
		every = d
	}
	if every < time.Minute {
		fmt.Fprintln(os.Stderr, "refresh interval: the shortest is 1m")
		os.Exit(2)
	}
	src := split(*sources)
	for _, s := range src {
		if s != "prices" && s != "changes" && s != "tfr" {
			fmt.Fprintf(os.Stderr, "unknown source %q (want prices, changes, tfr)\n", s)
			os.Exit(2)
		}
	}
	key := env("LLM_PRICES_KEY", env("TENSORUST_PRICES_API_KEY", ""))
	e := newExporter(newClient(key, *timeout), src, split(*providers))
	reg := prometheus.NewRegistry()
	reg.MustRegister(e)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	table := "free llm-prices release table"
	if key != "" {
		table = "llm-prices Pro live table"
	}
	slog.Info("tensorust-exporter", "version", version, "prices", table, "sources", src)

	if *once {
		e.refresh(ctx)
		mfs, err := reg.Gather()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := writeText(os.Stdout, mfs); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	go func() {
		e.refresh(ctx)
		e.run(ctx, every)
	}()
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<html><body><h1>tensorust-exporter %s</h1><p><a href="/metrics">/metrics</a></p><p>Prices: %s. Live table and change log by model: <a href="%s">llm-prices Pro</a>.</p></body></html>`, version, table, ProPricingURL)
	})
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	slog.Info("serving", "address", *listen)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("serve", "err", err)
		os.Exit(1)
	}
}
