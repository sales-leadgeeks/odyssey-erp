# Projects and hours

Pages: `/projects/workspace` (projects), `/projects/gantt` (schedule), `/projects/hours`
(own hours) and `/projects/hours/decisions` (approval). `v0.10-core` serves the schedule
only. The code is in `internal/projects/`; the public API is described in
[integrations](integrations.md).

## Who may do what

| Permission | Allows |
| --- | --- |
| `projects.view` | See every project of the company and its schedule, without rates; as the manager of a project also the hours booked on it, with theirs |
| `projects.manage` | Create and change projects, tasks, members, rates and milestones; decide about hours |
| `projects.time` | Book own hours on open projects of which one is a member |

Migration `000171` gives `projects.time` to the roles that hold `projects.manage`. Give it
to the roles of everybody else who works on projects. Whoever is the manager of a project
decides about its hours with any of the three.

## Projects

- A project is a draft, open, on hold, completed or cancelled. It is completed only when
  its tasks are done or cancelled, its milestones reached or cancelled, and nobody has
  hours that are not decided. Cancelling and opening again take a reason.
- A completed or cancelled project takes no changes.
- Its currency is that of the company unless another is given, and does not change.
- Members are people who work in the company. Each has a rate per hour in the currency of
  the project, which counts for hours booked afterwards. The manager is always a member.
- Tasks have a person from among the members, a start, an end and an estimate. The
  schedule shows them with the milestones and marks tasks that are late; tasks without
  dates are listed below it.

## Hours

1. A member books hours on a task as a draft. A day has at most 24 hours over all
   projects and companies, and cannot be in the future; tomorrow is accepted for people
   in time zones ahead of the server.
2. They submit them. What has been submitted does not change any more.
3. The manager of the project approves or rejects them, with a reason. Hours of the
   manager, and those in projects without one, are for anybody else with
   `projects.manage`. Nobody decides about their own.
4. Approving fixes the exchange rate of the day of work and the value in the currency of
   the company. Without a rate the hours stay submitted; see
   `/accounting/exchange-rates`. Hours that are not billable have no value.
5. Approved hours can be locked once they have been invoiced or paid. Until then the
   approval can be taken back by rejecting them from the list of approved hours, while
   the project is open.

A draft keeps the rate at which it was booked; an entry that was rejected and is sent
again takes the present one. Drafts keep a project from being completed, so whoever
decides also sees them and can reject those of people who have left.

Each step is in the audit trail.

## Not there yet

Dependencies between tasks, boards, budgets, cost of projects and invoices from hours are
planned in the [product workflow plan](product-workflow-depth-plan.md). Employee
allocations and project expenses can only be sent as JSON; no page shows them.
