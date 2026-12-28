# Units per product

A product is bought by the carton and sold by the piece. Each product has a **base unit**, which is the unit on its form. Stock,
reservations, movements, counts, planning, production, costs and reports count in it. A product can have
**further units**, each with what one of it is in the base unit: a carton is `12`, a third of a kilo is `1/3`.
Not in `v0.10-core`.

## Setting them up

On the page of the product (`/masterdata/products/{id}`, right `master.edit`): the unit, how much one of it is, whether it
is for buying, for selling or both, and its barcode. Every company sees the units of a shared product, and only an
administrator of the organization changes them. Barcodes belong to the company.

- Once a document has used a unit, how much it is does not change any more. Switch it off and add another unit with
  another name. What was ordered in it can still arrive, be billed and go back in it.
- The base unit cannot be changed once anything counts in it: stock or movements, purchase or sales documents, price
  lists, recipes or production orders, or a further unit. The form says which. This holds in all profiles.

## On documents

Requests, orders, requests for quotation, receipts, returns and bills ask for a unit in each line as soon as some
product has a further one. Left out, it is the base unit. Programs send `unit` with its name.

- A line keeps the unit it was written in, the quantity in it, the price for one of it, and how much the unit was on that
  day. That is what pages, PDFs and emails show, and what totals are made of: quantity times price as they stand there.
  The quantity in the base unit is beside it.
- A quantity has to come out in four decimals in both units. One third of a kilo does not; the message names the nearest
  quantities that do. Nothing is rounded.
- A receipt can use another unit than its order: ordered by the carton, 7 pieces arrive.
- Reports, exports and what was received or billed of an order are in the base unit, and name it.
- The barcode of a carton counts what is in it when goods are picked. A quantity with it is a number of cartons.

## What goods cost

1,000 cartons of 12 at 100.00 are 100,000.00 in the ledger, not 12,000 pieces at 8.3333. Each receipt gets its part of what
the line of the order costs, in cents, and **the last part gets the rest**, so that all of them come to the order.

"Last" is the part that completes the ordered quantity. Drafts of receipts count, cancelled receipts and
goods that were sent back do not. If the last part goes back or its receipt is cancelled, the one that fills the
gap is the last. The same holds for the returns of a line of a receipt: the one that returns the last of it takes back the rest
of its value. It holds for the bills of an order, too.

A cost that somebody types on a receipt instead of the price of the order counts as it stands. The average cost of
the stock has four decimals as before; what is left of a value by that shows in the difference between stock and ledger.

## Prices, contracts and matching

- The last price of a supplier is proposed for the unit of the line. Contracts are about the base unit: a carton without a price
  costs what the contract says for its pieces, rounded to four decimals, and is compared with that.
- Suppliers answer a request for quotation with a price for the unit that was asked for.
- Three-way matching compares quantities in the base unit and prices for the unit of the bill. A bill can be written in
  another unit than its order; choose it beside the quantity. A line that nobody changes keeps its amount, with the
  cent of the rest.
- A debit note credits its part of what the bill charged.
