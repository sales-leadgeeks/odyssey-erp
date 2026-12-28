# Operator handoff

What is left to do for somebody with access to the real systems. It grows with each change on this
branch and is complete only when `.autopilot/STATE.md` says `COMPLETE`.

## Order of an upgrade

1. Take a backup and try to restore it.
2. Run the read-only queries at the top of each new migration (000147 and later) and settle what
   they list.
3. Enter the accounts below, as far as the pages of the running release allow it; the rest directly
   after the migration, before anybody posts.
4. **Stop the web application and the worker of the earlier release, and wait until both have ended.**
   They would go on storing times and closing months in the old way, which `000199` and `000200`
   correct; the worker would post supplier invoices that the new policies hold back, and it does not
   understand the payment events that the new release writes.
5. Migrate. Migrations wait for running transactions, and everything else waits for them: do it when
   nobody works, or set `lock_timeout` for the user that migrates and try again.
6. Start the web application, then the worker of the same release.

To go back, stop both again, run the `down` migrations, and only then start the earlier release. With several
companies this works until the first invoice, payment or note after `000225`: from then on two companies may use the
same number, which the earlier release cannot have, and the way back is the backup. A `down` migration that refuses
changes nothing, but marks its version as begun; `migrate force <its own version>` takes the mark away.

## After the upgrade

- **Attendance from files.** Times without a time zone were stored seven hours late, and nothing says
  whether a file had one. The header of migration `000199` has the query that lists the imports and
  the statement that corrects one. Correct each import once.
- **Accounting months.** Every company closes its own now. Months that one company had closed for good
  are still locked for all companies that existed. If another company has to post to one, that is for
  the owner to decide: `UPDATE accounting_periods SET status = 'OPEN', closed_by = NULL, closed_at =
  NULL WHERE period_id = … AND company_id = …`, for a row whose `metadata` says `copied_from`.
- **Months with different dates.** The header of migration `000200` has a query for months that overlap.
  Companies that keep different dates go on with their own; a company that keeps none posts into the
  month of another. If one of them was a slip, delete it on `/accounting/periods` while it is empty.
- **Entries that do not balance** or belong to two companies are reported from the first night on, and
  stop a hard close. Correct them, or accept them with a reason: `/accounting/periods`, "Check entries" of the month.
- **Activities of the CRM** that were entered before show seven hours later than they were typed,
  which is when their reminders went out.

## Data that stops an upgrade

Three migrations refuse to go on, before they change anything, when they find what only somebody who knows the
data can decide. Run these first; no rows is what you want:

```sql
-- 000221: two accounts with the same email address but for capital letters
SELECT LOWER(BTRIM(email)), ARRAY_AGG(id) FROM users GROUP BY 1 HAVING COUNT(*) > 1;
-- 000222: tables that no release uses, unless somebody has filled them by hand
SELECT 'policy_versions' FROM policy_versions UNION SELECT 'compliance_decisions' FROM compliance_decisions
UNION SELECT 'signature_challenges' FROM signature_challenges UNION SELECT 'evidence_records' FROM evidence_records
UNION SELECT 'audit_events' FROM audit_events UNION SELECT 'quality_inspections' FROM quality_inspections
UNION SELECT 'quality_holds' FROM quality_holds UNION SELECT 'quality_ncrs' FROM quality_ncrs
UNION SELECT 'quality_capas' FROM quality_capas UNION SELECT 'subcontract_receipts' FROM subcontract_receipts;
-- 000223: amounts that are no number. This prints a statement for each column; run what it prints
SELECT format('SELECT %L, COUNT(*) FROM %I WHERE %I = ''NaN'' HAVING COUNT(*) > 0;', table_name || '.' || column_name, table_name, column_name)
FROM information_schema.columns JOIN information_schema.tables USING (table_schema, table_name)
WHERE table_schema = 'public' AND table_type = 'BASE TABLE' AND data_type IN ('numeric', 'double precision', 'real');
```

Migration 000225 gives receivables and payables their company and does not stop, but no page shows a bill of a
shared supplier whose company nobody knows. Set `ap_invoices.company_id` for these first:

```sql
SELECT i.id, i.number, i.total FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id
WHERE i.company_id IS NULL AND s.company_id IS NULL;
```

