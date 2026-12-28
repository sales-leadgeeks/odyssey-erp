# Units per product

A product is bought by the carton and sold by the piece. Each product has a **base unit**, which is the unit on its form. Stock,
reservations, movements, counts, planning, production, costs and reports count in it. A product can have
**further units**, each with what one of it is in the base unit: a carton is `12`, a third of a kilo is `1/3`.
Not in `v0.10-core`.

## Setting them up

On the page of the product (`/masterdata/products/{id}`, right `master.edit`): the unit, how much one of it is, whether it
is for buying, for selling or both, and its barcode. Every company sees the units of a shared product, and only an
administrator of the organization changes them. Barcodes belong to the company, which sets its own also for a shared product.

- Once a document or a price list has used a unit, how much it is does not change any more. Switch it off and add another unit with
  another name. What was ordered in it can still arrive, be billed and go back in it.
- The base unit cannot be changed once anything counts in it: stock or movements, purchase or sales documents, price
  lists, recipes or production orders, or a further unit. The form says which. This holds in all profiles.

## On documents

Requests, orders, requests for quotation, receipts, returns, bills, quotations, sales orders, deliveries, the till and price
lists ask for a unit in each line as soon as some product has a further one. Left out, it is the base unit. Programs send
`unit` with its name, or `uom` with `product_id` for quotations and orders. A line of `POST /pos/tickets` can
have `unit`.

- A line keeps the unit it was written in, the quantity in it, the price for one of it, and how much the unit was on that
  day. That is what pages, PDFs and emails show, and what totals are made of: quantity times price as they stand there.
  The quantity in the base unit is beside it.
- A quantity has to come out in four decimals in both units. One third of a kilo does not; the message names the nearest
  quantities that do. Nothing is rounded.
- A receipt can use another unit than its order: ordered by the carton, 7 pieces arrive.
- Reports, exports and what was received or billed of an order are in the base unit, and name it.
- The barcode of a carton counts what is in it when goods are picked. A quantity with it is a number of cartons.

## What goods cost

1,000 cartons of 12 at 100.00 are 100,000.00 in the ledger, not 12,000 pieces at 8.3333. A receipt gets what all that has arrived of the
line costs together, rounded to cents, less what the receipts before it have. So **each part makes up for the rounding of
those before it**, never by more than a cent, and all of them come to the order: pieces from a carton of 12 at 0.18 cost
0.02, 0.01, 0.02 and so on. No part is below zero.

Drafts of receipts count as arrived, cancelled receipts and goods that were sent back do not: what arrives instead of
them costs what they did. The returns of a line of a receipt share its value in the same way, and so do the bills and debit
notes of an order.

A cost that somebody types on a receipt instead of the price of the order counts as it stands. The average cost of
the stock has four decimals as before; what is left of a value by that shows in the difference between stock and ledger.

## Selling

- Quotations and orders take a unit in each line. A price that is left out is that of the base unit times the factor, rounded to
  two decimals; that is the price on the document, and its total is made of it. An order made from a quotation keeps
  the unit and the price.
- A delivery order proposes the unit of the order, or the base unit if what is left does not come out in that. Any
  unit in which the product is sold can be chosen, and also for goods that come back.
- An invoice has the goods as they left, at the price of the order for that unit with up to four decimals. Its amount is the part
  of the order in cents, as [above](#what-goods-cost): three invoices for a carton of three at 100.00 are 33.33, 33.34 and 33.33.
  An invoice that is voided no longer counts, and the next one makes up for it. Goods that do not come to another cent get no
  invoice. A credit note credits its part of the invoice in the same way.
- The file for Coretax has the unit, quantity and price of the invoice. Give further units their
  [tax code](tax-compliance.md) as well.
- Orders from web shops stay in the base unit, and stock is reported to the shops in it.
- A price list can name a price for a further unit, from a quantity of that unit on, on its page or in the column `Unit` of its file.
  Each list is asked in turn, as [before](sales.md#prices); in a list the price for the unit counts first, and without one that
  of the base unit for so many pieces, times the factor.

## At the till

A product that is sold in further units has them in the cart, and the barcode of a carton adds a carton. The till sells whole
units, and only those of which one comes out in the base unit and that have a price: a thousandth of 4.00 is less than a
cent, and needs one in a price list. The receipt names the unit.

Goods come back in the unit of the ticket: a whole carton, not three pieces of it, because the price was for the carton and
a piece may cost more by itself. If the customer keeps some of it, take the carton back and sell what is kept as a new
sale. There is no refund without a ticket.

## Prices, contracts and matching

- The last price of a supplier is proposed for the unit of the line. Contracts are about the base unit: a carton without a price
  costs what the contract says for its pieces, rounded to four decimals, and is compared with that.
- Suppliers answer a request for quotation with a price for the unit that was asked for.
- Three-way matching compares quantities in the base unit and prices for the unit of the bill. A bill can be written in
  another unit than its order; choose it beside the quantity. A line that nobody changes keeps its amount. That of a
  part can have either of the two cents that quantity times price lies between.
- What is billed of an order counts at its price for the next bill, whatever the supplier has charged: a difference that
  somebody accepted stays on its own bill.
- Drafts of bills that are written before the others are posted do not know of each other, nor does one that is written
  again after a void. Each can be up to a cent beside its part, and together they can be that much beside the order. `/finance/ap/received` shows what is left as a difference.
- A debit note credits its part of what the bill charged.
