# Backlog

Statuses: `todo`, `doing`, `done <commit>`, `blocked-external` + operator step,
`shelved` + reason. `a=` counts attempts. Evidence paths are from the inventory
at `f7cca74`; confirm before changing anything. Unless an item says otherwise,
its acceptance is: a test that fails without the change, the behaviour reachable
over HTTP or the worker, company and permission checks, and docs in line.

**Security rule:** this repository is public. Items marked `[S]` carry a neutral
title and module only. Rediscover the detail from the code; fix them early.

## Phase 0: baseline and inventory

| Id | Item | Status |
|---|---|---|
| P0-1 | `setup.sh`, state files, baseline gates | done f7cca74 |
| P0-2 | golangci-lint v2 config, pinned in CI and `setup.sh`, findings fixed | done 65a7bde |
| P0-3 | Integration suites: root causes, run all in make and CI, fail on skip. The four older failures (`TestARScope*`, `TestDeliveryStockTxReturn*`, `TestHorizonSchema*`, `TestFXARAPDatabaseIntegration`) pass at `bc3d6be`, sharded and serially in one database | done a0d318c |
| P0-4 | `make seed` then `make seed-realistic` conflicts on `INV-SEED-0001` (`scripts/seed/main.go:1661`: header without lines breaks the GL balance check in phase 18) | done: phase 18 posts only its own companies; both seeds in any order, twice |
| P0-5 | Compose worker exits without `WORKER_SYSTEM_USER_ID`; documented commands alone must give a working stack | done: both documented starts tried. The image build itself is not verified here (the Alpine package host is not reachable) |
| P0-6 | Dev-seed admin lacks permissions served by the app (HRIS scopes, finance payment/forecast/bank feed, p2p exception, rfq) `scripts/seed/main.go:524`; same for `cmd/bootstrap-admin/main.go:147` | done 764728e, 625fa0a |
| P0-7 | Seed roles used by code: procurement_officer, logistics_manager, finance, finance manager, finance user, Purchasing Manager | done 764728e, 625fa0a |
| P0-8 | Module inventory, six read-only passes, recorded below | done |

## Phase 1: known defects

### Access control and tenancy `[S]`
| Id | Item | Status |
|---|---|---|
| S-01 | `[S]` Logistics pages: access control review (`internal/app`) | done 764728e, 625fa0a |
| S-02 | `[S]` Portal invitations review (`internal/portal`) | done 764728e, 625fa0a |
| S-03 | `[S]` Payroll by-id scope review (`internal/payroll`) | done: central check `internal/app/record_access.go`, `TestRealisticRecordsStayInTheirCompany` |
| S-04 | `[S]` Documents by-id scope and ACL enforcement (`internal/documents`) | done: access entries count in lists, pages and changes, except in `v0.10-core` (decision 54) |
| S-05 | `[S]` SSO binding review (`internal/auth`) | doing: the unsafe flow is removed and its addresses lead back to the form; single sign-on itself is to be built with a rule for people of several companies |
| S-06 | `[S]` Banking and accounting route permissions (`internal/app`, `internal/finance/banking`) | done 764728e, 625fa0a |
| S-07 | `[S]` Treasury per-duty permissions (`internal/app`) | done 764728e, 625fa0a |
| S-08 | `[S]` Distribution access control review (`internal/distribution`) | done: company by the central check, own permission and another person for the approval, each status changes once |
| S-09 | `[S]` Freight API route permissions (`internal/freight`) | done 764728e, 625fa0a |
| S-10 | `[S]` Dashboard, analytics and insights scope (`internal/dashboard`, `analytics`, `insights`) | done 764728e, 625fa0a |
| S-11 | `[S]` Operational endpoints and static pages (`internal/app`) | done 764728e, 625fa0a |
| S-12 | `[S]` Contract, scorecard and variance by-id scope (`internal/procurement`) | done: central check `internal/app/record_access.go` |
| S-13 | `[S]` Inventory company scope (`internal/inventory`) | done 594217b |
| S-14 | `[S]` Master data scope and destructive deletes (`internal/masterdata`) | done 1e34d0d |
| S-15 | `[S]` Portal chat, offers and document status scope (`internal/portal`) | done 764728e, 625fa0a |
| S-16 | `[S]` Scoped role assignment and access-review effects (`internal/rbac`) | done: one set of rules in `internal/access`, for the pages and the older addresses |
| S-17 | `[S]` Session lifecycle review (`internal/shared`) | done: `internal/shared/session.go`, 000166 (`TestSessionsEnd*`, `TestNobodyChooses*`) |
| S-18 | `[S]` POS price, session and view/manage review (`internal/pos`) | done (price, tax and totals from the server; `pos.sell`; own session)  |
| S-19 | `[S]` Projects write scope (`internal/projects`) | done: every change takes `projects.manage`; the workflow itself is F-20 |
| S-20 | `[S]` Export cell escaping in audit and payroll CSV (`internal/audit`, `payroll`) | done: `TestCSVCellsAreNeutralised` |
| S-21 | `[S]` MRP hold release and JSON signing parity (`internal/mrp`) | done: the permissions of quality on both |
| S-22 | `[S]` Approval engine: approver company, self-approval (`internal/approvals`) | done: policies by company 8935ce1; company, role scope, delegation and self-approval in `internal/approvals/repository.go` (000165, `TestNobodyApproves*`, `TestARoleApproves*`) |
| S-23 | `[S]` Reporting compiler operator validation (`internal/reporting`) | done: a fixed list of comparisons, quoted names, no statement without a source |
| S-24 | `[S]` MFA secret storage and recovery (`internal/auth`) | done: `internal/signin`, recovery codes, operator reset (`TestTheSecondStep`) |
| S-25 | `[S]` User lists scope (`internal/users`, `hr`, `approvals`) | done: people of the active company; the lists of approvers were limited with S-18 |

