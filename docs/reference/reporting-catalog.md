# Reporting Catalog

This catalog maps the requested report/KPI inventory to current documented routes and
outputs. Its `Status` column describes route/code availability only. The
[authoritative feature matrix](feature-matrix.md) controls integration and production
certification. “Not mapped” means the requirement should not be advertised as available
until a route and data contract are added.

Reports that people put together, save, share, put on the dashboard and send by a timetable
have their own [guide](../guides/reports.md). Broader operational and HR coverage and the
certification sequence are planned in the
[`Reporting and Administration Depth Execution Plan`](../guides/reporting-administration-depth-plan.md).

| Report / KPI | Status | Route | Data source | Filters | Export |
|---|---|---|---|---|---|
| Trial balance | Implemented | `/accounting/trial-balance` | Posted GL journals | Active company (whole-entry rule); optional `as_of` date | PDF at `/accounting/finance/reports/trial-balance/pdf` (Gotenberg; same company scope and `as_of` rule as the page); 502 when Gotenberg fails or is unreachable; 503 only when no Gotenberg client is configured (production always configures one); no CSV |
| Balance sheet (consolidated) | Implemented | `/finance/consol/bs` | Posted journals of the members ([guide](../guides/consolidation.md)) | Group, month | HTML, CSV; PDF at `/finance/consol/bs/pdf`, `/pl/pdf` and `/tb/pdf` (502 when Gotenberg fails) |
| Profit & loss (consolidated) | Implemented | `/finance/consol/pl` | Posted journals of the members | Group, month | HTML, CSV; PDF at `/finance/consol/bs/pdf`, `/pl/pdf` and `/tb/pdf` (502 when Gotenberg fails) |
| Cash flow (treasury) | Implemented | `/finance/cashflow` | Bank transactions and accounting cash movements | Company, period | HTML; export contract needs explicit documentation |
| Balance sheet (accounting) | Implemented | `/accounting/balance-sheet` | Posted GL journals | Active company (whole-entry rule); optional `as_of` date | HTML; PDF at `/accounting/finance/reports/bs/pdf` (same scope and `as_of` rule; 502 when Gotenberg fails or is unreachable, 503 only when no Gotenberg client is configured) |
| Profit & loss (accounting) | Implemented | `/accounting/pnl` | Posted GL journals | Active company (whole-entry rule), month, department/cost centre | HTML, Excel; PDF at `/accounting/finance/reports/pl/pdf` (same scope, month and dimension rules; 502 when Gotenberg fails or is unreachable, 503 only when no Gotenberg client is configured) |
| Cash flow (accounting) | Implemented | `/accounting/cash-flow` | Posted GL journals | Active company (whole-entry rule); optional `from` and `as_of` dates | HTML; PDF at `/accounting/finance/reports/cash-flow/pdf` (not in `v0.10-core`) |
| Audit timeline | Implemented | `/audit` | Audit trail records | Active company (403 without one; the page, CSV and PDF all apply it, and a `company_id` query parameter is ignored); date range (90 days at most), filters. A record is shown to its company alone (`audit_logs.company_id`). Those of no company, about exchange rates or the account mapping for example, are for administrators of the whole installation: "Records" on the page, `records=installation` | CSV at `/audit/export.csv` (more than 100,000 rows are refused); PDF at `/audit/pdf` through Gotenberg, limited to 2000 rows in the query; when more exist its "Truncated" footer says so and points to the CSV; 502 when Gotenberg fails or is unreachable, 503 only when no Gotenberg client is configured |
| Budget vs actual | Implemented | `/accounting/budget` | `accounting_budgets` plus posted journal actuals | Active company (whole-entry rule), month, department/cost center | Scheduled email and Excel are documented |
| AR aging | Implemented | `/finance/ar/aging` | AR invoices, payment and credit note allocations | Active company, as-of date | HTML; by due date, in the currency of the company |
| Customer statement | Implemented | `/finance/ar/customer-statement` | AR invoices, credit notes, payments | Active company, customer, `from`, `to` | HTML; one table per currency with opening and closing balance |
| AP aging | Implemented | `/finance/ap/aging` | AP invoices, payment and debit note allocations | Active company, as-of date | HTML; by due date, in the currency of the company |
| Consolidated P&L / BS | Implemented | `/finance/consol/pl`, `/finance/consol/bs` | Posted journals of the members, translated to the currency of the group | Group, month | CSV, PDF |
| Finance insights | Implemented | `/insights` | Cached finance metrics | Company, date range | Dashboard/export behavior documented in insights guide |
| Reports that people put together | Implemented | `/reports` | Thirteen datasets: sales, purchases, stock, ageing, ledger, budget, production, headcount ([guide](../guides/reports.md)) | Columns, filters and period of choice; by a timetable to people and to S3 | CSV, XLSX; requires `report.run` and the permission of the data |
| Board pack | Implemented | `/board-packs` | Selected finance reports and KPIs | Template, period, group | PDF |
| Sales by customer/product | Not mapped | — | Sales orders/deliveries/invoices | — | — |
| Monthly revenue | Partial | Analytics/dashboard surfaces | AR and sales sources | Company, period | Analytics CSV/PDF |
| Stock valuation | Implemented | Inventory valuation surface | Inventory movements, AVG/FIFO costing | Company, warehouse, product | Export not catalogued |
| Dead stock / fast-moving items | Not mapped | — | Inventory movements | — | — |
| Attendance | Partial | `/hr/attendance` | Attendance records/imports | Company, employee, period | Not catalogued |
| Payroll | Partial | `/payroll` | Payroll runs and payslips | Company, period, employee | Payslip PDF; run export is CSV |
| Leave report | Partial | `/hr/leave` | Leave requests and balances | Company, employee, period, status | Not catalogued |
| HR dashboard | Implemented | `/hr/dashboard` | Employees, job history, attendance, leave balances, payroll runs | Company; year-to-date and 30-day windows | HTML; requires `hr.reports.view` |
| HR headcount | Implemented | `/hr/reports/headcount.csv` | Employees and effective-dated job history | `as_of` (default today) | CSV; requires `hr.reports.view`; [few people](../guides/reports.md#rights) are not shown by themselves |
| HR hires and leavers | Implemented | `/hr/reports/hires-leavers.csv` | Employee hire and termination dates | `from`, `to` (default year-to-date) | CSV; requires `hr.reports.view` |
| HR turnover | Implemented | `/hr/reports/turnover.csv` | Leavers and average headcount | `from`, `to` (default year-to-date) | CSV; requires `hr.reports.view` |
| HR absenteeism | Implemented | `/hr/reports/absenteeism.csv` | ABSENT attendance over scheduled working days | `from`, `to` (default year-to-date) | CSV; requires `hr.reports.view`; [few people](../guides/reports.md#rights) are not shown by themselves |
| HR leave liability | Implemented | `/hr/reports/leave-liability.csv` | Leave balances and base salary | `year` (default current year) | CSV; requires `hr.reports.view` and `hr.compensation.view` |
| HR overtime cost | Implemented | `/hr/reports/overtime-cost.csv` | POSTED payroll run overtime plus approved unrun overtime | `from`, `to` (default year-to-date) | CSV; requires `hr.reports.view` and `hr.compensation.view` |
| HR contract and probation expiries | Implemented | `/hr/reports/expiries.csv` | Employee contract and probation end dates | `days` (default 30) | CSV; requires `hr.reports.view` |
| Gross margin | Partial | Analytics/insights | Revenue and cost/valuation data | Company, period | Analytics CSV/PDF |
| ROI | Not mapped | — | — | — | — |
| Inventory turnover | Not mapped | — | — | — | — |
| Cash flow KPI | Partial | Dashboard/finance cash flow | Bank and accounting cash movements | Company, period | Not catalogued |
| Net profit | Implemented | P&L / analytics | Posted GL journals | Company, period, dimensions | CSV/PDF via report surfaces |

Route and export claims should be verified against handlers when a report is changed. The catalog intentionally distinguishes “implemented report” from “requested business report”; unsupported rows are documentation backlog items, not implied features.

## Company scope of the accounting statements

Every PDF is part of every build and is made by the same Gotenberg client (`report/gotenberg.go`). An answer that is no PDF is refused.

The `/accounting/*` statements (Trial Balance, Balance Sheet, Profit & loss, Cash Flow and Budget vs actual) show the active company's view of the shared ledger. A journal entry is left out in full when any of its lines is tagged to another company or posts to another company's account. Entries with no company information on shared accounts appear for every company. Entries that span two companies, such as eliminations, appear for neither company and belong to the consolidation reports. The Board Pack, variance and consolidation reports count only lines tagged to the company, so they can show different totals from these statements.

## HR dashboard and reports

All HR report routes require `hr.reports.view`, which migration 000134 grants to the Admin role only; grant it to other roles deliberately. Leave liability and overtime cost, and their dashboard cards, additionally require `hr.compensation.view`. The handler checks this server-side: without it the dashboard omits those cards and never computes them, and the two CSV routes return 403.

- Filters: `as_of` (headcount), `year` (leave liability), `days` (expiries, default 30), and `from`/`to` for the remaining reports (default year-to-date). Dates use `YYYY-MM-DD`; an unparsable or invalid filter returns 400.
- Every export is audited as `HR_REPORT_EXPORT` with the report name and filter. Auditing is best effort: a failed audit write is logged and the export still succeeds.
- No CSV contains national ID, tax ID, date of birth or address.
- CSV injection protection: any cell that starts with `=`, `+`, `-`, `@`, tab or CR (after trimming leading spaces) is prefixed with a single quote. Server-formatted negative numbers are therefore exported with a leading apostrophe (for example `'-12.5`); consumers that need the numeric value must strip it. A department named `=HYPERLINK(...)` exports as `'=HYPERLINK(...)`.
- Leave liability is available days x base salary / 21, summed per department. It counts all leave types because leave types have no paid-leave flag.
- Overtime cost combines overtime on POSTED payroll run lines with approved overtime not yet covered by a POSTED run, priced with the current company payroll policy. The unrun portion is an estimate and may differ from the eventual payslip.
