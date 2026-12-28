# Sales: quotations and orders

Quotations and sales orders are on `/sales/quotations` and `/sales/orders`. Delivery, invoices and returns
follow from an order ([distribution](distribution.md), [accounting](accounting.md)).

## Lines

Products are named by code; the list offers the active ones of the company. A price that is left out is the
one that [holds](#prices); under `v0.10-core` it is the price of the product, in the currency of the company, and
in another currency it has to be entered. The tax is
that of the product unless another rate is chosen, and the unit is that of the product or one of its
[further units](units.md), such as a carton; a draft keeps the unit that it has. After a mistake the form comes back as it was typed. Programs may send `product_id` with `quantity`, `uom`, `unit_price`,
`discount_percent` and `tax_percent` (and `fulfillment_warehouse_id` for an order) instead.

## Prices

Not under `v0.10-core`. `/sales/price-lists` (`sales.price.manage`; administrators have it at first; `v0.11-finance`
also asks for a right to see customers, quotations or orders) has the price lists of a company. A list has a name,
a currency, and prices per product **from a quantity on**, without VAT, for its base unit or for a [further one](units.md).

**Which price holds** is decided in one place (`prices.Find`) for quotations, orders, deals that become a quotation, and the till:

1. the list of the customer,
2. the list of their group (`/sales/customer-groups`),
3. the general list, for everybody,
4. the price of the product, if the document is in the currency of the company.

A list counts if it is in the currency of the document, in force on its day, and has the product from that quantity on.
Otherwise the next one is asked, and each product of a document for itself. Within a list it is the line with the highest quantity that is reached.
The quantity is that of one line; two lines of the same product are not added up. Nothing is converted: if there is no price in
the currency, the page says so and somebody enters one. A list gives a price, not a discount.

**New prices are a new validity.** A list has validities with a first and perhaps a last day. A new one begins as a draft
with the present prices; nobody uses it until it is released. From then on its prices do not change. Released prices of a list that has had
some begin today or later. On a day the validity counts that began last, and of two that began on the same day the one
released last, so a mistake of today can be put right today. One with a last day covers an older one for that time, and
then the older counts again; it replaces the whole list for these days, not single products. A release that has not
begun can be taken back as long as no document has used it.

**From a file.** A draft can be filled from a CSV or XLSX file with product code, unit (empty for the base unit), from quantity (empty for any) and price, up to
20,000 rows; the page has a template. Prices for the same product and quantity are replaced, and all others too if
somebody chooses that. If one row is wrong, nothing is taken and the page says which rows and why. It is still a draft then: look at it,
and release it.

**Another price or a discount** takes `sales.price.override`. Everybody who could write quotations or orders, or turn a deal into a customer, has
it after the upgrade, as they could type prices before; take it away where the lists shall decide. Where a list has
a price, a reason is needed as well. The document shows where each price came from, the price that held and the reason.
Without the right only the price that holds is accepted, also from programs (`price_reason` for each line).

What was quoted or ordered keeps its price: neither a new validity nor an edit of the rest changes it. The exceptions are drafts:
if the **quantity** of a line changes, its price is found anew, and if the **day** of the document changes, those of all lines are,
so that nobody gets the price of another day. What somebody has typed with the right for it stays, whatever the day, and so do lines
of an order that are as they were quoted. An order made from a quotation takes the quoted prices, and is in the currency of the
quotation. **Quote again** takes today's prices for lines whose price was of a list.

Not under `v0.10-core` either: quantities have at most four decimals, prices and discounts are rounded to two before they are summed
up, and a line is in a unit in which its product is sold. A draft keeps the unit that it was written with.

A line in a further unit has the price that the list has for that unit. Without one its quantity counts in pieces for the steps of
the list, and its price is that of a piece times what is in it, rounded to two decimals. That rounded price is the one on the document and in its totals. 12 pieces at 8.33 are a carton at 99.96.

| Reads its price from | |
| --- | --- |
| Quotations, orders, deals (`/crm`) | the lists |
| Till | the general list only, as nobody says who they are; the price of the ticket is fixed when it is written |
| Orders of web shops | what the customer has paid in the shop; the lists do not change it |
| Invoices, deliveries, returns | the order |
| Portal, API, reports | no price of a product; they show documents |

Prices are not sent to web shops.

## Quotations

Draft → submitted → approved → converted, or rejected. After *valid until* a quotation is neither submitted,
approved nor converted. What counts for a conversion is the day of the order: a customer who accepted in time
has their order entered with that day, but none before the quotation. **Quote again** starts a new quotation with the same lines.

## Customers who do not buy any more

A customer who was deactivated gets no new quotation or order, and their drafts are not submitted or
confirmed. Deliveries, invoices and payments of what was confirmed go on.

## Credit limit

A customer has a credit limit in the currency of the company; 0 is no limit. When an order is confirmed,
these are added up and may not exceed it:

- posted invoices that are not paid, less money of the customer that settles no invoice yet;
- other orders that were confirmed, as far as they are not invoiced; of an order that is done, what was
  delivered;
- the order itself.

Orders in other currencies count at the rate of the day; without a rate the order cannot be confirmed.
The page of a draft shows the sum. Over the limit an order is confirmed by somebody with
`sales.order.credit` who has made neither the order nor its quotation, nor changed it, with a reason that goes into the audit trail. What
they confirm is the order that their page showed; after another change they have to look again.
Orders of one customer are confirmed one after the other, so two of them cannot use the same room.

## Cancelling

An order without deliveries is cancelled. Of one that was delivered in part the rest is cancelled: what was
delivered stays, the order is completed, and the rest does not use up credit any more. Deliveries under way
have to be finished or cancelled first.

## Email

**Send by email** on an order queues it with its PDF for the address of the customer (`sales.order.edit`).