| S-26 | `[S]` AP company scope (`internal/ap`) | done d86a436 |
| S-27 | `[S]` Close, board pack and variance scope (`internal/close`, `boardpack`, `variance`) | done 2800dab, 377a3cf |
| S-28 | `[S]` Tax and bank statement by-id scope (`internal/tax`, `internal/accounting/banks`, `internal/finance/banking`) | done: central check `internal/app/record_access.go` |
| S-29 | `[S]` Journal, account, budget, elimination and consolidation scope (`internal/accounting`, `elimination`, `consol`) | done: budgets belong to a company (000170) |
| S-30 | An order whose approval was rejected cannot be freed: no reject route and the inbox entry is not reused; the repeater of an approval is recorded as its approver (`internal/approvals`) | done: decisions that did not arrive are repeated from the list, in the name of whoever took them (`TestADecisionReachesItsOrder`) |
| S-31 | Cross-docking accepts a receipt without a company (`internal/wms`) | done: the receipt has to carry the company |
| S-32 | Codes of branches, warehouses and other master data are unique in the installation, so a second company cannot have a branch `HQ` (000001 `branches_code_key`); belongs to Phase 2 | todo |
| S-33 | Styles of single pages apply everywhere: `analytics.css` aligns every cell of `.table-responsive` to the right, `close.css` and `login.css` restyle headers, cards and form labels. Mark numeric columns, then scope the rules; belongs to Phase 5, interface | todo |
| S-34 | Rights for one branch: `rbac_user_role_assignments.branch_id` exists, but `v0.11-finance` does not serve `/branch/select` and the other profiles ignore the branch. No longer offered; existing rows count for the company. Belongs to Phase 2 | todo |
| S-35 | The language of a page is chosen by a script that cuts every text at " / " (`localizeBilingualContent` in `web/static/js/main.js`), so a name such as "Kabel / Wire" is shown in part. Texts of the templates are checked (`TestValuesAreShownInBothLanguages`); values need the choice on the server. Belongs to Phase 4, locale | todo |

