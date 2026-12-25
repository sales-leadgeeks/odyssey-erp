# Accounting Period Policy

How months are kept, closed and reopened. The code is in `internal/close`; the pages are
`/accounting/periods` and `/close-runs/{id}`, for `finance.period.close`.

## One calendar, closed by each company

A month of the ledger (`periods`) exists once for all companies, because consolidation and
eliminations compare the same month of several of them. Whether it is open is a matter of each
company (`accounting_periods`, one row for a company and a month):

* A company adds a month on `/accounting/periods`. If another one keeps it already, both use the same
  month of the ledger. Dates that overlap a month with other dates are refused; a company whose months
  differ from those of others already goes on with its own. Every company posts into the months that it
  keeps, and a month that it has closed does not open again under the dates of another. New calendars of
  their own come with Phase 4.
* An open month that nothing refers to can be deleted, for example after a slip in its dates. A period has
  366 days at most.
* Closing a month locks it for that company alone. A company that keeps no row for a month can post to
  it as long as the ledger has it.
* An entry between companies needs the month to be open for each company on its lines.

## States

1. **OPEN** - postings are allowed on the days of the month.
2. **SOFT_CLOSED** - the month is being reviewed. Automatic postings are refused; a manual journal can
   still be entered for a correction.
3. **HARD_CLOSED** - final. Nothing is posted any more.

| From | To | What it takes |
|---|---|---|
| OPEN | SOFT_CLOSED | a close run |
| SOFT_CLOSED | OPEN | a reason; the checklist starts over and has to be signed off again |
| OPEN or SOFT_CLOSED | HARD_CLOSED | every item of the checklist done or skipped, and no entry of the month that needs attention (below) |

* A month has one close run of a company at a time. While the month is open it can be cancelled with a
  reason, and another can be started.
* Reopening a hard-closed month is not possible. Correct it with an entry in an open month. Whether
  there should be a way back, with a permission of its own and a second person, is for the owner to
  decide.
* A posting and a close at the same moment take turns: the close waits for the posting, or the posting
  finds the month closed.

## Entries that need attention

Every night at 02:30 Jakarta time the worker looks at all posted entries (`accounting:integrity`,
`internal/accounting/integrity`) for what the ledger itself would refuse: debits and credits that
differ, entries without lines, lines of another company, dates outside the month, and entries posted
after the hard close. Those who may close the periods of the company are told, once a day until it is
dealt with. The same check runs before a hard close and stops it, with the numbers of the entries.

Such an entry can often not be voided or reversed, because the ledger refuses the correction for the same
reason. "Check entries" of a month on `/accounting/periods` lists what was found; whoever closes chooses what
to accept and gives a reason, which goes into the audit log. That works in a closed month as well. An
accepted entry is not reported again, and no longer stops the close, unless its difference changes. An
entry between companies is accepted by each of them for itself.

## Audit trail

Creating, deleting, soft-closing, reopening and hard-closing a month, starting and cancelling a run, and
accepting entries are in the audit log with the state before and after, the person and the reason.

## Future Enhancements
* Implement the company-scoped fiscal calendar/version and legacy-period migration in
  the
  [`Reporting and Administration Depth Execution Plan`](../guides/reporting-administration-depth-plan.md),
  including month-based, 4-4-5, 4-5-4, 5-4-4, 52/53-week, and custom periods.
* Separate permissions for who prepares a close and who approves it.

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
