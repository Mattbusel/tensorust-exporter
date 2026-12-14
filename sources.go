package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	// FreePricesURL is the prices.json of the latest llm-prices release, signed with
	// ReleasePublicKey (prices.json.sig).
	FreePricesURL = "https://github.com/Mattbusel/llm-prices/releases/latest/download/prices.json"
	// ReleasePublicKey is the Ed25519 key that signs llm-prices release tables.
	ReleasePublicKey = "JMWqWwM3DNtY9/KgjA/DLph5IJSsEf5Mf6QB2E0q+LM="
	// ProBaseURL is llm-prices Pro: the live table, refreshed hourly, and its change log.
	ProBaseURL = "https://prices.tensorust.com"
	// ProPricingURL is where an llm-prices Pro key is issued.
	ProPricingURL = "https://prices.tensorust.com/?channel=prometheus#pricing"
	// TFRManifestURL is the hourly manifest of the faa-tfr-geojson build.
	TFRManifestURL = "https://github.com/Mattbusel/faa-tfr-geojson/releases/latest/download/manifest.json"
	// TFRChangesURL lists the TFRs added, removed and modified by the latest build.
	TFRChangesURL = "https://github.com/Mattbusel/faa-tfr-geojson/releases/latest/download/changes.json"

	maxBody   = 64 << 20
	userAgent = "tensorust-exporter (+https://github.com/Mattbusel/tensorust-exporter)"
)

// Rate is one priced column of a model, USD per 1M tokens.
type Rate struct {
	Kind  string
	Value float64
}

// Model is one row of a price table.
type Model struct {
	Provider, Model, Status string
	Rates                   []Rate
}

// PriceSnapshot is a loaded price table.
type PriceSnapshot struct {
	// Source is "free" (the llm-prices release table) or "pro" (the llm-prices Pro live table).
	Source    string
	Generated time.Time
	Models    []Model
	LoadedAt  time.Time
}

// ChangeSnapshot is what is known about the price change log.
type ChangeSnapshot struct {
	// Total is the number of price change events recorded since tracking began.
	Total float64
	// LastRefresh is when the live table was last read from the providers.
	LastRefresh time.Time
	// ByProviderKind counts events by provider and kind (added, changed, removed, ...); Pro only.
	ByProviderKind map[[2]string]float64
	// LastChange is the time of the latest event per provider/model; Pro only.
	LastChange map[[2]string]time.Time
	cursor     int64
}

// TFRSnapshot is the current list of FAA Temporary Flight Restrictions.
type TFRSnapshot struct {
	Generated           time.Time
	Total               float64
	Active              float64
	WithoutGeometry     float64
	ByType              map[string]float64
	Added, Removed, Mod float64
}

type client struct {
	http   *http.Client
	proKey string
	// base URLs, replaced in tests.
	freeURL, proURL, tfrManifestURL, tfrChangesURL string
	pubKey                                         ed25519.PublicKey
}

func newClient(proKey string, timeout time.Duration) *client {
	k, _ := base64.StdEncoding.DecodeString(ReleasePublicKey)
	return &client{
		http:           &http.Client{Timeout: timeout},
		proKey:         proKey,
		freeURL:        FreePricesURL,
		proURL:         ProBaseURL,
		tfrManifestURL: TFRManifestURL,
		tfrChangesURL:  TFRChangesURL,
		pubKey:         k,
	}
}