### Sales, finance and accounting
| Id | Item | Status |
|---|---|---|
| F-01 | AR invoice email goes to a fixed address and claims an attachment (`internal/ar/handler.go:344`); same defect in PO email (`internal/procurement/handler.go:422`) and overdue scan (`jobs/scheduler.go:58`) | done dc0add2, 7378ff1, 8935ce1 |
| F-02 | `internal/accounting/journals/repository.go:139` checks pgconn v1 errors; review callers, especially `postTx` | done 0d65782 |
| F-03 | AR and CRM amounts accept NaN/Inf (`internal/crm/handler.go:157,220`, `crm/service.go:69`) | done: `TestNumbersAreParsedInOnePlace`, `TestAnAmountIsANumber` |
| F-04 | Close run can never reach CANCELLED | done 2800dab |
| F-05 | Fixed assets: disposal/soft-close race, second pool connection under a row lock, category validation, stale source link aborts depreciation run | done 0d65782 |
| F-06 | Journals: void/reverse offered on a reversed entry, void skips hard close, dimension lists by company | done 0d65782 |
| F-07 | FIND-039 and FIND-040 are already fixed (`internal/delivery/orders/repository.go:765`, `internal/sales/orders/service.go:100`); correct the docs that list them open | done: noted in `docs/CHANGELOG.md`; the release notes that list them are records and stay |
| F-08 | Materialized views are never refreshed at runtime; `RefreshFinancialViews` has no caller (`jobs/fin_views_refresh.go:11`) | done c980b38: `monthly_results` and `monthly_cash_flow` are plain views on the ledger, 000177; `TestAnalyticsReadTheLedger` |
| F-09 | `consol:refresh` runs DELETE/INSERT on a materialized view and needs a period state nothing sets (`sql/queries/consol.sql:21`) | done: the statements read the ledger, with names, currencies, signs, earnings and a list of unmapped accounts (`TestAGroupAddsUpItsMembers`, `internal/consol/statements_test.go`); 000174; decision 62. Pages for groups and mapping are F-51 |
| F-10 | Dashboard KPIs use missing columns and hide the errors (`internal/dashboard/service.go:89-150`) | done 764728e |
| F-11 | Overdue invoice scan selects missing columns (`jobs/scheduler.go:31`) | done 2800dab |
| F-12 | AR/AP aging in analytics needs a month-end `as_of` the view never has (`sql/queries/analytics.sql:29`) | done c980b38: one query per side for any day (`sql/queries/aging.sql`), also behind the two ageing pages, whose buckets were named one step too old; `TestWhatIsOwedOnADay` |
| F-13 | AR payments post no cash journal (`internal/ar/service.go:726`); captured amount ignored for online payments (`ar/events.go:87`); worker AR service lacks ledger, tax, FX and audit wiring (`cmd/worker/main.go:625`) | done: 000154, `TestReceivablesMatchTheirControlAccount`, `TestOnlinePaymentsRecordWhatWasCaptured`; Stripe events carry no order id and are still refused |
| F-14 | Analytics PDF sends a unit-less `waitDelay` (`internal/analytics/export/pdf.go:56`) | done, checked with Gotenberg in `make live-check` |
| F-15 | Period validation at start-up queries a missing column (`cmd/odyssey/main.go:161`) | done 2800dab |
| F-16 | Delivery edit loads no lines and drops changes; creation needs an id the UI never shows; returns restock at sales price (`internal/delivery/orders/service.go:479,946`); failures flash as success (`handler.go:402`) | done: a sales order is chosen and its lines are filled in, editing keeps every field and line, refusals are errors with a reason; the restock cost was fixed with F-22 (`TestADeliveryFromTheFormToTheReturn`) |
| F-17 | Sales: line-item scripts collided, no order email button, credit limit / quotation validity / inactive customer unenforced; forms asked for numbers of rows and lost what was typed | done with the commit of this row: `cmd/odyssey/sales_forms_integration_test.go`, `internal/sales/orders/credit_test.go` |
| F-18 | CRM: reminders that failed or were late already stood in front of the queue for ever, errors were not explained, no pages for contacts, leads and opportunities could not be corrected, DISQUALIFIED unreachable, times read as UTC; also: a returning contact was a dead end, owners and products were numbers of rows, and `crm.manage` of another company counted under `v0.11-finance` | done with the commit of this row: `cmd/odyssey/crm_integration_test.go`, `internal/crm/pages_test.go` |
| F-19 | POS: warehouse query uses a missing column (`internal/pos/handler.go:94,568`), empty device config 500 (`repository.go:80`), payment/refund not atomic with stock and ledger (`handler.go:259-402`), tax booked as revenue (`internal/integration/hooks.go:183`), variance ignores refunds, no UI for sessions/refund | done (`internal/pos/till.go`, 000164, `TestTheTill*`)  |
| F-20 | Projects: timesheet status never selected so the workflow always fails (`internal/projects/repository.go:43`); no read routes or member management; mock Gantt | done: pages and one service for projects, tasks, members, milestones, schedule and hours (`TestAProjectFromPlanToApprovedHours`, `TestHoursAtTheSameTime`); employee allocations and project expenses still have no page, see F-47 |
| F-21 | Portal: profile save uses missing columns (`internal/portal/handler.go:67`), invitees get no company, mock data on `/portal/app` | todo |
| F-22 | Posting fails on the last day of a period: `time.Now()` compared with a midnight end date (`internal/accounting/journals/service.go:75,137`) | done 0d65782 |
| F-23 | Voiding a posted AR/AP invoice posts no reversal, and a part-paid invoice can be voided (`internal/ar/service.go:558`, `internal/ap/service.go:503`) | done: `TestReceivablesMatchTheirControlAccount`, `TestPayablesMatchTheirControlAccount` |
| F-24 | Soft close on a HARD_CLOSED period reopens it (`internal/close/service.go:172`) | done 2800dab |
| F-25 | Most journals carry no company (see phase 2) | done, 000175, 000176, 000178, 000179; reviewed, last findings fixed in 764695a |
| F-26 | FX: stored rate direction disagrees with `CalculateBaseAmount` (`internal/fx/exchangerateapi.go`); web AR/AP have no resolver (`cmd/odyssey/main.go`); realized FX journals use actor 0 (`internal/ar/fx_payments.go`); revaluation never built | doing: direction, provider, receipts and the resolver of the pages done (`TestProviderRatesAreWorthInTheBaseCurrency`, `TestFetchedRatesCanBeStoredAndUsed`, `TestAnInvoiceSettlesWhereItsGoodsAre`); the user of realized FX journals and period revaluation open |
| F-27 | Credit note, debit note and AP payment journals post after commit without retry (`internal/ar/credit_note_service.go:197`, `internal/ap/debit_note_service.go:88`, `internal/ap/service.go:727`) | done for credit notes, debit notes and payments; tax is still recorded after the commit (F-40) |
| F-28 | GRN-backed AP invoice debits inventory again, GRIR never clears (`internal/integration/hooks.go`) | done: `TestPayablesMatchTheirControlAccount`; a page to clear price differences belongs to purchase-to-pay (Phase 3) |
| F-29 | Bank transfer always fails without a source id (`internal/finance/banking/service.go:210`); account pickers inert; statement import fails on deposits (`sql/queries/accounting_banks.sql:44`) | done: one transaction for entry, journal and audit; exact amounts and rates; statements are checked, imported, posted, matched (`TestMoneyMovesBetweenBankAccounts`, `TestAStatementIsCheckedImportedAndPosted`, `TestMoneyThatWasRecordedBeforeCountsOnce`); migration 000172. The older importer was repaired in `2800dab`; what is left of it is F-48 |
| F-30 | Balance sheet omits current earnings, no year-end close; trial balance opening fixed at 0 (`internal/accounting/accounts/repository.go:92`) | done: earnings of this and earlier years in the equity, opening balances from the fiscal year of the company (000173), base currency (`TestReportsOverTwoFiscalYears`); decision 60. The consolidated statements still read one month, see F-09 |
| F-31 | Periods are unique by date across companies (000004) | todo |
| F-32 | Elimination posting uses a random source id and three commits (`internal/elimination/service.go:133`) | done: one transaction with a lock on the rule, one id per run, exact amounts, refused when the balances moved since the simulation, and a way back (`TestAnEliminationIsForGroupsOfBothCompanies`) |
| F-33 | AP matching: quantity compared with the PO rather than the receipt, resolved exceptions never postable, `from-grn` and `from-po` drafts skip matching, tax always 0, no policy UI (`internal/ap/matching.go:89`) | done with the commit of this row: compared per product with what arrived and was billed; what the supplier billed can be entered; a second person accepts differences; policy page; input tax in the ledger (decisions 75-77). Not in it: matching again by itself when goods arrive |
| F-34 | AR invoice and payment forms post to a GET-only path (`web/templates/pages/ar/ar_invoice_form.html:14`); detail page has no post, void or email action | doing: forms and actions done dc0add2; voiding a posted invoice waits for F-23 |
| F-35 | Chart of accounts create/edit links 404 and no write service; no budget or account-mapping UI | done: accounts, the account mapping and budgets have pages |
| F-36 | Variance rule without thresholds breaks its pages (`internal/sqlc/variance.sql.go`); report schedules page errors once a schedule exists; schedule enable is a no-op | done 377a3cf |
| F-37 | Period policy documents reopen, override and nightly GL integrity that do not exist (`jobs/gl_integrity.go:9`) | todo |
| F-40 | Tax documents are recorded and cancelled after the invoice is saved (`internal/ar/service.go`, `internal/ap/service.go`), so a failure leaves an invoice without one | done: cancelled in the transaction of the void, recorded by an outbox that the tax page shows (`TestAVoidTakesTheTaxDocumentAlong`) |
| F-41 | Payments cannot be reversed: no void for `ar_payments` or `ap_payments` | done, `internal/finance/reversals`, 000181; reviewed, findings fixed in 0002014 |
| F-42 | Partial payments of a foreign invoice at fractional rates can leave a cent on the control account; the last one should take the rest (`internal/integration/fx_payments.go`) | done, `fx.TakeLeftover`; reviewed |
| F-43 | Stripe and the mock provider send payment events without an order id, so they are never booked (`internal/connectors/providers`) | done: a payment is booked for the document of its intent; review open |
| F-44 | An order with one receipt that has a journal and one that has none puts its whole invoice on stock (`internal/integration/hooks.go` `goodsAccount`); only orders that span the upgrade to 000161 | todo |
| F-45 | Exchange rates cannot be entered on a page, although messages ask for it | done: `/accounting/exchange-rates`, `TestARateCanBeEntered` |
| F-46 | POS: card and bank payments stay on the till account until a settlement exists; drawer differences post no journal; no return of single lines; no list of sessions and tickets (`internal/pos/till.go`) | todo |
| F-47 | Employee allocations and project expenses (`/projects/{id}/resources`, `/expenses`) are stored and shown nowhere; expenses should be claims of HR with a project, and allocations part of the plan. Belongs to Phase 4, projects | todo |
| F-49 | An edit page that was opened before a colleague saved overwrites what they changed. Delivery drafts refuse it now (`Seen` in `internal/delivery/orders/dto.go`); quotations, sales orders, purchase orders, requisitions and master data still have to be checked. Belongs to Phase 2, concurrency | todo |
| F-50 | Pages of journals, bank statements, fixed assets and the stock valuation printed a fixed "IDR" | done with the commit of this row: `TestPagesNameTheCurrencyOfTheirMoney`. Payroll and the HR dashboard are in rupiah |
| F-51 | Consolidation groups, members, group accounts and the mapping of accounts exist only through the seed. They need a page (`finance.manage_consolidation`), with a suggestion by account code. Belongs to Phase 3, consolidation | todo |
| F-52 | The account mapping has one account for the whole installation, so companies with a chart of their own cannot post automatically: the ledger refuses an account of another company. `account_mappings.company_id` exists, but its unique key is `(module, key)`. Belongs to Phase 2 | todo |
| F-53 | Automatic postings name no branch, so the branch filter of the dashboards finds only freight and payroll. The warehouse of the document leads to one (`internal/integration/company.go`) | todo |
| F-54 | A second `make seed-realistic` doubled ten tables, among them the allocations of supplier payments, and `scripts/seed/realistic/verify.sh` failed beside the data of `make seed`, on an old name of a posting and on exchange rates that go on until today | done with the commit of this row: 106 of 106 checks after `make seed` and two runs, and planted errors are found |
| F-55 | Bank import, low: a number that starts again at 1 in every file, `1,500` with a missing cell, daily files with two-digit years of the 24th to 26th, phrases under titles that are not known (the preview warns) | todo |
| F-56 | Tax documents and withholding of invoices in a foreign currency are recorded with their amounts as if they were rupiah (`internal/tax/repository.go`, `ROUND(i.subtotal)`). They need the rate of the invoice, or that of the tax office, which is the owner's policy | done with the commit of this row: rate of the invoice (decision 79), corrections in open periods, recap by document |
| F-57 | What is withheld from a supplier is in the tax ledger only: the journal of the payment credits the whole amount to cash, and no liability is posted, so the reconciliation of the tax page never agrees (`HandleAPPaymentPosted`, `Recap`) | done with the commit of this row: withheld in the payment itself, with journal, tax record and tax ledger, also in treasury settlements |
| F-58 | Withholding at the payment was never recorded: the statement ran while the rows of another were read ("conn busy") | done with F-41; the worker records what is outstanding |
| F-59 | Low, from the third review: what a payment leaves unallocated is on no page, so ageing and ledger differ by it (G1); a sentence on the ageing page about payments dated before their invoice (G2); an old manual entry with a line on an account of another company is in the books of one with one side only (J1) | todo; G1 is done with F-71 |
| F-60 | Nobody sees parked events, open payment issues and dead letters without SQL. They need a page with "try again" (`outbox_events`, `payment_reconciliation_issues`, `connector_dead_letter_events`, `PaymentReconciliationService.ReplayDeadLetter`). Belongs to Phase 3, operations page | todo |
| F-61 | Low, from the review of reversals: an invoice worth less than half a cent is booked at a rate of 1 (`internal/integration/ar.go` `baseRate`); a note smaller than the rounding of its invoice is refused (customers) or posts nothing (suppliers); a posting accepts a period that is closed while it runs, LOCKED is refused | todo |
| F-62 | High, review of 0e3422f: online payments. A refund whose notice comes late is stored but not booked; a payment after a refused card is not looked up; a cancellation after the capture stays booked; days of Midtrans settlements and refunds; the lookup is held up by links that nobody opened; the page after paying asks customers to sign in | done with the commit of this row, together with bank transfers that Midtrans takes back after the settlement |
| F-63 | High, review of 0e3422f: addresses entered in connector settings could lead into the network of the server, and the answer was shown | done with the commit of this row: `connectors.HTTPClient`, more reserved ranges in `shared/outbound.go`, only the message of the provider is shown |
| F-64 | Medium, review of 0002014: revaluation counts paid invoices without allocations as open (`internal/fx/revaluation_repository.go:44`) | done with the commit of this row |
| F-65 | Medium, review of 0e3422f: a second payment for an invoice, or one after it was voided, is parked; nobody sees parked events; a refund that fails later is not reported; a part refunded by hand plus the rest from the provider reverses all; failed starts leave an open payment | todo |
| F-66 | Low, reviews of 0e3422f and b94edf5: a notice of Midtrans that takes money back is believed without asking, although its signature does not cover the status; issues that a notice opens alert nobody (F-60); the settings page offers Midtrans in profiles without its callback; the confirmation of a refund does not name the amount and a double click makes two; `event_type` in the changelog. Done: error texts with invalid bytes, address ranges, UGX and ISK at Stripe, links that never started, the order of an upgrade in `docs/guides/payment-recovery.md` | todo |
| F-67 | Medium: an amount typed with a thousands separator, `30.000`, is read as 30 (`shared.ParseAmount`, every form). Money with three digits after a single separator has to be refused or understood | done with the commit of this row: refused for money (`shared.ParseMoney`); quantities keep three decimals |
| F-68 | Medium, from the review of 6b768c2: the profile `v0.10-core` has no page to see why an invoice differs and none for account mappings (`ap.invoice.tax_input` is missing in the staging base seed); tax rates of old orders follow the table `taxes`; an order without a company is not locked ; a line that is free in the order (10 and 1 free) always needs a second person | todo |
| F-69 | High: no page sets up tax: rule versions and rates with a second person who reviews them, tax codes, withholding types, company identity, number ranges and accounts are SQL only, although `tax.config.manage` exists (`internal/tax/handler.go`) | done with the commit of this row: `/tax/settings` for identity, accounts, numbers and reviewed rules |
| F-70 | High for shops: sales at the till have output tax in the ledger and no tax document (`HandlePOSSalePosted`), so their tax periods cannot be locked. Needs the summary document for retail that the owner's tax adviser wants | done with the commit of this row: `TestSalesAtTheTillAreReportedInTotal` |
| F-71 | Medium: goods that go back after their invoice was paid cannot be credited: the debit note is made and cannot be posted, as nothing is open on the invoice. Needs a credit with the supplier that a later payment or a refund uses (`PostAPDebitNote`); the same on the sales side | done with the commit of this row, in the currency of the company: `TestMoneyThatSettlesNoInvoice`; rest in F-78 |
| F-72 | Low, from the review of 2a67760: invoices that a release before 000187 voided in a later month have the tax of the void in the original month and the journal in the later one; query in the operator handoff. Only for installations that used the tax module | todo |
| F-73 | Medium: types withheld with the invoice (`recognition_event` INVOICE) are not offered, as no posting of their liability exists; a payment without the tax number of the supplier is refused rather than withheld at the higher rate; credits after the tax was withheld do not give it back | todo |
| F-74 | Low: `make seed` leaves the accounts of payables and receivables unmapped, so posting asks for them first; only `make seed-realistic` sets them (`scripts/seed/main.go`) | done with the commit of this row |
| F-75 | High for filing: "Export Coretax XML" writes an XML of our own (`internal/tax/export.go`), not the template of the tax office, needs a schema that only SQL can enter, and covers output VAT only; numbers of tax invoices follow the scheme before Coretax. Build the official templates for output tax invoices, returns and withholding slips from their published schema (its host is not reachable here), with a page for the schema; `CoretaxService` is not wired up | todo |
| F-76 | Medium, sandbox only: a transfer to a supplier that a provider sends back cannot be booked. The state machine allows nothing after `SETTLED` and the reversal page refers to the provider (`internal/finance/payments/coordinator.go`), also: after `PARTIALLY_SETTLED` only `SETTLED` can follow, so an item whose rest never comes stays reserved (from the review of 2173544). With the settlement worker of phase 3; tests with a returned transfer and with a rest that never comes | todo |
| F-77 | Low: deleting an approved tax rule that has not begun loses the end that somebody had entered for the one before; stopping a range of invoice numbers loses their width, so the numbers that were used can be registered again with another split (never issued twice: unique index) (`internal/tax/settings.go`) (from the review of 2173544). The end and the width are kept, tests | todo |
| F-78 | Medium: unused money (`internal/finance/credits`) works only in the currency of the company: a note for a paid invoice in a foreign currency is refused, as its parts have other rates and revaluation does not know credits; the same after tax was withheld with the payment (needs a correction of the withholding slip, F-73), and money that a provider settled cannot be paid back in part (F-65) | todo |
| F-79 | Low: automatic journals take their day from UTC (`time.Now().UTC()` in `internal/integration/hooks.go`), so in Indonesia a sale before 07:00 on the first of a month is in the month before; tax records follow the same day. With the timezone of a company (Phase 4) | todo |
| F-80 | Low, from the review of 1511b4b: money of a payment that is dated after today was moved on the day of the database, before the payment itself | done with the commit of this row: `TestMoneyThatSettlesNoInvoice` |
| L-25 | Low: serial numbers are unique across products and companies (`inventory_serials_serial_number_key`), so a number that another company uses is refused; with L-20 | done with L-20 |
| L-26 | (was a second L-24) The other forms that take numbers of rows should use `internal/masterdata/choices` and `features/lines` (quotations and sales orders do since F-17): stock adjustments, transfers and counts, contracts, returns, deliveries. Deliveries and the till should let people name lots and serial numbers, and warn about expired ones; production a number for the lot it makes (`produced_lot_id` needs a lot that exists) | todo |
| L-27 | Low: a company could choose to refuse expired lots on deliveries and at the till, and get a daily notice of lots that expire soon; a quality hold on a lot does not follow it to another warehouse (`qms_holds.lot_id` is the row of one warehouse); two returns of one movement at the same moment into different warehouses can credit a lot with more than left from it (only the trail is off; locking the movement could deadlock) | todo |
| L-28 | Low, from the review of 708cb2c: a return of goods whose foreign receipt an earlier release did not convert leaves a difference between stock and goods received and not invoiced, as its invoice went to stock (`HandleDebitNotePosted`); returning pieces one at a time can leave a cent; a return whose goods are in another warehouse only says that there is not enough stock | todo |
| F-48 | `/accounting/banks/statements` is a second importer: it takes the first bank account of the company (`internal/accounting/banks/repository.go` `BankAccountIDForCompany`), does not know what was imported before, and confirming it changes no transaction. ADR-0006 wants one path. It belongs to the certified `v0.10-core`, so the addresses have to stay. A reconciliation cannot be taken back in either. `Known` compares its rows with those of `/finance/banking` only | todo |
| F-38 | Treasury settlement marks SETTLED without AP payment or ledger (`cmd/odyssey/main.go`); bank feeds have no connection route | done with the commit of this row for settlements: confirming an exported batch records a payment for each supplier; batches have an API and no pages, and bank feeds no route: both belong to Phase 3 |
| F-39 | AP payment balance checked outside the transaction (`internal/ap/service.go:578`); aging ignores debit notes; customer statement has no filter | done: balance checked under a lock; ageing deducts notes; a statement per customer and period with opening and closing balance, `TestAStatementOfACustomer` |

