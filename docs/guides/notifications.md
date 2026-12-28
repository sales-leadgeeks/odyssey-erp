# Notifications and Transactional Email

Odyssey provides a persisted in-app notification center and asynchronous
transactional email delivery. The HTTP server records notifications and
enqueues email tasks; `cmd/worker` sends queued mail through the configured
SMTP server.

## Data model

Migration `000042_notifications` creates two independent tables:

| Table | Purpose |
|---|---|
| `notifications` | Per-recipient notification records, including type, title, body, URL, read timestamp, audit timestamps, and an internal delivery dedupe key. |
| `notification_preferences` | How somebody gets each kind of notice; a row for each kind that they have chosen for. |

`users.ui_notifications` remains a global workspace UI toggle. It only controls
whether the bell is visible and does not replace channel preferences.

`notices_told` remembers whom a notice has reached, by its type and key, for 400 days. `notice_settings` holds what a company
has chosen: how many days ahead its people hear of what is due.

## Who gets what

Everybody chooses on `/settings/notices` how they get each kind of notice: in the app, by email, both or not at all. Without a
choice they get it both ways. What is about somebody's own security always comes, both ways, whatever is stored: a new password,
an identity of a provider that was linked, and a password for emergencies that was used (`Always` in `kinds.go`; the dispatcher
sees to it). The page shows the kinds that the release sends; a third way, [WhatsApp](whatsapp.md), is there for those who have confirmed their number. Whoever switches a kind on again hears of what is new from then on, not of
what they have missed. `v0.10-core` has no such page.

`/notices` lists everything that somebody has got in the app: what they have not read, what they have, and what is older. The bell
shows the latest ten and leads there. Titles and lines are written as "Indonesian / English", and a page shows one side; whatever
people or providers wrote stands on both sides, without that mark in it. The compiler asks every module for it: the body of a
notice is a `notifications.Text`, which a name becomes through `notifications.Plain` only, and what belongs on both sides is added
with `notifications.AddToBoth`.

A notice names the company if whoever gets it works in several.

All kinds are in `internal/notifications/kinds.go`, with their names. `TestEveryKindThatIsSentCanBeChosen` reads the code and
fails when a module sends one that is not there.

## What waits for people

`internal/duties` tells people what waits for them. Each duty is one statement about what waits now; who hears of it is the same
for all: active people who may open the page in that company. What nobody has, or whose holder cannot open it any more, goes to
those who manage it for the whole company. Whoever brought it about themselves is left out. A role that is held in one branch is
enough for what somebody has in person, but not for what nobody has, because records do not say of which branch they are. Older
roles are often of this sort: every morning the worker writes into its log how many people that leaves out. Give them the role
for the whole company if they should hear of it.

**Within minutes** (`notices:soon`, every five minutes), once for each occasion:

| Kind | Who hears of it | Who does if nobody has it |
|---|---|---|
| Maintenance work order | whoever has it | `cmms.work_order.close` |
| Alert of a sensor without a work order, again when it gets worse | | `cmms.work_order.execute` |
| Nonconformity: opened, or back from review | whoever has it | `qms.ncr.manage` |
| Nonconformity under review | | `qms.ncr.manage`, but not who found or entered it |
| Corrective action: opened, or found not effective | its owner | `qms.capa.manage` |
| Corrective action to verify | | `qms.capa.verify`, but not its owner |
| Quality inspection | its inspector | `qms.inspection.execute` |
| Complaint of a customer | whoever has it | `qms.complaint.manage` |
| Hold; that of an inspection of a document once it has failed, but not for who inspected | who made the production order that is on hold | `qms.hold.manage` in any case |
| Goods that failed an inspection | | `qms.goods.decide`, but not who inspected |
| Document to review, when it is their turn | the reviewer, if one was chosen; if they may no longer review, `documents.admin` | `documents.review`, `documents.approve`, but not its author |
| Disposal of a document, unless a legal hold keeps it; again when a hold has undone the approval | | `documents.admin`, but not who proposed it |
| Document approved, or in need of changes, when the last reviewer has decided; without what they wrote | its author | nobody |
| Decision about production | who has a role of the step, and those who stand in after its time limit | nobody |
| Work of a supplier accepted, refused or taken back | who made the production order | `mrp.manage` |
| Something new from planning by the timetable | | `mrp.manage`, `mrp.planner` |

More than three new things of a kind at once are one notice with the first five and a count. So nobody gets thousands of them on
the day on which these notices begin, or after an import.

**Every morning** (`notices:daily`, at 06:50 in Jakarta, and every hour until 11:50 for a worker that was away), one notice for
each kind with the first five, a count and a link to the list, and one email with all of them. A morning has one email: what a
later run finds on that day stands in the app, and in the email of the next morning if it is still so. It has what is late, and what is due within the days that the
company has chosen: three, unless somebody with `org.edit` enters another number on `/settings/notices`. It comes every day until
it is done.

