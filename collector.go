package main

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	descPrice = prometheus.NewDesc("llm_price_usd_per_million_tokens",
		"LLM API list price in USD per 1M tokens, by provider, model and kind (input, output, cache_read, cache_write_5m, batch_input, <tier>_input, ...).",
		[]string{"provider", "model", "kind", "status"}, nil)
	descModels = prometheus.NewDesc("llm_prices_models",
		"Rows in the price table in use, by provider.", []string{"provider", "table"}, nil)
	descGenerated = prometheus.NewDesc("llm_prices_table_generated_timestamp_seconds",
		"When the price table in use was generated (free) or read from the providers (pro).", []string{"table"}, nil)
	descLoaded = prometheus.NewDesc("llm_prices_table_loaded_timestamp_seconds",
		"When the exporter last loaded the price table.", []string{"table"}, nil)
	descChanges = prometheus.NewDesc("llm_price_changes_total",
		"Price change events recorded by llm-prices Pro since tracking began (models added, repriced, retired).", nil, nil)
	descLastRefresh = prometheus.NewDesc("llm_prices_live_refresh_timestamp_seconds",
		"When the llm-prices Pro live table was last read from the providers.", nil, nil)
	descChangesBy = prometheus.NewDesc("llm_price_change_events_total",
		"Price change events by provider and kind (llm-prices Pro key required).", []string{"provider", "kind"}, nil)
	descLastChange = prometheus.NewDesc("llm_price_last_change_timestamp_seconds",
		"Time of the latest price change event of a model (llm-prices Pro key required).", []string{"provider", "model"}, nil)
	descTFR = prometheus.NewDesc("faa_tfr_count",
		"Current FAA Temporary Flight Restrictions by type.", []string{"type"}, nil)
	descTFRTotal     = prometheus.NewDesc("faa_tfr_total", "Current FAA Temporary Flight Restrictions.", nil, nil)
	descTFRActive    = prometheus.NewDesc("faa_tfr_active", "TFRs in effect now.", nil, nil)
	descTFRNoGeom    = prometheus.NewDesc("faa_tfr_without_geometry", "TFRs defined only in NOTAM text (no drawable area).", nil, nil)
	descTFRGenerated = prometheus.NewDesc("faa_tfr_feed_generated_timestamp_seconds", "When the TFR list was last rebuilt.", nil, nil)
	descTFRChanges   = prometheus.NewDesc("faa_tfr_last_build_changes",
		"TFRs added, removed and modified by the latest rebuild.", []string{"change"}, nil)
	descUp = prometheus.NewDesc("tensorust_exporter_source_up",
		"1 when the last load of a source succeeded.", []string{"source"}, nil)
	descErrors = prometheus.NewDesc("tensorust_exporter_load_errors_total",
		"Failed loads by source; the last good data keeps being served.", []string{"source"}, nil)
)

// exporter keeps the latest snapshot of each source and serves it on scrape.
type exporter struct {
	c         *client
	providers map[string]bool
	sources   map[string]bool

	prices  atomic.Pointer[PriceSnapshot]
	changes atomic.Pointer[ChangeSnapshot]
	tfr     atomic.Pointer[TFRSnapshot]

	mu     sync.Mutex
	up     map[string]bool
	errors map[string]float64
}

func newExporter(c *client, sources []string, providers []string) *exporter {
	e := &exporter{c: c, sources: map[string]bool{}, up: map[string]bool{}, errors: map[string]float64{}}
	for _, s := range sources {
		e.sources[s] = true
	}
	if len(providers) > 0 {
		e.providers = map[string]bool{}
		for _, p := range providers {
			e.providers[p] = true
		}
	}
	return e
}

func (e *exporter) record(source string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.up[source] = err == nil
	if err != nil {
		e.errors[source]++
		slog.Warn("load failed; serving the last good data", "source", source, "err", err)
	}
}

