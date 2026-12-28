# Quality Management System (QMS)

## Current status

**Partial implementation, hardened in v0.11: tenancy, state machines, audit
trail, numbering.** The core logic resides in `internal/qms/`. QMS is served
only by the `full` release profile; the bounded profiles (`v0.10-core`,
`v0.11-finance`) do not mount `/qms`.

- **Tenancy:** every by-id read and write is scoped by the session company,
  including SPC samples, ATE results and lab tests (migration `000141` adds
  the company to ATE results and company foreign keys for SPC, ATE and LIMS).
- **State machines:** NCR and CAPA status changes follow fixed transition
  tables (see below); the database refuses unknown statuses, severities,
  source types and disposition types (`000143`).
- **Audit trail:** every QMS create, status change, disposition,
  verification and hold release writes an `audit_logs` row with the acting
  user.
- **Numbering:** NCR, CAPA, audit and complaint numbers come from
  `document_sequences` per company and year, so concurrent creates never
  collide.
- **Holds, inspections and CAPA links (Batch C):** quality holds in
  `qms_holds` are enforced on outbound stock movements and on MRP completion
  and operation reports, and are listed and released at `/qms/holds`;
  an inspection of goods holds them until it has passed, and one that names only a
  document raises a hold and an NCR when it fails; a CAPA
  links to its NCR and an NCR with open CAPAs cannot be closed.

## Supported scope

- **Non-Conformance Reports (NCR):** Tracking and disposition of non-conformances with severity, category, and source tracking.
- **Corrective and Preventive Actions (CAPA):** Lifecycle management for CAPAs including root cause analysis methods (5 Whys, Fishbone, etc.), team assignments, and effectiveness verification.
- **Audits & Findings:** An audit goes from `PLANNED` through `IN_PROGRESS`, `COMPLETED` and `REPORTED` to `CLOSED`, which takes that all its findings are closed. Planning and execution of internal, supplier, and regulatory audits against specific standards (ISO9001, AS9100, etc.). Includes finding tracking and risk assessments.
  An audit of the type `SUPPLIER` names its supplier, and gets a score from 0 to 100 with its report if the company gives one;
  the list can be narrowed to a supplier. There is one kind of audit: what the table `supplier_audits` had is in `audits` since
  migration `000258`.