func (c *client) get(ctx context.Context, url string, auth bool) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	if auth {
		req.Header.Set("Authorization", "Bearer "+c.proKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if auth && (resp.StatusCode == 401 || resp.StatusCode == 402 || resp.StatusCode == 403) {
		return nil, fmt.Errorf("GET %s: %s: the llm-prices Pro key was not accepted (keys: %s)", url, resp.Status, ProPricingURL)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxBody {
		return nil, fmt.Errorf("GET %s: body larger than %d bytes", url, maxBody)
	}
	return b, nil
}

type rawRow struct {
	Provider    string                     `json:"provider"`
	Model       string                     `json:"model"`
	Status      string                     `json:"status"`
	Input       *float64                   `json:"input"`
	Output      *float64                   `json:"output"`
	CacheRead   *float64                   `json:"cache_read"`
	CacheWrite  map[string]*float64        `json:"cache_write"`
	BatchInput  *float64                   `json:"batch_input"`
	BatchOutput *float64                   `json:"batch_output"`
	OtherTiers  map[string]json.RawMessage `json:"other_tiers"`
}

type rawTier struct {
	Input  *float64 `json:"input"`
	Output *float64 `json:"output"`
}

// parseTable reads a prices.json document or a Pro /v1/prices response.
func parseTable(b []byte, source string) (*PriceSnapshot, error) {
	var doc struct {
		Generated  string   `json:"generated"`
		PricesAsOf string   `json:"prices_as_of"`
		Models     []rawRow `json:"models"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("price table: %w", err)
	}
	if len(doc.Models) == 0 {
		return nil, errors.New("price table: no models")
	}
	s := &PriceSnapshot{Source: source, LoadedAt: time.Now()}
	for _, d := range []string{doc.PricesAsOf, doc.Generated} {
		if t, err := parseTime(d); err == nil {
			s.Generated = t
			break
		}
	}
	for _, r := range doc.Models {
		if r.Provider == "" || r.Model == "" {
			return nil, errors.New("price table: row without provider or model")
		}
		m := Model{Provider: r.Provider, Model: r.Model, Status: r.Status}
		if m.Status == "" {
			m.Status = "listed"
		}
		add := func(kind string, v *float64) {
			if v != nil {
				m.Rates = append(m.Rates, Rate{kind, *v})
			}
		}
		add("input", r.Input)
		add("output", r.Output)
		add("cache_read", r.CacheRead)
		ttls := make([]string, 0, len(r.CacheWrite))
		for ttl := range r.CacheWrite {
			ttls = append(ttls, ttl)
		}
		sort.Strings(ttls)
		for _, ttl := range ttls {
			add("cache_write_"+ttl, r.CacheWrite[ttl])
		}
		add("batch_input", r.BatchInput)
		add("batch_output", r.BatchOutput)
		tiers := make([]string, 0, len(r.OtherTiers))
		for t := range r.OtherTiers {
			tiers = append(tiers, t)
		}
		sort.Strings(tiers)
		for _, name := range tiers {
			var t rawTier
			if json.Unmarshal(r.OtherTiers[name], &t) == nil {
				add(name+"_input", t.Input)
				add(name+"_output", t.Output)
			}
		}
		s.Models = append(s.Models, m)
	}
	return s, nil
}

func parseTime(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02"} {
		if t, err := time.Parse(layout, strings.TrimSpace(s)); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("not a time: %q", s)
}

// prices loads the Pro live table with a key, the signed release table without one.
func (c *client) prices(ctx context.Context) (*PriceSnapshot, error) {
	if c.proKey != "" {
		b, err := c.get(ctx, c.proURL+"/v1/prices", true)
		if err != nil {
			return nil, err
		}
		return parseTable(b, "pro")
	}
	b, err := c.get(ctx, c.freeURL, false)
	if err != nil {
		return nil, err
	}
	sig, err := c.get(ctx, c.freeURL+".sig", false)
	if err != nil {
		return nil, fmt.Errorf("signature: %w", err)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil || len(raw) != ed25519.SignatureSize || !ed25519.Verify(c.pubKey, b, raw) {
		return nil, errors.New("prices.json: signature does not verify against the llm-prices release key")
	}
	return parseTable(b, "free")
}

// changes reads the change log status (free) and, with a key, the events after the last cursor.
func (c *client) changes(ctx context.Context, prev *ChangeSnapshot) (*ChangeSnapshot, error) {
	b, err := c.get(ctx, c.proURL+"/v1/status", false)
	if err != nil {
		return nil, err
	}
	var st struct {
		ChangeCursor float64 `json:"change_cursor"`
		LastRefresh  string  `json:"last_refresh"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("status: %w", err)
	}
	s := &ChangeSnapshot{Total: st.ChangeCursor}
	s.LastRefresh, _ = parseTime(st.LastRefresh)
	if c.proKey == "" {
		return s, nil
	}
	s.ByProviderKind = map[[2]string]float64{}
	s.LastChange = map[[2]string]time.Time{}
	if prev != nil && prev.ByProviderKind != nil {
		for k, v := range prev.ByProviderKind {
			s.ByProviderKind[k] = v
		}
		for k, v := range prev.LastChange {
			s.LastChange[k] = v
		}
		s.cursor = prev.cursor
	}
	for page := 0; page < 1000; page++ {
		b, err := c.get(ctx, fmt.Sprintf("%s/v1/changes?cursor=%d&limit=1000", c.proURL, s.cursor), true)
		if err != nil {
			return nil, err
		}
		var ev struct {
			NextCursor int64 `json:"next_cursor"`
			HasMore    bool  `json:"has_more"`
			Events     []struct {
				At       string `json:"at"`
				Provider string `json:"provider"`
				Model    string `json:"model"`
				Kind     string `json:"kind"`
			} `json:"events"`
		}
		if err := json.Unmarshal(b, &ev); err != nil {
			return nil, fmt.Errorf("changes: %w", err)
		}
		for _, e := range ev.Events {
			s.ByProviderKind[[2]string{e.Provider, e.Kind}]++
			if t, err := parseTime(e.At); err == nil {
				k := [2]string{e.Provider, e.Model}
				if t.After(s.LastChange[k]) {
					s.LastChange[k] = t
				}
			}
		}
		if ev.NextCursor > s.cursor {
			s.cursor = ev.NextCursor
		}
		if !ev.HasMore || len(ev.Events) == 0 {
			break
		}
	}
	return s, nil
}

// tfrs reads the TFR manifest and the latest build's changes.
func (c *client) tfrs(ctx context.Context) (*TFRSnapshot, error) {
	b, err := c.get(ctx, c.tfrManifestURL, false)
	if err != nil {
		return nil, err
	}
	var m struct {
		Generated string             `json:"generated_utc"`
		TFRs      float64            `json:"tfrs"`
		Active    float64            `json:"active_now"`
		NoGeom    []string           `json:"tfrs_without_geometry"`
		ByType    map[string]float64 `json:"by_type"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("tfr manifest: %w", err)
	}
	s := &TFRSnapshot{Total: m.TFRs, Active: m.Active, WithoutGeometry: float64(len(m.NoGeom)), ByType: m.ByType}
	s.Generated, _ = parseTime(m.Generated)
	if b, err := c.get(ctx, c.tfrChangesURL, false); err == nil {
		var ch struct {
			Added, Removed, Modified []json.RawMessage
		}
		if json.Unmarshal(b, &ch) == nil {
			s.Added, s.Removed, s.Mod = float64(len(ch.Added)), float64(len(ch.Removed)), float64(len(ch.Modified))
		}
	}
	return s, nil
}
