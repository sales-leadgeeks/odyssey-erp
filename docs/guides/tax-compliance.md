# Tax Compliance

Odyssey provides immutable Indonesian tax documents and ledgers under `/tax`.
Migration `000048_tax_compliance` adds effective-dated rule versions, PPN rates,
PPh 23/PPh 4(2) withholding types, tax codes, company NPWP/NITKU identity,
faktur ranges, account mappings, reporting periods, audit events, and versioned
Coretax export schemas.
Migration `000049_tax_capture_outbox` adds a transactionally written capture
outbox and reviewed per-schema XML declaration/field controls.

## Regulatory configuration

No current rate is silently seeded. Production configuration is usable only
when its version contains the official source URL and checksum plus
`reviewed_by`/`reviewed_at`. Reviewed effective ranges cannot overlap. This is
important because the 2025 PPN treatment may combine a 12% statutory rate with
an 11/12 DPP factor; it must not be flattened into an unversioned 11% formula.

Review configuration against the official DJP references:

- [Coretax XML templates and converters](https://www.pajak.go.id/id/reformdjp/coretax/template-xml-dan-converter-excel-ke-xml)
- [DJP PPh 23/26 guidance](https://www.pajak.go.id/id/pph-pasal-2326)
- [DJP PPh Pasal 4 ayat (2) guidance](https://www.pajak.go.id/id/pph-pasal-4-ayat-2)
- [PMK 11/2025 DPP Nilai Lain](https://www.pajak.go.id/id/peraturan/ketentuan-nilai-lain-sebagai-dasar-pengenaan-pajak-dan-besaran-tertentu-pajak-pertambahan)

Before posting taxable documents, set up on `/tax/settings` (not in `v0.10-core`; permission
`tax.config.manage`). The page lists what is missing today.

1. **Identity of the company**: registered name and address, NPWP and NITKU, from a day on. A new
   one ends the one before; the same day corrects it, and one that has not begun can be removed.
2. **Accounts** for `VAT_OUTPUT`, `VAT_INPUT`, `PPh23` and `PPh4(2)`. Those for VAT have to be
   the accounts of the account mapping (`ar.invoice.tax`, `ap.invoice.tax_input`).
3. **Numbers** for output tax invoices. No number can be registered twice, by any company.
   Stopping a range gives out no other number of it from that moment.
4. **Rates and codes**. Every company uses them, so entering them takes `org.edit` as well, unless
   there is only one company. A version replaces all rates of its kind, so it repeats those that stay. A rule
   names its official address and a copy of the regulation, of which only the SHA-256 is kept.
   It holds once somebody else has approved it; a rule that was open until then ends the day
   before. A rule that nobody has approved, or that has not begun, can be deleted. Invoices whose withholding type
   belongs to a rule that has ended ask for the type again when they are paid.
5. For the export, an official schema whose SHA-256 is its reviewed checksum. It has no page yet.

## Document and ledger lifecycle

Posting an AR/AP invoice snapshots posted source totals, counterparty tax ID,
the exact effective rule version, DPP, PPN, and source hash. Amounts are in whole
rupiah; those of an invoice in a foreign currency, and of its notes, are converted
at the rate that the invoice was posted with. A company whose base currency is not
the rupiah gets no tax document for a foreign invoice. Posted credit/debit
notes use a negative ledger sign. Withholding from suppliers is described below.

Tax documents, withholding records, ledger rows, correction events, and export
records reject update/delete operations in PostgreSQL. Cancellation and
replacement append an event and a reversing ledger row, dated like the journal
that takes the document back; both that tax period and the original one have to
be open. The original record is never rewritten. Voiding an invoice does this by
itself. Nobody can cancel the record of a document that stands: its journal would
stay, and the month could never be locked. What earlier releases allowed is put
right when such an invoice is voided, or by "Rebuild from posted sources" if it
was already. An invoice of another month whose tax waits for a tax number or a
number range is not voided before it is recorded; the page of taxes lists it. For
a party that has no tax number, write a credit or debit note instead. Where the
company had not set up its tax for that day, nothing is asked for, and that month
may not agree with the ledger then. Migration `000187` corrected documents of foreign
invoices that had been recorded with their amounts as if they were rupiah, by a
row in `tax_document_corrections` and a second ledger entry; those in locked
periods stay, and its header has the query that lists them. Reversing a supplier payment takes back what was withheld with
it, in the tax period of that day. Duplicate source documents and faktur numbers are prevented by
unique constraints.

AR/AP posting writes a tax-capture outbox row in the same database transaction
as the source status change. The worker retries incomplete captures every five
minutes, so an accounting integration succeeding while the immediate tax hook
fails cannot permanently omit the tax document. **Rebuild from posted sources**
remains an explicit recovery/audit control. Both paths use idempotent source
keys and never read editable browser totals.

VAT of [advances](advances.md#vat) is recorded with the advance, and goes back with each invoice that uses it, if the company has
chosen so. These records follow the advance and are not corrected here.

## Sales at the till

Retail customers get no tax invoice, so a shop reports what it sold in total. Whether a company
may do that is for its tax adviser to say; then tick **Penjualan di kasir dilaporkan gabungan**
in the identity of the company, from the first day of a month. From then on every completed
ticket with VAT gets a tax record without a number, from the same queue as invoices, and
**Rebuild from posted sources** makes those for tickets since that day; the worker goes on with
a long list. A refund has a record of its own on its own day, so it also works when the month of
the sale is locked, or was reported elsewhere. `/tax` shows the sales by day; the export of tax
invoices leaves them out. Without that setting, a period with VAT from the till does not agree
with the ledger and cannot be locked. A ticket counts on the day on which its last payment was
taken. Releases before migration `000193` booked the sales of the till without VAT; those tickets,
and refunds of them, have no tax record either. What they owe has to be corrected by hand.

## Tax withheld from suppliers

Choose the type on the supplier invoice (**Pajak yang dipotong dari pemasok**). The types of a
reviewed rule that hold today are offered. The rule says for each type when it is withheld: with
the payment, or with the invoice. The choice can change until the invoice is settled or a payment
batch has it. It needs books in rupiah, the tax number of the supplier, a tax code of the type and
an account for its article. The tax number is on the page of the supplier; one who has none gets the
sixteen zeros that the tax office prescribes. A rule can have a second rate for such suppliers, which
is not lower; without it, nothing of a type can be paid to them or posted with it. When a rule has
been replaced, an invoice keeps its type.

**With the invoice**, the tax is withheld for the whole invoice on the day on which it is posted, or
when the type is chosen later, for the day of the invoice. That month must not be locked, and nothing
of the invoice may be paid yet. It settles its part of the invoice like a payment without money, and
is in the list of payments as such: one journal debits payables and credits the account of the tax.
It is not reversed by itself. Another type, or none, on the invoice gives it back, as voiding the
invoice does. On a posted invoice that takes the right to post invoices (`finance.ap.post`).

**Notes** give tax back, for their amount without VAT. A debit note for a half of an invoice gives back
the half of what was withheld with it. One for a paid invoice takes money off its last payment first, and with it the tax that was
withheld for that part: the supplier owes the money, and the tax office is owed less. That goes into the
tax period of the note. If the month of the payment was reported already, the slip has to be corrected
with the tax office as well.

**With the payment:**
The tax is the rate on the invoice amount without VAT, in whole rupiah. Enter the money that is
paid; the tax belonging to it is added and settles the invoice as well. 545,000 for an invoice of
1,000,000 and 110,000 VAT at 2% settles 555,000. At most what is left after the tax can be paid.
One journal debits payables with both, and credits the bank and the account of the tax; the tax
record and the tax ledger are written in the same transaction, or the payment is refused. An
invoice in a foreign currency is withheld from at the rate of the payment date.

Settlements of payment batches do the same. A batch refuses an invoice whose tax could not be
recorded, because the money cannot be called back; while an invoice is in a batch nothing else
pays, credits, voids or changes it. That ends when the payment is booked, or when a provider
reports that it failed or was cancelled. Nobody changes a batch that is being paid. Confirming a batch that the bank paid records a payment
for each supplier, on the day that is given and from the account of the bank. If the bank did not
pay it, somebody ends it with a reason (`POST /finance/treasury/batches/{id}/cancel`), and its
invoices are free again. News of a payment in a month that is closed or locked is
booked today, with the real day in its note. Reversing a payment takes the tax back on the
day of the reversal. Payments of earlier releases with a type left the full amount to the supplier
and recorded the tax without a journal: their period shows a difference that a manual journal does
not remove; ask the tax adviser.

## Reconciliation, locking, and export

The monthly recap groups each tax category by its effective mapped GL account.
It compares the tax ledger with the journals of the same kind of documents, each
rounded to the rupiah, because the general ledger has cents. What else moved the
account, such as a payment to the tax office or a manual journal, is shown as
"Other movements" and does not count. Output tax of sales
at the till counts as well; see [below](#sales-at-the-till). The ledger keeps cents that are not
paid to the tax office; write them off now and then.

A tax period can be locked once it is over, when no category differs by even one
rupiah and every posted document of it has a tax record, also those without tax. It
cannot be opened again. It is refused while money that a provider paid out waits to be
booked (`/finance/treasury/operations`). A customer or a supplier without a tax number, such as one abroad, needs
the number that the tax office prescribes for that (sixteen zeros at the time of
writing) before the document can be recorded. Void an invoice in the month in which
its tax document was replaced: the tax goes back with the replacement and the
journal with the void. Once locked, database triggers reject new documents,
withholding, or ledger rows for that period.

Coretax XML generation is a POST action and requires `tax.report.export`. The output stores schema
version, content SHA-256, record count, DPP, and tax total. The application checks
the reviewed schema artifact checksum and XML structure. XML declaration and
optional elements such as `Sign` are effective schema-version data, not
hard-coded assumptions; `Sign` is omitted unless that reviewed schema enables it.

The local release suite also exercises the configured Coretax HTTP contract:
reviewed XML is posted to an explicit validator path, non-2xx or non-accepted
responses fail closed, and returned record counts/totals are compared with the
immutable export before a zero-difference GL recap is locked. This deterministic
contract test does not replace the official DJP XSD/converter and Coretax
staging/import evidence below.

### Tax invoices for Coretax

`/tax/coretax` (not under `v0.10-core`) writes the file that Coretax imports for output tax
invoices, and takes the numbers that it gives. It replaces "Export Coretax XML", whose
format is our own and cannot be imported; that button is left under `v0.10-core` only.

1. **Template.** Somebody who may change what companies share downloads the sample XML (or
   its XSD) for *faktur pajak keluaran* from the tax office, uploads it with its address and
   the VAT rate that it writes, and somebody else reviews it. A file with other elements, or
   in another order, than the program writes is refused: the program needs a change then. No
   file can be written without a reviewed template. The structure in the program comes from
   public descriptions and was not compared with the official file yet, so that comparison
   is the first thing to do.
2. **Numbers.** Choose "Coretax gives the numbers" with the identity of the company in the
   tax settings, from a day on. Invoices from that day use no number from a range of ours.
   The usual transaction code is chosen there, 04 at first.
3. **Complete.** The page lists the invoices of a tax period that wait for a number, with
   what is missing: identity, NITKU and country of the buyer; codes of units; a description
   for an invoice without lines. Goods have the general code 000000 unless another one is
   entered, and are goods unless they are said to be a service. Invoices without VAT are not
   listed and need no number. If you made a tax invoice with code 07 or 08 for one in Coretax,
   enter its number in the same way as the others.
4. **File.** It takes the complete invoices that are in no file yet, up to 1,000. If
   Coretax refuses it, withdraw it with the reason, and its invoices go into the next one. The
   page says so when an invoice is voided after its file was written: withdraw the file if it was
   not imported yet, and otherwise enter the number and cancel the tax invoice in Coretax.
5. **Numbers back.** Paste a line for each invoice: our number, a tab or semicolon, that of
   Coretax. All lines are stored or none, and each wrong one is named. With "Replace", two
   invoices can swap their numbers. A tax period cannot be
   locked while an output invoice has no number.

A line at 11% is written with a base of 11/12 of its price at 12%, as the template asks for;
the rate comes from the template and that of the line from the invoice. An invoice in a foreign
currency has its VAT rounded in cents of that currency, and Coretax works it out in rupiah: the two
can differ by about a hundred rupiah a line. The page shows what the file says; write the difference
off with the other cents. Codes 07 and 08, lines
without VAT, replacements and returns are entered in Coretax itself; the numbers of invoices
that were made there are entered here in the same way. Withholding slips have no file yet.

### Release gate

Structural validation is not proof that DJP will accept a file. For every schema
version, tax staff must validate representative invoice, return, credit/debit
note, cancellation, replacement, partial-payment, and rounding files against
the current official XSD/converter and complete a Coretax staging/portal import.
Record the reviewed official artifact and checksum only after that validation.
Production export remains blocked when no reviewed schema is active.

Tax staff must complete and retain the
[Coretax schema validation and release sign-off](tax-staff-coretax-validation.md)
before activating each schema version for production filing.

## Permissions

- `tax.view`: documents and recap.
- `tax.config.manage`: reviewed configuration and posted-source rebuild.
- `tax.period.lock`: close a reconciled tax period.
- `tax.document.correct`: cancellation and replacement events.
- `tax.report.export`: generate and download authority exports.
