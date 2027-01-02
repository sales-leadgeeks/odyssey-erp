# Changelog

All notable released changes are recorded here at a summary level. Detailed
release notes are immutable records under `docs/releases/`; completed phase logs
and older changelog material live in `docs/archive/`. Release readiness is tracked
only in the [authoritative feature matrix](reference/feature-matrix.md).

## Unreleased

### Upgrade notes

- `full` only: plans say what is inspected about which goods, and receipts, steps of production and finished goods ask
  for the inspection by themselves. So many of the goods stay on hold until it has passed, unless the company chooses
  otherwise at `/qms/plans`; without a plan nothing changes. Plans of earlier releases are not in use until somebody
  completes them. Migration `000257`. See [Inspection plans](guides/qms.md#inspection-plans).
- `full` only: **before the upgrade, choose who gets the new right `qms.goods.decide`** (only administrators have it afterwards).
  Goods that failed an inspection are no longer let go at `/qms/holds` with `qms.hold.manage`; whoever has the new right and has not
  inspected them decides on the page of the inspection, in parts if need be: use as they are, scrap, send back to the supplier,
  or do again at a step of production. The decision moves the stock itself. Failed goods that are on hold already wait for
  one, too. Migration `000307`. See [Decisions about failed goods](guides/qms.md#decisions-about-failed-goods).
- `full` only: a hold on a whole lot, a receipt or a work order follows goods that are counted into another lot, or out of one
  (migration `000308`).
- `full` only: purchasing keeps to the status of suppliers in quality. The newest record of each supplier counts: `REJECTED` and
  `ON_HOLD` refuse to submit and approve orders, to order under a contract, and to award requests for quotation; look at the
  records before the upgrade. See [Status of suppliers](guides/qms.md#status-of-suppliers).
- Migration `000258` moves the audits of the table `supplier_audits`, which no page showed, to the other audits, with their
  supplier and score, and removes the table. A number that another audit of the company has is replaced. Reports of your
  own that read `supplier_audits` or `quality_objectives.current_value` have to read `audits` and
  `quality_objective_measurements`.
- A company can switch off what it does not use at `/settings/modules` (`org.edit`): CRM, the till, personnel, payroll,
  projects, production, quality, maintenance, transport, documents. The menu and pages go for everybody there, notices and
  automatic work stop, and the data stays. What is open keeps a module on, such as goods on hold (`full` and
  `v0.11-finance`, migration `000298`). Every company uses everything until then: rows that somebody put into
  `company_module_features` by hand are set to in use, as nothing has read them so far.
- **Messages are seen again**, in all profiles: what was saved, and why something was refused. The page had them, but the style
  kept them outside of the window, so that only screen readers told them. A refusal stays until somebody closes it.
- The tax record of an invoice or note can only be cancelled or replaced by hand once the document itself is voided; voiding it
  does that by itself. Before, tax and ledger then differed in two months, and neither could be locked. "Rebuild from posted
  sources" on the tax page puts right what was cancelled by hand and voided in a later month; what was voided in a later month
  before it had any record stays as it is. An invoice of an earlier month whose tax waits for a tax number or a number range is
  not voided before it is recorded. In all profiles.
- `full` only: programs with a key read orders, deliveries, invoices, credit notes, payments, purchase orders, receipts, products,
  customers and suppliers under `/api/v2`, one with its lines, or a list of what has changed since they last asked. See
  [Reading documents](guides/integrations.md#reading-documents). Keys need one of the new scopes, and read only what the person who made
  them may see. Existing keys read nothing new. Four things change for what there is: nothing is sent to
  a webhook while the account of who added it is closed (before the upgrade, let somebody else add those that are needed); new subscriptions to events of credit notes need
  `finance.ar.credit_note.view`, as the page of notes does; `/api/v1/projects` and `/api/v2/projects` answer 404 in a company that has
  switched projects off; and a change of the units of a product is announced as `product.changed`.
- Migration `000309` gives twelve tables of documents and master data the time of their last change, in all profiles. The tables are
  locked until it ends, for one and a half seconds with a million invoices.
- A product can have further units besides its base unit, such as a carton of 12 or a third of a kilo, on its page. Requests,
  orders, requests for quotation, receipts, returns and supplier invoices take them, and quotations, sales orders, deliveries,
  their returns, invoices and credit notes, the till and price lists; stock, planning and reports stay in the base unit (`full` and `v0.11-finance`,
  migrations `000303` and `000304`, see [Units per product](guides/units.md)). Without further units
  nothing changes, except: in all profiles the unit of a product cannot be changed any more once stock, documents,
  recipes or price lists count in it, also not by a file; the message says which. The column of report files is called "Base unit". Picking takes a scan without a quantity as all that is left, or as one carton.
- Money that a customer pays before an invoice, or that a supplier gets before theirs, can be recorded as an advance on an account
  of its own, `/finance/ar/advances` and `/finance/ap/advances` (`full` and `v0.11-finance`, migration `000305`). First choose the
  accounts `ar.advance` and `ap.advance`. The new right `finance.ap.advance`, to pay suppliers in advance, goes to the
  administrator role only; give it to others yourself. Unused money of ordinary payments stays where it is. Advances have no
  VAT until a company chooses a day at `/accounting/advances` (migration `000306`). See
  [Advances](guides/advances.md).
- Money of a payment in a foreign currency that was paid back, and that came again after an invoice had used some of it, could
  leave a cent on the account of receivables or payables. That cent is an exchange difference now.
- Prices by customer, group of customers, quantity, day and currency: `/sales/price-lists`. Quotations, orders and the till
  use them and say where a price comes from. Without lists nothing changes. Two new rights: `sales.price.manage` for
  administrators, and `sales.price.override` for typing another price or a discount, which every role gets that may write
  quotations or orders. Take it away where the lists shall decide (`full` and `v0.11-finance`, migrations `000301` and
  `000302`, see [Sales](guides/sales.md#prices)). A draft of a list can be filled from a CSV or XLSX file. In all profiles an
  order made from a quotation has to be in its currency.
- Files can be attached to invoices, purchase and sales orders, goods receipts, delivery orders, manual journals, fixed
  assets and expense claims. Whoever may see the record opens them, and whoever may change it attaches and removes, without
  a right in the library (`full` and `v0.11-finance`, migration `000296`, see
  [Documents](guides/documents.md#files-attached-to-business-records)).
- A manual journal can have more than two lines, keeps what was typed when it cannot be posted, and shows accounts, month
  and person by name. The month of the books follows from its date. In `full` and `v0.11-finance` a journal can repeat
  every month: it waits to be checked and posted (migration `000295`, see [Accounting](guides/accounting.md)).
- Invoices, quotations, orders, requests for quotation, credit and debit notes and payslips begin with the name, address
  and tax number of the company that sends them. Sales orders and credit notes said "Odyssey ERP" there, and debit
  notes and payslips nothing. Look at these fields of your companies before the next document goes out. A company can
  have a logo as well, on its page under `/masterdata/companies` (`full` and `v0.11-finance`, migration `000294`).
- The worker removes what it needs no more, every night (`maintenance:old_rows`): keys of forms after 30 days, and what
  providers wrote in notices that were handled after 90 days, as it names customers. The first night after an upgrade can
  remove many rows. Keys of documents stay, and so does what a provider wrote about a payment, as evidence of it.
- Every route now refuses anonymous callers unless it is on a short public
  list, and routes that answered any signed-in user need a permission. The
  administrator role is granted them by migration `000147`; give other roles the
  ones they need (see the [RBAC reference](reference/rbac.md)). Accountants in
  particular need `finance.gl.view` or `finance.gl.edit` for `/accounting`.
- The application is built with Go 1.27.5, which `go.mod` names; build servers need that version or a newer one. `make vuln-check`
  compares what the programs call with the database of known vulnerabilities: 14 were found and are gone.
- **If the target `seed-production` of the Makefile was ever run, as earlier versions of the deployment guide said**, the installation has the
  accounts `admin@odyssey.local`, `manager@odyssey.local` and `accountant@odyssey.local` with passwords that everybody can read.
  Outside of development, tests and staging these passwords open nothing any more. Whoever works with such an account gets a new
  one from an administrator at `/access/users`, asks for it at the sign-in page, or from the operator with
  `bootstrap-admin --set-password person@example.com`, which leaves the roles as they are. Switch the accounts off that nobody
  needs, and look at `/audit` for what they did. The command is gone, and the demonstration data refuses production and every
  database with companies of its own. A new installation begins with `bootstrap-admin`, which makes the first company as well
  ([deployment](DEPLOYMENT.md#4-the-first-administrator-and-the-first-company)).
- Payments to suppliers through Midtrans Payouts (Iris) are served by `full` when
  a company switches them on in its payment rules and connects the provider.
  Outside `APP_ENV=production` keys for real money are refused.
- The worker of `full` reads the text of uploaded documents, and the library searches it
  ([guide](guides/documents.md#the-text-of-documents)). The image has the programs for it; on a server
  of your own install `poppler-utils` and `tesseract-ocr` with `ind` and `eng` for the worker, or set
  `DOCUMENT_TEXT=false` for the web process and the worker. Copies of the files are made under `TMPDIR`
  while they are read. Versions from before are read when somebody asks for it. Migration `000264`
  builds the search index again and locks the texts of documents meanwhile.
- On `full` and `v0.11-finance` a version is reviewed by the people whom its submitter chooses, together or
  in turn, all of them or a number of them, by a day, and has comments; the open page follows what others do
  ([guide](guides/documents.md#reviews-and-comments)). Whoever refuses a version now says what has to change,
  its author can no longer refuse it either, and a new version ends the open review of the one before. Reviews
  that are open when you upgrade go on. The notice to the author no longer has the reason in it. Migration `000283`
  builds an index on the versions of documents and locks them meanwhile; `000284` adds the comments. `v0.10-core` is unchanged.
- A Prometheus scraper of the web application needs `METRICS_TOKEN`.
- Customers are not sent overdue reminders until a company sets an interval on
  its master-data page.
- Before migrating, run the read-only queries at the top of migrations `000150`
  (accounting periods with two open close runs, which stop it) and `000151`
  (payables whose company cannot be derived, which nobody sees until it is set).
- Goods receipts have a right of their own, `procurement.receive`. Every role with `procurement.edit` gets it as well; take it
  from those who order if somebody else receives. Under `v0.10-core` receipts go with `procurement.edit` as before: a role that is
  made there after this migration needs the new right as well before the company moves to another profile.
- After upgrading, look at `/access/duties`: it lists people who already hold duties that check each other, without a
  reason yet. Nothing is taken from them.
- Set up the backups ([guide](guides/backup-and-restore.md)): nothing makes any until an operator has installed the timers.
- Set `APP_BASE_URL` for the worker, or report mails carry no link.
- Loads have pages and carry delivery orders and transfer orders instead of loose goods; the JSON
  requests for loads, routes, horizons and rules are gone. Loads that an earlier release sent and
  never finished are listed at `/distribution/loads?status=DISPATCHED`, where somebody says whether
  the goods got there; until then their stock is not taken out
  ([guide](guides/distribution.md#loads-of-earlier-releases)). Who sends a load needs the right to
  send what is on it, `delivery.order.ship` or `distribution.transfers.dispatch`. Migrations
  `000261` and `000262`.
- The balance sheet includes the earnings of this and earlier years, shows liabilities and
  equity as positive amounts, and warns when the two sides differ. The trial balance and the
  cash flow statement start with the fiscal year and have an opening balance; both can be
  asked for other days. Amounts are in the base currency of the company. Migration `000173`
  adds the month in which the fiscal year of a company starts; it is January unless changed
  ([policy](reference/period-policy.md#year-end)).
- Consolidated statements read the ledger. The balance sheet shows balances instead of the
  movements of one month, with their signs and with the earnings; members with another
  currency are translated, and there is no statement without their rates. Accounts without
  a group account are named ([guide](guides/consolidation.md)). Migration `000174` drops
  the view that they used.
- Bank transfers work, also between currencies, and are posted with their entries or not
  at all. A statement is shown before it is imported, and its rows can be posted, matched
  with what was recorded before, or reconciled ([guide](guides/banking.md)). Migration
  `000172` restores the journal numbers that reconciling erased; run its two statements
  again after the programs have been replaced. The CSV import of earlier releases read an
  amount such as `1,000.50` as 1.00 and could take the month for the day; compare such rows
  with the statement, using the second query at the top of `000172`. Money that was
  recorded and then imported counted twice: match the waiting rows.
- Stock movements take from lots and return to them, and `/inventory/lots` shows lots and serial
  numbers ([guide](guides/inventory-replenishment.md#lots)). Migration `000191` reduces lots to
  the stock; stop the earlier release first, and count the lots that it marks as estimated.
- Goods can be returned to a supplier from the page of their receipt
  ([guide](guides/procurement.md#mengembalikan-barang-ke-pemasok)).
- Contracts with suppliers bind orders (`v0.11-finance` and `full`). Contracts that are `ACTIVE` before the
  upgrade count from the first day on: an order that is dearer, or goes to another supplier although a contract
  names its product, is approved only after somebody else has accepted the difference. Only administrators hold
  `procurement.variance.approve` for that; give it to whoever decides, look through `/procurement/contracts` and
  end what does not count any more, or choose another rule in `/procurement/settings`
  ([guide](guides/procurement.md#kontrak-pemasok)). Programs that used the JSON routes for contracts,
  scorecards and requests for quotation find them in `v0.10-core` only. Migration `000251` stops if somebody
  has written into the table `price_history`, which no release used.
- A credit or debit note can be posted for an invoice that was paid already. The money that is
  left over is used for another invoice or paid back ([guide](guides/accounting.md)), and the
  ageing shows it, also what earlier payments left over, so its totals can change, in every
  profile. The form for
  customer payments offers the open invoices instead of asking for their row number.
- Sales at the till can be reported for VAT in total, which a company says with its tax
  identity ([guide](guides/tax-compliance.md#sales-at-the-till)). Until it does, its tax periods
  with such sales cannot be locked, as before.
- Payroll can be set up and run on pages: rules, accounts, periods, components, one-offs, holiday
  allowance and monthly components ([guide](guides/payroll.md)). A run is posted as a whole, and one
  whose journal an earlier release posted alone can be finished. Three things are calculated
  differently: every day of overtime has a first hour (it was one a month, which paid too much),
  additions that are not taxable are not taxed, and people hired after the period are not paid for it.
  A period that is paid afterwards is paid with the salary of its last day.
  Migration `000194`.
- PPh 21 of December, and of the month in which somebody leaves, is that of the whole year less what was
  withheld ([guide](guides/payroll.md#the-tax-of-the-year)). Such a payroll needs rules for the year, which
  a second person approves, and is refused without them. The last payroll of the year also settles
  people it does not pay, and a second payday in a month is taxed with the first. Migration `000195`.
- A payroll run can be recorded as paid, which settles payroll payable, and one that is wrong can be
  reversed before that ([guide](guides/payroll.md#paying-and-correcting)). The cash forecast leaves out
  runs that were paid. Migration `000196`.
- The [cash forecast](guides/cash-forecast.md) has pages, scenarios, a warning and exports, and reads the
  books anew. Forecasts of before were wrong where a supplier belongs to all companies, where VAT on
  purchases was added to that on sales, and where payroll was paid and not on the statement yet. Late
  receivables are probable and not committed, and do not count after 30 days. Payments that no statement
  shows yet are taken off the balance; what the program cannot tell, somebody links to its rows. Migration `000245`.
- CRM: contacts have pages, leads and opportunities can be corrected, a lead can be given up and taken
  up again, and customers, products and owners are chosen by name ([guide](guides/crm.md)). Times are those
  of the business and not of the server, also in other lists with a time. One reminder that cannot be
  sent does not stop the others. Whoever sees the whole CRM needs the permission in that company under
  `v0.11-finance`. Migration `000198`.
- Quotations and orders name products by code and take prices, taxes and units from them; a form with a
  mistake keeps what was typed. The credit limit of a customer, the validity of a quotation and
  inactive customers are enforced, and an order can be sent by email from its page
  ([guide](guides/sales.md)). **Limits that were entered before count from now on.** The rest of an order that was
  delivered in part can be cancelled. Migration `000197`.
- The profile `v0.10-core` serves the routes that it was released with and no others. Work for later
  releases under the same addresses had become part of it.
- The menu has the general ledger, journals, chart of accounts, trial balance, profit and loss, balance
  sheet, fixed assets, debit notes, bills of materials and the search in documents. Some of them could
  only be opened by their address.
- Whoever may delegate approvals names a deputy on the page of their approvals, where they see and end it
  as well; the form was on a page for administrators of policies.
- A payslip that could not be mailed is tried again every day until it is.
- The PDFs of the stock card and of goods receipts, which were always empty, show the goods, for
  people who may see them on the page. The stock card shows the latest movements when there are more
  than it can hold, and says so; it showed the oldest.
- Projects have pages for tasks, members, milestones, schedule and hours. Migration
  `000171` adds `projects.time` for booking own hours; give it to the roles of those who
  only work on projects. Nobody approves their own hours.
- The audit timeline includes the whole last day, finds an actor by a part of the mail
  address, and exports at most 100,000 rows at once; more are refused with a message.
- Companies, and master data that every company uses, change only with `org.edit`
  or in an installation with one company. New products, suppliers and categories
  belong to the active company unless marked as shared.
- Consolidated figures and elimination rules are open to users who work in every
  company concerned. Approval policies are created for the active company.
- A monthly report schedule sends at the start of each calendar month.
- Migration `000162` maps the accounts for customer payments from those of
  invoices and supplier payments. Its checks list what is still missing, without
  which a customer payment is refused, and the payments of earlier releases, which
  have no journal and need a manual correction.
- Migrations `000152` to `000160` change the numbers of new documents:
  `PO-2612-00001` instead of a timestamp, `BILL-` and `APPAY-` for payables. They
  can only be reverted while no two companies have used the same number; each names
  those that have.
- Migration `000161` lists stock documents that an earlier release failed to post
  after it had booked part of them. Posting such a draft now books what is missing
  and takes back a journal that was left over; a draft nobody wants any more needs
  a manual journal.
- `CONNECTORS_DEVELOPMENT_MODE=true` stops the application and the worker in
  staging, finance-sandbox and production.
- Read the query at the top of migration `000163` before migrating: it lists goods
  receipts in a foreign currency that were booked as if they were in the currency
  of the company, and need a manual correction.
- Sign-in: run migration `000166` before the new release. Sessions stay open, and end
  `SESSION_TTL` after signing in from then on. `TRUSTED_PROXIES` says whose
  `X-Forwarded-For` is believed; behind more than one proxy, a
  load balancer or a CDN list all of them, or all visitors share one allowance; never
  list a network in which users sit. Second steps keep working;
  encrypt their secrets with `bootstrap-admin --seal-second-steps` once the earlier
  release will not be started again.
- People and roles: administrators give and end roles, change, close and reset
  accounts, and decide access reviews on pages of their own, within the rights and
  companies they hold themselves ([guide](guides/access-administration.md)). The
  addresses under `/permissions` follow the same rules, `/users` lists only the people
  of the active company, and on `v0.11-finance` the permissions for both are read in
  that company. Read the queries at the top of migration `000167`: they list roles held in
  no company, and people who lose a role because every assignment of it is over.
  Migrate first and then replace all servers at once: the new release does not run on
  the old schema, and the old one does not ask for a new password.
- Approvals: whoever submits a document does not approve it any more, unless the
  policy allows it, and a step needs people who are active, work in the company and
  hold `approvals.inbox`. That includes the managers who approve leave, overtime,
  expenses and profile changes. Documents that nobody can approve stay drafts, with
  the reason; pending ones wait until somebody can. Roles that a policy names
  receive `approvals.inbox`. The queries at the top of
  migration `000165` list the policies, managers and requests that need a change; the
  page of the policies switches whether the requester may approve.
- Documents: the access entries of a document count from `v0.11-finance` on, as do
  separate authors and approvers, a password for signatures, and the file rules of a
  classification. Read the queries at the top of migration `000168`: they list
  documents that will no longer be open to everybody with the permission. `v0.10-core`
  keeps what its certification describes. The list of documents, which was always
  empty, shows them. Migrate before replacing the programs, and when going back
  replace the programs first: every list of documents uses a function of `000168`.
- Forms with files are limited to `MAX_UPLOAD_MB` (50) megabytes, and their temporary
  files are removed.
- Budgets belong to a company and have pages under `/accounting/budgets`. Migration
  `000170` gives existing ones the company of their account, or the only one there is;
  the query at its top lists the rest, which nobody sees until they are entered for a
  company.
- A transfer between warehouses under `/distribution` is approved by somebody other
  than its creator, administrators included, and says by whom. The query at the top of
  migration `000169` lists those approved before. Only its
  creator adds lines to it.
- Transfer orders move the stock and post it: goods leave one warehouse, are in transit, and
  arrive in the other in one or several parts, at their cost and with their lots. They have
  pages under `/distribution/transfers`; the JSON requests for them are gone. Migration
  `000235` puts orders that were dispatched without moving any stock back to approved. Choose
  an account for goods in transit in the
  [account mapping](reference/account-mapping.md), or they stay in that of the stock
  ([guide](guides/distribution.md#transfer-orders)).
- Goods of a transfer order that never got there can come back to the warehouse that they left
  (migration `000260`), and a delivery order does not ship goods that were put on hold after it was
  confirmed.
- Carriers, fleets, vehicles, drivers and trips have pages: what a trip carries, when it left,
  arrived and came back, and what it cost. A carrier has a supplier, and a shipment an order.
  Trips that were dispatched are on the road since migration `000236`
  ([guide](guides/logistics.md)).
- What is sold through a delivery order or a till is cost of sales: it goes to the account of
  `ar.return.cogs`, to which returns of customers went before, and no longer to the loss of stock.
  Companies without that account keep the old one; choose it in the
  [account mapping](reference/account-mapping.md). Entries that were posted before stay as they
  are, and what comes back leaves the account in which its sale was put.
- Freight becomes part of the cost of goods, or an expense, and is posted. The bill of the carrier
  is a supplier invoice, and a page of each purchase order traces both. Choose the four accounts for
  freight in the [account mapping](reference/account-mapping.md#freight), or nothing is posted.
  Charges that an earlier release called invoiced or paid were never in the ledger; migration
  `000237` sets them aside. `000238` turns rates of carriers that nothing used into rate cards out of
  use. `POST /api/freight/charges/{id}/invoice` and `/pay`, which only changed a status, are gone
  ([guide](guides/freight.md)).
- Releasing a quality hold through `/mrp/quality-holds/{id}/release` also takes
  `qms.hold.manage`, and signing through `/mrp/compliance/signatures` takes
  `mrp.quality.approve` instead of `mrp.manage`, like the pages for both.
- The point of sale sells a product only once its tax is chosen in the product data
  (0% if it is not taxed); the first query at the top of migration `000164` lists the
  products that have none. Selling is the permission `pos.sell`, which every role
  receives that could look at the point of sale before. Take it from those that
  should only look, and leave refunds to `pos.manage`.
- Material issued to production moves its value to work in progress, so issuing
  needs the accounts for work in progress and stock that completion needed before.
- With `APP_BASE_URL` set, `POST /portal/admin/invitations` mails the invitation and no longer
  returns its token.
- Stop the web application and the worker before migrating, and start the new release afterwards.
  Migrations `000199` and `000200` correct data that the release before would go on writing the old way.
- Every company closes its own months (`000200`, see the
  [period policy](reference/period-policy.md)). A month that one company had closed for good was locked
  for everybody and stays so for the companies that exist now; one that was closed provisionally is
  open again for the others.
- Migration `000199` corrects clock times of attendance that were entered by hand, and the last day
  of delegations: they were stored seven hours late. Times from CSV files without a time zone were
  too, but cannot be told from right ones; the file has a query to find the imports and a statement
  to correct one. `/portal/employee/attendance` answers with the right moment now, `01:30Z` for 08:30. Due times of CRM activities were typed the same way and are not changed: they
  show seven hours later than they were typed, which is when their reminders went out.
- Manufacturing works on its pages (see its [guide](guides/manufacturing-mrp.md)). Whoever has `mrp.view` can open them;
  `mrp.operator` and `mrp.planner`, which nothing asked for before, let people produce and plan. Migration `000205` links the
  steps of open orders that were not waiting for each other. Minutes of existing steps stay those of a whole order. The first
  planning run after the upgrade replaces the open recommendations and exceptions of earlier ones. Signatures on recipes are
  shown as stale, as their versions now contain the state of the recipe: sign again what has to be signed.

- Give `report.run` to the roles that should put reports together, `report.share` to those that share them, and
  `report.schedule.manage` to those that send them by a timetable. The administrator role gets them with migrations `000268`
  to `000270`.
- Migration `000268` removes the tables `reporting_datasets`, `reporting_dataset_fields` and `report_runs`, which no release
  has used. If somebody has put rows into them by hand, all three stay as `before_000268_datasets`,
  `before_000268_dataset_fields` and `before_000268_runs`.
- Headcount and absences on the personnel dashboard and in its CSV files no longer show groups of fewer than five people
  by themselves. `/reports/settings` changes the number; with 1 everything is as before. `v0.10-core` stays as it was.
- Web shops (`full` only): orders of Shopify that an earlier release has held arrive on `/sales/shop-orders` within minutes of
  the upgrade and wait there. Nothing is made of them, and the shop is told nothing, until somebody with `org.edit` switches it
  on for the connection. Choose the day from which orders are taken over so that none comes a second time that was entered by
  hand. Let the shop send the notices `orders/cancelled` and `refunds/create` as well. Migration `000266`; `000267` drops
  `connector_sync_runs`, to which nothing has ever written. See the [guide](guides/web-shops.md#after-an-upgrade).
- Give the web process the same `WORKER_SYSTEM_USER_ID` as the worker, or `/getting-started` calls the account missing.
- Give `master.import` to the roles that should bring master data from files, besides the rights of the forms. The administrator
  role gets it with migration `000285`; until now it opened nothing.

- WhatsApp (`full` only): messages that an earlier release had waiting are closed, as Meta takes no free text, and what it had
  stored of messages is emptied. A preference for WhatsApp that is in the database already has no effect until its owner confirms
  their number; until then such notices come by email. The secret needs `business_account_id` as well. Migration `000292`.

### Fixed

- `/accounting/opening` takes over the balances of the old books: the trial balance, open invoices of both sides, stock by lot and
  serial number, fixed assets with their depreciation, banks and leave. All of it is posted at once when the parts agree with
  the trial balance, by a second person, and can be undone while nothing has used it. Migration `000287`. Choose the account
  `opening.clearing` in the account mappings. A note on such an invoice is an amount with a reason and an account of your choice,
  without VAT (`000288`). Not part of `v0.10-core`. See
  [Starting a company](guides/starting-a-company.md#opening-balances).
- `/getting-started` lists what a company still needs before its first posting, with a link for each step, and the dashboard says so
  until all is there. Not part of `v0.10-core`. See [Starting a company](guides/starting-a-company.md#what-is-missing).
- The chart of accounts, units, categories, products, customers, suppliers and employees come from CSV or XLSX files, with a
  template for each. A preview says for every row what it would do; a file is taken over as a whole or not at all, and only as it
  was looked at. Not part of `v0.10-core`. See [Starting a company](guides/starting-a-company.md#master-data-from-files).
- Notices by WhatsApp: a company switches it on with templates that Meta has approved, people confirm their number with a code
  and choose what goes there, and the page of the connection shows what was delivered, read or failed. What does not arrive comes
  by email, once; a message without an answer is not sent again; STOP is kept for the number. Cash, personnel, passwords and
  emergency access stay off phones until the company chooses a template for them. Not tried against a real account yet. See
  [Notices by WhatsApp](guides/whatsapp.md).
- People put reports together themselves: sales by customer and product, purchases, lead time of suppliers, stock turnover
  and stock that does not move, ageing, ledger, budget, production and headcount, with columns, filters and a period of
  their choice, on the page and as CSV or XLSX. Reports are saved with their versions, shared with the company, and put
  on the dashboard; each is read with the rights of whoever looks at it. Not part of `v0.10-core`. See
  [Reports](guides/reports.md).
- Reports are sent by a timetable with the file, by email and in the program, to people who may see their data at that
  moment, and to a connected S3 bucket. See [By a timetable](guides/reports.md#by-a-timetable).
- A large file can be downloaded over a slow line: reports as files have three minutes, not `APP_WRITE_TIMEOUT`.
- DHL Express takes the parcels of a load (`full` only, migration `000299`): booking with label and courier, cancelling, and
  tracking that completes deliveries. Two switches on the page of the connection, both off. A booking whose answer never came is
  not made twice, and the price of DHL is only proposed for a freight charge. The adapter had spoken an interface that DHL does not
  have; `base_url` is not needed any more. Not tried with DHL yet. See [Booking a carrier](guides/carriers-by-interface.md).
- Web shops (Shopify): orders become drafts of sales orders with the total of the shop, discounts, tax and shipping included, or
  the page says what is missing or differs. The shop is told of shipments and of what can still be sold. The adapter speaks
  release `2026-07` of the API instead of `2024-04`, which is not supported any more, and an answer in the 400s no longer counts
  as done. Not tried against a real shop yet. See [Web shops](guides/web-shops.md).
- The bell opened a list that nobody could see. It opens now, also with the keyboard and on a phone, in the
  language of the page, and leads to `/notices` with everything that somebody has got. A new password, a linked
  identity and a password for emergencies are always told, whatever choice is stored. What is due comes as one
  email a morning. See [Notifications](guides/notifications.md).
- Giving somebody a role with which they hold duties that check each other, such as proposing and approving payments,
  needs a reason; a page lists who does. Access reviews can be opened for everybody, keep what was decided about, and are exported as
  CSV. Roles can be made from templates and compared. See
  [People, roles and access reviews](guides/access-administration.md#separation-of-duties).
- Backups: `odyssey-backup` stores the database every hour, and with the documents and board packs every night, encrypted for a
  key that is not on the server, and brings one back with a comparison of rows, files and the master key. The scripts for
  recovery that assumed containers are gone. See [Backup and restore](guides/backup-and-restore.md).
- A company can require single sign-on, with named accounts that keep a password for emergencies, and a sign-out at the
  provider ends the sessions here. Until now such notices failed. Whoever has forgotten a password gets a link by email. See
  [Sign-in](guides/sign-in.md#with-the-provider-only).
- Each connection to a provider has a page: its state, which the worker checks every hour, a new secret that is tried
  before it is stored, what was sent and received, what has stopped, and mappings of a marketplace. See
  [Integrations](guides/integrations.md#looking-after-a-connection).
- Webhooks tell other programs of orders, deliveries, invoices, payments, receipts and master data. Keys and addresses have a
  page. See [Webhooks](guides/integrations.md#webhooks).
- Single sign-on: a company can connect its OpenID Connect provider, and its people link their account once with their
  password. Nobody who also works in another company can use it. Migration `000213`; not part of `v0.10-core`; see
  [Sign-in](guides/sign-in.md#single-sign-on).
- Forms that asked for the number of a row offer records by name, or take a document by its number: invoices to
  customers and of suppliers, matching exceptions, the stock card, board packs, insights, eliminations, and quality.
  The two invoice forms keep what was entered when something is refused.
- Whoever opens a page and has to sign in first goes on to that page afterwards.
- Tax can be withheld from suppliers together with their invoice, and at a higher rate from those without
  a tax number, if the rule says so. Debit notes give back the tax that was withheld for their part, also
  on paid invoices ([guide](guides/tax-compliance.md#tax-withheld-from-suppliers)).
- The page of a delivery and of a ticket shows lots and serial numbers, warns about expired lots, and leads to
  a page where the warehouse says which ones left ([guide](guides/inventory-replenishment.md#lots)). The list
  of goods on the page of a delivery was always empty; it is there now.
- Suppliers have a tax number on their page. Until now it could only be set in the database.
- Money that settles no invoice can be used and paid back in foreign currencies, too, and notes are possible
  for paid invoices in them. Exchange differences are booked with each step.
- What is open in foreign currencies can be revalued at the end of a month, with a preview, and is taken back
  on the next day ([guide](guides/transaction-fx.md#revaluation-at-the-end-of-a-month)). Until now the program
  had tables and accounts for it, but nothing that did it.
- Whoever works in several companies and opens a record of another one of them is offered to go there; before, the page
  did not exist.
- Emails of notifications lead to what they are about when `APP_BASE_URL` is set, and show names as text.
- Following a link from another site, such as a web mail, no longer signs people out, under every profile.
- Tax invoices for Coretax: `/tax/coretax` writes an import file for output invoices like the template of the tax office,
  once that has been uploaded and reviewed, lists what an invoice still misses, and takes the numbers that Coretax gives.
  A company chooses with its tax identity that Coretax gives its numbers; nothing changes for others. Migration `000212`;
  see [Tax invoices for Coretax](guides/tax-compliance.md#tax-invoices-for-coretax). Not part of `v0.10-core`.
- Purchase orders keep the tax rate that they were made with (migration `000211`); until now a new rate of a tax changed
  what old orders were compared with. A line without a price beside a priced line of the same product, such as one free
  for ten, no longer needs a second person. Existing orders got the rate of the day of the migration.
- Documents: `/documents/control/retention` has policies for how long versions are kept, legal holds, and proposals to
  dispose of versions, which somebody decides. Disposal takes the text of a file out of the search as well, never
  touches a version in force, and is tried again when the storage fails; before, one that failed or met a hold was
  given up. The worker acts as `WORKER_SYSTEM_USER_ID` and no longer as user 1. Migration `000210`. Not part of
  `v0.10-core`. A hold and a policy on a category cover those below it, several proposals can be decided together,
  an approval can be taken back until the night, and a hold sends what was approved back for another decision. The
  worker does this at 18:00 UTC, which is 01:00 in Jakarta, and no longer at 01:00 UTC.
- A reconciliation of a bank transaction can be taken back (`v0.11-finance` and `full`). Deleting a tax rule that has not
  begun gives the one before it back the end that somebody had entered, and a range of tax invoice numbers that was
  stopped keeps the number of digits, so none of its numbers can be registered again in another way. Migration `000209`.
- Invoices and credit notes in a foreign currency that are worth less than half a cent are not posted; an invoice was
  posted with its foreign amount before.
- The till: single lines of a ticket can be taken back, with their part of price, discount and tax. Card, QRIS and
  transfer money can have accounts of its own and waits on `/finance/banking/till` until somebody records that the bank
  has paid it out, less its charge. `/pos/history` lists sessions and tickets, and somebody other than the cashier
  accepts what a drawer had too much or too little, with a journal. Migration `000208`; see
  [After an upgrade](guides/pos.md#after-an-upgrade) for payments of the past. Not part of `v0.10-core`, except that its
  sales use the accounts that are chosen.
- `/accounting/banks/statements` no longer imports files by itself, always for the first account of the company and without
  looking at what was there. It lists the statements of all accounts, and its import leads to the page of the account.
  Statements that it had imported stay in the list; import their files at the account to work with the transactions. That
  import reads the columns by their titles, which the old one ignored, and proposes no invoice of a customer.
- The day of the program and of the database is that of Jakarta, whatever the clock of the server is set to. Between
  midnight and seven in the morning, journals, numbers and "today" in reports were those of the day before. Migration
  `000207_times_with_a_zone` converts the times of freight; stop the earlier release before it runs. Entries that were
  booked on the day before stay there; documents of those hours, such as an invoice that was posted at half past one on the
  first of a month, count from now on for the day on which they were posted, so the ageing and the statement of the last day
  of a month before the upgrade can differ from the ledger by them.
- Online payments: when a customer pays twice, or pays an invoice that was voided, the money is on their account instead of
  nowhere. Partial refunds, refunds that fail later and disputes that are lost are booked by themselves. What needs a person
  is listed under Receivables, Online payments. The form of a refund says how much goes back, and sending it twice asks once.
  Midtrans is asked what a notice means before anything is booked. Migration `000206_online_money`; no data changes.
- The menu shows what a person may open, in both languages, and marks the page that they are on. The button for something
  new does the same. It no longer says "development" at the bottom.
- Manufacturing: products shared by companies can be made. An approved recipe that begins later no longer leaves the days
  before it without one, and a new revision can change its materials. Orders of parts such as 0.3 get finished; an order uses
  and returns only the material and the lots that were issued to it; what is left when an order ends goes back or is written
  off. Planning asks for materials of what is really made, counts deliveries under way, open orders and requests, and goes on
  when one product cannot be planned. The schedule goes on after a finished step and keeps the hours of steps planned by hand.
  Exceptions are resolved by what they are about, not by a click that did nothing. What programs send about an inspection is
  kept. Signatures on inspections, nonconformities and actions read the records of quality.
- Manufacturing at size: planning 2,000 products with 5,000 lines of sales orders takes two seconds and no longer runs into
  the limit of a request. A schedule never gives two steps the same machine at the same time, and knows breaks between
  shifts. A lot that is not there is refused instead of replaced by another one. A count at a workplace corrects the account
  of work in progress. Signatures on production orders of the release before show as outdated, as they covered the schedule
  of the steps; the page takes a new one.
- Maintenance: schedules by meter reading can be made, and a schedule has steps with which its work orders
  begin. Work orders take steps, an assignee and dates. Locations and sensors with their alerts have pages. A new
  spare part leads to the list, which shows its stock, not to a page that is not there.
- Quality: complaints can be recorded, handled step by step and turned into a nonconformity or an action;
  they could only be read. Audits move from plan to close with their findings, whose page failed as soon as
  there was one. `/qms/measurements` draws control charts and keeps test equipment and laboratory samples.
- Quality: target, planned, approval and expiry dates were left out when a record was saved, and a wrong date
  was left out without a word.
- `/wms/operations`, `/cmms/dashboard`, `/qms/dashboard` and `/mrp/quality` showed invented data or none. The
  warehouse page picks, packs and ships waves (see [Warehouse operations](guides/wms.md)); the others
  show what is open, late or out of limits in the company. `/documents/workspace` leads to the library.
- Picking: several scanners lost counts of each other, a delivery order named for a task was ignored, and
  goods could be marked as shipped before their delivery order took them out of stock. Scans count only once
  the wave is released, which programs that send JSON have to do first.
- Approved expense claims are posted and paid (`/hr/expenses/payments`, permission `hr.expense.pay`, see
  [expense claims](guides/expense-claims.md)). They stopped at the approval, reached no ledger, and nobody
  could see which were paid. Nothing is posted before a company names the account for it.
- Entries that documents post by themselves carry the branch and the warehouse of the document, so
  dashboards filtered by branch show them; they found freight and payroll only. Where a document leads
  to several branches it names none. Entries of earlier releases are not changed.
- An invoice for an order with a receipt that has a journal and one from before receipts had any is
  divided between them. All of it went to the stock.
- Only one company could keep an accounting month, and its close locked the books of all others.
- A nightly check finds journal entries that do not balance, have no lines, belong to two companies,
  or lie outside their month or after its close; it tells those who close the periods, and a month
  with such entries is not closed for good. The job of that name only wrote a line to the log. Two
  jobs that did nothing (`inventory:revaluation`, `procurement:reindex`) are gone.
- `/portal/app` shows customers, suppliers and employees their own papers, requests for
  quotation, messages and documents. It showed an invented person, invented requests and an
  invented conversation, and most data had no page. Staff invite people, answer messages and
  close access at `/portal/admin`; invitations go by email.
- Delivery orders are made by choosing a sales order and entering quantities; the
  form asked for numbers of database rows. Editing shows the lines and keeps the
  vehicle, tracking number, notes and lines, which it dropped without a word. A
  refused action is no longer shown as a success, and says why.
- 22 SQL statements that PostgreSQL always refused, among them every accounting
  period close, the tax recapitulation, scheduled reports, bank statement
  import, the consolidation refresh, POS terminals and WMS bins. A test now
  plans every static statement in the module against the schema.
- Emailing an AR invoice or a purchase order sent a note without attachment to a
  fixed address. The worker now mails the customer or supplier the document as a
  PDF; drafts and recipients without an address are refused on the spot.
- The new-invoice and new-payment forms of AR posted to an address that only
  answers GET.
- Closing a period: a soft close can no longer reopen a hard-closed ledger, a
  close run can be cancelled and a soft-closed period reopened with a reason,
  and each step is audited.
- A request that names a record of another company, in its address, a form or a
  JSON body, is refused before a module sees it: `404` for the address, `400`
  with an explanation for a form. This closes payroll bank files, documents,
  contracts, bank transactions, projects, warehouse tasks and tax. A form sent
  after the company was changed in another tab gets the same answer, and changing
  the company leads from a record to its list.
- Sales orders, quotations, deliveries and returns were counted per company but
  had to be unique in the installation, so the first one of a month failed in
  every company but one. Requests, purchase orders, receipts, RFQs, adjustments
  and stock takes had a timestamp for a number, and payables one cut off after
  9999. All are now counted by one function, per company where the document names
  one. A number may be skipped when a document is not saved after all.
- Stock adjustments and stock takes with more than one line can be posted, and
  goods receipts, goods returns and production are booked together with their
  journal or not at all.
- Goods added by an adjustment or a stock take were worth nothing. They take the
  cost entered, else the average cost; without either the line is refused. A
  count has a field for the cost of goods the books do not know.
- A cancelled or returned delivery put its goods back into stock at the selling
  price, and a point-of-sale refund at zero. They come back at the cost at which
  they left.
- Sign-in: a session gets a new id when its user signs in, a request that ends late
  does not bring an ended session back, and a new password or a change of the second
  step ends the other sessions. Codes of the second step work once, their secrets are
  encrypted, and there are recovery codes. Wrong passwords and codes are limited by
  account as well as by address, also for invitations and signatures.
- The limit of 60 requests a minute was shared by everybody behind one address, such as
  an office or a row of tills. Signed-in users have 300 each.
- The button for single sign-on on the sign-in page never worked, and is gone, with
  "remember me" and a link for lost passwords that did nothing.
- Approvals: one person could approve twice for two delegates, a policy could name
  people of other companies, a role counted in every company, and a rejection that
  did not reach its document was lost. Reminders of overdue steps were never sent.
  Policies can be written for every module, with several approvals per step, and
  switched off.
- Point of sale: opening the page created a terminal and a session, prices, taxes
  and totals were those the browser sent, and output tax was booked as revenue.
  Cashiers open and close a till with a counted drawer, price and tax come from the
  product data, a payment is saved with its goods and its journal or not at all,
  and a refund reverses both and counts in the drawer that pays it.
- Work in progress was credited by completion and never debited, so its account
  only fell.
- Shipping a warehouse task that is not packed took its goods out of stock before
  refusing. A task without a bin now ships from the warehouse of its wave; before,
  it shipped without touching stock.
- A transfer, and material issued to production, keeps its average cost. The FIFO
  report values the stock at its last receipts instead of its first.
- Held goods cannot be transferred to a warehouse where nothing holds them.
- A customer payment posted no journal, so cash and receivables never moved, and
  voiding a posted invoice left its journal. Both are booked now, and invoices,
  payments, credit and debit notes are saved together with their journal or not
  at all. An invoice with a payment or credit on it can no longer be voided.
- The invoice for received goods debited stock a second time. It settles goods
  received and not invoiced, where a difference in price stays visible.
- Daily exchange rates were never stored: every fetch broke a rule of its table,
  and would have stored the inverse of what the documents expect. Rates are stored
  as the value of one foreign unit in the base currency, and invoices and payments
  in a foreign currency can be posted from the pages.
- Bank statements with amounts such as `1.250.000,75` were refused or read wrongly.
  The import takes both ways of writing, names the line it cannot read, and refuses
  `1.000`, which could be a thousand or one.
- An account that is no longer active takes no new automatic postings; the account
  mapping page counts it as missing.
- Exchange rates can be entered under Finance, Exchange rates (not in
  `v0.10-core`), by whoever holds `finance.fx.override` and may change what all
  companies share. For its day an entered rate goes before a fetched one.
- A receipt of an order in a foreign currency is converted at the rate of the day.
- An invoice made from an order settles the goods received for it instead of
  booking them a second time as an expense.
- Voiding an invoice cancels its tax document in the same step, or refuses both
  when the tax period is locked. Posting or voiding without tax settings no longer
  reports an error (`FIND-037`); the tax page lists the documents that still have no
  record.
- Only the company that had opened a month could record bank transactions and tax
  documents in it.
- Payables aging deducts debit notes.
- Maintenance, quality and some other pages were written for a stylesheet that is
  not loaded. Their columns, cards, buttons, badges and messages are styled now.
- Amounts such as `NaN` or `Inf` were accepted by forms of purchasing, sales, CRM,
  leave, banking and maintenance. Every form takes plain numbers only and says so.
- Text in the audit, payroll, treasury and consolidation files can no longer start
  a formula in a spreadsheet, and negative numbers stay numbers.
- The accounts that automatic journals use can be chosen under Finance, Account
  mapping (not in `v0.10-core`). The page counts what is still missing.
- An online payment is booked with the amount the provider captured instead of the
  balance of the invoice, and by a worker that posts to the ledger. Money for an
  invoice with nothing open is kept as a failed event for somebody to decide.
- Two payments at the same moment can no longer settle a supplier invoice twice.
- Records of one company could be opened, changed or listed from another in
  payables, inventory, bank statements, master data, journals, eliminations,
  consolidation, variance, board packs, documents and work orders. A sweep now
  signs in an administrator of an empty company and tries every seeded record,
  form and list of another.
- Deleting master data that is in use took the records referring to it along; it
  is refused now. Creating or changing a tax always failed.
- `FIND-039` and `FIND-040`, listed as open in the rc.11 notes, are fixed:
  delivery returns work through the routes, and the fulfillment warehouse of a
  sales order line is checked against the company.
- `docker compose --profile full up --build` starts a working worker, and
  `make seed-realistic` runs after `make seed`.
- Journals: duplicates are recognised inside a caller's transaction, a posting
  on the last day of a period is accepted whatever the time, and manual entries
  only take the active company's accounts, periods and dimensions.

## v0.10.0-rc.7 — 2026-08-26

The active `v0.10-core` candidate is the immutable rc.7 tag at commit
`5ed11da8`; it preserves the reviewed `ec65cc0` application baseline and the
`000124` migration ceiling. See the [version history](releases/VERSION_HISTORY.md)
for the candidate lineage. Production certification remains pending.

### Changed

- Retained the exact rc.7 candidate identity across staging, release-check, and
  certification documentation.
- Made release-hygiene checks portable to environments without ripgrep while
  keeping candidate, migration, artifact, and evidence gates fail closed.

## v0.10.0-rc.5 — 2026-08-12 (superseded)

The superseded rc.5 `v0.10-core` candidate retained application baseline
`ec65cc0` and superseded rc.4. See the [release notes](releases/v0.10.0-rc.5.md).
Production certification remained pending.

### Changed

- Retargeted release identity, staging certification, and current-candidate
  documentation to rc.5.
- Preserved rc.4's immutable tag and candidate identities while recording its
  failed E2E route-sweep result.

## v0.10.0-rc.4 — 2026-08-12

This candidate used reviewed application baseline `ec65cc0`. CI run
`31610988259` failed in the E2E route sweep, so rc.4 was not deployed or
certified and is superseded by rc.5. Its annotated tag and candidate commit
remain immutable. See the [release notes](releases/v0.10.0-rc.4.md).

### Changed

- Added exact candidate identity, artifact digest/SBOM, migration-boundary, and
  structured staging-certification evidence requirements.
- Kept the v0.11-finance implementation and migration `000125` outside the
  v0.10-core release line.

## Unreleased

- CMMS/QMS audit fixes (Batch A): `/qms` is served only by the `full` release
  profile, and the CMMS and QMS dashboards require an active company and a module
  view permission. Every CMMS by-id read and write is scoped by company, and
  creates refuse another company's asset, location, parent or task template. IoT
  and predictive writes require the manage permissions.
- CMMS meter-based PM schedules now become due from meter readings and advance
  their next due meter; PM generation is a compare-and-set on the schedule, so
  concurrent runs create one work order. Predictive-alert dedupe is atomic
  (`ON CONFLICT DO NOTHING` on a unique open-alert index).
- CMMS refuses adding or issuing spare parts on completed work orders, rejects
  NaN, Inf and negative hours, costs and quantities, and audits IoT sensors, IoT
  readings, predictive models and new alerts. The log-only
  `fixed_assets.asset.disposed` CMMS handler was removed; those events are now
  acknowledged as unhandled.
- QMS NCR and CAPA status changes follow transition tables and are
  compare-and-set updates. An NCR takes a single disposition, which moves it
  to `DISPOSITIONED`; only a dispositioned NCR can be closed. A CAPA becomes
  `EFFECTIVE` only through the new verify action, gated by `qms.capa.verify`.
  Separation of duties: the detector or creator of an NCR cannot approve its
  disposition and the CAPA owner cannot verify it, so a company needs a second
  user with `qms.ncr.manage` / `qms.capa.verify`
  ([QMS guide](guides/qms.md#separation-of-duties)).
- QMS hardening (Batch B): every NCR, CAPA, audit, finding, supplier,
  inspection, complaint, SPC, ATE and LIMS by-id action is scoped by the
  session company, and inspection, SPC, ATE and LIMS writes require the
  seeded `qms.inspection.execute` / `qms.specification.manage` (or
  `qms.admin`) permissions. The separation-of-duties rules above apply to
  every NCR and CAPA, including ones raised by MRP events.
- QMS numbers NCRs, CAPAs, audits and complaints from `document_sequences`
  (per company and year, continuing after the highest existing number), so
  concurrent creates no longer collide. Every QMS mutation writes an
  `audit_logs` row with the acting user.
- QMS validates supplier ratings (0-100), SPC control limits and sample
  values, audit planned dates, NCR and CAPA source types and NCR severity
  before writing; NCRs raised by `mrp.ncr.requested` without a severity or
  category default to `MAJOR` / `MATERIAL`. The unrouted CAPA and audit
  update paths, which dropped fields, were removed.
- Quality holds (Batch C): `qms_holds` is the single hold table. Under
  `RELEASE_PROFILE=full` (or unset) only, an `ACTIVE` product hold blocks
  outbound stock movements (adjustment documents, delivery confirmation, WMS
  ship, POS sale, MRP component issue, procurement goods return, distribution
  load delivery) and an `ACTIVE` work-order hold blocks MRP completion and
  operation reports; the bounded profiles wire no checker and keep their
  previous behaviour. Holds are listed at `/qms/holds` (`qms.hold.view`) and
  released there (`qms.hold.manage`). Operation-level hold semantics were
  dropped: a work-order hold blocks every operation of the work order
  ([QMS guide](guides/qms.md#quality-hold-enforcement)).
- QMS inspection results (Batch C): posting results marks an inspection
  `PASSED`, or `HOLD` with a hold and an automatic `MAJOR` NCR in the same
  transaction. The NCR records the posting user as detector, so under the
  separation-of-duties rules a second user must approve its disposition.
- QMS CAPAs link to their NCR (`ncr_id`), and an NCR cannot be closed while a
  linked CAPA is not `EFFECTIVE` or `CLOSED`.
- CMMS spare parts can link to an inventory product (of the company or
  shared) and a warehouse of the company; the links are catalogue information
  only and spare-part usage still posts no stock movement.
- Migrations `000144` (hold product/warehouse/lot columns, status check, legacy
  `OPEN`/`MRP` value fixes), `000145` (`capas.ncr_id` with backfill) and
  `000146` (spare-part product and warehouse links) are for the main/v0.11
  line only; the v0.10-core line stays capped at `000124`. The
  [audit data checks](operations/qms-cmms-audit-data-checks.md) list the rows
  `000144` changes or refuses and the CAPAs `000145` leaves unlinked.
- Migrations `000141` (company on ATE results, company foreign keys for SPC,
  ATE and LIMS), `000142` (revoke the CMMS/QMS/documents grant from role 1
  unless it is an admin role) and `000143` (QMS status, severity, source and
  disposition checks, supplier foreign keys) are for the main/v0.11 line
  only; the v0.10-core line stays capped at `000124`. Before its checks,
  `000143` rewrites legacy values that have one safe mapping (empty NCR
  severity/category from `mrp.ncr.requested` to `MAJOR`/`MATERIAL`, empty
  NCR/CAPA source type to `INTERNAL`, MRP inspection statuses
  `PENDING`/`RELEASED` to `PLANNED`/`CLOSED`) and logs the counts; it then
  refuses to apply while other rows violate a check. The
  [audit data checks](operations/qms-cmms-audit-data-checks.md#qms-values-outside-the-000143-constraints)
  list them with a remediation for each.
- **Rollout order for `000138`-`000146`:** run the migrations, then deploy the
  new web (`cmd/odyssey`) and worker (`cmd/worker`) binaries immediately, with
  no window in which old binaries run against the migrated schema. After
  `000141` sets `qms_ate_test_results.company_id` NOT NULL, an old web binary's
  ATE result insert (which sends no company) fails. After `000143`, an old
  worker still stores `mrp.ncr.requested` NCRs with `severity=''`, which
  `chk_ncrs_severity` refuses, so those outbox events retry and dead-letter.
  Drain or pause the worker before migrating if old binaries cannot be
  replaced at once.
- QMS and CMMS list pages (NCRs, CAPAs, audits, supplier quality,
  inspections, complaints, assets, work orders, PM schedules) and the asset
  dropdowns showed no rows when no filter was set; the list queries now treat
  an unset filter as "any". Closing an NCR and linking a CAPA to it are
  serialised on the NCR row, and a CAPA cannot be linked explicitly to a
  closed or cancelled NCR. A quality hold's product, warehouse and lot are
  checked against its company. `000138` composite keys on IoT sensors and
  predictive alerts now cascade on asset delete like their single-column
  keys. MRP `QUALITY_HOLD` record snapshots read `qms_holds`.
- Migrations `000138` (composite company foreign keys for CMMS references),
  `000139` (backfill `next_due_meter` for meter-based schedules) and `000140`
  (unique open predictive alert per sensor/model) are for the main/v0.11 line
  only; the v0.10-core line stays capped at `000124`.
- Added the cumulative `v0.11-finance` roadmap handoff: scoped finance routes,
  verified statement transport, tax/payment/PO forecast readers, exact decimal
  treasury amounts, and durable payment-result/effect idempotency. Production
  certification remains pending.
- Added bounded v0.11 hardening for bank-feed cursor-cycle detection,
  company/scenario-scoped manual/recurring forecast adjustments with exact
  source-line validation, and canonical settlement batch/item binding before
  accounting effects. Provider and staging certification remain pending.
- Added fail-closed forecast freshness warnings and exact source-line visibility;
  treasury payment controls now revalidate policy limits, independent approval,
  duty separation, bank-format identity, and supplier-bank evidence. Calendar/cut-off
  scheduling and legacy-reference backfill remain contract-gated.
- Added payment proposal submission/proposer binding, exact active AP-allocation
  reservation checks, revision approval invalidation, and cross-connection/mixed-artifact
  export guards. Treasury export now also uses an optimistic revision/status compare-and-set
  so stale artifacts cannot mark a concurrently changed batch as exported. Settlement imports
  now bind outbox identity and reject distinct terminal replays; immutable snapshot, artifact
  custody, proposal/review UI, and provider evidence remain open; route-specific scoped
  treasury RBAC is now applied to each payment duty.
- Added profile-gated bank-feed scan/recovery with company settings, consent/status checks,
  stale-run recovery, per-connection leases, stable task IDs, and duplicate-safe enqueue;
  AP matching now rejects cumulative over-invoicing with exact four-decimal quantities.
- Added an atomic PostgreSQL treasury proposal-item insert that locks the AP invoice,
  repeats paid/reserved balance checks (including active draft reservations), and prevents
  concurrent drafts from over-reserving one invoice; the latest forecast read now selects
  the newest run even when it is incomplete.
- Forecast latest-run reads now distinguish a missing snapshot (`404`) from repository
  failures (`500`), and worker payment/provider construction remains confined to the
  `finance-sandbox`/`v0.11-finance` profile while recovery and settlement effects stay
  disabled outside that migration-backed boundary.
- Hardened the Midtrans connector with structured vaulted credentials, explicit
  sandbox/live endpoint selection, injected transport retries, provider status health
  checks, strict webhook validation, monotonic payment transitions, refund/status
  commands, timeout recovery, payout reconciliation, and executable sandbox
  certification coverage.
- Operationalized payment recovery with scheduled provider reconciliation, durable
  unmatched-payment issues and administrator alerts, transactional refund request
  state persistence, connector dead-letter audit/replay records, and Prometheus
  recovery metrics.
- CI now supplies a non-production encryption key for route-dump/server smoke tests,
  aligns reporting and project migrations with the existing BIGINT company/user
  schema, and regenerates the reporting SQLC boundary accordingly.
- The remaining full HTTP E2E blockers and their acceptance criteria are recorded in
  the [HTTP E2E regression guide](guides/e2e-regression.md). The release candidate is
  not certified while that sweep remains red.
- Delivery orders now reserve sales order quantities: open delivery orders
  (`DRAFT`, `CONFIRMED`, `IN_TRANSIT`) count against each sales order line, and
  Create, Update and Confirm refuse a quantity above `quantity -
  quantity_delivered - reserved` (`ErrOverDelivery`, naming the line and what
  remains). A request naming the same sales order line twice is refused
  (`ErrDuplicateLine`). Every delivery writer locks the sales order lines first,
  then the delivery order, then its lines. Existing over-reserved draft or
  confirmed delivery orders fail Confirm until one is cancelled; see the
  pre-deploy check in the [staging deployment guide](STAGING_DEPLOYMENT.md).
  Returns still do not reduce `quantity_delivered`, so returned goods are not
  re-deliverable from the same line (unchanged).
- Sales confirm, cancel, reject and convert now require their own permissions:
  `sales.order.confirm`, `sales.order.cancel`, `sales.quotation.reject` and
  `sales.quotation.convert` (convert also needs `sales.order.create`). Migration
  `000137` grants each to the roles that held the old guard, so the Sales Staff
  role gains confirm, cancel and convert. See the [RBAC reference](reference/rbac.md).
- Customers can be deactivated and reactivated (`sales.customer.delete`);
  customer code suggestions are now the highest existing `CUST-<digits>` code plus one,
  and a duplicate code reports a clear error.
- Stricter sales and delivery form validation: malformed numbers, dates, ids and
  short or mismatched line arrays answer 400 naming the field and line instead of
  silently storing zero values or panicking.
- Sales-order and quotation line and header amounts are rounded half-up to two
  decimals per line.
- Updating a quotation or sales order with an empty posted line list is an
  error instead of deleting the lines and keeping the old totals. CRM zero-line
  quotations cannot be submitted until lines are added.
- Sales-order Cancel is refused when the order has non-cancelled delivery orders
  or delivered quantity.
- Sessions without an active company get 401 on sales and AR routes (the
  company-1 fallback is gone), and sales and AR routes (invoices, payments,
  aging, customer statement, credit notes) are scoped to the session company.
  Products with no company remain usable on quotations and orders.
- Credit notes are refused once payments are counted against the invoice
  balance, and payment allocations are validated under an invoice row lock.
- At most one live (non-VOID) AR invoice per delivery order, and a credit note
  can be created again for a return after the earlier one was voided
  (migrations `000135` and `000136`). Both abort on existing live duplicates;
  run the finders in [Order-to-Cash Audit Data Checks](operations/o2c-audit-data-checks.md)
  before migrating.
- Marketplace order import is parked: `ecommerce.order.created` events are held
  in the outbox and nothing is imported. See the
  [replay runbook](operations/marketplace-import-parked.md).
- Emailing a sales order now sends it to the customer with a PDF attachment
  through the worker, and is refused when the customer has no email address.
- `/delivery` answers 503 (instead of 404) when the inventory service is missing.
- Delivery confirm and cancel, return confirm and cancel, their stock movements
  and their GL postings now commit in one transaction, and multi-line delivery
  orders no longer fail on confirm. Inventory movement codes are now per line
  (`DO-<doc>-C-<lineID>`, `DO-<doc>-X-<lineID>`, `RDO-<number>-C-<lineID>`,
  `RDO-<number>-X-<lineID>`); reports matching the old per-document code must use
  a prefix match. Returns with lines can be read again (`getReturnLines` selected
  a nonexistent column).
- The worker requires `WORKER_SYSTEM_USER_ID` at startup (an active `users.id`);
  see [Worker System User](DEPLOYMENT.md#worker-system-user).

## v0.10.0-rc.3 — 2026-08-10

Self-managed VPS deployment target and release-gate cleanup on top of the
`v0.10.0-rc.2` candidate. See the [release notes](releases/v0.10.0-rc.3.md).
Production certification remains pending.

### Changed

- Removed the obsolete Render configuration, deployment guide, and blueprint test.
- Updated the production release gate to verify the self-managed VPS runbook.
- Documented the VPS deployment target and kept feature certification explicitly
  evidence-based in the authoritative feature matrix.

## v0.10.0-rc.2 — 2026-08-10

Coretax and Indonesian PPh 21 release-test completion on top of the
`v0.10.0-rc.1` candidate. See the [release notes](releases/v0.10.0-rc.2.md).
Production certification remains pending.

### Added

- **Coretax release contract:** Explicit endpoint configuration, fail-closed
  submission/validation, accepted-response handling, and export/validator/GL
  reconciliation coverage.
- **Annual PPh 21 reconciliation:** Versioned progressive annual bands,
  integer-rupiah taxable-income rounding, last-tax-period corrections, and a
  PMK 168/2023 worked-example fixture.

## v0.10.0-rc.1 — 2026-08-10

Release candidate for the post-v0.9.1 platform work. See the
[release notes](releases/v0.10.0-rc.1.md). Production certification remains pending.

### Added
- **Production release gates**: Added a repeatable production build check, a final
  tagged/certified release gate, and a release checklist covering migrations,
  external certification, runtime controls, deployment, and rollback. The candidate
  remains non-production-certified until its evidence gates are complete.
- **MRP compliance hardening**: Added server-generated canonical snapshots with immutable JSONB/hash/version evidence, actor-bound one-time challenges, active policy-role and separation-of-duties checks, password/TOTP reauthentication, retention metadata, and immutable decision/signature/audit guards. Migration `000118` adds the evidence boundary and challenge bindings; downstream staging flows and regulator-specific validation remain planned.
- **Document and CMMS advanced foundations**: Added a durable Asynq OCR task with
  text extraction and search-index updates, persisted collaboration changes,
  tenant-scoped full-text search, retention-expiry to disposition processing, and
  company-checked CMMS IoT readings, predictive-model records, and idempotent anomaly
  alerts. Migration `000117` adds collaboration-change/search constraints and fixes
  the CMMS advanced foreign keys to the existing `assets` table. Scanned-document OCR
  and real ML inference still require injected providers.
- **Finance automation**: Added tenant-scoped treasury batch controls with SQL-backed
  active-item totals, verified bank-feed event inbox processing, database-backed rolling
  forecasts with FX snapshots, and an idempotent finance outbox dispatcher. Live bank-feed
  provider adapters and payment operation handlers remain deployment work.
- **Distribution**: Added authenticated `/distribution` routes for planning horizons,
  load/shipment lifecycle, dispatch, delivery inventory posting, manual routes, and
  transfer orders. Added a database-backed opt-in lifecycle test.
- **Capability status hygiene**: Reclassified advanced documents, CMMS telemetry,
  WMS, portal, POS, marketplace, and project depth as partial or planned where their
  end-to-end workflows are not complete. See the [feature matrix](reference/feature-matrix.md)
  for the current release dimensions.
- **Connector hardening**: Provider transport now has vault-resolved configuration,
  fail-closed production behavior, retry/idempotency controls, deterministic webhook
  replay keys, and contract-test seams. This does not certify every provider or
  channel workflow; development fakes require `CONNECTORS_DEVELOPMENT_MODE=true`.

### Changed

- Consolidated current setup, testing, architecture, and contributor guidance.
- Archived obsolete task artifacts, phase test plans, and duplicate setup guides.
- Added `make docs-check` to validate active documentation links and Make targets.
- Isolated generated SQLC/database types behind repository adapters and local service contracts.
- Standardized safe HTTP error classification and response helpers across affected handlers.
- Documented the repository and HTTP boundary policy in ADR-0014.

## v0.9.1 — 2026-05-28

Enterprise UI/UX overhaul across core operations. See the
[release notes](releases/v0.9.1.md).

## v0.9.0 — 2026-01-11

Sales and Accounts Receivable baseline. See the
[release notes](releases/v0.9.0.md).

## v0.8.0

Board Pack Generator release. See the [release notes](releases/v0.8.0.md).

## v0.7.0

Finance export reliability release. See the [release notes](releases/v0.7.0.md).
