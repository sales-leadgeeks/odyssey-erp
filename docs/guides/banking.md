# Bank accounts

`/finance/banking/accounts` shows the bank accounts of the company, what is on them and
how much of that no journal knows of yet. Every amount of an account is in its own
currency; the ledger is in the base currency of the company.

Reading needs `finance.gl.view`, everything else `finance.gl.edit`. Accounts, ledger
accounts and transactions of another company are not found.

## Recording

| Action | What it does |
|---|---|
| New account | Name, number, currency, opening balance and the asset account of the ledger. The opening balance is not posted: enter it with the opening journal. |
| Record a transaction | One entry and its journal, together or not at all. A negative amount leaves the account. |
| Transfer | One entry in each account and one journal. Between two currencies the received amount is needed as well. |

A foreign amount is posted at the rate of the day of the transaction. Without a rate, an
entry is refused. In a transfer, the side in the base currency says what it is worth; when
both sides are foreign, the amount that was sent does, at its rate. Two bank accounts that
share a ledger account need no journal between them. The date has to be in an open
accounting period. A form counts once, however often it is sent.

## Statements of the bank

1. Choose a CSV, OFX or QFX file of at most 5 MB. The next page shows every row, and
   which rows the account has already. Nothing is saved at this point.
2. Import. The new rows are saved together, and wait for a journal.
3. For each waiting row, do one of these:
   - **Post** it, by choosing the account of the other side.
   - **Match** it with an entry that was recorded here before, such as a transfer or a
     settled payment. The entry becomes reconciled, and the row no longer counts. The page
     offers entries of the same amount within 31 days.
   - **Reconcile** it when another document has recorded it in the ledger, such as a
     customer receipt.

A CSV file needs a column for the date (`date`, `tanggal`) and one for the amount
(`amount`, `jumlah`, `nominal`), or one each for `debit` and `credit`. Columns may be in any
order; the separator is a comma, a semicolon or a tab. A description and a reference are
optional.

A file with any mistake is not imported at all; the page names the lines. In particular:

- Two columns of the same meaning are refused, for either could be meant.
- All dates of a file are read in one way: year first, day first, or, when that is
  impossible, month first.
- `1,000.50` and `1.000,50` are both understood, and `DB` or `CR` behind an amount. An
  amount such as `1.000` could be one or a thousand, so it is refused.
- An OFX file in another currency than the account is refused.

A row is known by the number that the bank gives out once (`FITID`), or else by its date,
amount and reference. Two equal rows in one file are two transactions.

Bank feeds use the same import. They never post and never reconcile.

The `v0.10-core` profile has no posting of statement rows; it can match and reconcile them.

## Known limits

- A reconciliation cannot be taken back on the page.
- `/accounting/banks/statements` is an older, separate worksheet: it takes the first bank
  account of the company, and does not know what was imported before.
