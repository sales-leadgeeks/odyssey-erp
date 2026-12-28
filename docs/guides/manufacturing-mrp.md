# Manufacturing / MRP

Recipes, production orders, planning and the schedule of a company, under `/mrp`. Use the
[feature matrix](../reference/feature-matrix.md) for the release status of each capability. How decisions are to be
enforced is specified in the [`Manufacturing Governance Execution Plan`](manufacturing-governance-plan.md); local
acceptance evidence is linked from [`horizon-mvp.md`](horizon-mvp.md).

## Pages

| Page | What it is for |
| --- | --- |
| `/mrp/dispatch` | Production orders, a new one, and the work that is ready at every workplace |
| `/mrp/work-orders/{id}/dispatch` | One order: material, steps, finished goods, work done by suppliers, history, closing |
| `/mrp/boms` | The recipes of a product with their revisions, and its steps |
| `/mrp/exceptions` | Planning: what to order, what needs a look, how products are replenished |
| `/mrp/scheduling` | Dates of the steps by workplace, by hand or worked out |
| `/mrp/wip-locations/manage` | Workplaces with their hours, and the warehouses for work in progress |
| `/mrp/genealogy` | Which materials are in a lot, and which goods were made of one |
| `/mrp/analytics` | What was made, scrapped and finished on time |
| `/mrp/quality` | Orders on hold, inspections and nonconformities from production |
| `/mrp/decisions` | Decisions that production waits for: ask for one, take a step, see what was decided |
| `/mrp/decision-policies` | What has to be decided, by whom, and who signs records |

| Permission | May |
| --- | --- |
| `mrp.view` | read all of these pages |
| `mrp.operator` | also start orders, issue and return material, report steps, receive finished goods |
| `mrp.planner` | also plan, create and release orders, set rules, schedule |
| `mrp.manage` | all of it, and recipes, workplaces, closing orders, work done by suppliers, inspections and holds |

| `mrp.quality.approve` | take the steps of decisions that belong to one's role, and sign records |
| `mrp.policy.manage` | say what has to be decided, and by whom; administrators have it |

Give them on the page of a role ([People, roles and access reviews](access-administration.md)); no role has
`mrp.operator` or `mrp.planner` from the start.

## From nothing to finished goods

1. On `/mrp/wip-locations/manage` create a workplace, and say which warehouse holds the work in progress of the store.
2. On `/mrp/boms` choose a product, write its recipe and approve it, and write its steps.
3. On `/mrp/dispatch` create an order, open it and release it. Start it when people begin.
4. Issue the material. The page proposes what is still needed; the goods move to the warehouse for work in progress.
5. Report the steps, and receive what is finished, with a lot number if the product has lots.
6. Close the order when no more will be made, and say what became of the material that is left.

## Rules

**Recipes.** A revision is a draft until it is approved, and does not change after that. From its first day it replaces
the present one, which stays in force until the day before. A later revision that is approved already stays, and the new
one ends the day before it. An order gets the recipe that is in force on the day on which it starts, chosen again when it
is released.

**Steps.** The minutes of a step are for each piece or for the whole order; the step says which. Steps written before this
was asked are for the whole order. A step that yields 90% good pieces is planned for as many more. Released orders keep the
steps that they were released with.

