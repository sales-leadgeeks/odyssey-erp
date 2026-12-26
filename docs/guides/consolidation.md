# Consolidated statements

`/finance/consol` has the balance sheet, the profit and loss, and the trial balance of a
group of companies, as a page, CSV and PDF. They read the posted journals of the members
each time. "Entities" limits a statement to some of the members.

Reading needs `finance.view_consolidation`, exporting `finance.export_consolidation`. A group is open to a
user who may see or set up consolidated figures in all of its enabled members (for the whole
company, not in a branch only), while working in one of them.

| Statement | Amounts | Rate |
|---|---|---|
| Balance sheet, trial balance | Balances on the last day of the month | Closing rate |
| Profit and loss | Movements of the month | Average rate |

- Assets are positive as debits; liabilities, equity and revenue as credits. A contra
  account is negative.
- No closing journal is posted, so what the members earned and have not distributed is a
  line of the equity.
- Everything in the balance sheet is translated at the closing rate, the equity and the
  earnings included. Both sides stay equal, and no translation difference is shown.
- The rates are those in `fx_rates` for the month, for a pair such as `USDIDR`: what one
  unit of the currency of the member is worth in that of the group. A rate has six decimals,
  too few for what a rupiah is worth in dollars: below 1, the pair the other way round is
  used when it is there, so enter `USDIDR` also for a group in dollars. Without a rate there
  is no statement; the page names the pairs. `/finance/consol/rates` keeps them for each month
  and proposes the average and the last of the [daily rates](transaction-fx.md) of that month,
  where there are any. All groups use the same rates, so only those who may change shared
  records (`org.edit`) save them.
- Local amounts are left out when the members use several currencies.
- A member account that is not mapped to a group account is missing in the statement. The
  page and the exports name such accounts, and `consol:refresh` logs them every night,
  together with missing rates and the number of journals that name no company.

## Setting up a group

`/finance/consol/groups` is for those who hold `finance.manage_consolidation` in every company
of a group, also in those that are switched off, while they work in one of them: a group opens
the books of its companies.

1. Name the group, its currency and its companies.
2. Take the accounts of one company as accounts of the group. Others can be added, renamed,
   and removed while nothing uses them.
3. Map the accounts of each company. "Map equal codes" does those with the same code and
   type; an account goes only into one of the same type. The page lists what is left.

A company that is taken out of a group keeps its mapping for when it comes back. Changes are
in the audit trail (`consol_group`, `consol_rate`).

Intercompany balances are not eliminated by these pages: post them with an elimination run
(`/eliminations/runs`). Its journal belongs to neither company; it is part of a statement
that has both, and of no other. A run takes the smaller of two opposite balances: at the end
of the period, or within it for revenue and expenses. What was eliminated before is taken
off, so a run posts only what is left. It posts the amount that the simulation showed, and
can be reversed. It compares the balances as they are in the books, so
both companies have to keep them in one currency. For others, enter a manual journal in each
company, against a clearing account that is mapped to the same group account in both.

## Known limits

- Equity is not kept at historical rates, and there is no share for minority owners.
- Journals without a company are in no statement of a group. Only entries from before
  migration 000176 can lack one; its first lines say how to find and complete them.
