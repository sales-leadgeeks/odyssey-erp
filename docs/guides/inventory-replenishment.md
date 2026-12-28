# Inventory traceability and replenishment

## Product setup

Each product has an inventory policy configured in **Master Data → Products**:

* **Cost method:** weighted average (`AVG`) or FIFO. LIFO is deliberately not
  offered because it is not the selected accounting policy for this application.
* **Minimum stock** and **reorder target:** determine when an item is shown in
  the reorder alert and how much is requested.
* **Preferred supplier:** required for automatic replenishment.
* **Traceability:** choose either batch/lot tracking or serial-number tracking;
  a product cannot use both modes.

A product can have further units, such as a carton of 12; stock stays in the base unit ([Units per product](units.md)).

## Receiving stock

Create a Goods Receipt (GRN) as usual. For a batch-tracked product, enter a lot
number and (when applicable) an expiry date. For a serial-tracked product,
enter one comma-separated serial number per received unit. Posting validates
these requirements and writes the lot/serial record together with the inbound
inventory movement.

A serial number belongs to a product: two products may use the same one. A piece
that is in stock cannot be received again; one that left can come back, to the
company that had it. A failed posting leaves the GRN unposted; correct the
receipt data and retry it.

## Lots

Every movement of a product that has lots takes from them or adds to them:

- **Goods that leave** are taken from the lot that somebody named: on a stock
  adjustment, a stock transfer, an issue to production, or by returning a
  receipt line to its supplier. If nobody named one, the system assumes stock
  without a lot first, then the unexpired lot that expires first, then expired
  lots, and lots on quality hold last. Such lines are marked as assumed, and the
  lots as estimated.
- **Deliveries and sales at the till** do not ask for lots. The page of a draft delivery proposes
  which ones to take, in the order in which they expire. Afterwards the page of the delivery or the
  ticket shows what was assumed, warns about lots that were past their expiry date, and leads to a
  page where the warehouse says what really left (`/inventory/lots/movements/{id}`, with
  `inventory.edit`). It corrects the lots of that movement, not its quantity or cost. Every
  movement that took goods can be opened from the page of lots, except transfers and material of
  production. Once goods have come back to their lots, count the lots instead. A lot that was counted
  since the movement keeps what was counted.
- **Expired lots.** On the form of a company (`/masterdata/companies`) somebody chooses whether deliveries
  and the till warn when only goods of expired lots are left, or refuse to sell them. The same form
  says how many days before their expiry date lots are announced to everybody with `inventory.edit`:
  once for each lot, or again if its date changes. The worker does it every morning (`inventory:watch`).
- **A quality hold on a lot** means that lot in every warehouse of the company, unless it names one.
- **Goods that come back** return to the lots that they left from, at the cost
  at which they left.
- **Transfers** take the lots along, with their expiry dates. Those of a
  [transfer order](distribution.md#transfer-orders) are in no warehouse until they arrive.
- **Lots never stop a movement** and never change its cost. Whoever holds the goods is right,
  and the books may be wrong. A form that names a lot is refused if the lot holds less.

`/inventory/lots` (inventory dashboard → Lots and serial numbers; not in
`v0.10-core`) shows lots by expiry date, stock that is in no lot, and for each
product where a lot came from and went, in all warehouses. Count an estimated
lot and enter what is there; that corrects the lot and its expiry date, not the
stock. All lots together cannot hold more than the stock. To write off expired
goods, name their lot on a stock adjustment.

## Serial numbers

The system does not guess which piece left. The page of the delivery or the ticket says how many
serial numbers are still missing, and leads to a field to scan them into. The page of lots shows where there are
more serial numbers than pieces. Choose the pieces and say what happened: they
left with a movement (never more than it took), were used, broken or lost, with
a note, or are in a warehouse.

## Replenishment workflow

The Inventory dashboard lists balances below the minimum stock. Select
**Create reorder requests** to create draft Purchase Requests grouped by the
configured preferred supplier. Quantity is `reorder target − current stock`
(or `minimum stock − current stock` if no higher target is configured).

The action never issues a Purchase Order directly. Draft PRs continue through
the normal review and approval flow before a PO is created, preserving the
procurement control point.

## Reporting dimensions

Departments and cost centers are optional dimensions on new journal lines.
Existing entries remain valid. Profit and Loss and Budget vs Actual accept both
filters and can be downloaded as native Excel workbooks. Report builder and
dashboard widgets remain follow-up work.

## Scheduled report email

`report_schedules` stores active schedules for P&L and Budget vs Actual. A
worker scan runs hourly and queues an email when a daily, weekly, or monthly
schedule is due. The message contains the selected reporting period and a link
that preserves the configured department/cost-center filter. Email delivery is
retried by Asynq up to three times.

Create schedule rows through the database administration workflow; each schedule
requires at least one recipient and a frequency of `DAILY`, `WEEKLY`, or
`MONTHLY`. Operators can manage schedules at `/accounting/report-schedules`.
Changes are recorded in the audit log. Departments and cost centers can be
created at `/accounting/dimensions` for the currently active company.

The Jobs dashboard surfaces the number of failed/archived tasks. Treat a value
above zero as an operational alert: inspect the worker log, resolve SMTP or
report-data errors, then retry or requeue the affected task.

## Deployment

Apply migrations before enabling these workflows:

```bash
make migrate-up
```

Run the focused verification suite:

```bash
ODYSSEY_TEST_MODE=1 GOTENBERG_URL=http://127.0.0.1:0 \
  go test ./internal/inventory ./internal/procurement ./internal/accounting/journals ./internal/accounting/reports
```
