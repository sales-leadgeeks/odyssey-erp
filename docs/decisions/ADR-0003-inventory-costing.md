# ADR-0003 – Inventory Costing Strategy

## Status
Accepted – Phase 3

## Context
Inventory valuation underpins procurement, fulfillment, and financial reporting. The ERP must support transactional stock movements, integrate with procurement receipts, and expose reliable running balances for reporting and AP integration. We selected Average Moving Cost (AVCO) for the initial release to prioritise simplicity while ensuring deterministic costing in multi-user scenarios.

## Decision
* Use Average Moving Cost across all warehouses. Each inbound movement recalculates `avg_cost` by weighting existing balance with incoming quantity.
* Enforce strict non-negative balances by default. Transfers and adjustments run inside repeatable-read transactions to eliminate race conditions.
* Store detailed movements in `inventory_tx`/`inventory_tx_lines` and running balances in `inventory_balances` for fast lookup. A lightweight `inventory_cards` table captures pre-aggregated ledger rows to power reports.
* Support weighted average and FIFO per product. LIFO is intentionally excluded
  because it is not the selected accounting policy for this application.

## Consequences
* Integration with procurement simply calls the inventory service with inbound payloads; no costing logic leaks into procurement.
* Average cost recalculation happens inside the transaction pipeline ensuring atomicity but requires consistent unit cost inputs for adjustments.
* Every night, and on `/inventory/check` (not in `v0.10-core`), balances, average costs and lots are compared with the
  movements. Those who may change the stock are told what does not agree. They can write a difference down as a
  movement: the stock and its value stay, and nothing is posted to the ledger.
* FIFO valuation uses inbound movement history in chronological order. Product
  configuration, lots, and serial numbers are stored alongside inventory data.
