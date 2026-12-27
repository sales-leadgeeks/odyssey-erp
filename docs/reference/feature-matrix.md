# Authoritative Feature Matrix

**Reviewed:** 2026-10-09

**Current release candidate:** `v0.10.0-rc.11`. This candidate is not
production-certified; the matrix below remains the authority for promotion evidence.

**v0.10.0-rc.11 boundary:** the annotated rc.11 tag identifies the candidate
commit (`<short-sha>`, recorded when the tag is cut). The rc.11 line is the
superseded rc.10 tag `0745957` plus the rc.11 fix commits for the defects the
invalidated rc.10 certification run hid (`FIND-011` to `FIND-018`, `FIND-021`,
`FIND-023`, `FIND-025` to `FIND-027` in the
[certification record](../releases/v0.10-core-staging-certification.md#findings)):
document version upload, signature challenges, the document and CMMS journey
routes, AR/AP posting balance, actor and audit, workspace company scoping
([tenancy scope rollout](../releases/v0.10-tenancy-scope-rollout.md)), one
shared `DOCUMENT_STORAGE_DIR`, a reproducible release bundle with a sibling
SBOM, the delivery actor and company, stock-movement audit, the staging
seeder, and the schema checksum gate. The superseded rc.10 tag carries the
approval finalization fix (`Decide` returns the post-decision request, and the
step quorum count is scoped to the request) and its
[remediation runbook](../releases/v0.10-approval-finalization-remediation.md).
The superseded rc.9 tag carries the worker fix commits (payslip
delivery row lock and mail deadlines, AP invoice actor binding and dedupe,
worker pool sizing, connector outbox claim-before-execute, bounded retry for
variance and board-pack tasks, and release-profile gating of worker handlers);
the historical rc.8 lineage is recorded in the
[candidate identity reconciliation](../releases/v0.10-candidate-identity-reconciliation.md).
It has no `ec65cc0` baseline ancestry and adds no migration: the candidate
includes migrations through `000124_scoped_rbac_global_compatibility`.
Commit `1a8343e4499420467ba3dda04a2683782c6c79d7`, migration
`000125_payment_settlement_results`, and v0.11-only routes are excluded. Under
`RELEASE_PROFILE=v0.10-core` the worker does not register the v0.11-only
`bankfeeds:sync`, `bankfeeds:event`, `cashforecast:refresh`, and
`finance:automation_dispatch` handlers (nor the latter's schedule), nor those of
scheduled reports (`reports:due`, `reports:run`).

**Release profiles:** `v0.10-core` is the bounded v0.10.0 production profile and
claims only rows marked `yes` in the **v0.10.0 scope** column. `v0.11-finance` is
the cumulative v0.11.0 finance-automation profile and selects the five v0.10
core rows plus Finance automation through the **v0.11.0 scope** column. The
v0.11.0 profile is not production-certified yet. `full` is reserved for a
release that certifies every row in this matrix. The final production gate
requires `RELEASE_PROFILE` to be set explicitly; staging and v0.10.0 promotion
use `RELEASE_PROFILE=v0.10-core`.

**Deployment target:** self-managed VPS using the [VPS production deployment
guide](../DEPLOYMENT.md). Hosting choice does not automatically change a
capability's production-certification status.

This is the single release-status authority for current product capabilities. The
[module catalog](module-catalog.md) remains the capability inventory and links to
guides; it must not be used as evidence of integration or production certification.
Archived plans and acceptance notes are historical unless this matrix links to them
as current evidence.

## Status definitions

Each capability is assessed independently across the release scope and four
status dimensions:

- `v0.10.0 scope` — `yes` means the capability is part of the bounded
  `v0.10-core` release claim; `no` means it remains outside that profile. A
  v0.11-only capability or migration is never included by this column;
- `v0.11.0 scope` — `yes` means the capability is part of the cumulative
  `v0.11-finance` release claim; `no` means it remains outside that profile. The
  profile currently defines scope for certification work; it is not a production
  approval;
- `full` evaluates every row regardless of either scope column;
- `code-complete` — the scoped behavior has an implementation and focused tests;
- `integration-complete` — the behavior is wired through its route, worker, persistence,
  and cross-module boundary for the supported lifecycle;
- `production-certified` — VPS staging/production evidence, operational controls,
  backups, rollback, and any required provider or build-tag checks are recorded;
- `documented` — active documentation describes the supported scope and its remaining
  gaps without implying a stronger status.

Scope values are `yes` or `no`. Status values are `yes`, `partial`, or `no`. A
`partial` value is intentionally not a release claim. A route may exist for local
evaluation while its row remains `partial` or `no`.
CI checks the source files listed in **Advertised production route source** only when
`integration-complete` is `yes`; it rejects explicit placeholder responses there.

| Capability | v0.10.0 scope | v0.11.0 scope | code-complete | integration-complete | production-certified | documented | Advertised production route source | Evidence / remaining gate |
|---|---|---|---|---|---|---|---|---|
| AR/AP invoice and payment lifecycle | yes | yes | yes | yes | no | yes | `/finance/ar` -> `internal/ar/handler.go`; `/finance/ap` -> `internal/ap/handler.go` | Core ledger and invoice workflows are implemented; production certification still requires environment-specific migration, reconciliation, and operational evidence. |
| Sales order and delivery lifecycle | yes | yes | yes | yes | no | yes | `/sales` -> `internal/sales/handler.go` | Core order and delivery paths are wired; `v0.11-finance` and `full` add price lists by customer, group, quantity, day and currency (`/sales/price-lists` -> `internal/sales/prices/handler.go`, `TestPricesComeFromTheLists`); broader returns, scheduling, and external fulfillment depth remain partial. |
| Inventory movement and stock-take foundation | yes | yes | yes | yes | no | yes | `/inventory` -> `internal/inventory/handler.go` | Movement, stock-take, adjustment, and AVG/FIFO foundations are available; lots follow every movement and serial numbers are kept on `/inventory/lots` (not in `v0.10-core`); breadth and production evidence remain open. |
| Document control foundation | yes | yes | yes | yes | no | yes | `/documents` -> `internal/documents/http/handler.go` | Versions, ACL, review, signatures, retention, and persistence boundaries are wired. `v0.11-finance` and `full` attach files to invoices, orders, receipts, deliveries, manual journals, fixed assets and expense claims (`/files` -> `internal/attachments/handler.go`, `TestRecordsHaveFiles`). `v0.11-finance` and `full` add chosen reviewers together or in turn, all or a number of them, with a due day and passing on, comments on a version, and a page that shows both and who else is there without being loaded again (`000283`, `000284`, `TestSeveralPeopleReviewAVersion`, `TestCommentsOnAVersion`, `TestAnOpenPageShowsWhatOthersDo`). These, text recognition and collaborative editing are not certified. |
| CMMS maintenance foundation | yes | yes | yes | yes | no | yes | `/cmms` -> `internal/cmms/http/handler.go` | Work orders, assets, calendar and meter-based PM, meters, and the spare-part catalogue with work-order usage are wired; by-id access is company-scoped with composite company foreign keys (`000138`), meter PM is backfilled (`000139`), and a sensor has one open alert (`000232`). Assets, spare parts and schedules are changed on pages. A spare part that is linked to a product and a warehouse leaves the stock with its journal when it is issued, and comes back at the same cost (`000230`; not in `v0.10-core`, where the links are for information only); mobile operations and production rollout evidence remain open. |
| Finance automation | no | yes | yes | yes | no | yes | `/finance/bankfeeds` -> `internal/finance/bankfeeds/handler.go`; `/finance/forecasting` -> `internal/finance/forecasting/handler.go`; `/finance/treasury` -> `internal/finance/treasury/handler.go` | Tenant-safe bank-feed processing, verified statement transport, rolling forecasts with tax/payment/PO readers, exact-money treasury controls, payment/result outbox contracts, a provider-neutral payment execution coordinator, and durable PostgreSQL execution/result/effect idempotency boundaries exist. Payment batches work from the proposal to the file or a connected provider and into the books, tested over HTTP (`TestABatchGoesFromTheProposalToThePayment`, `TestSuppliersArePaidThroughAProvider`). Transactions come from banks through SNAP (`TestABankIsConnected`), and payments name their bank account. The [cash forecast](../guides/cash-forecast.md) has pages for weeks, days and their documents, scenarios with adjustments, a warning, a comparison with what came, and exports (`TestATreasurerUsesTheForecast`, `TestTheForecastReadsTheBooks`, `TestForecastsAreComparedWithWhatCame`). What is left is for the operator: accounts with a payment provider and a bank, and a trial with them. |
| Supplier contracts, and orders that keep to them | no | yes | yes | yes | no | yes | `/procurement/contracts` -> `internal/procurement/sourcing/handler.go`; `/procurement/settings` -> `internal/procurement/sourcing/handler.go` | Contracts go from a draft over the approval of somebody else to active, replaced, expired or terminated; orders take price and days from them, and one that differs is approved only after its difference was accepted (`000248`, `TestAContractFromDraftToItsNextVersion`, `TestAnOrderKeepsToItsContract`). `v0.10-core` keeps its JSON routes and compares nothing. |
| Notices before supplier contracts end, and monthly supplier scorecards | no | yes | yes | yes | no | yes | `/procurement/scorecards` -> `internal/procurement/sourcing/handler.go`; `/masterdata/suppliers/{id}` -> `internal/masterdata/suppliers/handler.go` | The worker (`procurement:watch`) tells people once per contract and last day, expires contracts, and makes a scorecard per supplier and month from orders, receipts, returns, inspections and requests, which people judge and publish (`000249`, `TestPeopleAreToldBeforeAContractEnds`, `TestSuppliersGetAScoreEachMonth`). |
| Requests for quotation, from the question to the award | no | yes | yes | yes | no | yes | `/procurement/rfqs` -> `internal/procurement/sourcing/requests_page.go` | Several suppliers are asked by email, their answers are entered and compared in the currency of the company, and somebody else awards all or line by line, which makes draft orders or draft contracts (`000250`, `TestSeveralSuppliersAreAskedAndTwoGetOrders`, `TestAnAwardMakesContractsOrNothing`). `v0.10-core` keeps its JSON routes (`TestCoreAwardsThroughItsRoutes`). |
| What a company needs before its first posting | no | yes | yes | yes | no | yes | `/getting-started` -> `internal/gettingstarted/gettingstarted.go` | Ten steps with what is missing and the page for it, and a line on the dashboard for whoever can do one (`000286`, `TestACompanyIsToldWhatItStillNeeds`). |
| Opening balances of a company | no | yes | yes | yes | no | yes | `/accounting/opening` -> `internal/accounting/opening/pages.go` | Trial balance, banks, open invoices, stock, fixed assets and leave from files or by hand, posted together against one account, and undone together (`000287`, `TestACompanyBeginsWithItsOpeningBalances`, `TestOpeningRecordsLiveOn`, `TestOpeningBalancesAreUndoneAtOnce`, `TestUndoingAndUsingAtTheSameTime`), and notes on those invoices by amount (`000288`, `TestNotesOnOpeningInvoices`; 5,000 invoices with 5,000 rows of stock in `TestFiveThousandInvoicesAndRowsOfStock`). |
| Master data from CSV and XLSX files | no | yes | yes | yes | no | yes | `/masterdata/import` -> `internal/masterdata/imports/pages.go` | Accounts, units, categories, products, customers, suppliers and employees, by the rules and rights of their forms, with a preview and all or nothing (`000285`, `TestMasterDataComesFromFiles`, `TestAFileIsTakenOverAsItWasLookedAt`, `TestImportsAskForTheRightsOfTheRecord`; 20,000 products in `TestTwentyThousandProducts`). |
| Procurement, freight, and logistics execution | no | no | partial | partial | no | yes | `/procurement` -> `internal/procurement/handler.go`; `/logistics` -> `internal/logistics/pages.go`; `/freight` -> `internal/freight/handler.go` | Carriers, vehicles, drivers and trips have pages, tested over HTTP by `cmd/odyssey/trips_integration_test.go`. Freight is divided over receipts and transfers, changes stock and ledger together, is billed as a supplier invoice and traced per purchase order; `cmd/odyssey/freight_integration_test.go` follows it over HTTP and compares stock, accrual and ledger after steps in any order. Quotes are not compared, and there is no proof of delivery or carrier API. |
| Distribution lifecycle | no | no | yes | partial | no | yes | `/distribution` -> `internal/distribution/loads_page.go` | Loads of confirmed deliveries and approved transfers are made from what waits in a warehouse, checked against the vehicle and the rules of the warehouse, go with a trip or a carrier, leave as a whole or not at all, and arrive stop by stop (`000261`, `cmd/odyssey/loads_integration_test.go`). The order of the stops is suggested from coordinates, or from postcodes and cities, without a service outside (`000262`, `TestTheOrderOfStopsIsSuggested`). Transfer orders (`/distribution/transfers`) go from draft over approval to dispatch, receipt in parts, return and closing, and post stock, lots and ledger with goods in transit (`000235`, `000260`). Provider-backed routing and proof of delivery remain. |
| Advanced document processing | no | no | partial | partial | no | yes | `/documents/library/{id}/versions/{versionID}/ocr` -> `internal/documents/http/handler.go`; `/documents/search` -> `internal/documents/http/handler.go` | The worker reads the text of each uploaded PDF, picture and text file, with Tesseract where there is none, and the library searches it for those who may read the document (`000264`, `TestAScanIsReadAndFound`, `TestReadingsThatFail`, `TestWhatReadingsKeepAndSay`, `TestTheTextGoesWithTheFile`, `TestTheProgramsReadFiles`); a search has at most 20 words (`TestALongSearchCostsNobodyTheirTime`). Reviews, comments and live pages are part of document control. The text of office files, and editing a file together in the browser, remain; collaboration sessions are only persisted, for programs. Retention and disposal are part of document control. |
| CMMS IoT and predictive features | no | no | partial | partial | no | yes | `/cmms/sensors` -> `internal/cmms/http/workshop.go`; `/api/v1` -> `internal/api/devices.go`; `/cmms/iot` -> `internal/cmms/http/handler.go`; `/cmms/predictive` -> `internal/cmms/http/handler.go` | Sensors, and test equipment of the quality module, send what they measure with an API key of the company, each item once (`000231`, `TestDevicesSendReadings`). Each sensor has a unit and up to four limits on its page, a reading beyond one raises the alert when it is stored, an alert can become a work order, and old readings are removed after a number of days that the company sets (`000232`, `TestReadingsBeyondALimitRaiseTheAlert`). Notices to people and calibrated inference remain; models are metadata only. |
| Quality management (QMS) | no | no | partial | partial | no | yes | `/qms` -> `internal/qms/http/handler.go` | NCR, CAPA, audits, supplier quality, inspections, complaints, SPC, ATE, and LIMS are implemented and hardened: company-scoped by-id access, NCR/CAPA transition tables with separation of duties, audit trail, `document_sequences` numbering, and schema checks (`000141`-`000143`). Batch C: quality holds in `qms_holds` are enforced on outbound stock movements and MRP completion/operation reports (checker wired under `full` only) and listed/released at `/qms/holds`; plans with versions and criteria ask for inspections of what receipts, production steps and finished goods bring, and people plan them for goods in stock, and so many of the goods stay on hold until they have passed (`000257`, `cmd/odyssey/inspection_plans_integration_test.go`); an inspection that names a document only posts `PASSED` or `HOLD` + hold + NCR; audits of suppliers are audits with a supplier and a score, and quality objectives are written and measured at `/qms/objectives` (`000258`); CAPAs link to NCRs with an NCR close guard (`000144`, `000145`). Not served by bounded profiles (`v0.10-core`, `v0.11-finance`), only by `full`. |
| MRP planning and execution foundation | no | no | yes | partial | no | yes | `/mrp` -> `internal/mrp/handler.go` | Recipes, production orders, material by order and lot, planning level by level, a schedule within the hours of workplaces, tracing and results work on their pages in every profile, tested from an empty company to the closed order, its stock and its journals (`cmd/odyssey/production_integration_test.go`). Minutes at the rate of a workplace and steps done by suppliers are part of the cost of goods and of work in progress where a company has accounts for them, not in `v0.10-core`; reports and goods of suppliers that were accepted can be taken back with their cost, each delivery of a supplier has its own inspection, and what is left when an order closes goes to an account for differences (`cmd/odyssey/production_costs_integration_test.go`). Planning also runs by a timetable of the company, off by default and not in `v0.10-core`, and says what is new since the run before; runs that nobody ordered from are removed after 90 days (`cmd/odyssey/planning_timetable_integration_test.go`). Open: standard costs, notices about planning; downstream staging remains. |
| MRP compliance controls | no | no | yes | partial | no | yes | `/mrp` -> `internal/mrp/handler.go` | Controlled-record signatures are implemented: canonical snapshots with server-derived versions and hashes, policy checks with approver roles, password or TOTP reauthentication, immutable signature and audit records, and the governance pages (audit log, gate status with the policy and who signs, decision form). Decision gates (`/mrp/decisions`, not in `v0.10-core`; off until a company sets a policy) stop the approval of a recipe and the release, receipts and closing of an order until up to five steps are decided by different people, none of whom asked or made the record, with evidence, time limits and retention (`cmd/odyssey/decisions_integration_test.go`). Decisions about single operations and quality holds, one-time signature challenges, and regulator-specific validation are not implemented. |
| Notices of what waits for people | no | yes | yes | partial | no | yes | `/settings/notices` -> `internal/notifications/choices.go`; worker -> `internal/duties/run.go` | Within minutes people hear of work orders, alerts of sensors, nonconformities, corrective actions, inspections, complaints, holds, document reviews, disposals of documents, decisions about production and work of suppliers that wait for them, and every morning of what is due or late, for the modules that the release serves. Only active people who may open the page in that company; what nobody has goes to those who manage it (`cmd/odyssey/notices_integration_test.go`). Everybody chooses for each kind between the app, email, both and neither, except for what is about their own security; the bell and `/notices` show what they got, and the morning is one email. SMS and WhatsApp are not offered yet. |
| Connector transport foundation | no | no | yes | partial | no | yes | `/settings/integrations` -> `internal/connectors/http_handlers.go`; `/webhooks/connectors` -> `internal/connectors/http_webhook.go` | Vault references, fail-closed production configuration, outbox/inbox, replay keys, scheduled reconciliation, dead-letter audit/replay, and provider transport foundations exist. Each connection has a page with its state, its secret, what was sent and received, what has stopped, and mappings; the worker asks providers every hour (`000253`, `TestAConnectionCanBeLookedAfter`). Provider sandbox and limited-production certification remain. |
| Public API and webhooks | no | no | partial | partial | no | yes | `/settings/api` -> `internal/api/pages.go`; `/api/v1` -> `internal/api/handler.go`; `/api/v2` -> `internal/api/handler.go` | People create and revoke keys, subscribe addresses to events, and see and repeat what was sent. The database announces orders, deliveries, invoices, payments, receipts and master data in the transaction that changes them (`000252`, `TestEveryEventIsAnnounced`, `TestOthersAreTold`). Other programs can read and create projects, and send readings and results; reading the documents themselves remains. |
| Payment, carrier, marketplace, messaging, and identity connectors | no | no | partial | partial | no | yes | `/webhooks/connectors` -> `internal/connectors/http_webhook.go`; `/finance/ar/invoices/{id}/pay-online` -> `internal/ar/online.go` | Customers pay invoices with Midtrans or Stripe: link, notice, booking, refund and recovery are tested against stand-ins (`TestCustomersPayOnline`). Web shops and parcels have rows of their own. The workflows of the other channels and provider certification remain. |
| Booking a carrier (DHL Express) | no | no | yes | partial | no | yes | `/distribution/loads/{id}/parcels` -> `internal/parcels/pages.go`; `/settings/integrations/{id}/carrier` -> `internal/parcels/settings.go` | Parcels of a load are booked once, also when the answer is lost, with label and courier; deliveries are complete when DHL says that they arrived, whatever the order of the news; the price is proposed for a freight charge and never booked by itself (`000299`, `cmd/odyssey/parcels_integration_test.go`). Off until somebody switches it on; `full` only. Tested against a stand-in; nobody has tried it with DHL ([guide](../guides/carriers-by-interface.md)). |
| Web shops (Shopify) | no | no | yes | partial | no | yes | `/sales/shop-orders` -> `internal/marketplace/pages.go`; `/settings/integrations/{id}/shop` -> `internal/marketplace/settings.go` | Orders become drafts of sales orders once, with exactly the total of the shop or not at all; what changes there later is cancelled here or put before a person; shipments and available stock are sent, also after lost answers, outages and 429 (`000266`, `cmd/odyssey/marketplace_integration_test.go`). Every direction is off until somebody switches it on; `full` only. Tested against a stand-in; nobody has tried it against a real shop, and notices that got lost are not looked for ([guide](../guides/web-shops.md)). |
| Notices by WhatsApp | no | no | yes | partial | no | yes | `/settings/notices/number` -> `internal/messaging/people.go`; `/settings/integrations/{id}/messages` -> `internal/messaging/settings.go`; `/webhooks/connectors/{companyID}/{connectionID}` -> `internal/connectors/http_webhook.go` | People confirm their number with a code and choose the kinds; approved templates that fit, one message for each notice, states in any order and twice, email instead once, STOP (`000292`, `cmd/odyssey/messages_integration_test.go`). Off until a company switches it on; `full` only. Tested against a stand-in; nobody has tried it with a real account. Customers, SMS and push are not there. |
| Consolidation PDF exports | no | no | yes | yes | no | yes | `/finance/consol/tb/pdf` -> `internal/consol/http/handlers_tb.go`; `/finance/consol/pl/pdf` -> `internal/consol/http/handlers_pl.go`; `/finance/consol/bs/pdf` -> `internal/consol/http/handlers_bs.go` | Trial balance, balance sheet and income statement of a group export PDF through Gotenberg in every build, tested from the ledgers of two companies to the printed page (`TestAGroupAddsUpItsMembers`) and against a real Gotenberg (`make live-check`). They answer 502 while Gotenberg is down. |
| Phase 14 transaction FX and P7 foundation | no | no | partial | partial | no | yes | none | Local acceptance evidence is historical/local only. Staging migration, production worker, provider, and cross-feature evidence remain pending. |
| RBAC and scoped access governance | no | no | yes | yes | no | yes | `/access` -> `internal/access/handler.go`, `/permissions` -> `internal/rbac/permissions_handler.go` | Permission middleware and module policies exist; effective-dated company/branch assignments, compatibility migration/seed rollout and exact scoped checks across the v0.10-core route groups are implemented. Administrators give and end roles, change accounts, decide access reviews and change what a role allows within the rights and companies they hold (`cmd/odyssey/access_admin_integration_test.go`). Duties that check each other meet in one person only with a reason, reviews cover everybody and are exported, and roles come from templates and can be compared (`cmd/odyssey/duties_integration_test.go`). Remaining work is staging evidence. |
| Portal self-service depth | no | no | yes | partial | no | yes | `/portal` -> `internal/portal/handler.go` | Lists, requests for quotation, messages, documents, invitations by email and employee self-service work and are tested over HTTP. Customers pay open invoices with the connected providers from the list of their invoices (profile `full`, `TestCustomersPayOnline`). Open: a forgotten password needs somebody of the staff (S-39 of the backlog). |
| Accounting and audit PDF exports | no | no | yes | yes | no | yes | `/accounting/finance/reports/trial-balance/pdf`, `/accounting/finance/reports/bs/pdf`, `/accounting/finance/reports/pl/pdf`, `/accounting/finance/reports/cash-flow/pdf` -> `internal/accounting/reports_pdf.go`; `/audit/pdf` -> `internal/audit/http/handlers.go` | Trial Balance, Balance Sheet, P&L and Cash Flow (this one not in `v0.10-core`) export PDF through Gotenberg with the same company scope and `as_of`/period rules as the HTML pages. The audit timeline (page, CSV and PDF) is scoped to the active company (403 without one); see the reporting catalog. Its PDF is limited to 2000 rows in the query, with a "Truncated" footer when more exist; its CSV refuses more than 100,000 rows. All return 502 when Gotenberg fails or is unreachable; 503 occurs only when no Gotenberg client is configured, which production never does. |
| Reporting and BI depth | no | no | partial | partial | no | yes | `/reports` -> `internal/reporting/pages.go`, `/report` -> `report/sample.go` | People put reports together from thirteen datasets and take them as CSV or XLSX, by the permission of the data; the sums are compared with the ledger, the stock and the ageing (`TestRealisticReportsAgreeWithTheBooks`, `TestAReportShowsWhatItsReaderMaySee`). Reports are saved with versions, shared, read with the rights of their reader, and put on the dashboard (`TestSavedReportsAreReadWithTheRightsOfTheirReader`, `TestReportsOnTheDashboard`). They are sent by a timetable with the file, or with a link, to people who may see them then, and to a connected bucket (`TestAScheduledReportReachesPeople`, `TestAReportGoesToConnectedStorage` against a stand-in). A real bucket and evidence from staging remain. |

## Release interpretation

Do not describe a capability as production-ready solely because `code-complete` is
`yes`. For `RELEASE_PROFILE=v0.10-core`, every row marked `v0.10.0 scope=yes` must
have all four status columns set to `yes`, plus the route, provider, migration, and
operational evidence named in the final column. For `RELEASE_PROFILE=v0.11-finance`,
the same rule applies to every row marked `v0.11.0 scope=yes`; that cumulative
profile is currently not certified because Finance automation and the five core
rows still have `production-certified=no`. `RELEASE_PROFILE=full` applies the same
rule to every row. Rows outside the selected profile are not release claims and must
remain unavailable to that profile's production route set. In particular, the Phase
14/P7 evidence guide records local verification; it does not certify staging or
production. The VPS deployment target satisfies the infrastructure selection only;
it does not certify incomplete feature workflows. For rc.11, selecting
`RELEASE_PROFILE=v0.10-core` must not expose v0.11-only routes or apply migration
`000125`.

Run the same checks locally and in CI:

```bash
make release-check
make pdf-release-check
# The final gate always requires an explicit profile:
RELEASE_PROFILE=v0.10-core make production-release-check
# v0.11-finance is a cumulative, not-yet-certified scope for staging evidence:
RELEASE_PROFILE=v0.11-finance make production-release-check
```
