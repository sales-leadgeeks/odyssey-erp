# Expense claims

An employee claims what they paid for the company in the portal, their manager decides, the claim is
posted, and finance pays it. The code is in `internal/hr/expenses`.

| Step | Where | Who |
|---|---|---|
| Claim, with a receipt from document management | `/portal/app`, "Leave and claims" | the employee |
| Decision | `/approvals`, by the policy for `EXPENSE` | the approver |
| Posting | with the decision, or `/hr/expenses/payments` | `hr.expense.pay` |
| Payment | `/hr/expenses/payments` | `hr.expense.pay` |
| Overview of all claims | `/hr/expenses` | `hr.expense.admin` |

`v0.10-core` has the claim, the decision and the overview; there an approved claim is not posted.

## Settings

On `/hr/expenses/payments`, for each company:

- **The account for what is owed to employees**, a liability. Nothing is posted before it is chosen.
- **Categories**, each with an expense or asset account. Once there are any, employees choose from them.
  Names are compared without regard to capitals.

## Posting

The entry debits the account of the category and credits what is owed to the employee. If the category
has an account and today's month is open, it is made in the moment of the approval. Otherwise the
claim waits under "Not posted yet", where somebody chooses the account and the day. The decision never
fails because of the ledger.

Claims that were approved before this release wait there, too. **Withdraw** those that were paid another
way.

## Payment

Tick the claims, choose the bank account and the day on which the money left. That is one entry, like the
one line on the statement of the bank. This records a payment; it does not send one.

- Nobody posts or pays their own claim.
- A payment that was recorded by mistake is **undone** with a reason: its entry is reversed today, and the
  claims can be paid again.
- An approved claim that is not paid can be **withdrawn** with a reason; its entry is reversed.

Every step is in the audit log. Claims are in rupiah. Paying them with the payroll, advances, and taxes on
benefits are not covered.