Afterwards it takes the same for `ap_payments` and `ap_debit_notes` of that bill, in one transaction.

## Before the tax module is used on existing data

Migration 000187 corrects tax documents of foreign invoices in open tax periods. Two things stay as
they are and need a decision with the tax adviser:

- documents of foreign invoices in locked periods; the header of the migration has the query;
- invoices that an earlier release voided in a later month: their tax went back in the original month,
  the journal in the later one, so neither month can be locked.

```sql
SELECT l.company_id, d.source_type, d.source_number, a.end_date AS tax_until, i.voided_at::date
FROM tax_ledger_entries l JOIN tax_documents d ON d.id = l.tax_document_id
JOIN tax_periods t ON t.id = l.tax_period_id JOIN accounting_periods a ON a.id = t.accounting_period_id
JOIN (SELECT 'AR_INVOICE' AS source_type, id, voided_at FROM ar_invoices
      UNION ALL SELECT 'AP_INVOICE', id, voided_at FROM ap_invoices) i
  ON i.source_type = d.source_type AND i.id = d.source_id
WHERE l.source_type LIKE '%_CANCEL' AND i.voided_at::date > a.end_date;
```

## Before lots are relied on

Until migration `000191` lots only grew: nothing that left the stock was taken from them. The
migration takes the surplus from the lots that expire first, marks what is left as estimated, and
keeps the old quantities in `inventory_lot_corrections`. The query at its top lists the products
concerned. Stop the web application and the worker of the earlier release before migrating, or
receipts add to lots while nothing takes from them. Then count the estimated lots on
`/inventory/lots`, first those that have expired: the books may have given up goods that are still
on the shelf.

## Before payment batches are confirmed

Confirming an exported batch (`POST /finance/treasury/batches/{id}/settle`) booked nothing in
earlier releases. Look for batches that were confirmed and whose invoices are still open, and
record their payments by hand. Batches with payments that name no invoice are refused now. One that
is `EXPORTED` already cannot be confirmed; if the bank paid it, record the payments by hand after
ending it, and if it did not, just end it:
`POST /finance/treasury/batches/{id}/cancel` with `{"reason": "…"}` (permission
`finance.payment.execute`). That frees its invoices, so find out first what the bank did.

```sql
SELECT b.company_id, b.reference_code, b.status, t.id AS item, t.amount, i.number
FROM treasury_payment_batches b JOIN treasury_payment_batch_items t ON t.batch_id = b.id AND t.status = 'ACTIVE'
LEFT JOIN ap_invoices i ON i.id = t.ap_invoice_id
WHERE (b.status = 'SETTLED' AND i.status = 'POSTED') OR (b.status IN ('APPROVED', 'EXPORTED') AND i.id IS NULL);
```

## Before the till is used after migration 000208