### Inventory, procurement and logistics
| Id | Item | Status |
|---|---|---|
| L-01 | Inventory sync always queued for company 1 and requires connector values that do not exist (`internal/integration/hooks.go:441`, `internal/connectors/service.go:466`) | doing: the queueing that could never succeed is gone; a sync of available quantities with a product and location mapping belongs to the connector work of Phase 3 |
| L-02 | Freight records the company as actor (`internal/freight/service.go:208,219,272,324`, `gl_posting.go:264,345,367`) | done: the person who acts is recorded (`TestStatusTransition_InvoicedToPaid`) |
| L-03 | Stock take and adjustment reuse one transaction code per line, so 2+ lines never post, and the ledger entry of line 1 survives (`internal/inventory/service.go:665,834`) | done: `TestAnAdjustmentPostsAllItsLines`, `TestAStockTakePostsTheLastCountOfEachProduct` |
| L-04 | Numbering clashes: `ADJ/YYYYMM/nano%1000`, nano-based PR/PO/GRN/ST numbers, unlocked MAX+1 for returns (000041:185), CMMS work orders COUNT+1; use `document_sequences` per company | doing: one locked generator (000152 to 000160) for sales, purchasing, stock, payables, receivables and maintenance; shipments, trips and customer codes keep their own |
| L-05 | PR-based purchase orders always have price 0 (`internal/procurement/service.go:237`) | done with the commit of this row: prices and taxes are entered with the order, last ones proposed |
| L-06 | GRN posting commits per line and posts to the ledger after commit (`internal/procurement/service.go:514-566`) | done: `TestAReceiptIsPostedWholeOrNotAtAll`, `TestSimultaneousReceiptsAllCount` |
| L-07 | Positive adjustments and stock-take gains are valued at zero (`internal/inventory/service.go:664,835`); FIFO valuation inverted (`service.go:890`) | done: 000161, `TestFoundGoodsTakeTheCostThatIsStated`, `TestAdjustmentTakesItsCostFromStock`, `TestFIFOValuesTheStockAtItsLastReceipts` |
| L-08 | Transfers are two transactions, use a typed unit cost and skip holds (`internal/inventory/service.go:376`) | done: `TestATransferKeepsTheValue`, `TestTransferRespectsHolds` |
| L-09 | Reorder requests always fail over HTTP (`cmd/odyssey/main.go:319`) | done 594217b |
| L-10 | Procurement audit never stored: actor 0 (`internal/procurement/service.go:902,530`) | done 81b7a25 |
| L-11 | Contracts: create fixed in a0d318c; still no submit route, JSON-only, templates never rendered, scorecard and expiry jobs are TODO, variances never checked on PO approval (`internal/procurement/contracts_integration.go`) | doing |
| L-12 | Purchase returns have no routes (`internal/procurement/service.go:616`) | done with the commit of this row: `TestGoodsGoBackToTheSupplier` |
| L-13 | Logistics: `logistics.NewHandler` never built, trip completion skips effects (`internal/logistics/service.go:262-437`), dead links, forms without tokens, invoice button posts nothing | doing: rate card form, form tokens and dead links done; `logistics.NewHandler`, trip effects and the invoice button open |
| L-14 | WMS: wave and bin creation use a missing column (`internal/wms/handler.go:123`), ship never deducts stock (`repository.go:50`), `/wms/operations` is mock data | doing: columns fixed, shipping posts stock with the status (`TestOnlyAPackedTaskIsShipped`); picked goods of a delivery order and the operations page open |
| L-15 | Distribution: 500 for unknown ids and holds, unlocked approval, loads stuck in DISPATCHED (`service.go:368`), some rule types block every load (`service.go:331`). A load stays DISPATCHED for good when one shipment fails after its status has changed: check service and shipments first, or do all in one transaction | done: one transaction for load, shipments and stock, reasons for refusals, 404 for unknown ids, vehicle rules asked at dispatch, rules can be switched off (`TestALoadMovesAsAWhole`) |
| L-16 | Freight ledger posting never wired; account codes used as ids (`internal/freight/gl_posting.go:49`) | todo |
| L-17 | Procurement UI: no PR submit or list, no GRN post button, no PO reject, one-line forms, dead detail links, no navigation | done with the commit of this row: requests with list and submit, orders with their page, editing, rejection, cancelling and closing, receipts from an order; lines by code or name; also receipts without serial numbers, which the form could never save |
| L-18 | `inventory:revaluation` and `procurement:reindex` only print and are never enqueued (`jobs/`) | todo |
| L-19 | UI and seed create suppliers/products without company, which RFQ and WMS then reject | doing: UI stamps the company 1e34d0d; seed still creates shared products and suppliers |
| L-20 | Outbound stock never reduces `inventory_lots.qty_on_hand` and never releases a serial (`internal/inventory/service.go`), so lots only grow | done with the commit of this row: `TestGoodsLeaveByLot`, `TestLots*`, `TestSerialNumbersSayWhereAPieceIs`; plan reviewed |
| L-21 | Issuing material posts no journal while completion credits the WIP account, so WIP only goes down (`internal/mrp/production.go`) | done: `TestProductionReachesTheLedger` |
| L-22 | Distribution loads post stock line by line, apart from their status (`internal/distribution/service.go:439`); use `PostAdjustments` in one transaction with the load | done: see L-15 |
| L-23 | `CreateReorderRequests` opens a second connection inside its transaction and is not atomic (`internal/inventory/service.go`) | done with the commit of this row: one transaction, less what is on its way |
| L-24 | Every `make seed` adds the lines of the seeded orders and receipts again | done 2c58fe9, 209bc5f: a seeded database is left alone, `TestSeedingAgainChangesNothing` |

