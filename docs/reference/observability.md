# Observability Overview

This document captures the core observability assets for the finance and platform surfaces. It summarizes the dashboards, alert rules, and labeling conventions in the deployment playbook.

## Dashboards

### Finance Observability

* **UID:** `finance-dashboard`
* **Location:** `deploy/grafana/dashboards/finance.json`
* **Key panels:** HTTP request rate, error rate percentage, finance latency p95 (ms), cache hit ratio, analytics job success/failure ratio, anomaly trend by severity.
* **Variables:**
  * `route` – Regex filter for finance endpoints (defaults to `/finance/.+`).
  * `company` – Multi-tenant selector for finance organizations.
  * `branch` – Narrow down to branches within a company.
  * `severity` – Severity filter for anomaly counts (defaults to `HIGH|MEDIUM|LOW`).

### Platform Health

* **UID:** `platform-dashboard`
* **Location:** `deploy/grafana/dashboards/platform.json`
* **Key panels:** CPU utilization, memory allocation, GC duration, goroutines, database pool usage, and Redis command throughput.

Both dashboards refresh every 30 seconds and assume a Prometheus datasource identified as `PROM_DS` in Grafana provisioning.

## Prometheus Alerts

The finance alert suite lives in `deploy/prometheus/alerts/finance.yml`. All rules apply consistent label keys (`route`, `code`, `job`, `severity`). Incident response procedures must be maintained with the deployment environment rather than inferred from historical phase runbooks.

| Alert | Expr summary | For | Severity |
| --- | --- | --- | --- |
| `HighErrorRate` | Finance 5xx ratio > 2% over 5m | 5m | `critical` |
| `HighLatency` | Finance p95 latency > 800ms | 10m | `warning` |
| `AnomalySpike` | High severity anomalies > 3 / hour | 15m | `warning` |

## Labeling Conventions

* `route` – HTTP route template (e.g., `/analytics`).
* `code` – HTTP status code family (`2xx`, `5xx`, etc.).
* `job` – Background job identifier (e.g., `analytics.insights_warmup`).
* `severity` – Alerting severity (`critical`, `warning`).

These keys are referenced in dashboards, alert routing, and forthcoming runbook steps to keep finance operations consistent.
