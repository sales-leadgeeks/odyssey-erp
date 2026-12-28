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

A row that is money without an invoice becomes an [advance](advances.md) from here.

Payments of customers and to suppliers, refunds of unused money and payment batches can name
a bank account in their currency. Their journal then goes to the ledger account of that bank
account in place of `ar.payment.cash` or `ap.payment.cash`, and the entry is here, to be matched
with the row of the statement. A reversal takes both back. A payment that names none is as
before: post its row of the statement against that cash account, which moves the money to where it is, or
reconcile the row by hand. By hand is not possible while an entry of the same amount that was recorded here waits to be matched, and an
account in a foreign currency with such rows cannot be [revalued](transaction-fx.md#revaluation-at-the-end-of-a-month). Payments that were recorded before the
upgrade name none, other than those that a provider made.

At the end of a month, what is on accounts in foreign currencies is
[valued at the rate of that day](transaction-fx.md#revaluation-at-the-end-of-a-month).

## Statements of the bank

1. Choose a CSV, OFX or QFX file of at most 5 MB. The next page shows the totals, the
   first 500 rows, and which of them the account has already. Nothing is saved yet.
2. Import. The new rows are saved together, and wait for a journal.
3. For the waiting rows, do one of these:
   - **Post** them: tick the rows and choose the account of the other side.
   - **Match** a row with an entry that was recorded here before, such as a transfer or a
     payment that names this account. The entry becomes reconciled, and the row no longer counts. The page
     offers entries of the same amount within 31 days, each for one row only.
   - **Reconcile** it when another document has recorded it in the ledger, such as a
     customer receipt.

An import by a user can be undone on the page while none of its rows has been posted,
matched or reconciled. Rows that a later import passed over as known are gone as well then:
import that file again.

### Straight from the bank

Transactions can come from the bank without a file (not in `v0.10-core`). The program speaks the
bank statement service of SNAP, the national standard that Bank Indonesia prescribes to banks.

1. Ask the bank for access to **Bank Statement** (service code 14) and give it your public key.
2. An administrator (`org.edit`) adds **Bank (SNAP BI)** under `/settings/integrations`. The secret
   is a JSON object with what the bank gave: `base_url` (all that stands before `/v1.0`),
   `client_key`, `client_secret`, `partner_id`, `channel_id`, and your `private_key` in PEM format,
   its lines separated by `\n`. Switching the connection on asks the bank whether the keys are right.
   BCA wants `"whole_days": true` as well. A bank that writes signatures in hexadecimal needs
   `"hex_signatures": true`.
3. Whoever has `finance.bank_feed.manage` chooses under `/finance/bankfeeds` which bank accounts are
   fetched, and from which day. **Fetch now** asks for them. The worker does it by itself when the
   [payment rules](supplier-payment-batches.md) say so, at the pace that is set there.

Rows come once, whenever they are fetched, and wait for a journal like those of a file. Only days
that are over are fetched, as a bank may still change those of today; the last three days are looked
at again, for what was booked late. A row whose text the bank changes after its day comes a second
time: undo is not possible, so leave the first one or reconcile it by hand. The page shows what each
attempt brought and why one failed; other accounts of the connection go on. After a failure the
worker tries again in an hour. Whoever stops an account keeps its transactions.

Files and fetching do not mix well, as a bank may give another reference or text in each. An account
with rows of files is fetched from the day after them, and no file should be imported for days that
were fetched. Rows with the same day, amount and text are recognised either way.

Not certified with a bank: the interface was built from the published standard and tested with a
stand-in that checks tokens and signatures. Try it with the sandbox of the bank first.

### Files

A CSV file needs a column for the date (`date`, `tanggal`) and one for the amount
(`amount`, `jumlah`, `nominal`), or one each for `debit` and `credit`. Columns may be in any
order; the separator is a comma, a semicolon or a tab. A description and a reference are
optional.

A file with any mistake is not imported at all; the page names the lines. In particular:

- Two columns of the same meaning are refused, for either could be meant. So is an amount
  next to a column for debit or credit.
- All dates of a file are read in one way: year first, day first, or, when one of them
  would then not exist, month first. A date in the future, or more than ten years ago, is
  refused: it shows that day, month and year were taken for each other.
- `1,000.50` and `1.000,50` are both understood; in a file with commas between the columns
  they need quotes, and a line where a comma seems to have cut an amount is refused. An
  amount such as `1.000` could be one or a thousand, so it is refused.
- `DB` or `CR`, or a word such as `Debit`, `Kredit`, `Masuk` or `Keluar`, can stand behind
  the amount or in a column of its own, titled `D/K`, `Type`, `Jenis`, `Mutasi` or not at
  all. An amount with a sign of its own has to agree. When such words are in a column with
  another title or among other words, or when a column with such a title has words that are
  not known and no amount has a sign, the file is refused: passing over it would turn
  payments into receipts.
- An OFX file with several accounts, in another currency than the account, or with a type
  that contradicts the sign of the amount is refused.
- The file is UTF-8 or the older Western encoding of Windows.

A row is known when the account has one from a statement with the same date, amount,
reference and description. With another description, that date, amount and reference have to
occur equally often in the file and in the account; without a reference, or with one that has no digit, such as `-` or `BIFAST`, the
description decides. The number that a bank gives a row (`FITID`) is its reference, because
some banks start again with every file. Two equal rows in one file are two transactions,
unless the bank gave them one number. The same rows are recognised in another file format
when the reference is the same there, and so are those that an earlier release imported.
Look at the preview: a payment that is wrongly shown as known can be recorded by hand.

`/accounting/banks/statements` lists the statements of all accounts of the company. "Mark as checked" there says that
somebody has compared a statement with the bank; it changes no transaction, and its import cannot be undone any more. Its
import leads to the page of the account: there is one way to import a statement.

A reconciliation can be taken back (not under `v0.10-core`): the transaction is as it was before it was reconciled at all, and a row of a
statement that was matched with an entry waits again.

Card, QRIS and transfer money of the till arrives through `/finance/banking/till`; see
[Card and transfer money](pos.md#card-and-transfer-money).

Bank feeds use the same import, with the number of their provider. They never post and
never reconcile.

The `v0.10-core` profile can match and reconcile the rows of a statement, but not post them
or undo an import.

## Known limits

- A reconciliation cannot be taken back on the page.