### Platform, quality and manufacturing
| Id | Item | Status |
|---|---|---|
| Q-01 | Approval escalation unscheduled; `EscalationHours` never set; dedupe key ignores the step (`internal/approvals/service.go:134`, `handler.go:224`) | done: `approvals:remind_overdue`, hourly (`TestOverdueStepsAreRemembered`) |
| Q-02 | Approval policy form covers only PO and LEAVE and lacks company/escalation/quorum fields; no edit or deactivate | done: page for every module, quorum, reminder and switching off (`TestAPolicyIsWrittenOnThePage`) |
| Q-03 | Connectors: disabled is not enforced (`internal/connectors/outbox_worker.go:112` and others) | done: a disabled connection sends and takes nothing, enabling asks the provider; review open |
| Q-04 | Connector webhooks and API-key POSTs are refused by CSRF middleware (`internal/app/middleware.go:170`) | done 764728e, 625fa0a |
| Q-05 | BI export never enqueued; `awss3` missing from the catalog (`jobs/bi_export.go:24`) | todo |
| Q-06 | Connector secret column VARCHAR(255) and 160-byte UI cap (000087, `internal/connectors/http_handlers.go:32`) | done, 000182; review open |
| Q-07 | PDF errors drop Gotenberg's message (`report/gotenberg.go:77`) | done: the reason is part of the error (`TestRenderHTMLSaysWhatWasWrong`) |
| Q-08 | Audit: tie-breaker, CSV bound, "to" day excluded, actor filter by id only (`sql/queries/audit.sql`, `internal/audit/http/handlers.go:204`) | done: whole last day, stable order, actor by a part of the address, export of at most 100,000 rows (`TestAuditTimelineFilters`) |
| Q-09 | Payment events: intent committed before the outbox event (`internal/connectors/inbox_processor.go:112`), recovery publishes none (`reconciliation.go:252`), Stripe captures lack the order id, "Pay Online" form broken | done: one transaction per notice, recovery books as well, payment links on the invoice (`TestCustomersPayOnline`); review open |
| Q-10 | Outbox claim takes no lease; unhandled events marked published (`internal/outbox/dispatcher.go:87,131`); webhook batch abort (`internal/api/webhooks.go:98`) | done, 000182: events are leased and wait after a failure, unhandled ones are parked, a webhook fails alone; review open |
| Q-11 | CMMS: spare-part detail route missing (create redirects to a 404), meter PM impossible from the UI, mock dashboard, uncalled location/task/alert services | todo |
| Q-12 | QMS: audit page template errors (`audit_detail.html:64,107`), list filters treat zero as a value (`sql/queries/qms.sql:321,346`), dropped dates, mock dashboard, complaints read-only, ATE registration unreachable | todo |
| Q-13 | Documents: library and ACL lists always empty (`sql/queries/documents.sql:99,236`), status button without route, no review UI, disposition unreachable, no numbering rule for new companies, approval metadata not stored | doing: lists, numbering, review, signing, publishing, archiving and approval data done; open: pages for retention policies, legal holds and disposal, which still run as user 1 |
| Q-14 | MRP: draft signature not stale after approval (`internal/mrp/canonical_snapshot.go:204`), inactive policies unmarked, `approver_roles` default (000118) | todo |
| Q-15 | MRP pages: scripts blocked by CSP and missing CSRF header, JSON tags missing, split query fails (`internal/mrp/handler.go:466`), scheduler breaks after a completed operation (`scheduling.go:62`), quality inputs discarded behind 202, gates read tables nothing writes | todo |
| Q-16 | MRP planning: one uncovered demand aborts the run, open orders ignored, future-dated BOM supersedes at once, dependencies need consecutive sequences, exception actions only mark RESOLVED | todo |
| Q-17 | Payroll: run stuck in APPROVAL, no UI or service for periods, policies, mappings | done with the commit of this row: `TestPayrollFromNothing`, `TestPayrollIsPostedAsAWhole`, `TestPayrollIsForThoseWhoMay` |
| Q-27 | High: annual PPh 21 reconciliation was unwired, so December and the last month of a leaver were withheld by TER | done with the commit of this row: `TestTheTaxOfTheYearIsSettled`, `TestSettleTheYear`, `cmd/odyssey/payroll_tax_year_integration_test.go` |
| Q-30 | The tax of the year leaves out income from a former employer (its certificate), zakat through the employer, and people who become or stop being residents within the year; certificates (BPA1) are not produced (with F-75) | todo |
| Q-33 | From the review of the tax of the year: import opening figures from a file (now one person at a time); demo runs have lines without contributions and count as complete; overtime that was approved while a run waits stays PENDING until HR tries again, and the page of the run does not say so | todo |
| Q-34 | The menu shows every page of the profile to everybody; somebody with two permissions sees about 100 links that do not open (`partials/sidebar.html`). Leave out what the permissions of the user do not allow | todo |
| Q-35 | Low, from the review of a84f5e0 and 2ce3593: a payslip that is being mailed at the moment of a reversal goes out without the mark; `payroll_payments`, payslips and deductions of a reversed run have no trigger that keeps them; the refusal to pay does not name the old account; what "stays in payroll payable" follows the component of today, not the journal; tax above the pay with any deduction on top refuses the whole run (from the review of 29ed45e) | todo |
| Q-28 | A posted run could not be paid out in the ledger or reversed | done with the commit of this row: `TestAPayrollIsPaidAndReversed`, `TestReversedPayrollMigration` |
| Q-29 | Overtime on rest days and holidays has multipliers of its own; there are two only. Inactive employees without a last day are left out of a run without a word, except of the last one of the year. PTKP is that of the last pay day, so a marriage that is entered within the year changes all of it without a warning. Severance (tax of its own) is not covered | todo |
| Q-18 | Users: no edit, deactivate, reset or role change; no role-permission page | done: `/access/users`, `/access/roles` |
| Q-19 | Mock pages: home, `/documents/workspace`, `/wms/operations`, `/projects/gantt`, `/cmms/dashboard`, `/qms/dashboard`, `/mrp/quality` | todo |
| Q-20 | Stock-card and GRN PDFs always empty (`report/sample.go:225,261`) | done with the commit of this row: `TestPrintedStockCardAndReceipt` |
| Q-21 | HR: delegation form behind the wrong permission, and no way to end one; payslip mail stalled for good after five failures | done with the commit of this row: `TestWhoeverIsAwayNamesSomebody`, `TestAPayslipThatCouldNotBeSentIsTriedAgain`. Leave has its retry in the inbox of approvals ("Try again"), like every document |
| Q-31 | Approved expense claims reach no ledger and are never paid (`internal/hr/expenses/service.go`). Accounts by category, posting with the approval, payment with a payroll or from a bank account | todo |
| Q-32 | Low: when the only person that a step names has left, `Refresh` finds nobody; the requester has to cancel and submit under another policy | todo |
| Q-22 | Scheduled report emails contain relative links and no report (`jobs/report_schedule.go:46`) | doing: links use APP_BASE_URL 7378ff1; the mail still carries no report |
| Q-23 | Navigation lacked ledger pages, reports, contracts, scorecards; `partials/nav.html` unused | done with the commit of this row: `TestLinksLeadSomewhere` finds pages that nothing leads to. Contracts and scorecards have no pages yet (Phase 3) |
| Q-24 | The API takes webhook subscriptions, but no module publishes an event (`internal/api/webhooks.go` `Publish` has no caller). Their secrets are encrypted with `SESSION_SECRET`, so a new one makes them unreadable; it should be `APP_MASTER_KEY`. Belongs to Phase 3, connectors | todo |
| Q-25 | The portal shows invoices without a way to pay them online; staff send the link. Belongs to Phase 3, portal | todo |
| Q-26 | `users.closed`, `users.reopened` and `users.renamed` act on an account in every company but are in the audit trail of the active one only (review of ed47c39, B6) | todo |

