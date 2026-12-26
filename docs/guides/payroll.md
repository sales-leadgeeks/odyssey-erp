# Payroll engine

Indonesian payroll is a versioned calculation engine. Regulatory values are data in migration `000046_payroll_engine`; no tax, BPJS, overtime, or rounding rate is compiled into the Go service.

## Regulatory provenance

The reviewed migration records its source URL/reference and effective date in `payroll_rule_versions`. A run stores `tax_rule_version_id`, `bpjs_rule_version_id`, and `company_policy_id`; its JSON line breakdown repeats those IDs for payslip/audit evidence.

Release data was checked on 30 July 2026 against:

- [PP 58/2023 official JDIH copy](https://jdih.kemenkeu.go.id/download/e47c3fc4-a912-4bf1-bcad-335fee3f71f8/2023pp058.pdf): PTKP-to-TER categories and all monthly TER A/B/C brackets, effective 1 January 2024.
- [PMK 168/2023 official JDIH page](https://www.jdih.kemenkeu.go.id/dok/pmk-168-tahun-2023/summary): monthly TER operation and last-tax-period annual reconciliation guidance.
- [DJP worked example](https://www.pajak.go.id/id/siaran-pers/perhitungan-pph-21-lebih-mudah-berikut-ketentuannya): category mapping and the permanent-employee monthly/last-period distinction.
- [BPJS Ketenagakerjaan Penerima Upah](https://www.bpjsketenagakerjaan.go.id/penerima-upah.html): JHT, JP, JKK, and JKM contribution splits/risk classes.
- BPJS Ketenagakerjaan letter `B/1226/022026`, effective 1 March 2026: JP maximum wage Rp11,086,300. This also reconciles to the statutory annual-ceiling formula using the previous Rp10,547,400 ceiling and [BPS's official 2025 GDP growth of 5.11%](https://www.bps.go.id/id/pressrelease/2026/02/05/2546/pertumbuhan-ekonomi.html), truncated to the published hundred-rupiah ceiling.
- Perpres 64/2020: PPU health contribution (employee 1%, employer 4%) and Rp12,000,000 wage ceiling.

Do not edit an effective rule version. Add a new version and brackets/rates, retain its official document reference, and set `reviewed_at` only after payroll/legal review. Migration `000047_payroll_review_fixes` rejects overlapping reviewed rule ranges by rule type and overlapping company-policy ranges by company. `CreateDraft` refuses periods without a reviewed effective tax/BPJS version or effective company policy. The selected PTKP annual amount is retained in each line breakdown as regulatory evidence even though monthly TER calculation uses its mapped category.

## Setup

Everything is on `/payroll/settings` (permission `payroll.policy.admin`). `/payroll` says what is still
missing.

1. **Rules of the company**, from a day on: the hours that the overtime rate divides by, whether overtime
   is paid on the base salary or with the fixed allowances, the multipliers of the first hour of a day
   and of later ones, the JKK risk class and the rounding. Overtime on holidays and rest days can have
   rates of its own: for the first hours, the hour after them, and the rest. The days come from
   `/hr/holidays` and the shift of the employee, or Saturday and Sunday without a shift. Without such
   rates these days are paid like working days. New rules end the
   ones before; the same day corrects them. They cannot change for a pay day whose run was submitted.
2. **Accounts**: salaries and the employer's BPJS (expense), payroll payable, PPh 21 and BPJS payable.
3. **Periods**. The next month is proposed. A period is done when its run is posted.
4. **Additions and deductions**. A flag says whether an addition is taxed, and one whether it is a fixed
   allowance, which counts for BPJS and THR. A deduction for somebody else, such as a cooperative or a loan,
   can name its own account; the others stay in payroll payable. A deduction can be marked as zakat, which
   the company passes on to a recognised body: it reduces the income of the year.
5. Salaries, PTKP status and bank accounts are on the page of the employee; monthly additions and
   deductions on `/payroll/recurring`.
6. An approval policy for the module `PAYROLL`.

## A run

1. `/payroll` makes the run of a period and calculates it. Its page lists everybody, and warns of
   employees without a salary, without a bank account, inactive without a last working day, with another
   PTKP status than earlier in the year, and with overtime that HR had to refuse because
   the payroll of its month was posted. Such overtime is shown once, on the next run. Overtime that was
   approved while the run waits is named as well; HR tries it again on `/hr/overtime`.
2. While it is a draft, one-off additions and deductions (each with a reason) and the THR can be entered,
   for people whom this run pays. What somebody gets after their last payroll, such as severance, has tax
   rules of its own and does not belong here.
   **Propose for everybody** fills in a month of pay (base salary and fixed allowances) after a year of
   service and a twelfth for each month before, for those who had none this year. Employees who celebrate
   another holiday have to be removed.
   For days that were not worked enter an addition below zero, with a taxed component: it lowers gross,
   tax and expense. A deduction does not; it is taken from pay that was earned and taxed.
3. Submitting calculates once more. If the figures are not those that the page showed, the new ones are
   shown and nothing is submitted. It is also refused while an account or an open accounting period is missing.
4. The approval posts the run: journal, status, payment batch and payslips in one transaction. If it
   cannot be posted then, the run says so, and **Post** (`payroll.post`) does it later. After a
   rejection it is a draft again, with the reason. One that will never be posted, because its books were
   closed meanwhile, is made a draft again with a reason (`payroll.post`).
5. The bank file has everybody with a bank account.

## Tax of a month

The monthly rate is that of everything paid in a month. A second payment in it withholds what the month
owes less what the first one withheld, so the first one has to be posted before. If the tax is more than
the pay, as much is withheld as there is, and the page of the run says who still owes how much; the
last payroll of the year takes it into account. With a deduction on top, the run is refused instead.

## The tax of the year

In the last tax period of an employee, PPh 21 is what the whole year owes less what was withheld. That
is a run with a pay day in December, and the run of the period in which somebody leaves. What was
withheld too much goes back to the employee with that pay.

- **Rules**: `/payroll/settings`, *Annual PPh 21*. Job expense (rate, and limit for each month), brackets
  and rounding, from a tax year on, with their source. Nothing is preset, and they hold once somebody
  else with `payroll.policy.admin` has approved them. Without them such a run is refused. To correct a
  mistake enter them again for the same year: the latest approved ones count, and the old ones stay
  with the runs that used them.
- **Figures of the year** are those of the posted runs: gross with the taxable contributions of the
  employer, JHT and JP that the employee paid, PPh 21. A run is refused while there are months in which
  somebody was employed and was not paid here; it says how many. Enter opening figures for all of them
  on `/payroll/tax`, zero for months without pay. The number of months is that of the months
  that were not paid here; it is 0 if only part of a month was paid elsewhere. They can be entered as long
  as a later period of the year will settle the employee once more.
- **Order**: every payroll of the year has to be posted before the one that settles it. Two payments in
  December are posted one after the other. A period that will not be paid with Odyssey, such as one
  of a trial, is marked **Not paid here** on `/payroll/settings`, with a reason; its month then needs
  opening figures.
- **Somebody who comes back** in the year in which they left is settled again, with all of the year.
- **Somebody whom the last payroll of the year does not pay**, because they are on leave or have no salary,
  is settled with it, too, if tax comes back. The page of the run names those who are not settled.
- **Somebody whose leaving is recorded after their last payroll** gets a line of their own in the next run
  of the year, if tax comes back; the page of the run names them. If that was settled by hand, say so on
  `/payroll/tax`, with what was given back, and calculate again. If too little was withheld, they settle it in
  their own return. A year that is over and was not settled is shown there, and on the payrolls of the
  year after it, until somebody says how it was settled. That holds for what was paid until then: somebody who
  returns is settled again, and what they were given back by hand counts.
- The tax year and month are those of the pay day. PTKP is deducted for the whole year, with the status
  on the pay day: change it from 1 January only.
- `/payroll/tax` shows the year by employee and exports it as CSV, for the certificates (BPA1), which
  Odyssey does not produce. Employees who start or end being residents within the year are not covered.
- **A former employer** of the same year: enter the net income and the tax of their certificate on
  `/payroll/tax`. The income joins the year, and the tax is credited.
- **Zakat** that is deducted with a component marked as such reduces the income of the year in its last payroll.
- Opening figures of many employees are pasted from a spreadsheet, all lines or none.

## Paying and correcting

Once the money has left, record it on the page of the run (`payroll.post`): it goes from the bank account
to payroll payable, all of it at once. If part was paid in cash, move that part with a journal between
bank and cash. A record that was a mistake is undone with a reason. Deductions without an account of their own stay
in payroll payable; the page says how much.

A posted run cannot be changed. One that is wrong and was not paid can be reversed with a reason: its
journal is reversed today, or on its pay day if that is still to come, its payslips are marked and not sent any more, and its period is open for
another run. That is refused while a later run has settled the tax of the year with it. After it was
paid, correct a mistake with a one-off in the next period.

Overtime counts by day: each day has a first hour. It is paid the same on rest days and holidays; enter
the difference as a one-off where the law asks for more.

Salary, monthly components and department are those of the pay day, or of the last day of the period
if it is paid afterwards: a raise from January is not for December that is paid on 5 January. The bank
account is that of the pay day, and so are the rates for tax and BPJS and the rules of the company.

## As-of department and final-period pay

Draft calculation resolves each line's department as of the period `pay_date`, or its last day if it is paid afterwards: `COALESCE(jh.department_id, e.department_id)`, where `jh` is the `hr_employee_job_history` row valid on that date (latest `valid_from` wins). Employees without a matching history row fall back to the current `hr_employees.department_id`, so existing data behaves as before.

Employee selection is `(e.termination_date IS NULL OR e.termination_date >= p.starts_on) AND (e.status='ACTIVE' OR e.termination_date IS NOT NULL) AND e.hire_date <= p.ends_on`. A leaver is therefore paid for the period in which they leave (and any period starting on or before the termination date), is excluded from later periods, and an INACTIVE employee without a termination date stays excluded.

Offboarding relies on this rule. Starting an offboarding checklist records `termination_date` and `termination_reason` on the employee and leaves the status ACTIVE. Completing it (on or after the termination date) sets the employee INACTIVE and keeps `termination_date`. The leaver is therefore still paid for the final period, the one that contains the termination date, and is not paid for any period that starts after it. Cancelling the offboarding clears `termination_date` again.

`Repository.CreatePeriod` creates OPEN periods and rejects any period that overlaps an existing period of the same company (`ErrPeriodOverlap`), checked in the same transaction. There is no database exclusion constraint, so pre-existing overlapping data cannot break migrations.

**Final-period pay is not prorated.** A leaver whose termination date falls inside a period receives the full base salary and allowances for that period; the engine does not scale by days worked. If a partial month is owed, enter a one-off addition below zero, with a taxed component, for the difference on that period before the run is submitted for approval. A deduction would leave the tax on pay that nobody received. The same applies to a rehire that starts mid-period.

**Rehire.** Recording an ACTIVE job change effective after the termination date clears `termination_date` and `termination_reason` (audited `EMPLOYEE_REHIRED`), so the employee is selected again by the rule above. The scheduled `hr:apply_job_changes` job skips employees that still have a termination date.

**Future-dated rehire edge case.** A rehire recorded with a start date in the future clears `termination_date` immediately, while the status stays INACTIVE until that start date (the scheduled job applies it then). During that gap the payroll filter no longer matches the employee (no termination date, not ACTIVE), so recalculating the run for the leaving period drops the leaver's final pay. Finalize (post) the leaving period's payroll **before** recording a future-dated rehire; a posted run is immutable and is not affected.

## Bank changes and back-dated salary changes

A bank change (`ChangeBank`) splits the compensation assignment on its effective date: the current assignment ends the day before and a new one starts on the effective date with the new bank details and the same salary terms. A later salary change dated **before** that effective date is therefore rejected with `ErrLaterChangeExists` ("a later change exists"). To correct salary retroactively, date the salary change on or after the latest assignment start, or have the bank change re-entered afterwards.

## Overtime sources and leave days

Draft calculation sums approved overtime minutes from two sources per employee and period: legacy `payroll_overtime` rows with `approved_by IS NOT NULL` for the period, plus HR overtime requests (`hr_overtime_requests`) with `status='APPROVED'` and `worked_on BETWEEN p.starts_on AND p.ends_on`. Do not record the same employee-day in both sources; the two are added, so a duplicate is paid twice. Prefer HR overtime requests for new data.

HR overtime approval policies (module `OVERTIME`) use `Amount = hours` (minutes / 60), not minutes. Recalculate DRAFT runs after overtime is approved and before submitting them for approval, since lines freeze once a run leaves DRAFT.

Approved leave days are summed as NUMERIC so half days are preserved. `Input.LeaveDays` (int64) keeps the rounded value (0.5 becomes 1, 1.5 becomes 2) and `Input.LeaveDaysExact` carries the exact string (for example `"1.5"`) into the line breakdown JSON as `LeaveDaysExact`. Leave days are informational and never affect pay.

## Deployment order

- Apply migrations **before** deploying the new code (new code reads the HRIS tables and columns added by `000130`-`000134`). Roll the **code back first** if you need to reverse a release, and only then run `migrate down`; older code cannot run against a schema that is missing tables the older build still queries, and newer code cannot run against a rolled-back schema.
- `CreatePeriod` refuses overlapping periods but there is no database constraint, so check existing data on staging and production **before** deploying. Any rows returned must be fixed by hand, otherwise an employee can be selected in two periods:

```sql
SELECT a.company_id, a.id AS period_a, b.id AS period_b, a.starts_on, a.ends_on, b.starts_on AS b_starts_on, b.ends_on AS b_ends_on
FROM payroll_periods a
JOIN payroll_periods b ON b.company_id = a.company_id AND b.id > a.id
  AND a.starts_on <= b.ends_on AND b.starts_on <= a.ends_on
ORDER BY a.company_id, a.id;
```

- Never point `make migrate-up` at a remote database; it is guarded and refuses any DSN that is not localhost or that sets `host=`, `hostaddr=` or `service=`. Use `make migrate-up-remote` deliberately.

## Lifecycle

`DRAFT → APPROVAL → POSTED (→ REVERSED)` is enforced by conditional updates. Calculation locks the run and its period, uses the rules that hold on the pay day, and atomically replaces only draft line snapshots. It records base salary, recurring/one-off components, overtime, THR, attendance/approved leave counts, department, PTKP/TER, BPJS, tax, and net pay. Approval rejection returns an unposted run to draft for correction and records its actor and note in `payroll_run_events`. Approval finalization posts it automatically. The audit trail has who created, discarded and changed what.

Posting uses `payroll_runs.run_uuid` as the accounting source ID. Regular run UUIDs are deterministically derived from company and payroll period, while the partial unique index permits only one posted regular run per company/period. Posted lines are never recalculated or deleted; a wrong run is `REVERSED` and followed by another for its period; `ADJUSTMENT` and `REVERSAL` runs exist in the schema only.

The journal debits salary and employer BPJS expense and credits payroll, PPh 21 and BPJS payables, and the accounts of deductions. Salary expense is what is paid and withheld, so a rounded net pay balances. Lines are grouped by mapped accounting department/cost center. A posted run creates one payment batch; `/payroll/{id}/bank.csv` exports employee bank instructions.

## Payslips and access

Posting creates immutable payslip records that also serve as a durable delivery outbox. Initial enqueue errors do not undo a posted run or stop later employees from being queued. The worker runs `payroll:payslip_dispatch` every five minutes to re-enqueue records without `delivered_at`, then `payroll:payslip_email` renders `payroll_payslip_pdf.html` through Gotenberg and sends the PDF with the shared SMTP mail client. The delivery task ID is `payroll-payslip-{payslipID}-{day}`; a task retries at most five times, and the next day has another one until the payslip is delivered.

`/payroll/payslips/{id}.pdf` allows payroll staff, the linked employee user, or that employee's linked manager. Authorization is enforced in the repository query as well as route RBAC. Missing and unauthorized records both return HTTP 404 to prevent payslip-ID enumeration.

## Verification

Run:

```sh
ODYSSEY_TEST_MODE=1 GOTENBERG_URL=http://127.0.0.1:0 go test ./internal/payroll ./jobs ./internal/app
```

Calculator tests cover all TER categories, bracket boundaries, the PP 58 K/0 Rp10m example, BPJS health/JP caps, overtime, prorated/full THR, negative adjustment, and symmetric rounding. Service tests cover approval, balanced journals, deterministic source IDs, and repeated-post idempotency.

`CalculateAnnualPPh21` applies the PMK 168/2023 last-tax-period rule. The release suite loads the
official Tn A worked example from
[`internal/payroll/testdata/pph21_december_2024_tn_a.json`](../../internal/payroll/testdata/pph21_december_2024_tn_a.json)
and asserts the annual liability and final-period amount. Production activation
still requires payroll/legal review of the effective rule version and the
company's operational evidence.
