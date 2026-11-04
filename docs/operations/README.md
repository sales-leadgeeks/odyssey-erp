# Operations Runbooks

On-call runbooks that alert annotations link to. Keep heading names stable:
alert rules in `deploy/prometheus/alerts/` reference them by anchor.

- [Finance service runbook](runbook-ops-finance.md) – `HighErrorRate`, `HighLatency`, `AnomalySpike`
- [Marketplace import (parked)](marketplace-import-parked.md) – held `ecommerce.order.created` events, inspection query, re-enable steps
- [Order-to-cash audit data checks](o2c-audit-data-checks.md) – read-only finder queries for rows the O2C audit fixes would now refuse (over-applied credit notes)
