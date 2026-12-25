# Sales: quotations and orders

Quotations and sales orders are on `/sales/quotations` and `/sales/orders`. Delivery, invoices and returns
follow from an order ([distribution](distribution.md), [accounting](accounting.md)).

## Lines

Products are named by code; the list offers the active ones of the company. A price that is left out is the
price of the product, in the currency of the company; in another currency it has to be entered. The tax is
that of the product unless another rate is chosen, and the unit is that of the product; a draft keeps the unit
that it has. After a mistake the form comes back as it was typed. Programs may send `product_id` with `quantity`, `uom`, `unit_price`,
`discount_percent` and `tax_percent` (and `fulfillment_warehouse_id` for an order) instead.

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
