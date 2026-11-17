# Fixed Assets operations

## Prerequisites

Create the required chart-of-account entries, then open **Accounting → Fixed
Assets → Categories**. Every category requires:

* Asset account
* Accumulated depreciation account
* Depreciation expense account
* Useful life in months and residual rate

For disposal with proceeds or a gain/loss, also select the cash-proceeds,
disposal-gain, and disposal-loss accounts. Do not register an asset until its
category is configured.

## Registering an asset

Open **Accounting → Fixed Assets → New asset**, select a category, and enter
the asset number, name, in-service date, acquisition cost, and useful life.
The register records the asset as `ACTIVE`; acquisition capitalization remains
an accounting entry handled through the journal workflow.

## Monthly depreciation

The worker runs at **02:10 UTC on the first day of every month**. For each
eligible active asset it posts straight-line depreciation:

* Debit: depreciation expense
* Credit: accumulated depreciation

The process uses a deterministic source reference per asset and month, so it
does not intentionally post duplicate depreciation. The matching accounting
period must be `OPEN`; a locked or missing period prevents posting.

To investigate a failed run, inspect the Jobs dashboard and worker log, correct
the account/period configuration, then requeue the worker task.

## Disposal

From the asset register enter the disposal date and proceeds. The system posts
derecognition of the asset and accumulated depreciation, records proceeds, and
posts the resulting gain or loss to the configured category account. Disposal
requires an open accounting period and the relevant proceeds/gain/loss accounts
when the calculation produces those amounts.

Disposal requires the `finance.gl.edit` permission and runs in one transaction:
the journal, the disposal record, the status change and the outbox event are
committed together or not at all. Proceeds are entered with at most two decimals;
enter `0` for a scrapped asset. Rejected cases:

* Asset not found in the active company: 404.
* Asset already disposed, or a disposal journal already exists for it (needs
  manual review): 409.
* Disposal date before the in-service date or before the last depreciation run,
  no open period for the date, a hard-closed period, or a missing cash, gain or
  loss account for the amounts produced: 400 with a specific message.

Disposal uses accumulated depreciation as recorded; it does not catch up
depreciation to the disposal date.

## Manual journals and reporting dimensions

Use **Accounting → Journals → New journal entry** to post a balanced manual
journal. Each line can carry an optional Department and Cost Center, allowing
Profit and Loss and Budget vs Actual reports to be filtered by those dimensions.

### Voiding and reversing a manual journal

Open a journal from **Accounting → Journals** to see its lines. A POSTED journal
whose source is `MANUAL` shows two actions, **Void** and **Reverse**. Both need
the `finance.gl.edit` permission and an active company, and both write an
audit row (`journal.void`, `journal.reverse`) in the same database commit as the
change. Void requires a reason, which is stored in the audit meta.

- **Void** marks the entry `VOID`. It is refused when the entry's period is
  closed or locked, or when the entry has already been reversed.
- **Reverse** posts a second entry with every debit and credit swapped, linked to
  the original, which stays POSTED. An entry can be reversed once. The reversal
  is dated like the original when its period is open; when the period is closed,
  it is posted on the first day of the next open period instead. If that period
  is hard closed, or has no close-management record, the reversal is rejected
  and nothing is written.
- Only `MANUAL` journals can be voided or reversed. Journals created by other
  modules (AR, AP, inventory, payroll, fixed assets) stay consistent with their
  documents and are corrected there.
- A reversal entry (`MANUAL:REVERSAL`) can never be voided or reversed. A mistaken
  reversal is corrected by posting a new manual journal.
- Void and reverse of the same entry are mutually exclusive. If two people act at
  the same time, one succeeds and the other is told the entry changed
  concurrently; reload the journal and check its status before retrying.

Trial Balance, Balance Sheet, Cash Flow and Profit & Loss read live POSTED
journal lines, so a void or reversal shows there immediately. Only reports built
on the `gl_balances` materialized view wait for its next refresh.

Reversing an entry whose period is LOCKED is refused; void and reverse never
override a locked period. The reversal memo is stored on the reversal entry, not
in the audit log: the `journal.void` audit meta carries the reason, while
`journal.reverse` audit meta records the reversal entry id, not the memo. The company check
applies only to lines and accounts tagged with a company. Manual journals
created from the UI carry no company dimension, so `finance.gl.edit` is the
real boundary.

## Report schedules

Report schedules can select current or previous month, Department, Cost Center,
frequency, and recipients. The worker records queued deliveries in
`report_schedule_deliveries`. Use **Retry** to reset a schedule for the next
hourly scan; schedule changes and retry actions are recorded in the audit log.