- **Supplier Quality:** Supplier approval status, quality ratings and risk levels.
- **Quality Objectives:** `/qms/objectives`, see [Quality objectives](#quality-objectives).
- **Inspections:** Plans with criteria ask for inspections of goods by themselves, see [Inspection plans](#inspection-plans). Results are posted at `POST /qms/inspections/{id}/results` (`qms.inspection.execute` or `qms.admin`); see [Inspection results](#inspection-results).
- **Customer Complaints:** `/qms/complaints` records a complaint and moves it from `RECEIVED` through
  `TRIAGED`, `INVESTIGATING` and `RESPONDED` to `CLOSED` (`qms.complaint.manage`). Responding takes what the
  customer was told. An open complaint can lead to one nonconformity report and one corrective action.
- **Quality Holds:** placed by people, by failed inspections and by MRP events
  (`mrp.quality_hold.requested`, `mrp.quality_hold.release_requested`),
  kept in `qms_holds`, listed at `GET /qms/holds/` (`qms.hold.view`, filters
  `module` and `reference_id`) and released at
  `POST /qms/holds/{id}/release` (`qms.hold.manage`); see
  [Quality hold enforcement](#quality-hold-enforcement).
- **Measurements:** `/qms/measurements` draws the control charts with their last 30 values, and keeps test
  equipment and laboratory samples. Programs use the endpoints below.
- **Statistical Process Control (SPC):** JSON endpoints `POST /qms/spc/charts`
  (control chart with limits; `qms.specification.manage` or `qms.admin`) and
  `POST /qms/spc/data` (a sample on a chart of the session company, flagged
  when outside the limits; `qms.inspection.execute` or `qms.admin`). Both
  also require `qms.inspection.view` or `qms.admin`.
- **Automated test equipment (ATE):** equipment sends its results with an API
  key to `POST /api/v1/qms/results`, each of them once, see
  [Devices](integrations.md#devices). `POST /qms/ate/results` records a result
  for equipment of the session company (`qms.inspection.execute` or
  `qms.admin`).
- **Laboratory information (LIMS):** `POST /qms/lims/samples` logs a sample
  and `POST /qms/lims/results` records a test against a sample of the
  session company, moving it from `LOGGED` to `IN_TESTING`
  (`qms.inspection.execute` or `qms.admin`).

NCRs raised by the `mrp.ncr.requested` event carry no severity or category;
they are created with severity `MAJOR` and category `MATERIAL`.

## NCR and CAPA workflow

The status actions follow fixed transition tables (`internal/qms/domain.go`,
`NextNCRStatus` and `NextCAPAStatus`); any other change is refused with a
flash message, and setting the current status again changes nothing. Each
change is a compare-and-set on the status that was read, so of two
concurrent changes one wins and the other is told the record changed.

- **NCR:** `OPEN` → `UNDER_REVIEW` or `CANCELLED`; `UNDER_REVIEW` → `OPEN` or
  `CANCELLED`; `DISPOSITIONED` → `CLOSED` (which sets the actual closure
  date). `CLOSED` and `CANCELLED` are final. `DISPOSITIONED` is reached only
  by recording the disposition: an `OPEN` or `UNDER_REVIEW` NCR takes exactly
  one (`REWORK`, `REPAIR`, `USE_AS_IS`, `SCRAP` or `RETURN_TO_SUPPLIER`),
  approved by the acting user with `qms.ncr.manage`.
- **CAPA:** `OPEN` → `IN_PROGRESS` → `VERIFYING`; `VERIFYING` → `IN_PROGRESS`
  (rework) or `EFFECTIVE`; `EFFECTIVE` → `CLOSED` (which sets the completion
  date). `EFFECTIVE` is reached only through **Verify as Effective**
  (`POST /qms/capas/{id}/verify`, permission `qms.capa.verify`), which records
  the verification result and the effectiveness date. `qms.capa.manage`
  alone cannot mark a CAPA effective.

### NCR and CAPA link

A CAPA carries `ncr_id` (migration `000145`). The CAPA form's NCR field, or
a CAPA created with source type `NCR` and a source id (including the
`mrp.capa.requested` event), links the CAPA to that NCR of the same company.
An explicit NCR id that does not resolve in the company is refused; a link
derived from the source fields that does not resolve leaves `ncr_id` empty,
as the `000145` backfill does. The NCR detail page lists its linked CAPAs.

Closing an NCR is refused while any linked CAPA is not `EFFECTIVE` or
`CLOSED` (cancelling is not guarded).

## Inspection plans

`/qms/plans` (`qms.specification.manage` or `qms.admin` writes, `qms.specification.view` and `qms.inspection.view` read) holds
what is inspected about which goods, and when. A plan is about a product or a category; the plan of a product comes first, then
that of its category, then of the nearest category above it. It has one occasion:

| Occasion | Who asks for the inspection | What it is about |
|---|---|---|
| goods come from a supplier | whoever posts the receipt | each product and lot of the receipt, with all of its quantity |
| production, after a step by its number | whoever reports the step as finished | the good pieces of the step that no inspection has let pass |
| production, without a number | whoever receives finished goods | the goods of that receipt from production |
| goods in stock | whoever plans one at `/qms/inspections/new` | the product, warehouse, lot and quantity that they name |

How much is looked at is everything, a number, or a percentage of the quantity, rounded up to whole pieces. A criterion is
something to measure, with a lower limit, an upper limit or both and a unit, or a question that has to be answered with yes; it is
required or can stay empty. Only one plan is in use for the same goods and occasion.

A plan that is changed gets a new version. An inspection keeps the version that counted when it was made. Plans of earlier
releases, and those that production asks for, are shown as not complete: they are used once somebody has said for which goods and
when.

**What happens to the goods** is a rule of the company on the same page (`qms.admin`), for goods that come from then on:

- *Hold*, which it is until somebody chooses: the inspection is made, and the goods stay until it has passed. A production order
  whose step is inspected goes on after that. It takes no finished goods before the step was reported as finished, and never more
  than there are good pieces reported on it.
- *Warn*: the inspection is made, and the goods can leave. The pages of the receipt and of the production order say that they
  have not passed yet.
- *Off*: plans ask for no inspections. People can still plan them.

Goods without a plan are not touched by any of this, and whatever fails is on hold under each of the rules. Only `full` asks for
inspections; the other profiles have no page for them.

## Inspection results

An inspection with a plan shows its criteria. The inspector writes what they found, several values with semicolons between them
if several pieces were measured, and the limits say whether it conforms. All results conform: it has passed, and the goods come
off their hold. One does not: the goods stay on hold until somebody else decides what becomes of them, see
[Decisions about failed goods](#decisions-about-failed-goods), and nothing else is made of it by itself. Whoever has `qms.ncr.create` can
write a nonconformity report.

A failure holds what is still there of the goods in that warehouse and is not on hold for something else. If everything has been
sold or sent back, nothing is on hold, the inspection is `FAILED`, and the page says so.

An inspection that nobody will carry out is withdrawn on its page, with a reason (`qms.inspection.execute` or `qms.admin`), for
example when the goods left under the rule *Warn*. One that keeps goods on hold is made instead, and so is one that a delivery of
a supplier to production waits for. If a count did not find those goods it can be withdrawn; what turns up later is on hold, and
somebody else lets it go. The inspection of a step is withdrawn by itself when the report that finished the step is taken
back, when no good pieces are left on it, and when its order is closed; if the report was about some of the pieces, the
inspection is about the others.

One without a plan, for goods in stock, is the same, but the inspector writes the criteria as well and says what conforms.

An inspection that names a document and no goods, as those that people and production plan by the number of a receipt or work
order, works as before: `POST /qms/inspections/{id}/results` records one or more characteristic
results on a `PLANNED` or `IN_PROGRESS` inspection of the session company, in
one transaction:

- every result conforming: the inspection becomes `PASSED`;
- any result non-conforming: the inspection becomes `HOLD`, an `ACTIVE`
  hold is written to `qms_holds` and an NCR (`OPEN`, severity `MAJOR`,
  source type `INSPECTION`, detected by the acting user) is raised. The hold
  is on the inspection's reference when it is a work order (`WORK_ORDER`,
  including MRP-created inspections), a GRN or a product (`PRODUCT`, with
  `product_id` set, so the product's outbound moves are blocked); otherwise
  it is on the inspection itself (`INSPECTION`);
- the release of that hold closes the inspection, and whoever posted the results does not release it, here as for goods.

Posting results again is refused; the inspection detail page shows the
recorded results.

## Decisions about failed goods

Whoever has `qms.goods.decide`, and has not inspected the goods, decides on the page of the inspection, about all of them or a
part. Only administrators have this right after an upgrade: give it to somebody before, because until then nobody else lets
goods go that failed. Each decision takes just its quantity off the hold and carries itself out at once, or, if something is in
the way, such as a closed month, does nothing at all. The rest stays on hold.

| Decision | What happens |
| --- | --- |
| Use as it is | The goods are free. |
| Scrap | They leave the stock from their lot, with the journal of a stock adjustment, dated today. At a step of production they are taken from its good pieces and counted as scrap; finished goods of the order that were received already leave the stock from their lot as well. |
| Send back to the supplier | A goods return against the receipt that is chosen, made and confirmed. Its page asks for the debit note, also when the supplier has sent the bill already. Offered are receipts in the same warehouse that brought these goods and can still be returned; for the inspection of a receipt, that one only. |
| Make again | At a step only: its good pieces are fewer, the step is open once more, and what is reported then is inspected again. Not once the step after it has begun or goods were received. Goods in a warehouse cannot be made again here. |

The quantity is in the base unit; a [further unit](units.md) of the product can be chosen beside it. Serial numbers of pieces that
leave can be named, and never more than leave; without them the page of lots does it later, as for any movement. An order goes on,
and its finished goods are free, when all pieces of the step are decided. With the last decision the inspection is closed. A decision neither needs a nonconformity
report nor changes one.

Goods that a count did not find are written off by the count. If nobody expects them any more, the same person says so on that
page, with a reason: the hold stops waiting for them, and nothing is posted a second time. Otherwise they are on hold again as soon
as a count finds them.

After the inspection of a step, pieces can be at the step and, if the order had gone on, in warehouses; each place has its own form.
Pieces that are in neither, for example because they were sold before the inspection failed, are given up in the same way.

If another hold keeps the goods too, the decision says which: release that one first. Goods that a count has taken out of their
lot are counted into it again before they can go back to the supplier.

If two people decide about the same goods at once, the second is told that they have changed. `qms_goods_decisions` keeps who
decided what, when and why, and the page shows it.

## Quality objectives

An objective at `/qms/objectives` has a target, says whether that or more is good (first pass yield) or that or less (defects per
million), who is responsible, how often it is measured, and since when it counts. Who has `qms.audit.view` sees them, and who has
`qms.audit.manage` writes them.

Whoever is responsible records what was measured, and so does whoever manages objectives; no other right is needed for one's own.
What was measured on the latest day says whether the objective is met. After a mistake, record the day again: the measurement
recorded last for a day counts, and the earlier one stays in the list. An objective that was reached or is not in use any more
takes no measurements. Nobody is reminded to measure, and nothing is measured by itself.

## Quality hold enforcement

`qms_holds` is the single hold table. Under `RELEASE_PROFILE=full` (the
default when the variable is unset) the QMS service is wired as the inventory
hold checker (`cmd/odyssey/wiring.go`, `wireQualityHolds`); the bounded
profiles (`v0.10-core`, `v0.11-finance`) do not serve QMS and wire no checker,
so their stock behaviour is unchanged.

Goods leave a warehouse through adjustments below zero and through transfers,
whichever module posts them: adjustment documents, deliveries, shipments of the
warehouse, sales at the till, returns to suppliers, loads, material for
production. Each asks, inside its transaction and with the balance locked, what
active holds of the company keep there (`held_goods`, migration `000226`), writes
nothing if it would take some of that, and says `Quality hold #<id>: <reason>`.
What a hold keeps depends on what it is on:

| Hold on | Keeps |
|---|---|
| a product, optionally in one warehouse | all of it |
| a lot of a product | that lot, in whichever warehouse it is; the others go on leaving |
| a goods receipt | the lots that it brought; of a product without lots as much as it brought, in its warehouse |
| a work order | the lots that it made, or as much as it made; and the order itself: no completion and no report on a step |
| a step of a work order that is inspected | the order itself, and of what it made only what came after the inspection was asked for; a report can still be taken back while nobody has inspected |
| goods of an inspection | so many of the product or of the lot, in the warehouse of the inspection; the rest goes on leaving |
| an inspection that names neither a document nor goods | nothing |

Goods without a lot cannot be told apart, so as many as are on hold have to stay
behind. The goods of an inspection count once if their receipt or work order is on hold as a whole. A movement that names no lot takes what is free first and is refused only
when that is not enough. Several holds on one document mean the same goods. A
transfer is allowed when the goods stay on hold where they arrive: a lot does,
everything else in a warehouse that is itself on hold for the product
(quarantine). Nothing leaves a quarantine before its hold is released. A receipt without lots goes on keeping its quantity where it was
received: release its hold once the goods are in quarantine.

A stock take is never refused, because a count records what is there; it takes
goods on hold last. When it finds fewer than are on hold for inspections, those holds are on what is left, of the oldest inspections
first, and remember what is missing, up to all of it. As soon as a stock take or an adjustment finds more of the product, in any
warehouse of the company, as many are on hold again, until somebody else than whoever inspected decides about them; `/qms/holds` shows
what is missing. When goods change lots, because a lot was counted or the lots of a movement were named, holds
follow them. One on a whole lot, a receipt or a work order gets a part for as many as went to another lot, or are without one now;
releasing any part releases all of it. Goods that arrive are not asked.

Whoever has `qms.hold.manage` places holds at `/qms/holds`, by the number of a
receipt or work order, or by product, lot and warehouse; the page of lots leads
there. Goods that wait for an inspection cannot be released there, nor by production: record its results first. Goods that failed are not
let go there either, but [decided about](#decisions-about-failed-goods); the page says so and leads to the inspection. A release matching no `ACTIVE` hold of the session company answers `404`.

Every hold's scope is checked against its company when it is raised: a
`PRODUCT` hold's product is its reference (a different product is
refused), any hold's product must be visible to the company, its warehouse
must belong to one of the company's branches, and a lot needs a product and
must be a lot of that product (and of the hold's warehouse, when one is
set) in one of the company's warehouses.

## Status of suppliers

`/qms/supplier-quality` (`qms.supplier_quality.manage`) says what quality thinks of a supplier, and purchasing keeps to the newest
record (`full` only, and unless the company has switched off quality). A new record replaces the one before, which stays as history.

| Status | Purchasing |
| --- | --- |
| No record, `APPROVED` | is free |
| `CONDITIONAL`, or approved until a day that is over | sees a warning with the notes on the page of the order |
| `REJECTED`, `ON_HOLD` | is refused, with the notes as the reason, when an order is written under a contract, submitted or approved, and when a request for quotation is awarded |

Both that stop orders need notes. Orders that were approved before go on, and what they bring can be received.

## Notices

Assigned nonconformities, corrective actions and inspections, what waits for a decision or a verification, new holds, and every
morning what is due or late: see [Notifications](notifications.md). Whoever may not decide by the rules below is not asked.

## Separation of duties

- The user who detected or created an NCR cannot approve its disposition.
- The owner of a CAPA cannot verify it.
- Whoever recorded that an inspection failed neither decides about its goods nor releases its hold, also when it names a receipt or a work order and no goods,
  and also when they are an administrator.

A company with a single QMS user therefore cannot disposition its own NCRs
or verify its own CAPAs: give `qms.ncr.manage` and `qms.capa.verify` to at
least two users of each company that uses QMS. The rules apply to every
NCR, including ones raised automatically: whoever is recorded as detector
cannot approve the disposition. An NCR raised by a failed inspection records
the user who posted the results as detector, so a second user must approve
its disposition. The
[audit data checks](../operations/qms-cmms-audit-data-checks.md#ncrs-and-capas-that-the-separation-of-duties-rules-leave-stuck)
list the NCRs and CAPAs that no other user of the company can move on.

## Gaps

- Severity rules for inspection NCRs are not implemented (the failure of an inspection
  that names no goods raises a `MAJOR` NCR).
- Goods of an inspection stay in their warehouse until they are let go, also if there is a quarantine.
- Goods in a warehouse cannot be made again: a production order that takes them as its material is in the backlog.
- Calibration management beyond raising a CMMS calibration work order from
  an audit finding, and automated regulatory reporting, are not supported.