| Kind | Day |
|---|---|
| Maintenance work orders, calibrations among them | planned end, or else the planned start |
| Regular maintenance; schedules that did not become a work order | next day of the schedule |
| Warranties of assets | the day on which they end |
| Spare parts at the level to order again, or under their minimum | |
| Nonconformities, corrective actions, inspections | target day, day of the inspection |
| Reviews of documents | the day set for them, or else that on which they were asked for |
| Production orders past their day | due day |
| Work of suppliers that is not back | day of the order for the service, or else of the step, or of the production order |
| Repeating journals of which a month waits | day of the journal |
| Bank feeds whose last run has failed since yesterday | |

To add a duty, add its kind to `kinds.go` and its statement to `duties.go`. The key names the occasion: the record, and the state
or day that makes it new.

## HTTP API and workspace bell

All endpoints operate on the authenticated session user. A user cannot list or
mark another user's records.

| Method | Route | Behavior |
|---|---|---|
| `GET` | `/api/notifications?limit=10` | Lists recent notifications. |
| `GET` | `/api/notifications?unread=true&limit=10` | Lists unread notifications. |
| `GET` | `/api/notifications/unread-count` | Returns `{"count": n}`. |
| `POST` | `/api/notifications/{id}/read` | Marks one owned notification as read. |
| `POST` | `/api/notifications/read-all` | Marks all notifications for the session user as read. |

POST requests require the standard CSRF token. The workspace bell loads the
recent list and unread count, then calls the mark-read endpoints as the user
opens notification links or selects **Mark all as read**. It opens and closes
like the menu of the user, also with the keyboard: Enter opens it, Escape
closes it and goes back to the bell.

## Other notices

The initial dispatcher hooks are:

| Event | Current trigger | Recipient |
|---|---|---|
| Invoice issued | AR invoice changes from `DRAFT` to `POSTED`. | User posting the invoice. |
| Approval requested | Purchase order is submitted for approval. | User submitting the PO until role-based approver routing is introduced. |
| Report delivered | Board-pack generation reaches `READY`. | User stored in board-pack `requested_by` metadata. |
| Scheduled report ready | A report was made [by a timetable](reports.md#by-a-timetable). | Each recipient who may see its data. |
| Scheduled report stopped | A report was not sent, somebody no longer gets it, or its sender has left. | The sender or recipient; when the sender has left, whoever can take the timetable of a shared report over, or those who got a private one. |
| Password reset | Authenticated password change succeeds. | User changing the password. |
| Approval assigned | An approval request enters a policy step. | Each resolved approver for the current step. |
| Approval escalated | A pending assignment passes its escalation deadline. | The overdue assignment's approver. |
| Approval approved | An approval request is finalized as approved. | The original requester. |
| Approval rejected | An approval request is finalized as rejected. | The original requester. |
| CRM activity reminder | An incomplete activity reaches its reminder time. | Activity owner. |
| CRM activity escalated | A reminded activity passes its due date. | Owner's active HR manager, falling back to owner. |
| CRM owner reassigned | A manager/admin changes CRM ownership. | New owner. |

Dispatch checks `notification_preferences` before each channel. An in-app
record is written only when the in-app channel is enabled, and email is queued
only when the email channel is enabled. A notification delivery failure is
logged without reverting the completed invoice, PO, report, or password action.

Each dispatched event has a stable dedupe key. Repeating dispatch after a queue
failure returns the original in-app record instead of inserting a duplicate.
Email tasks use the in-app notification ID as their correlation/task ID (or a
stable event hash when in-app delivery is disabled), so an enqueue retry cannot
create a second pending task. Transactional email tasks retry at most five times.

## SMTP configuration

Configure both the HTTP server and worker with the same environment. Only the
worker opens the SMTP connection; the server enqueues `mail:send` tasks in
Redis.

| Variable | Default | Description |
|---|---|---|
| `SMTP_HOST` | `127.0.0.1` | SMTP server hostname. |
| `SMTP_PORT` | `1025` | SMTP server port. |
| `SMTP_FROM` | `no-reply@odyssey.local` | Envelope and message sender. |
| `SMTP_USERNAME` | empty | Optional SMTP authentication username. |
| `SMTP_PASSWORD` | empty | Optional SMTP authentication password. |

For local Docker development, Mailpit is available as `mailpit:1025` and does
not require credentials. Never commit production SMTP credentials.

## Deployment and verification

1. Apply migrations `000042_notifications` and
   `000045_notification_delivery_idempotency` with `make migrate-up`.
2. Deploy or restart both `cmd/odyssey` and `cmd/worker`.
3. Confirm Redis is reachable by both processes and SMTP is reachable by the
   worker.
4. Post a draft AR invoice and verify the bell count increases.
5. Inspect the Asynq queue and SMTP inbox to verify email delivery.

Run the focused tests with:

```bash
ODYSSEY_TEST_MODE=1 GOTENBERG_URL=http://127.0.0.1:0 \
  go test ./internal/notifications ./jobs
```

## Troubleshooting

| Symptom | Check |
|---|---|
| Bell is hidden | Verify `users.ui_notifications` is `TRUE`. |
| Bell is visible but empty | Verify migration `000042` is applied and the event recipient is valid. |
| In-app works but no email task appears | Check `notification_preferences.email_enabled` and that the user is active with an email address. |
| Email task retries or fails | Check worker logs, `SMTP_HOST`, port, authentication, and network access. |
| Report notification is absent | Verify the board pack contains `requested_by` metadata and reached `READY`. |
