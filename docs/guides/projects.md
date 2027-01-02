# Projects and hours

Pages: `/projects/workspace` (projects), `/projects/workspace/{id}/schedule` (the
calculated schedule), `/projects/gantt` (the dates that were entered), `/projects/hours`
(own hours) and `/projects/hours/decisions` (approval). `v0.10-core` serves
`/projects/gantt` only. The code is in `internal/projects/`; the public API is described in
[integrations](integrations.md).

## Who may do what

| Permission | Allows |
| --- | --- |
| `projects.view` | See every project of the company and its schedule, without rates; as the manager of a project also the hours booked on it, with theirs |
| `projects.manage` | Create and change projects, tasks, members, rates and milestones; decide about hours |
| `projects.schedule.view` | See the calculated schedule; the way there is the page of the project, which takes `projects.view` |
| `projects.schedule.manage` | Plan: durations, fixed dates, links, milestones of tasks, when work really started and ended, the working week; keep baselines |
| `projects.schedule.override` | Put another baseline in the place of the active one. `000310` gives it to administrators only |
| `projects.time` | Book own hours on open projects of which one is a member |

Migration `000310` gives `projects.schedule.view` to roles that see or manage projects, and
`projects.schedule.manage` to those that manage them, who also set dates and durations on
the form of a task. Migration `000171` gives `projects.time` to the roles that hold `projects.manage`. Give it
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
- Tasks have a person from among the members, a start, an end or a duration, and an
  estimate.

## Schedule

The schedule is calculated whenever its page opens (`Calculate` in
`internal/projects/timetable.go`), and nothing of it is stored but in baselines. Two thousand tasks with four
thousand links take some hundredths of a second.

- **Working days** are the days of the week chosen for the project, Monday to Friday unless
  changed, without the holidays of the company (`/hr/holidays`). Adding a holiday or changing
  the week moves everything that is calculated.
- **Of start, end and duration** at most two are entered. Dates that somebody enters are
  fixed and never move. What is blank is calculated: as early as the links allow, from the
  day on which the plan counts. That is the one chosen for the project, else the first date
  on a task, else the day on which the project was created; the page says which.
- **Links** say what a task waits for, with a lag in working days that may be negative:

  | Kind | The task | With lag 0 |
  | --- | --- | --- |
  | FS | starts after the other has ended | on the next working day |
  | SS | starts after the other has started | on the same day |
  | FF | ends after the other has ended | on the same day |
  | SF | ends after the other has started | on the working day before |

  A task cannot wait for itself, nor in a circle, whatever the kinds; whoever adds a link
  holds the project meanwhile. Cancelled tasks and their links do not count.
- **A fixed date that does not go with a link** stays, and the page says by how many working
  days. So it does with an entered date on a day off, and with a milestone that is due before
  the last of its tasks ends.
- **At the latest** is when a task can be done without moving the end of the project or a
  fixed date. The **float** is how far that is away. **Critical** is what has none, or less
  than none because a fixed date is missed already.
- **What really happened** counts more than the plan. The status `IN_PROGRESS` records the day
  on which work started, `DONE` the day on which it ended; both can be corrected on the page
  of the plan. Opening a task again takes the end away, cancelling it keeps both.
  An open task that was in progress once stays on the day it started, whatever it waits for,
  and the schedule says so; clear that day on the page of its plan to have it calculated.
- Work that should have ended is marked as late, and does not push what waits for it: change
  its duration or its date.
- A task with one date and no duration, or only with links, counts as one day and says so. One
  without dates, duration and links is listed below the schedule and does not count.

## Baselines

A baseline keeps the schedule as it was on a day: dates, duration and float of each task, the
milestones, and the calendar with which it was calculated (the working week, the holidays in
between and the day from which it counted). The database refuses to change or delete one, so
a project that has baselines cannot be deleted either (`000311`).

The first baseline of a project is active at once. The schedule shows it below each bar, and
by how many working days each task, milestone and the project end later or earlier now, as
the calendar of the project counts them today. Another baseline takes its place only on its
own page, by somebody with `projects.schedule.override`, with a reason; the page lists which
was active when, who decided and why. Nobody else has to approve it.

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

Boards, budgets, cost of projects and invoices from hours are
planned in the [product workflow plan](product-workflow-depth-plan.md). So are owners and
acceptance criteria of milestones, tasks below tasks, and the approval of a schedule by a
second person. Employee
allocations and project expenses can only be sent as JSON; no page shows them.
