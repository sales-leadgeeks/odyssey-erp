# Accounting Period Policy

Status: Finalised

This policy defines lifecycle management, permissions, and audit requirements for accounting periods in Odyssey ERP.

## Period Lifecycle
1. **Draft (implicit)** – Period record created via UI/API but not yet opened. Validated for non-overlap and chronological order.
2. **OPEN** – Default operational state. Journal postings and reversals allowed. System ensures journal dates fall within `start_date` and `end_date`.
3. **SOFT_CLOSED** – Month-end review completed. Adjustments are discouraged but still allowed while finance executes the close checklist. Reversal automatically posts into the earliest subsequent OPEN period.
4. **HARD_CLOSED** – Financial statements published. Only users with `finance.override.lock` may reopen/override. Locking captures time, actor, and justification in audit log and the posting guard blocks new journals.

Transitions:
* Draft → OPEN (requires `finance.period.close`). System stores opener ID/timestamp.
* OPEN → SOFT_CLOSED (requires `finance.period.close`). Validation ensures all source modules have completed (procurement receipts approved, AP invoices posted, inventory adjustments reconciled). Integrity job must pass with zero imbalances before closing.
* SOFT_CLOSED → OPEN (reopen) allowed with justification; requires `finance.period.close` and records audit entry with before/after status.
* SOFT_CLOSED → HARD_CLOSED (requires `finance.period.close`). Optional manual approval step may be toggled via configuration.
* HARD_CLOSED → SOFT_CLOSED (override) is planned, not implemented: a hard close is final. It is meant to need `finance.override.lock` and a second factor.
* A close run whose period is still OPEN can be cancelled with a reason; another can then be started.

* Reopening resets the close checklist; the sign-off has to be given again. A period has one close run at a time.
* A period that belongs to no company (`accounting_periods.company_id IS NULL`, as migration 000008 created them for older ledgers) cannot be closed while the installation has more than one company, because that would lock the ledger for all of them. There is no screen for this yet; a database administrator assigns the period once the companies agree who closes it. Close runs of the other companies are cancelled with it, whatever their state, so that the new owner can start one:

  ```sql
  SELECT id, name, start_date, end_date FROM accounting_periods WHERE company_id IS NULL ORDER BY start_date;
  BEGIN;
  UPDATE period_close_runs SET status = 'CANCELLED', updated_at = NOW() WHERE period_id = <period> AND company_id <> <company> AND status <> 'CANCELLED';
  UPDATE accounting_periods SET company_id = <company>, updated_at = NOW() WHERE id = <period> AND company_id IS NULL;
  COMMIT;
  ```

## Validation Rules
* Period date ranges may not overlap and must progress sequentially (previous period end + 1 day == next period start).
* Journal posting service validates period status atomically within transaction; race conditions mitigated via `SELECT ... FOR UPDATE` on period row.
* GL postings referencing historical periods must pass override permission checks.
* Source modules respect `periods.current_open` pointer to default period when not explicitly provided.

## Audit Trail
* All state transitions create entries in `audit_logs` with `entity = 'period'` and JSON metadata `{ "from": "OPEN", "to": "SOFT_CLOSED", "period_id": <id>, "reason": "<text>" }`.
* UI requires operator to enter free-text reason for closing, reopening, or locking.
* Reports include last lock timestamp and actor for transparency.

## Operational Procedures
* Nightly Asynq job `jobs/gl_integrity.go` validates that per-period debits equal credits, no orphaned source links exist, and all postings fall inside active periods.
* Prior to closing, finance runs `make reports-demo` to generate TB/P&L/BS snapshots and reviews anomalies.
* After locking, any discovered errors require override process: request approval, unlock, post adjustments in corrective period, relock.

## Future Enhancements
* Implement the company-scoped fiscal calendar/version and legacy-period migration in
  the
  [`Reporting and Administration Depth Execution Plan`](../guides/reporting-administration-depth-plan.md),
  including month-based, 4-4-5, 4-5-4, 5-4-4, 52/53-week, and custom periods.
* Introduce segregation-of-duties automation: separate permissions for preparer vs approver.
* Add webhook notifications on period status changes to alert BI systems.

## Year end

No closing journal is posted. Every company sets the month in which its fiscal year starts
on its master-data page (January unless changed), and the reports carry the result over:

* The balance sheet shows the earnings of this year and of earlier years as lines of the
  equity. A correction in an earlier year is in them at once.
* In the trial balance, revenue and expenses start at zero with the fiscal year; what they
  came to before is a line of its own. The opening balance is everything before the first
  day of the report, which has to be in the fiscal year of its last day.
* To close a year, hard-close its periods.

An accountant may still move the result to an account of the equity by journal, for
example when the owners decide about it. Date it on the last day of the year: the line for
earlier years then falls by that amount, and the profit and loss report of that month
shows the journal as well. The cash flow statement leaves it
out, for it moves no cash; post tax that is still owed in a journal of its own.
