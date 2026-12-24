# Open findings of the review of "post payments and voids, and every document with its journal"

- H1 Foreign purchase: the receipt books qty x unit cost unconverted, the invoice the converted base amount, so the difference stays on GRIR (`hooks.go` goodsAccount, HandleGRNPosted). Convert the receipt; settle GRIR with what the receipt booked.
- H2 Void with a locked tax period: ledger reversed, tax document stays issued, no retry (`ar/service.go`, `ap/service.go`). Cancel or check tax in the transaction of the void.
- M1 Void and post show an error when there is no tax document (`tax` CancelSource returns ErrNoRows).
- M2 "Nothing was saved" is shown by callers that are not atomic (POS, banking): drop it from the shared text.
- M3 An invoice made from an order whose goods were received with a journal goes to expense; GRIR never clears.
- M4 Tests that do not notice: journal error ignored in debit and credit notes; `FOR UPDATE` removed from LockInvoices; worker AR service without a ledger.
- L1 no seed maps `ap.debit_note.*`. L2 goods return of a receipt without a journal credits stock twice. L3 one payment twice on one foreign invoice books one FX journal. L4 a settlement for a capture booked by the earlier release is parked as a false alarm. L5 ErrInvalidStatus of ar and ap has no message. L6 realistic seed uses another source module for AR invoices. L7 rounding of partial payments. L8 docs: account-mapping, marketplace-import-parked, comment in ap_wiring.
- O1 the server never sets the FX resolver. O2 treasury settlement does not use LockInvoices. O3 AR/AP journals carry no company (Phase 2). O4 AP aging ignores debit notes. O5 Stripe and mockpay events carry no order id.
