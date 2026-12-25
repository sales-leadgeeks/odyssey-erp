# Payroll (Q-17): plan

Three commits, each usable alone.

## 1. Set up and run (migration 000194)
- `/payroll/settings` (permission `payroll.policy.admin`): rules of the company from a day on (overtime
  divisor and multipliers, JKK risk class, rounding), the five accounts, components (additions and
  deductions; taxable, counts for BPJS), periods (the next month is filled in).
- `/payroll/{id}`: the lines of a run, employees without a salary for that day, what is missing before it
  can be posted; calculate, submit, discard a draft, post an approved run whose posting failed.
- Per run while it is a draft: one-off additions and deductions with a reason, THR (proposed from months of
  service, editable). Per employee: recurring components (on the run and with the salary in HR).
- Posting: journal, status, batch and payslips in one transaction. A run whose journal was posted by an
  earlier release without the rest is finished.
- Engine: nobody hired after the end of the period; components that are not taxable are not taxed; a net
  pay below zero is refused with the name; the mock rates of `indonesia.go` go away.
- Submitting is refused while accounts, an open accounting period or bank accounts are missing.

## 2. Annual PPh 21
- Rules of the year are data with a source, entered on the settings page, nothing preset: job expense rate
  and cap per month, rounding, brackets. Reviewed by somebody else, like tax rules.
- Figures from before Odyssey (or a former employer) per employee and year: gross, pension, withheld.
- The last tax period of an employee (December, or the month in which they leave) uses
  `CalculateAnnualPPh21` over the posted runs of that year. Without rules for the year the run is refused:
  withholding by TER in the last period is wrong. A refund to the employee is possible.
- A page and CSV per year: gross, pension, PTKP, tax, withheld.

## 3. Pay out and correct
- A posted run is paid: journal payroll payable against a bank account, once; status of the batch.
- A posted run can be reversed with a reason before it is paid: the journal is reversed, payslips are
  marked, and a new run for the period is possible.
