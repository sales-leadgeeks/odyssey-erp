# F-75: files that Coretax imports

The tax office publishes its templates on
<https://www.pajak.go.id/id/reformdjp/coretax/template-xml-dan-converter-excel-ke-xml>. That host is not reachable from
the build environment, so nothing here is confirmed by an official file. What follows is how Odoo 18 writes output tax
invoices (`addons/l10n_id_efaktur_coretax` in its public repository, read 2026-12-25). Names and codes are the format of
the tax office; no code was taken.

Root `TaxInvoiceBulk` (`xmlns:xsi`, `xsi:noNamespaceSchemaLocation="TaxInvoice.xsd"`), then in order:
`TIN`, `ListOfTaxInvoice` / `TaxInvoice` with `TaxInvoiceDate` (YYYY-MM-DD), `TaxInvoiceOpt` (`Normal`), `TrxCode` (01 to
10), `AddInfo`, `CustomDoc`, `CustomDocMonthYear`, `RefDesc` (our number), `FacilityStamp`, `SellerIDTKU` (22 digits),
`BuyerTin` (16 digits, or sixteen zeros), `BuyerDocument` (`TIN`, `National ID`, `Passport`, `Other ID`), `BuyerCountry`
(ISO alpha-3), `BuyerDocumentNumber`, `BuyerName`, `BuyerAdress` (spelled so), `BuyerEmail`, `BuyerIDTKU`,
`ListOfGoodService` / `GoodService` with `Opt` (`A` goods, `B` service), `Code` (6 digits, `000000`), `Name`, `Unit`
(`UM.0001` ... `UM.0039`; Kilogram 0003, Liter 0007, Meter 0013, Unit 0018, Set 0019, Piece 0021, Boks 0022, Jam 0027,
Kegiatan 0030, Lainnya 0033), `Price`, `Qty`, `TotalDiscount`, `TaxBase`, `OtherTaxBase`, `VATRate`, `VAT`, `STLGRate`,
`STLG`.

`TaxBase` is price times quantity less discount. With the rate of 12% for goods that are not a luxury, `OtherTaxBase` is
11/12 of it and `VAT` 12% of that (code 04); with code 01 both bases are equal. At most 1,000 invoices in a file.

Returns, BPPU and BPNR: no description was reachable.

## State

Built for output invoices (`internal/tax/coretax_*.go`). Open: returns and withholding slips (F-82), once their files are
at hand. `sameTemplate` compares an uploaded file with what the program writes.
