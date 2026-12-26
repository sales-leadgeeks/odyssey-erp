# Reports

People put reports together themselves at `/reports`: they choose data, columns, filters and a period, look at the result
and take it as CSV or XLSX. The pages are in every profile but `v0.10-core`. The fixed reports (balance sheet, profit and
loss, ageing, VAT, personnel) stay where they are; see the [reporting catalog](../reference/reporting-catalog.md).

## What a report can show

The data is described in the program, in `internal/reporting/datasets.go`: each dataset has its columns, the permission
that opens it, and one written-out SQL statement with the company in it (`sql.go`). A report names a dataset and columns
of it. Nothing else can be asked for, and no SQL is put together at run time: filters, sums and order are worked out in
Go, with exact decimal numbers.

| Data | Period means | Permission |
|------|--------------|------------|
| Sales by customer and product (invoices, credit notes, the till) | from, until | `finance.ar.view` |
| Orders not delivered yet | now | `sales.order.view` |
| Purchases by supplier and product (invoices, debit notes) | from, until | `finance.ap.view` |
| Lead time of suppliers | from, until | `procurement.view` |
| Stock turnover | from, until | `inventory.edit`, as the valuation |
| Stock that does not move | at the end of the last day | `inventory.edit` |
| Receivables by age, payables by age | at the end of the last day | `finance.ar.view`, `finance.ap.view` |
| Ledger by account and month; budget and actual | from, until | `finance.gl.view` |
| Steps of production and their schedule | from, until | `mrp.view` or `mrp.manage` |
| Headcount | at the end of the last day | `hr.reports.view` |
| Contracts and probations that end | from, until | `hr.reports.view` |

Salaries, overtime cost and the value of leave are no datasets.

- **Sales and purchases** are on the day of posting. An invoice that was voided is there twice, the second time below zero
  on the day when it was voided, as in the ledger. Lines add up to the header to the cent, in the currency of the document
  and converted at its rate, so that the totals are those of the journal.
- **Used** stock left for a sale, for maintenance or for production. Turnover is the cost of that by the average of the
  value at the beginning and at the end. Adjustments, transfers and returns to suppliers are not usage.
- **Lead time** counts from the approval of the order to the receipt. An order that was approved after the day on which it
  was expected is neither in time nor late, as in the scorecards.
- **Ageing** has the sums of the pages under finance, by document.

## Rights

`report.run` opens the pages, and each dataset needs its own permission as well. Both are read in the whole company at the
moment of the request; a role in one branch opens nothing. `report.share` shares reports, and `report.settings.manage`
opens the settings. Migrations `000268` and `000269` give them to the administrator role. Every file that is taken is in
the audit trail (`report.export`), as is every change of a saved report.

**Few people.** A group of fewer than five people is not shown by itself: small groups are put together before anything
is filtered, and with the next larger one if they are still few. The number is a setting of the company; with 1 every
group is shown. Data with names offers no counts.

## Saved reports

A report that is shown can be saved with a name. It belongs to whoever saved it. With `report.share` it can be shared with
the company; then it is listed for everybody who may see its data, and is still read with the rights of whoever looks at
it: somebody without the permission of the data gets neither the page nor a file, and is told why. A shared report is
changed by its owner or by somebody with `report.share`.

Every change is a new version. Earlier versions can be looked at and used again, which makes another version.

When a release takes a column away, or it becomes something else, the report names it and is not shown until somebody
chooses its columns again. It is never made without the column.

## On the dashboard

Everybody can put up to eight reports on their own dashboard, saved or not: the first five rows with the totals of all of
them, or the total of one column. Each is read when the dashboard is opened, with the rights that its user has then. The
rule about few people counts here as well. `/reports/widgets` changes their order.

## Rows, sums and limits

Without "Show every row", rows with the same texts and dates are put together: numbers are added up, days are averaged,
and rates such as turnover are worked out again from the sums. Money in different currencies and quantities in different
units are never added: the column with the currency or unit comes along by itself, and there is a line of totals for each.
Page and files show the same totals.

| Limit | Value |
|-------|-------|
| Rows of data in the period | 300,000 |
| Rows of the report | 50,000 |
| Time | 30 seconds |
| Back / ahead | 5 years / 1 year |

A report that reaches one is refused and says which. A file is never cut off. The page shows the first 100 rows.

In files, numbers are numbers, dates are dates, and texts stay as they are: codes keep their zeros, and a text that begins
like a formula is not one. XLSX has a second sheet that says what the report shows. A spreadsheet program itself keeps 15
digits of a number.

## A new dataset

Add it to `Datasets` with its statement; a money column names the column with its currency, unless it is in that of the
company, and a quantity the one with its unit. `TestDatasetsAreWhole` and `TestEveryDatasetCanBeRead` check the rest. Then
compare its sums with the books in `TestRealisticReportsAgreeWithTheBooks`.