// refresh loads every enabled source once.
func (e *exporter) refresh(ctx context.Context) {
	if e.sources["prices"] {
		s, err := e.c.prices(ctx)
		if err == nil {
			e.prices.Store(s)
		}
		e.record("prices", err)
	}
	if e.sources["changes"] {
		s, err := e.c.changes(ctx, e.changes.Load())
		if err == nil {
			e.changes.Store(s)
		}
		e.record("changes", err)
	}
	if e.sources["tfr"] {
		s, err := e.c.tfrs(ctx)
		if err == nil {
			e.tfr.Store(s)
		}
		e.record("tfr", err)
	}
}

// run refreshes every interval until ctx ends.
func (e *exporter) run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.refresh(ctx)
		}
	}
}

func (e *exporter) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descPrice, descModels, descGenerated, descLoaded, descChanges, descLastRefresh,
		descChangesBy, descLastChange, descTFR, descTFRTotal, descTFRActive, descTFRNoGeom, descTFRGenerated, descTFRChanges, descUp, descErrors} {
		ch <- d
	}
}

func unix(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

func (e *exporter) Collect(ch chan<- prometheus.Metric) {
	if p := e.prices.Load(); p != nil {
		perProvider := map[string]float64{}
		for _, m := range p.Models {
			if e.providers != nil && !e.providers[m.Provider] {
				continue
			}
			perProvider[m.Provider]++
			for _, r := range m.Rates {
				ch <- prometheus.MustNewConstMetric(descPrice, prometheus.GaugeValue, r.Value, m.Provider, m.Model, r.Kind, m.Status)
			}
		}
		for prov, n := range perProvider {
			ch <- prometheus.MustNewConstMetric(descModels, prometheus.GaugeValue, n, prov, p.Source)
		}
		if !p.Generated.IsZero() {
			ch <- prometheus.MustNewConstMetric(descGenerated, prometheus.GaugeValue, unix(p.Generated), p.Source)
		}
		ch <- prometheus.MustNewConstMetric(descLoaded, prometheus.GaugeValue, unix(p.LoadedAt), p.Source)
	}
	if c := e.changes.Load(); c != nil {
		ch <- prometheus.MustNewConstMetric(descChanges, prometheus.CounterValue, c.Total)
		if !c.LastRefresh.IsZero() {
			ch <- prometheus.MustNewConstMetric(descLastRefresh, prometheus.GaugeValue, unix(c.LastRefresh))
		}
		for k, v := range c.ByProviderKind {
			if e.providers == nil || e.providers[k[0]] {
				ch <- prometheus.MustNewConstMetric(descChangesBy, prometheus.CounterValue, v, k[0], k[1])
			}
		}
		for k, t := range c.LastChange {
			if e.providers == nil || e.providers[k[0]] {
				ch <- prometheus.MustNewConstMetric(descLastChange, prometheus.GaugeValue, unix(t), k[0], k[1])
			}
		}
	}
	if t := e.tfr.Load(); t != nil {
		for typ, n := range t.ByType {
			ch <- prometheus.MustNewConstMetric(descTFR, prometheus.GaugeValue, n, typ)
		}
		ch <- prometheus.MustNewConstMetric(descTFRTotal, prometheus.GaugeValue, t.Total)
		ch <- prometheus.MustNewConstMetric(descTFRActive, prometheus.GaugeValue, t.Active)
		ch <- prometheus.MustNewConstMetric(descTFRNoGeom, prometheus.GaugeValue, t.WithoutGeometry)
		if !t.Generated.IsZero() {
			ch <- prometheus.MustNewConstMetric(descTFRGenerated, prometheus.GaugeValue, unix(t.Generated))
		}
		ch <- prometheus.MustNewConstMetric(descTFRChanges, prometheus.GaugeValue, t.Added, "added")
		ch <- prometheus.MustNewConstMetric(descTFRChanges, prometheus.GaugeValue, t.Removed, "removed")
		ch <- prometheus.MustNewConstMetric(descTFRChanges, prometheus.GaugeValue, t.Mod, "modified")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for s := range e.sources {
		v := 0.0
		if e.up[s] {
			v = 1
		}
		ch <- prometheus.MustNewConstMetric(descUp, prometheus.GaugeValue, v, s)
		ch <- prometheus.MustNewConstMetric(descErrors, prometheus.CounterValue, e.errors[s], s)
	}
}
