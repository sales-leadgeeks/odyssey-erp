# Operator handoff

What is left to do for somebody with access to the real systems. It grows with each change on this
branch and is complete only when `.autopilot/STATE.md` says `COMPLETE`.

## Order of an upgrade

1. Take a backup and try to restore it.
2. Run the read-only queries at the top of each new migration (000147 and later) and settle what
   they list.
3. Enter the accounts below, as far as the pages of the running release allow it; the rest directly
   after the migration, before anybody posts.
4. **Stop the worker of the earlier release, and wait until it has ended.** It would post supplier
   invoices that the new policies hold back, and it does not understand the payment events that the
   new release writes.
5. Migrate. Migrations wait for running transactions, and everything else waits for them: do it when
   nobody works, or set `lock_timeout` for the user that migrates and try again.
6. Start the web application, then the worker of the same release.

## Accounts that automatic postings need

`/accounting/account-mappings` lists all of them with those that are missing. New since `v0.10`:

| Key | What | Without it |
| --- | --- | --- |
| `ap.invoice.tax_input` | Input tax. The same account as `VAT_INPUT` in the tax settings, or the tax recap never agrees | Supplier invoices with tax are not posted |

## To confirm by the owner

`.autopilot/DECISIONS.md` lists every decision that was made without the owner. Those marked
"confirm" about supplier invoices:

- Earlier matching policies post what agrees by themselves. End them on
  `/finance/ap/matching-policies` and enter new ones if a person has to look (decision 75).
- Tolerances start at zero, and somebody else accepts differences. A company with one person in
  payables needs a second one (decision 76).
