# tensorust-exporter

Prometheus exporter for LLM API prices, LLM price changes and FAA TFR counts. Alert when a model
you depend on is repriced, chart price per 1M tokens next to your token usage to get spend in
Grafana, and track Temporary Flight Restrictions.

```sh
docker run -p 9877:9877 tensorust/tensorust-exporter
curl -s localhost:9877/metrics | grep 'model="gpt-4o"'
```

Helm:

```sh
helm repo add tensorust https://mattbusel.github.io/tensorust-exporter
helm install llm-prices tensorust/tensorust-exporter --set serviceMonitor.enabled=true
```

Images: `docker.io/tensorust/tensorust-exporter`, `ghcr.io/mattbusel/tensorust-exporter`
(linux/amd64, linux/arm64). Binaries for Linux, macOS and Windows are on the
[releases](https://github.com/Mattbusel/tensorust-exporter/releases) page.

## Metrics

| metric | labels | |
|---|---|---|
| `llm_price_usd_per_million_tokens` | `provider`, `model`, `kind`, `status` | list price; `kind` is `input`, `output`, `cache_read`, `cache_write_5m`, `cache_write_1h`, `batch_input`, `batch_output`, `<tier>_input`, `<tier>_output` (`priority`, `flex`, `fast`, ...) |
| `llm_prices_models` | `provider`, `table` | rows in the table in use (`table` = `free` or `pro`) |
| `llm_prices_table_generated_timestamp_seconds` | `table` | when the table was generated (free) or read from the providers (pro) |
| `llm_price_changes_total` | | price change events (models added, repriced, retired) recorded since tracking began |
| `llm_prices_live_refresh_timestamp_seconds` | | when the live table was last read from the providers |
| `llm_price_change_events_total` | `provider`, `kind` | change events by provider and kind (Pro) |
| `llm_price_last_change_timestamp_seconds` | `provider`, `model` | time of each model's latest price change (Pro) |
| `faa_tfr_total`, `faa_tfr_active`, `faa_tfr_without_geometry` | | current TFRs, those in effect now, those defined only in NOTAM text |
| `faa_tfr_count` | `type` | TFRs by type (SECURITY, VIP, HAZARDS, SPACE OPERATIONS, SPECIAL, ...) |
| `faa_tfr_last_build_changes` | `change` | TFRs added, removed and modified by the latest hourly rebuild |
| `tensorust_exporter_source_up`, `tensorust_exporter_load_errors_total` | `source` | load health; a failed load keeps serving the last good data |

Spend per model in PromQL, with your own token counter (for example the GenAI semantic
conventions' `gen_ai.client.token.usage`):

```promql
sum by (gen_ai_request_model) (
  rate(gen_ai_client_token_usage_sum{gen_ai_token_type="input"}[1h])
  * on (gen_ai_request_model) group_left
  label_replace(llm_price_usd_per_million_tokens{kind="input"}, "gen_ai_request_model", "$1", "model", "(.*)")
) / 1e6 * 3600
```

Alert on a repricing of a model you use (Pro):

```yaml
- alert: LLMModelRepriced
  expr: changes(llm_price_last_change_timestamp_seconds{model=~"gpt-4o|claude-sonnet-4-6"}[2h]) > 0
```

## Price tables

Without a key, prices come from the free llm-prices release table (about 650 models from the
official provider pricing pages; the exporter checks its Ed25519 release signature).

With an [llm-prices Pro](https://prices.tensorust.com/?channel=prometheus) key the exporter reads
the live table instead: refreshed hourly, about 1,600 priced rows including the hosts of
open-weight models at their own rates, plus the change log by provider and model
(`llm_price_change_events_total`, `llm_price_last_change_timestamp_seconds`). Set
`LLM_PRICES_KEY` (Helm: `pro.existingSecret` or `pro.key`).

## Settings

| flag | environment | default | |
|---|---|---|---|
| `-listen` | `LISTEN_ADDRESS` | `:9877` | address of `/metrics` and `/healthz` |
| `-sources` | `SOURCES` | `prices,changes,tfr` | sources to export |
| `-providers` | `PROVIDERS` | (all) | only export prices of these providers, comma-separated |
| `-interval` | `REFRESH_INTERVAL` | `1h` | how often every source is reloaded (1m or more) |
| | `LLM_PRICES_KEY` | | llm-prices Pro key |
| `-once` | | | load once, print the metrics and exit |

## Related

- OpenTelemetry: the `genaicost` Collector processor (`github.com/Mattbusel/llm-prices/otel/genaicostprocessor`)
  writes the cost on GenAI spans; `tensorust[otel]` (PyPI) and `@tensorust/sdk/otel` (JSR) do it in the SDK.

MIT licensed. Tensorust LLC.
