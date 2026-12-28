# Starting a company

How a new company comes to its first posting. The first administrator and the first company are made on the server, see
[Deployment](../DEPLOYMENT.md#4-the-first-administrator-and-the-first-company).

## What is missing

`/getting-started` lists what a company needs before its first posting, in the order of the work: a chart of accounts with
all five types, the account mappings that nearly every company needs, an open period for today, tax rates and the tax settings, a
branch, a warehouse, units, a second person with a role, and the account of the worker (`WORKER_SYSTEM_USER_ID`). Each step says
what is missing and leads to its page. The page opens for whoever may do one of the steps, and the dashboard says how many wait for
them until all are done.

A company that does not need a step, such as a warehouse when it sells services, says so there; that is in the audit trail
(`setup.not_needed`) and can be taken back. The accounts for a till, production, freight and exchange rates are not among the
steps: a posting that needs one of them is refused with a sentence. `v0.10-core` has no such page.

## Master data from files

`/masterdata/import` takes the chart of accounts, units, product categories, products, customers, suppliers and employees
from CSV or XLSX. It is served by `v0.11-finance` and `full`, not by `v0.10-core`. This order works, as each file can only
name what is there already: accounts; units, categories and suppliers; products; customers; employees (their departments and
positions are made at `/hr/employees` before).

1. Download the template of what you want to bring. The XLSX has a second sheet that says what each column takes. Delete the
   example.
2. Send the file. The page says for every row whether it is new, changed (from what to what), the same, or wrong and why, with
   the number that the row has in the spreadsheet. Nothing has been saved yet.
3. Take it over. All rows are written or none. If somebody has changed one of the records since you looked, nothing is written
   and you see what the file would do now.

A file with wrong rows cannot be taken over. Download them as a file with the reasons, correct them in your file and send it
again.

### Rules

- **Columns** are known by their heading, in Indonesian or English, in any order. A heading that is not known, a needed one that
  is missing, or two that mean the same refuse the file. Columns that are not there are named on the page and stay as they are.
- **The code** says which record is meant, as it is written. The same file a second time changes nothing. Blanks around a text go,
  and several of them, or ones that only look like a blank, become one. A new code that is there already but for capitals or
  blanks can be taken, with a warning in the preview.
- **An empty cell** leaves what there is. To clear something, use the form.
- **Codes, phone and tax numbers** are text. Where a spreadsheet has made a number of one, it is taken as long as the cell
  shows all of it; one that shows as `1.2E+15`, or has more than 15 digits, is refused, in a CSV file as well. The columns of the template are
  formatted as text, so that zeros in front stay.
- **Amounts** are written as in the forms, `1250.50`. In a CSV file `30.000` is refused, since it can mean two things. A number in
  a cell of an XLSX file has no such doubt.
- **Dates** are `2026-12-31`, or a date in XLSX. `03/04/2026` is refused; `31/12/2026` can only be read in one way.
- Text that begins with `=`, `+`, `-` or `@` is text, also in the files that can be downloaded. Formulas are not calculated: what
  the cell last showed counts. A formula that nothing has calculated yet is refused; open the file in the spreadsheet and save it.
- A workbook has one sheet with rows.

| Limit | |
|-------|---|
| Size of a file | 10 MB |
| Products, customers, suppliers | 20,000 rows |
| Accounts, units, categories | 5,000 rows |
| Employees | 2,000 rows |
| A workbook, unpacked | 96 MB for all of it, 100 sheets, 200 columns, a million different texts |
| Reading a file | 30 seconds |

### Who may

`master.import` opens the page. Each kind also takes the rights of its form: `finance.gl.edit` for accounts, `master.edit` for
units, categories, products and suppliers, `sales.customer.create` and `sales.customer.edit` for customers, and
`hr.employee.admin` for employees. Units, and records that every company uses, are changed by whoever holds `org.edit`; an
installation with one company does not ask for that. Barcodes of products take `wms.manage`, as on their page.

Personal data of employees (NIK, NPWP, date of birth, address) take `hr.employee.sensitive`, salary and bank account
`hr.compensation.admin`. For others these headings are not known, and the preview shows nothing of them; if somebody loses the
right between the preview and taking the file over, nothing is taken over and the page says so. A salary is only taken for
an employee who has none, from the hire date on. Department, position, manager, employment type and salary of somebody who is
there already change on a certain day, so they are changed on their page.

Bank accounts of suppliers are not in the file: a second person accepts them on the page of the supplier.

A file is seen by whoever sent it, and kept until it is taken over or thrown away. The worker removes one that has waited for a
day, at night (`maintenance:old_rows`). The audit trail has who took over which file, with the numbers of new, changed and
unchanged records (`data_import.take`), and an entry for each account of the ledger that is new or changed.

## Opening balances

`/accounting/opening` takes over what the company has on the last day of the old books. The books here begin on the day after it.
It is served by `v0.11-finance` and `full`, not by `v0.10-core`.

1. Bring the master data first (above): accounts, customers, suppliers, products, and also warehouses, bank accounts, asset
   categories and leave types. Choose the accounts for receivables, payables, stock and **opening balances** in the account
   mappings (`opening.clearing`, an equity account that is used for nothing else). Make the period of the opening day.
2. Begin with the day. It is the last day of a month that is over.
3. Fill in the parts, from a file with its template or a row at a time. A file with a wrong row changes nothing and names the
   rows; a file without one takes the place of all rows of its part. The draft is the preview: nothing is posted yet.
4. The page compares the trial balance with its parts and says what is wrong or missing. When nothing is, somebody posts it.

| Part | What it has |
|---|---|
| Trial balance | All accounts, those of receivables, payables, stock and fixed assets as well: these are only compared |
| Bank accounts | What is on each account, in its currency. Rupiah has to be what the trial balance says; for others the page shows the rate |
| Open invoices of customers and suppliers | Number, date, due date, the amount that is still open, and for foreign currencies the rate of the old books, or the amount in them |
| Stock | By warehouse, product and lot, with serial numbers. The value of the row is posted, to the cent. The unit cost has four decimals, and what that leaves stays in the average |
| Fixed assets | With the depreciation up to and including that month. It goes on with the next one |
| Leave | What people are entitled to and have taken, for the year of the day or the next one. Nothing of it is posted |

A part has at most 5,000 rows. An amount, also in the currency of the company, is at most 999,999,999,999.99, as in a line of the
ledger, and a quantity less than ten billion. The draft points out assets that have been in service since before the opening month
and have no depreciation; that does not stand in the way.

### What is posted

One entry for each part, on the opening day, against the account for opening balances. Nothing may be left on that account, and
every part has to be exactly what the trial balance says, or nothing is posted. No part goes to revenue, tax, or gains and
losses of stock.

- Balances of revenue and expense accounts are taken if the day is within a fiscal year. They all show in the month of the
  opening day. On the last day of a fiscal year they are refused: they belong to the account for earnings of earlier years.
- Advances of customers and to suppliers are parts of their own, without VAT, which has a column beside it. They agree with the
  accounts `ar.advance` and `ap.advance`, and are [advances](advances.md) afterwards that invoices can use. No bank account has a
  movement of them.
- Credit balances of customers, goods received and not billed, goods on their way and work in progress stay lines of
  the trial balance, without a record behind them. A journal clears them.
- An invoice of a customer keeps its number. One of a supplier gets a number here and keeps its own as the number of the
  document. What is still to be paid to a supplier is without tax that was withheld already, and nothing is withheld later.
- Stock can only be taken over for products that have not moved in the warehouse yet. So post the opening before goods move.

The invoices are aged by their due dates, paid, reminded, revalued, forecast and counted for credit limits like others. They are
neither in the tax periods nor in the reports of sales and purchases, cannot be voided one by one, and are not printed or sent
from here: the old program has them.

A credit or debit note on one of them is made on its page. It has no lines, so it is an amount with a reason, at most what the
invoice was less the notes that there are, and whoever makes it chooses the account: mostly an expense for a customer, and income
for a supplier. It changes the result of this year. It has no VAT: a tax note, if one is due, belongs to the old program. As with
other notes, one makes the draft and somebody with the right posts it, and what was paid already becomes unused money.

### Who may

Whoever has `finance.gl.edit` fills in the draft and posts it, but not the person who has changed it last. With `org.edit` as
well, somebody can let one person do both for the company; that counts for drafts that are changed after it was switched on, and the
audit trail says that one person did both (`opening_balance.post`). The part for leave takes `hr.leave.admin`. Whoever has
`finance.gl.view` can read everything but that.

### Afterwards

Close all months up to the opening day at `/accounting/periods`. Until then an entry on or before that day still changes the balances
that were agreed to, and the page says so. Undoing needs the month open again.

### Undoing

What is posted cannot be changed. It can be undone as a whole, with a reason, as long as nothing has used any of it; otherwise the page
names what has: payments, notes and batches with an invoice, files that are attached to a record (remove them there first), depreciation or disposal of an asset, movements of the goods,
transactions of a bank account, leave, or a revaluation since. The period of the day has to be open. Undoing reverses the
entries on the opening day and removes the invoices, assets and leave that came of it. The rows stay, and the next draft
starts with them.
