package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

const freeTable = `{"generated":"2026-12-14","models":[
 {"provider":"openai","model":"gpt-4o","status":"listed","input":2.5,"output":10,"cache_read":1.25,"cache_write":{},"batch_input":1.25,"batch_output":5,"other_tiers":{"priority":{"input":4.25,"output":17}}},
 {"provider":"anthropic","model":"claude-sonnet-4-6","input":3,"output":15,"cache_read":0.3,"cache_write":{"5m":3.75,"1h":6}}]}`

const proTable = `{"prices_as_of":"2026-12-14T17:00:00.000Z","models":[
 {"provider":"openai","model":"gpt-4o","input":2.5,"output":10},
 {"provider":"deepinfra","model":"x/y","input":0.1,"output":0.2}]}`

type fixture struct {
	srv  *httptest.Server
	priv ed25519.PrivateKey
	pub  ed25519.PublicKey
	sig  string
	auth []string
}

func newFixture(t *testing.T) *fixture {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{priv: priv, pub: pub}
	f.sig = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(freeTable)))
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.auth = append(f.auth, r.URL.Path+" "+r.Header.Get("Authorization"))
		pro := r.Header.Get("Authorization") == "Bearer lpp_live_test"
		switch r.URL.Path {
		case "/free/prices.json":
			fmt.Fprint(w, freeTable)
		case "/free/prices.json.sig":
			fmt.Fprint(w, f.sig)
		case "/pro/v1/status":
			fmt.Fprint(w, `{"change_cursor":2120,"last_refresh":"2026-12-14T17:47:19.153Z"}`)
		case "/pro/v1/prices":
			if !pro {
				w.WriteHeader(401)
				return
			}
			fmt.Fprint(w, proTable)
		case "/pro/v1/changes":
			if !pro {
				w.WriteHeader(401)
				return
			}
			if r.URL.Query().Get("cursor") == "0" {
				fmt.Fprint(w, `{"next_cursor":2,"has_more":true,"events":[{"seq":1,"at":"2026-11-15T04:22:46Z","provider":"openai","model":"gpt-4o","kind":"added"},{"seq":2,"at":"2026-12-01T00:00:00Z","provider":"openai","model":"gpt-4o","kind":"changed"}]}`)
			} else {
				fmt.Fprint(w, `{"next_cursor":2,"has_more":false,"events":[]}`)
			}
		case "/tfr/manifest.json":
			fmt.Fprint(w, `{"generated_utc":"2026-12-14T17:45:50Z","tfrs":58,"active_now":42,"tfrs_without_geometry":["0/0367"],"by_type":{"SECURITY":42,"VIP":8}}`)
		case "/tfr/changes.json":
			fmt.Fprint(w, `{"added":[{"notam_id":"6/1"}],"removed":[],"modified":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fixture) client(key string) *client {
	c := newClient(key, 5*time.Second)
	c.freeURL = f.srv.URL + "/free/prices.json"
	c.proURL = f.srv.URL + "/pro"
	c.tfrManifestURL = f.srv.URL + "/tfr/manifest.json"
	c.tfrChangesURL = f.srv.URL + "/tfr/changes.json"
	c.pubKey = f.pub
	return c
}

func scrape(t *testing.T, e *exporter) string {
	reg := prometheus.NewRegistry()
	reg.MustRegister(e)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := writeText(&b, mfs); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestFreeTableAndTFRs(t *testing.T) {
	f := newFixture(t)
	e := newExporter(f.client(""), []string{"prices", "changes", "tfr"}, nil)
	e.refresh(context.Background())
	out := scrape(t, e)
	for _, want := range []string{
		`llm_price_usd_per_million_tokens{kind="input",model="gpt-4o",provider="openai",status="listed"} 2.5`,
		`llm_price_usd_per_million_tokens{kind="priority_output",model="gpt-4o",provider="openai",status="listed"} 17`,
		`llm_price_usd_per_million_tokens{kind="cache_write_1h",model="claude-sonnet-4-6",provider="anthropic",status="listed"} 6`,
		`llm_prices_models{provider="openai",table="free"} 1`,
		`llm_price_changes_total 2120`,
		`faa_tfr_count{type="SECURITY"} 42`,
		`faa_tfr_total 58`,
		`faa_tfr_active 42`,
		`faa_tfr_without_geometry 1`,
		`faa_tfr_last_build_changes{change="added"} 1`,
		`tensorust_exporter_source_up{source="prices"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(out, "llm_price_change_events_total") {
		t.Error("per-provider change counts need a Pro key")
	}
	for _, a := range f.auth {
		if strings.Contains(a, "Bearer") {
			t.Errorf("no key configured, but a request carried one: %s", a)
		}
	}
}

func TestBadSignatureKeepsLastGoodTable(t *testing.T) {
	f := newFixture(t)
	e := newExporter(f.client(""), []string{"prices"}, nil)
	e.refresh(context.Background())
	f.sig = base64.StdEncoding.EncodeToString(make([]byte, 64))
	e.refresh(context.Background())
	out := scrape(t, e)
	if !strings.Contains(out, `kind="input",model="gpt-4o"`) {
		t.Error("the last good table should still be served")
	}
	if !strings.Contains(out, `tensorust_exporter_source_up{source="prices"} 0`) || !strings.Contains(out, `tensorust_exporter_load_errors_total{source="prices"} 1`) {
		t.Error("a failed load should be visible")
	}
}

func TestProKey(t *testing.T) {
	f := newFixture(t)
	e := newExporter(f.client("lpp_live_test"), []string{"prices", "changes"}, []string{"openai"})
	e.refresh(context.Background())
	e.refresh(context.Background()) // the change log continues from its cursor
	out := scrape(t, e)
	for _, want := range []string{
		`llm_prices_models{provider="openai",table="pro"} 1`,
		`llm_price_change_events_total{kind="added",provider="openai"} 1`,
		`llm_price_change_events_total{kind="changed",provider="openai"} 1`,
		`llm_price_last_change_timestamp_seconds{model="gpt-4o",provider="openai"} 1.7960832e+09`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s\n", want)
		}
	}
	if strings.Contains(out, "deepinfra") {
		t.Error("the providers filter should drop other providers")
	}
	if n := testutil.CollectAndCount(e, "llm_price_usd_per_million_tokens"); n != 2 {
		t.Errorf("price series = %d, want 2", n)
	}
}

func TestRejectedProKey(t *testing.T) {
	f := newFixture(t)
	_, err := f.client("wrong").prices(context.Background())
	if err == nil || !strings.Contains(err.Error(), "prices.tensorust.com") {
		t.Fatalf("err = %v", err)
	}
}

// TestLive loads every real source (TENSORUST_LIVE=1; LLM_PRICES_KEY adds the Pro feed).
func TestLive(t *testing.T) {
	if os.Getenv("TENSORUST_LIVE") == "" {
		t.Skip("TENSORUST_LIVE not set")
	}
	e := newExporter(newClient(os.Getenv("LLM_PRICES_KEY"), 60*time.Second), []string{"prices", "changes", "tfr"}, nil)
	e.refresh(context.Background())
	out := scrape(t, e)
	for _, s := range []string{"prices", "changes", "tfr"} {
		if !strings.Contains(out, fmt.Sprintf(`tensorust_exporter_source_up{source=%q} 1`, s)) {
			t.Errorf("source %s did not load", s)
		}
	}
}
