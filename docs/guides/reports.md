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
| Sales by customer and product (invoices, credit notes, the till) | from, until | `finance.ar.view`; the till also `pos.view` or `pos.manage` |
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
moment of the request; a role in one branch opens nothing. `report.share` shares reports, `report.schedule.manage` sends
them by a timetable, and `report.settings.manage` opens the settings. Migrations `000268` to `000270` give them to the
administrator role. Every file that is taken is in the audit trail (`report.export`), as is every change of a saved report
or a timetable.

**Part of the data.** Sales of the till take a right of the till as well. Whoever does not have it gets the report without
them, and the page, the second sheet of an XLSX file and the email say so. The totals are then without them, too.

**Few people.** A group of fewer than five people is not shown by itself: small groups are put together before anything
is filtered, and with the next larger one if they are still few. The number is a setting of the company; with 1 every
group is shown. Data with names offers no counts. The rule is the same for headcount and absences on the personnel
dashboard and in `/hr/reports/headcount.csv` and `/hr/reports/absenteeism.csv`; how many people work in the whole company
is shown in any case. The pages do not protect against comparing them: headcount counts by department and kind of
employment, absences by department alone, so 21 people here and 20 there are one person of the kind that is not shown.
Contracts that end are listed by name. Give `hr.reports.view` to people who may know that. `v0.10-core` has neither the
rule nor its setting.

## Saved reports

A report that is shown can be saved with a name. It belongs to whoever saved it. With `report.share` it can be shared with
the company; then it is listed for everybody who may see its data, and is still read with the rights of whoever looks at
it: somebody without the permission of the data gets neither the page nor a file, and is told why. A shared report is
changed by its owner, or by somebody with `report.share` who may see its data. An owner who may no longer see the data can
still rename the report, take it back and remove it, but not go back to an earlier version.

Every change is a new version. Earlier versions can be looked at and used again, which makes another version.

When a release takes a column away, or it becomes something else, the report names it and is not shown until somebody
chooses its columns again. It is never made without the column.

## By a timetable

Somebody with `report.schedule.manage` sends a saved report every day, on a day of the week, or on a day of the month (the
last one of a month that is shorter), at a time in Jakarta. It goes to people who work in the company, at most 50, and if
wanted to storage that the company has connected.

- Each of them gets a notice that leads to the file. With "Also send an email" they get an email with the file, or with a
  link if it is larger than 5 MB.
- Reports that name people are a link in any case, which takes a sign-in, and do not go to connected storage. A company
  can allow both in the settings.
- The period is counted from the day on which the report is due: "last month" stays the same when the worker is late.
- The file is made with the rights of whoever made the timetable. Everybody who gets it has to have `report.run` and the
  permission of the data at that moment, and again when the file is opened. Whoever has lost one gets nothing, and is told
  so once. Whoever sees less than the sender, because sales of the till are among the data, gets a file without them.
- Somebody with `report.share` looks after the timetables of shared reports. To change one, resume it or press "Send now"
  they have to see its data; pausing and removing are always possible.
- "Send now" works once in ten minutes, and not while a run is under way.

**When a timetable stops.** It stops, and its sender is told why, when they have lost a right that it needs, when the
report was removed or is no longer shared by its owner (what it is called since then is not said), and when the program
was killed five times while it made or sent the file. The sender resumes it once the reason is gone.

A sender is gone who has no open account, or no role in the company now and none that begins later. They hear nothing.

- If the report is shared, up to ten people are told who have every right that the timetable needs, and `report.share`. One
  of them takes the timetable over on its page, and it is sent with their rights from then on. The report stays that of
  its owner. The audit trail (`report.schedule.take`) says who took over what from whom.
- A private report never opens to anybody else. Those who have got it are told that it does not come any more, without its
  name. The sender reads why on the page of the timetable when they are back, and resumes it.

The worker looks every five minutes. A time is taken once, however many workers there are; after an interruption only the
last time that was missed is made up for. What does not work is tried five times: a file that has been made is not made
again, and nobody who has got it gets it twice. If the worker stops while an email is sent, nobody knows whether it went
out; it is not sent again, and the run says so. The page of the timetable has its runs with what became of each recipient.

Files of runs are kept for 30 days, which is a setting. They are in the database, so that every web process and worker
has them.

### Connected storage

An administrator connects a bucket under integrations (Amazon S3, or storage that works like it: `endpoint` is then its
https address, and `use_path_style` true if it needs that). The secret needs the right to write objects and to ask for the
bucket. A file is `reports/<timetable>/<time>/<name>`, and is replaced when it is tried again. What the storage answers
against it is on the page of the run, without the secret; a file has two minutes to arrive. The old task `analytics:bi_export`, which nothing started, is
gone.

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
| Time to read, by a timetable | 30 seconds |
| Time to read, on a page | 5 seconds less than `APP_WRITE_TIMEOUT` or `APP_REQUEST_TIMEOUT`, whichever is shorter, and at most 30: with the defaults 10 |
| Files made at the same time | 2 in each web process and worker |
| Back / ahead | 5 years / 1 year |

A report that reaches one is refused and says which. A file is never cut off. The page shows the first 100 rows. Whoever
wants a file while two others are made is told to try again after two seconds; the worker waits. The largest possible XLSX
(50,000 rows with every column of sales) takes about five seconds and up to 700 MB of memory while it is made, so plan
1.5 GB for each process where reports of that size are usual.

In files, numbers are numbers, dates are dates, and texts stay as they are: codes keep their zeros, and a text that begins
like a formula is not one. XLSX has a second sheet that says what the report shows. A spreadsheet program itself keeps 15
digits of a number.

## A new dataset

Add it to `Datasets` with its statement; a money column names the column with its currency, unless it is in that of the
company, and a quantity the one with its unit. `TestDatasetsAreWhole` and `TestEveryDatasetCanBeRead` check the rest. Then
compare its sums with the books in `TestRealisticReportsAgreeWithTheBooks`.