Card, QRIS and transfer payments of the past are listed on `/finance/banking/till` as on their way to
the bank, and earlier differences of drawers on `/pos/history?differences=1` as not accepted. Whoever
knows the books takes those that were posted by hand off the list ("Everything until a day was posted
before"), before anybody records new arrivals. Choose the accounts below first if card money should not stay in the account of the till.

## Before `RELEASE_PROFILE=full` is upgraded

Rights count in the company where somebody holds the role, as in `v0.11-finance`. Until now a role that
somebody held in one company counted in every company where they worked. This lists who loses what: each role
with the companies in which its holder works without holding it there (roles for one branch count nowhere).

```sql
WITH held AS (
    SELECT user_id, role_id, company_id, branch_id FROM rbac_user_role_assignments
    WHERE valid_from <= NOW() AND (valid_to IS NULL OR valid_to > NOW())
)
SELECT DISTINCT u.id, u.name, r.name AS role, c.code AS not_any_more_in
FROM user_roles ur
JOIN users u ON u.id = ur.user_id AND u.is_active
JOIN roles r ON r.id = ur.role_id
LEFT JOIN held works ON works.user_id = u.id
LEFT JOIN companies c ON c.id = works.company_id
WHERE NOT EXISTS (SELECT 1 FROM held h WHERE h.user_id = u.id AND h.role_id = r.id AND h.company_id = c.id AND h.branch_id IS NULL)
ORDER BY u.id, role, not_any_more_in;
```

Give them the role in the companies where they need it (`/settings/access`), or name a role that has to work
everywhere in `RBAC_GLOBAL_ROLES`: it counts in every company then, also in new ones, for everybody who
holds it. The server and the worker need the same list; each applies its own, and they would undo each other. API keys can be made by
whoever holds `api.manage` in that company. Notices about online payments go to those with
`finance.ar.payment` in the company of the payment, and no longer to administrators of others.

If a migration stops, nothing of it was changed, but its version is marked as begun. Put the data right, run
`migrate force <the version before it>` with the same connection, and upgrade again.

Of the migrations after `000225` two can stop, before they change anything, when somebody has filled tables by hand that no
release writes: `000238` (landed costs, sequences and jobs of routes) and `000251` (prices of suppliers that repeat no contract).
Each has its query at the top. `migrate up` goes on from the
version of the database: one that was migrated from an unfinished branch has to be made again.

## Set up after the upgrade to this release

1. **Backups.** Nothing makes any until somebody installs the timers: storage in another place, a key pair whose private half is not
   on the server, and a restore that was tried ([Backup and restore](../guides/backup-and-restore.md)).
2. **Accounts of the demonstration data.** If the target `seed-production` was ever run, look through `admin@odyssey.local`,
   `manager@odyssey.local` and `accountant@odyssey.local`: their published passwords open nothing outside of development any more.
3. **Build servers** need the version of Go in `go.mod`; production was built without the security releases of Go until now.
4. **Accounts** in `/accounting/account-mappings`, besides those below: `ar.return.cogs` (sold goods leave the stock for it from
   now on), `inventory.transfer.in_transit` and `grn.variance`, the accounts of freight, `inventory.maintenance.expense`, and
   `fx.revaluation.gain` and `.loss`. The page names what each is for and what happens without it.
5. **Rights.** `/access/duties` lists who holds duties that check each other. `procurement.receive` records receipts of goods: every
   role that could order has it, so take it from those who should not do both. Rights that only administrators hold until
   somebody gives them: `procurement.variance.approve` and `mrp.policy.manage`.
6. **What reaches people.** `/settings/notices` is new: everybody chooses, and what is due comes as one email a morning. The worker
   needs `APP_BASE_URL` for links and a mail server.
7. **Text of documents.** The worker reads scans with Tesseract and Poppler, which the image brings; a native installation needs the
   packages ([Documents](../guides/documents.md)). Files from before are read when somebody asks for it.

## Connections: what only a real account can show

Each was built against the published contract and tested against a stand-in on the same machine. Before one is relied on, somebody
with an account tries it, with keys for tests first:

| Connection | Try |
| --- | --- |
| Midtrans, payments of customers | Payment, refund, one that expires; the notice arrives with `APP_BASE_URL` reachable from outside |
| Midtrans Iris, payments to suppliers | One transfer that arrives and one that comes back; the rules of `/finance/treasury/rules` first |
| Bank transactions through SNAP | One day of one account; no bank was reached from here (decision 146) |
| An identity provider | Sign in, sign out there, and the account for emergencies ([Sign-in](../guides/sign-in.md)) |
| A web shop (Shopify) | A development shop: an order with VAT, a change, a cancellation, a parcel, the stock ([Web shops](../guides/web-shops.md)) |
| A carrier (DHL Express) | With `"test": true`: a parcel in the country and one abroad, a courier asked for and cancelled, the codes of tracking ([Booking a carrier](../guides/carriers-by-interface.md#before-you-rely-on-it)) |
| Storage for reports (S3) | One timetable with a small report, to a bucket with a key that may only write there ([Reports](../guides/reports.md)) |
| Notices by WhatsApp | A test number of Meta: a code, one notice, STOP, a new code; that the templates are approved; what a locked phone shows ([Notices by WhatsApp](../guides/whatsapp.md)) |
| Devices of machines | One sensor with its limits ([Maintenance](../guides/cmms.md)) |

## One server process

Run one `odyssey` process for each database. Two people who save the same record at the same moment wait for each
other in that process (`internal/app/edits.go`). A second process behind a load balancer would need a lock in the
database there. Workers may be several.

## Choices that nobody has made yet

Everything goes on as before until somebody makes them:

- `/payroll/settings`: rates for overtime on holidays and rest days. Until then it is paid like on
  working days; ask the payroll adviser which rates hold. Shifts and holidays have to be right first.
- `/accounting/account-mappings?own=1`: accounts of its own for a company with its own chart.
- `/masterdata/companies`: whether goods of expired lots may be sold, and notices before lots expire.

## Accounts that automatic postings need

`/accounting/account-mappings` lists all of them with those that are missing. New since `v0.10`:

| Key | What | Without it |
| --- | --- | --- |
| `ap.invoice.tax_input` | Input tax. The same account as `VAT_INPUT` in the tax settings, or the tax recap never agrees | Supplier invoices with tax are not posted |
| `pos.card`, `pos.transfer` | Card money, and QRIS and transfers, of the till on their way to the bank | They stay in the account of the till, as before |
| `pos.fee` | What the bank keeps of it | An arrival with a charge is refused |
| `pos.difference` | What a drawer had too much or too little | A difference cannot be accepted, unless it was posted before |

## Before tax invoices go to Coretax

The site of the tax office could not be reached while this was built. Somebody with access downloads the
sample XML for *faktur pajak keluaran* from
<https://www.pajak.go.id/id/reformdjp/coretax/template-xml-dan-converter-excel-ke-xml> and uploads it on
`/tax/coretax`. If the program refuses it, it names the elements that differ: that needs a change of the
program, and no way around it. Look at how the sample fills in what we leave empty, such as
the document number of a buyer with a tax number. Then import a file with one invoice, and look at it in Coretax before
sending more. Follow [Coretax schema validation](../guides/tax-staff-coretax-validation.md). For returns
and withholding slips the official templates are needed first (backlog F-82).

## Single sign-on

It was tried with a small provider of our own, also in a browser, and not with a real one. Register the
application with the provider of one company, link one account, and see that a second company for that
person ends the session. The steps are in [Sign-in](../guides/sign-in.md#single-sign-on). The provider has
to know one redirect address only, the one that the page shows.

## To confirm by the owner

`.autopilot/DECISIONS.md` lists every decision that was made without the owner. Those marked
"confirm" about supplier invoices:

- Earlier matching policies post what agrees by themselves. End them on
  `/finance/ap/matching-policies` and enter new ones if a person has to look (decision 75).
- Tolerances start at zero, and somebody else accepts differences. A company with one person in
  payables needs a second one (decision 76).
- Payroll needs its settings before the first run (`/payroll/settings`), and the review of a payroll or
  legal adviser: the rates in `payroll_rule_versions` come with their sources and are not certified,
  overtime has the same multipliers on every day, and companies that had rules before migration `000194`
  pay it on the base salary alone until they choose otherwise; the holiday allowance is
  a month of base salary and fixed allowances (decisions 90 and 91). Runs that earlier releases calculated paid overtime with one first hour a
  month; compare them if there was overtime on more than one day.
- Payroll that was posted before migration `000196` is still owed in payroll payable. Record what was
  paid on the page of each run, unless journals were made for it by hand; the cash forecast shows such
  runs as unpaid until then. If the account for payroll payable changed since a run was posted, the
  page asks for the old one; the header of the migration has a query that lists such runs.
- Before the payroll of December, or when somebody leaves: enter the rules for the annual PPh 21 on
  `/payroll/settings` with the payroll adviser, have a second person approve them, and enter opening
  figures on `/payroll/tax` for the months that were paid outside Odyssey (decision 92). Earlier
  releases withheld by monthly rates in those months, too. A past December has to be settled by hand.
  People who left earlier this year get back what was withheld too much with the next run, once
  there are rules: if that was settled by hand already, say so on `/payroll/tax` before it. The last
  payroll of the year does the same for people it does not pay, such as those on leave (decision 96).
  Payrolls name how many people were not settled in the year before; say on `/payroll/tax` how that was done.
- Credit limits of customers are enforced when an order is confirmed (decision 97). Check the limits that
  were entered before, 0 is none; the header of migration `000197` has a query for customers who are over
  theirs. Give `sales.order.credit` to whoever may let an order go over: administrators have it.
- Approved expense claims are posted and paid on `/hr/expenses/payments` (decision 102), not in `v0.10-core`.
  Nothing is posted before the page names the account for what is owed to employees and the categories
  with theirs. Mark the claims that were reimbursed before as paid another way. Give `hr.expense.pay` to
  whoever pays: administrators have it. The owner has to agree that the approver of a claim may also pay it.
- Production (`/mrp`): material that is left when an order ends and was used up is an expense on the account for
  stock losses, not part of the cost of the goods (decision 103). Give `mrp.operator` to people who produce and
  `mrp.planner` to those who plan; no role has them. Check whether the minutes of existing steps are for a piece
  or an order: they count for the order until somebody writes the steps anew (decision 104).
- `v0.10-core` has the list of payrolls only, as it was released. Setting payroll up, one-offs, paying,
  reversing and the tax of the year need `v0.11-finance` or `full`. Under `v0.10-core` a payroll of
  December, or of a period in which somebody leaves, is refused until the rules for the annual PPh 21,
  and opening figures where they are needed, were entered under one of those (decision 95). The page
  says so. If payroll is used, run `v0.11-finance`, which has everything of `v0.10-core`.
- The difference of a drawer is accepted by somebody who is neither its cashier nor who counted it
  (decision 111). A shop with one person needs a second one for this. Card money is on its way to the
  bank until somebody records what the bank paid out (decision 110).
- Documents are kept without an end until somebody enters policies on `/documents/control/retention`. How long
  papers have to be kept is for the owner and a lawyer to say; one person with `documents.admin` decides about what a
  policy proposes (decisions 113 and 114). Backups keep what was disposed of until they are deleted themselves. One administrator can
  add a policy and decide what it proposes; say whether that should take two people. What an earlier release gave
  up (`FAILED`) is proposed again in the first night after the upgrade.
- Money that customers pay online for an invoice that is settled or voided is kept for them as unused
  money, and a refund by the provider opens the invoice again (decisions 107 and 108).
- Days begin at midnight in Jakarta everywhere, whatever the timezone of the server (decision 109).
- Sales at the till are reported in total only for a company that says so in its tax identity; the
  tax adviser has to agree that it may (decision 89).
- Decide with the accountant who revalues foreign currencies at the end of a month (`finance.fx.revalue`, only
  administrators at first), and check the accounts `fx.revaluation.gain` and `fx.revaluation.loss` in the account
  mapping. Whoever has `finance.fx.view` sees
  on that page what customers and suppliers owe in foreign currencies.
- Going back to the release before migration 000214: first choose "None" on drafts whose type is withheld
  with the invoice, and wait until the tax page lists no document as outstanding. The earlier release
  would record their tax without a journal, or twice.
- Enter the tax numbers of suppliers (`/masterdata/suppliers`), which no page asked for until now. Without
  them no tax document of a purchase is recorded, and nothing can be withheld.
- The rule of a tax to withhold says whether it goes with the payment or with the invoice, and how much
  is withheld from suppliers without a tax number (decision 122). Without that rate they cannot be paid.
  Confirm both for each type with the tax adviser, and how withholding slips of earlier months are
  corrected after a debit note.
- Tax is withheld from suppliers with the payment, on the amount without VAT, and at the exchange
  rate of the payment date (decisions 81 and 82). Tax of foreign invoices is reported at the rate
  of the invoice (decision 79). The tax adviser has to agree before the first period is locked.
- A session that began at an identity provider lasts 12 hours, because the provider does not say when somebody
  leaves (decision 120). People who work in several companies cannot use single sign-on.
- **Reports change from the upgrade on:** the cost of what is sold stands under cost of sales and no longer under losses of stock, in
  every profile; entries that are booked stay (decision 194). Without `ar.return.cogs` the old account stays. Should a sale be
  refused instead?
- **Money.** Payment batches are never approved by whoever proposed them, and payments through a provider are off until a company
  switches them on (137, 140 to 143). Bank accounts in foreign currencies are revalued at the end of a month (145). The cash
  forecast assumes days for VAT, income tax and BPJS, and counts late customer invoices for 30 days (184): assumptions, no advice.
  Whoever has `finance.forecast.view` sees the total of a payroll (186).
- **Freight** makes what is still in stock dearer; what has left, and differences between a charge and its bill, are a cost of the
  day (187). Charges of earlier releases that were "posted" without a journal are set aside (188). Freight for deliveries to
  customers is an expense (196).
- **Purchasing.** An order that is dearer than its contract waits for somebody else (177, 178); differences between receipt and
  invoice are cleared by a person, per order, and there is no tolerance (155). The weights of the scorecards are 35, 25, 20 and 20 (179).
- **Production and quality.** Decisions about recipes and orders are off until a company sets a policy, and nobody decides about
  their own (166). A quality hold keeps as much as the receipt brought (136). A sensor alarms only after somebody has set limits (150).
- **People.** Pairs of duties that check each other need a reason, and are not forbidden (174; the 24 pairs are in the
  [RBAC reference](../reference/rbac.md)); so are the templates for roles suggestions (176). A company may demand its identity
  provider; the named accounts for emergencies keep a password (171).
- **Web shops.** An order becomes a draft with exactly the total of the shop, or waits. Prices that include VAT often differ by a
  cent: of 20,000 simulated orders 43 % would wait at the difference of 0 that is set today, and none at 0.05 (197). Copies of
  notices are kept for 30 days, the contact of an order 90 days (198).
- **Reports and documents.** Groups of fewer than five people are hidden on reports and personnel pages, except under `v0.10-core`
  (202). Decide who gets `report.run`, `report.share` and `report.schedule.manage`: no role but the administrator has them after an
  upgrade (201). A long report as XLSX takes up to 700 MB of memory for a moment, and two are made at a time: plan 1.5 GB for each
  process. One request for changes ends the review of a document, and its author does not choose who stands in (199).
- **Quality.** A product with an inspection plan stays on hold from its receipt until the results are there; a company can choose to be
  warned only, or nothing (204). Whoever inspected goods that failed does not decide about them: somebody else needs the right
  `qms.goods.decide`, which only administrators have after an upgrade. A failure neither opens a nonconformity report nor moves the
  goods by itself (205); the decision does. Audits need `qms.audit.manage`.
- **Printed documents.** Invoices, quotations, orders, credit and debit notes and payslips begin with the name, address and tax
  number of the company (207); they said "Odyssey ERP", or nothing. Look at these fields before the next one goes out.
- **Files on records.** Whoever may see an invoice, order, receipt or claim opens its files, whatever their classification in the
  library (212).
- **Notices on phones.** A limit of 1,000 messages a month for each connection, as Meta bills them; cash, personnel, passwords and
  emergency access go by email unless a company chooses otherwise; STOP holds for all companies (213).
- **What the program forgets.** Keys of forms after 30 days, notices of providers 90 days after they were handled; what they wrote
  about payments stays (209).
- **Opening balances.** The opening day is the last of a month; two people take part unless the company switches that off; revenue and
  expenses of the year so far show in that month; notes on old invoices carry no VAT and count in this year; nothing is withheld
  from old supplier invoices; advances and goods on their way are lines of the trial balance only (211). Close the months up to that
  day afterwards.
- **Units.** The base unit of a product that is in use cannot be changed any more, in every profile (216). Give it a further unit.
- **Advances.** Nobody can record one before the accounts `ar.advance` and `ap.advance` are chosen. The company's accountant says
  whether advances in foreign currency are revalued, and where the difference goes (217). `finance.ap.advance` is with the
  administrator role only, and nobody else approves such a payment.
  VAT on advances is off; the tax adviser says whether and from when it is due (219), and such documents are entered in Coretax
  by hand.
- **Prices.** Every role that writes quotations or orders may still type any price (`sales.price.override`). Take that right away where
  price lists shall decide (214). A document that is dated back gets the price of its day. Programs that send an order in another
  currency than its quotation, or in another unit than that of the product, are refused now.
- **Modules.** A company switches off what it does not use at `/settings/modules` (210). Nothing is off after an upgrade.
- **Dates and codes.** Companies may use the same codes and numbers (128, 132), and close their months for themselves.
- Invoices without VAT need no number of Coretax, and do not keep a tax period open (decision 121).