### Added while working
| Id | Item | Status |
|---|---|---|
| X-01 | `/close-runs` is not served by the bounded profiles although `/accounting/periods` links to it (`internal/app/capabilities.go`): serve it in v0.11-finance, hide the action in v0.10-core | done |
| X-02 | Template link sweep: every static `href`, `action` and script URL must match a registered route in each profile that serves the page | done: `TestLinksLeadSomewhere` follows every link, form and asset in the three profiles |
| X-03 | Tenant sweep: an administrator of company B requests every by-id route with ids of company A; extends `cmd/odyssey/access_sweep_integration_test.go` | done 8935ce1; extend its examples as the seed grows (40 of 82 by-id pages have none yet) |
| X-04 | POS catalog GET creates a terminal and a session (`internal/pos/handler.go`) | done (the catalog only reads)  |
| X-05 | `make vet` does not see integration-tagged files; add `go vet -tags integration` | done |
| X-06 | Tax retry query concatenates a number into an interval (`internal/tax/repository.go:451`); use `make_interval` | done: `make_interval` |
| X-07 | AR/AP invoice email and overdue reminders need a public base URL before they can link back | todo |
| X-09 | Test the four stages the tenant sweep cannot reach: JSON APIs, by-id POST routes without a form (about 180), pages without a seeded example, downloads | done differently: every by-id route and every id field is checked against the schema (`TestRealisticRecordAccess`), and new ones fail the build |
| X-10 | Exception actions accept any word and resolve the exception (`internal/mrp/exceptions.go:51`; part of Q-16) | done: `TestAnExceptionTakesOnlyKnownActions`; that an action changes the plan is Q-16 |
| X-11 | MRP signature roles are looked up globally on v0.11-finance (`internal/mrp/compliance.go:180`) | done: the role counts in the company of the record (`TestSignBOMEndToEnd`) |
| X-12 | Development provider `mockpay` accepts any signature when `CONNECTORS_DEVELOPMENT_MODE=true`; refuse that mode in production | done: `TestLoadConfigRefusesProviderDoublesInService` |
| X-08 | Portal: invitation by email with an accept page; the token is still returned to the inviting user (part of F-21) | todo |
| X-13 | No page or seed creates document classifications (`internal/documents/http/handler.go:648`), so a fresh installation cannot classify a document | done: created with the first document, and on the classifications page |
| X-14 | Request bodies have no limit of their own outside JSON; set one per route kind (part of Phase 5) | done: `MAX_UPLOAD_MB` for forms with files, 4 MB for JSON, 10 MB for other forms; temporary files are removed |
| X-15 | An elimination rule stores any `group_id` (`internal/elimination/service.go`); check that the group holds both companies | done: `TestGroupFiguresNeedEveryCompany` |
| S-36 | Under `full` and `v0.10-core` a permission counts in every company that somebody may enter, not only where their role is (`rbac.Granted`, by design: `RequiresScopedAccess` is for `v0.11-finance`); duties such as `sales.order.credit` are weaker there (from the review of c67e6a2). Belongs to Phase 2 | todo |
| X-16 | Mail identity lasts 10 seconds (`jobs/`): a double click across the boundary sends two. Use an id from the form | todo |
| X-17 | A record of another company answers 404 and one without permission 403, so a signed-in user can tell which numbers exist elsewhere (`internal/app/record_access.go`). Accepted: numbers are sequential, the answer shows nothing else | shelved: accepted risk, see decision 27 |
| X-18 | `/portal/admin/invitations` stores a second party id of the other type unchecked (`internal/portal`) | done: `TestPortalInvitationNamesTheCompanysOwnParty` |
| X-19 | Templates use classes that no stylesheet defines, among them `form-error` and `feedback--*` (`web/static/css`), so messages have no style; check classes like links | done: `web/static/css/core/compat.css`, `TestClassesHaveAStyle`; 46 names that only mark a place are listed beside the test |

## Phases 2 to 6
Seeded from the prompt, section 6; split into items when the phase opens. Extra
input from the inventory:
- Privacy service is a mock (`internal/users/privacy.go`); `internal/reporting` has no callers.
- Feature matrix has no rows for CRM, POS, Projects, HR, payroll, approvals, users, notifications, and overstates MRP and QMS.
- `.disabled` test files: two in `internal/procurement`, one in `internal/distribution`.
- Dead code: `internal/hr/benefits`, `internal/payroll/indonesia.go`, `internal/shared/esignature.go`, `internal/freight/mock_repository.go`.