**Material** belongs to its order: it is used, and goes back, from the warehouse and the lots where this order has it. A
receipt uses what the recipe needs for all pieces made so far, less what was used before, so roundings do not add up, and
is refused while material is missing. The finished goods cost what that material did, and their part of the work; see
[Cost](#cost).
A lot that somebody names is the one that moves: if it is not there, or the order does not have it, nothing does. When a
stock count has found less at the workplace than the order was issued, the order goes on with what is there, and closing
it leaves the rest to what the count has booked; the audit log says how much was missing.

**Closing.** An order that made nothing becomes cancelled, another one closed. Material that is left goes back to the store,
or was used up; then its value is an expense (`inventory.adjustment.loss`).

**Quality holds** (profile `full` only) stop receiving goods and reporting steps until quality releases the order. A hold
takes effect when the worker has read it, usually within seconds.

**Reports** on a step can be taken back one by one, with a reason, by whoever wrote them or somebody with `mrp.manage`, as
long as the order is open and not on hold. A step that the report had finished is open again and those after it wait; once
a later step has been worked on, its reports go first. The page points out steps that have reported fewer good pieces than
goods were received. A program that reports with an `Idempotency-Key` may send the same report again.

**Work done by a supplier** starts with sending the goods, for an agreed cost or with the number of the purchase order for the
service. They come back at once or in parts, and each delivery is accepted or inspected first. What was inspected is
accepted, goes back to be done again, or is refused, and then nobody pays for it. If the delivery has an inspection of
quality, that has to pass first, or quality has to release what it held. Such an inspection is one of the same order and
belongs to one delivery: what comes later takes another.

Goods that were accepted and turn out to be bad, or that were received by mistake, are taken back on the page of the order
with a reason, for as long as the order is open: they go back to the supplier, where they can be received again, or are
refused. The order gets back what they have cost. After it has closed, the supplier owes a debit note on the invoice, which
is written under purchasing.

## Cost

Goods cost what their material did. Two more things become part of it as soon as a company wants that:

- **Work and machines**: the minutes that people report on a step, times the cost of an hour at its workplace, which is set on
  `/mrp/wip-locations/manage`. It takes an account for `manufacturing.work.absorbed`, such as the one for wages.
- **Suppliers**: the agreed cost of a step, for the goods that were accepted. It takes an account for
  `manufacturing.subcontract.cost`. Use the one that invoices for services go to (`ap.invoice.expense`), so that the two settle
  each other; the invoice of an order for a service that was named when the goods were sent goes there in any case. What an
  invoice charges more or less than was agreed stays on that account as an expense, and so does what comes after the order
  has closed. That is why it cannot be an account of what the company owes.

Both also take an account for `manufacturing.variance`. Without a rate or without these accounts nothing changes: minutes and
suppliers are written down and cost nothing. For what was reported or accepted before an account was chosen it stays that
way. The accounts are chosen on the page of the [account mapping](../reference/account-mapping.md); `v0.10-core` has neither.

What enters work in progress is posted at that moment, in cents: a report, accepted goods, and their opposite when either is
taken back. A receipt of goods takes their part of it: for each step what was reported so far, divided by the good pieces
that were reported there, or by those of the whole order if nobody said how many. The last goods take what is left. Minutes
that are taken back after goods have taken them come off the next goods, but goods never cost less than nothing.

When an order closes, what is left of its work goes to `manufacturing.variance`: the work for pieces that were never made, for
example. So do the cents that come together because every journal is rounded, also those of stock counts of material that
orders hold; without that account they stay in work in progress, as before, until an order closes when there is one. Costs of
a supplier that come after the order has closed are an expense, as the invoice says.

Work in progress does not always end at zero. The average cost of goods in stock has four decimals, and what is lost by that
is not taken out: up to 0.00005 for each piece at the workplace, every time that its average changes. Usually nobody sees it,
but with cheap goods in large numbers a few rupiah stay in the account, or are missing there, after all orders have closed.
For 100,000 pieces that is up to 5 each time.

The page of an order shows these amounts to people with `mrp.manage`. Rates hold from the next report on. The program does not
work out rates, spread overheads or compare with a standard cost: what an hour costs is for the company to decide.

## Decisions

A company can let production wait for a decision. Nothing waits until somebody with `mrp.policy.manage` puts a policy in
force on `/mrp/decision-policies`, one for each event:

| Event | Who asks | What waits |
| --- | --- | --- |
| A recipe is approved | `mrp.manage` | the draft stays a draft |
| A production order is released | `mrp.manage`, `mrp.planner` | the order stays a draft |
| Finished goods are received | `mrp.manage`, `mrp.operator` | every receipt of the order; one decision holds for all of them |
| A production order is closed | `mrp.manage` | closing; a draft is cancelled without a decision |

A policy has a name, one to five steps with the roles that decide each of them, and says whether a step takes a file or a
reference as evidence. Whoever may bring the event about asks for the decision on the page of the order or recipe, or on
`/mrp/decisions`, by the number of the order or by product and version of the recipe.

- A step waits for the one before it. One person decides one step. Whoever asked decides none, and neither does whoever made
  the order or the recipe, also if a colleague asked; no role, right or setting changes that. The page of the policies shows
  how many people have the roles of a step.
- Each step is signed with the password or an authenticator code. The signature covers the record as it is at that moment
  and stays in the log of signatures.
- Evidence belongs to a step. Files have at most 10 MB. Nobody can change or remove evidence, nor add to a step that was
  decided; the database refuses it as well.
- A decision about a recipe or about releasing an order counts for the record as it was when somebody asked. If that has
  changed, it has to be asked for again. An order gets its recipe and steps when it is released: the decision covers the
  ones that it would get, its page names their versions, and with others in force it has to be asked for again as well.
- A decision ends by itself when it is not needed any more: the draft was cancelled, or the order released without it after
  the policy was switched off. The list shows it as taken back.
- A decision that was refused, taken back or has lapsed can be asked for again. The earlier one stays in the list.
- A step can have a time limit. After it the step goes on waiting and is marked, or the decision lapses, or people with
  other roles may decide as well. Nothing is approved because nobody answered.
- A decision goes by the policy as it was when somebody asked for it. Switching a policy off lets production go on.

**How long they are kept.** With 0 days, or without a policy in force, for ever. Otherwise the worker removes decisions with
their evidence every night once they are older than the policy says, counted from the decision or, if that was later, from
the end of the order or the approval of the recipe. Decisions that were asked for while the policy promised more are kept
for that long, and those that were promised to be kept for ever stay for ever. Signatures, the versions of records that were signed, and the audit log always stay, and the log says what
was removed.

The program follows these rules; whether they are enough for a standard or an authority is for the company to judge.
`v0.10-core` has no decisions: nothing waits there, also with a policy in the database.

## Planning

Planning runs when somebody presses the button, and by a timetable if the company has one. For every product with a rule in a warehouse it compares, day by day:

- what is needed: open sales orders, what released and draft production orders still take, and the safety stock. Goods of a
  delivery that is confirmed have left the stock and are not needed again.
- what is there or comes: stock, purchase orders (not of services, nor drafts without a price), requests that planning made,
  and production orders.

What is missing becomes a recommendation, which one click turns into a draft production order or a purchase request. For
goods that are to be made it then asks for their materials, on the day on which production has to begin. Material is planned
in the warehouse of the order itself; the page shows what other warehouses have, so that somebody can transfer it.

- A new run replaces the recommendations of the one before.
- A supply that comes too late is used and reported, not ordered a second time.
- A supply that should be here already counts and is reported. "Do not count it any more" leaves it out until somebody takes
  that back.
- A product without a rule or an approved recipe, or that is made of itself, is reported; the others are planned.
- What was dismissed is not reported again until it has gone away and comes back.
- What is in stock counts for every need, also for one of yesterday. A draft is planned with the recipe that it will get.

**Timetable.** Somebody with `mrp.planner` or `mrp.manage` switches it on at the end of the page: the days of the week and a
time, in Jakarta. It is off until then. The worker looks every five minutes and plans each company once for each time, also
if midnight has passed by then. After a time away it catches up on the last time that it missed. A run always plans as of the
day on which it runs. When one fails, the page says so and shows the result before it; it is tried three times, and then
again at the next time. `v0.10-core` has no timetable.

The page says when and by whom planning ran last, and how much is new since the run before: orders that were not
recommended then for the same need, or for less, and findings that nobody had seen. Both are marked in the lists, and the
last ten runs are listed. When a run by the timetable has found something new, `mrp.manage` and `mrp.planner` hear of it. A run replaces the recommendations of the one before, also when
nobody has looked at them, and makes no orders by itself.

**How long runs are kept.** The worker removes runs after 90 days, at night, with what they recommended and the figures that
they were worked out from. Those from which something was ordered stay, and so do the last two of each company. Findings stay
as well, with what people have noted about them. `v0.10-core` keeps all runs.

**Notices.** People also hear of a decision that waits for them, of an order of theirs that was put on hold, and of the work of
a supplier that was accepted or refused; every morning of production orders past their day and of work of suppliers that is not
back. See [Notifications](notifications.md).

## Schedule

Steps that nobody has given a date fill the free hours of their workplace, the most urgent order first, up to 180 days
ahead. A step begins when those before it end. Steps with a date given by hand keep it and use hours as well. A workplace
without shifts works its hours per day from Monday to Friday, from eight o'clock. Two machines in one shift of eight hours
have 16 hours of work. A night shift is entered in two parts, the first of them until 00:00;
nobody works between two shifts. A special day has the hours of work that are entered for it, whichever shifts it has.
A workplace does one thing after the other, each with all of its machines and, where shifts overlap, with both crews. A step that somebody planned by hand keeps
its time. When that has passed and the step is not finished, it is reported, and what waits for it is planned after the
work that is left.

A split step can go to another workplace. The next step waits for both parts.

## Other programs

The addresses that the pages post to take JSON, too, with the answers that they always had. Names may be written as
`product_id` or `ProductID`. `materials/issue`, `materials/return` and `complete` need an `Idempotency-Key`; a key that comes
back with another product or quantity is refused. `POST /mrp/work-orders/{id}/complete` with `{"close": true, "leftover":
"returned"}` closes an order. `POST /mrp/boms/{id}/revisions` takes `lines`; without them the revision copies its source.

Inspections, nonconformities, actions and holds that a program sends here become records of quality. The step, plan, defect
code, disposition and measurements of an inspection are kept in its description, and an outcome of `PASSED`, `FAILED` or
`HOLD` is recorded as its result; goods that failed are put on hold, and quality [decides](qms.md#decisions-about-failed-goods) about them.

`POST /mrp/work-orders/{id}/reports/{report}/take-back` takes a `reason`. `POST /mrp/subcontract-operations` takes `cost` or
`service_order`; `…/{id}/receive` takes `inspect` or an `inspection_id`, and `…/{id}/judge` the quantities `accepted`, `back` and
`refused`. `…/{id}/take-back` takes `back`, `refused` and a `reason`. The last two take the `delivery_id` that they are
about, which is only needed when there are several. With an `Idempotency-Key` each of the four can be sent again and is done
once; the same key with something else is refused.

## Not covered

- Standard costs, and overheads other than in the cost of an hour. Changing the cost of goods that were received already.
- Planning across warehouses, or for goods that several companies share.
- Decisions about single steps of an order, about splitting or moving them, and about releasing quality holds, which has its
  own right (`qms.hold.manage`).
- One-time challenges for signatures.
- Regulator-specific validation of electronic signatures and reauthentication with an external identity provider.
- Sales-order lines without a warehouse are not planned, as nobody knows where the goods are needed.

## Governance pages

These signatures write down who agrees with a record. Production does not wait for them; for that see
[Decisions](#decisions).

Server-rendered pages over the controlled-record tables (`mrp_controlled_record_policies`, `mrp_electronic_signatures`, `mrp_audit_events`). Handlers live in `internal/mrp/handler.go`; reads go through `internal/mrp/compliance_queries.go` and signing through `ComplianceService.Sign` in `internal/mrp/compliance.go`.

| URL | Purpose | Permission |
| --- | --- | --- |
| `GET /mrp/decisions/audit` | Audit log with record type, event type and record id filters | `mrp.view` or `mrp.manage` |
| `GET /mrp/gates/{type}/status?record=<number>` | Policy, current record version and signatures for one record | `mrp.view` or `mrp.manage` |
| `GET /mrp/decisions/form` | Decision (signature) form | `mrp.quality.approve` |
| `POST /mrp/decisions` | Submits the signature, then redirects to the gate page | `mrp.quality.approve` |
| `GET /mrp/compliance/audit-export.csv` | CSV export of the audit log | `mrp.manage` |

- The sidebar "Governance" entry opens the audit log. The "Decision" tab and the "Submit decision" links appear only for users who hold `mrp.quality.approve`.
- `POST /mrp/decisions` is limited to 5 attempts per user per minute (429 after that). It asks for the signer's password or TOTP code again and never echoes it back on an error.
- The route permission only opens the form. Which user may sign a record type comes from `mrp_controlled_record_policies.approver_roles`, which holds **role names** (for example `admin`). Without any, nobody can sign. Policies written before migration `000205` without roles name `mrp.manager`, which is no role; choose real ones.
- The pages take what people call a record: the number of an order, nonconformity or action; product code and version for a
  recipe or a routing; order number and code for a step; and the number of the order for its inspection or hold. Programs
  may still send `record_id`.
- Policy rows must use the canonical record type names `BOM`, `WORK_ORDER`, `OPERATION`, `ROUTING`, `INSPECTION`, `QUALITY_HOLD`, `NCR` and `CAPA`. The gate page normalizes the URL type to these names before looking up the policy.
- `INSPECTION`, `NCR` and `CAPA` are the records of quality with that number, inspections those of production orders. Their versions begin with `qms:`. A signature without it belongs to a record that this module kept before quality did, and is shown as such.
- The version of a recipe contains its state and its last day: a signature on a draft is stale once it is approved, and one on an approved recipe when a later recipe ends it.
- The version of a production order changes with what is reported on its steps and when one is split, but not with their schedule.
- `QUALITY_HOLD` is a hold of a work order: the active one, or else the last. Releasing the hold changes its version, so a signature taken while the hold was active shows as stale afterwards.
- The dev, realistic and staging seeders install default policies for every canonical record type (`make seed` grants `mrp.quality.approve` to `admin` and `manager`; the realistic seeder grants it to `admin` and `qa_manager`; the staging seeder grants no MRP permission).
- Policies are set on the gate page of their record type by whoever has `mrp.manage` and `permissions.assign`, as they decide who signs. Each change is in the audit log of the signatures. `v0.10-core` does not have that form; there, create policies with SQL, for example:

  ```sql
  INSERT INTO mrp_controlled_record_policies
    (company_id, record_type, requires_signature, retention_days, active, approver_roles, reauthentication_required)
  SELECT c.id, t.record_type, true, 2555, true, ARRAY['admin'], true
  FROM companies c
  CROSS JOIN unnest(ARRAY['BOM','WORK_ORDER','OPERATION','ROUTING','INSPECTION','QUALITY_HOLD','NCR','CAPA']) AS t(record_type)
  WHERE c.code = 'ODY-01'
    AND NOT EXISTS (
      SELECT 1 FROM mrp_controlled_record_policies p
      WHERE p.company_id = c.id AND LOWER(TRIM(p.record_type)) = LOWER(TRIM(t.record_type)))
  ON CONFLICT (company_id, record_type) DO NOTHING;
  ```

- Give signers `mrp.quality.approve` on the page of their role (`/access/roles/{id}`; see [People, roles and access reviews](access-administration.md)). Add `mrp.manage` only if that role should also operate MRP and download the CSV export. The role must also appear in the policy's `approver_roles`.
- The JSON endpoint `POST /mrp/compliance/signatures` takes the same permission, limit and values as the form: one of its meanings, and a separate `reason`.
- `POST /mrp/quality-holds/{id}/release` releases holds of work orders only and takes `qms.hold.manage` besides `mrp.manage`. Pieces that failed an
  inspection are decided about on its page instead.
