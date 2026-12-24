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
| Transfer | One entry in each account and one journal. Between two currencies the received amount is needed as well; within one it has to be the same, and bank charges are a transaction of their own. |

A foreign amount is posted at the rate of the day of the transaction. Without a rate, an
entry is refused. In a transfer, the side in the base currency says what it is worth; when
both sides are foreign, the amount that was sent does, at its rate. Two bank accounts that
share a ledger account need no journal between them. The date has to be in an open
accounting period. A form counts once, however often it is sent. Nothing can be recorded in
an account that is not active, or whose ledger account is not.

## Statements of the bank

1. Choose a CSV, OFX or QFX file of at most 5 MB. The next page shows the totals, the
   first 500 rows, and which of them the account has already. Nothing is saved yet.
2. Import. The new rows are saved together, and wait for a journal.
3. For the waiting rows, do one of these:
   - **Post** them: tick the rows and choose the account of the other side.
   - **Match** a row with an entry that was recorded here before, such as a transfer or a
     settled payment. The entry becomes reconciled, and the row no longer counts. The page
     offers entries of the same amount within 31 days, each for one row only.
   - **Reconcile** it when another document has recorded it in the ledger, such as a
     customer receipt.

An import can be undone on the page while none of its rows has been posted, matched or
reconciled.

A CSV file needs a column for the date (`date`, `tanggal`) and one for the amount
(`amount`, `jumlah`, `nominal`), or one each for `debit` and `credit`. Columns may be in any
order; the separator is a comma, a semicolon or a tab. A description and a reference are
optional.

A file with any mistake is not imported at all; the page names the lines. In particular:

- Two columns of the same meaning are refused, for either could be meant. So is an amount
  next to a column for debit or credit.
- All dates of a file are read in one way: year first, day first, or, when a date would
  then not exist or not have come yet, month first. A date in the future is refused.
- `1,000.50` and `1.000,50` are both understood; in a file with commas between the columns
  they need quotes, and a line with too many fields is refused. An amount such as `1.000`
  could be one or a thousand, so it is refused.
- `DB` or `CR` can stand behind the amount, or in a column of its own that has no title or
  the title `D/K`. Under any other title the file is refused, for passing over it would
  turn payments into receipts.
- An OFX file with several accounts, or in another currency than the account, is refused.
- The file is UTF-8 or the older Western encoding of Windows.

A row is known when the account has one from a statement with the same date, amount and
reference; without a reference, the description decides. The number that a bank gives a row
(`FITID`) is its reference, because some banks start again with every file. Two equal rows
in one file are two transactions, unless the bank gave them one number. The same rows are
recognised in another file format, and those that an earlier release imported.

Bank feeds use the same import, with the number of their provider. They never post and
never reconcile.

The `v0.10-core` profile can match and reconcile the rows of a statement, but not post them
or undo an import.

## Known limits

- A reconciliation cannot be taken back on the page.
- `/accounting/banks/statements` is an older, separate worksheet: it takes the first bank
  account of the company, and does not know what was imported before.
