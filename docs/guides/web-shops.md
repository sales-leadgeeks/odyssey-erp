# Web shops (Shopify)

A connected shop can do three things, each with a switch of its own for each connection, and all of them are off until
somebody turns them on: its orders become drafts of sales orders, it is told what was shipped, and it is told how much can
still be sold. This is part of the release profile `full`. The others have no page for it and take no notices; news that is
in their database already is held.

**Nobody has tried this against a real shop yet.** The paths and fields are those of Shopify's own library (release `2026-07`
of the Admin API, `@shopify/shopify-api` 15.2.0). What the library leaves open was read from the types and samples of
`bold-commerce/go-shopify` 4.7.0: what is inside of `line_items`, `tax_lines`, `discount_allocations`, `shipping_lines`,
`refunds` and `fulfillment_orders`, and the body with which shipments are sent (`line_items_by_fulfillment_order`,
`tracking_info`). The names of the rights below, the 60 days, and how long a shop repeats its notices are in neither. The tests
use a stand-in that speaks the same. Try it with a development shop first, see
[Before the first real order](#before-the-first-real-order).

## Setting up

1. In the shop, create an app with the rights `read_orders`, `read_products`, `write_inventory`, `read_locations` and those to
   read and write fulfillment orders. Without `read_all_orders` the shop does not show orders older than 60 days.
2. Under `/settings/integrations`, connect Shopify with the address of the shop, the access token and the secret with which
   it signs its notices ([fields](integrations.md#provider-credential-payloads)), and enable the connection.
3. In the shop, let the address on the page of the connection have the notices `orders/create`, `orders/updated`,
   `orders/cancelled` and `refunds/create`. Notices of a shop are the only way in which its orders get here.
4. Map what the shop sells, by SKU to the number of the *variant*, the customers of the shop, `guest` for those without an
   account, and the warehouse that ships as `default`.
5. Set the switches on the same page.

The worker works for each shop every three minutes, in the name of `WORKER_SYSTEM_USER_ID`.

## Orders

Every notice brings the whole order, and only the newest state of it is kept, by the time that the shop gives. So it does not
matter which notices come twice or in which order. `/sales/shop-orders` lists the orders of all shops, for those who see sales
orders.

- **Switched off,** orders wait on that page. Whoever switches the import on says from which day of the shop. Older ones go
  on waiting and can be taken over one by one.
- **Taken over,** an order is asked for at the shop once more, and becomes one draft of a sales order with the day of the
  order, its number as the note, the mapped customer, products and warehouse, and the unit of each product. Somebody confirms
  it as always. Whether the customer has paid the shop is shown; the payment is not recorded here.
- **What is missing is said.** A customer, a product or the warehouse that is not mapped, or a product that is not sold any
  more, stops the order with all reasons at once. Nothing takes the place of it. Map it, and try again, one or all.
- **The amounts are those of the shop,** or there is no sales order. Pieces that were taken off, discounts, taxes in the
  prices or on top, and the cost of shipping are counted. A line whose discount is no even percentage becomes one or two
  lines at the price after it. If total or tax would differ, the page says by how much. Tips and duties have no line here, so
  such orders are entered by hand.
- **Prices that include VAT:** a sales order works out the tax from the price without it, and about one price in ten that
  includes 11% cannot be written that way, Rp50,000 for example, which would come to 49,999.99. Set *Difference that is
  accepted* to 0.01 for each line that orders usually have, such as 0.05, or these orders stop. It is 0 until somebody says
  otherwise.
- **Shipping** needs a product of its own, chosen by SKU. It is a product like others: to be delivered and invoiced it needs
  stock in the warehouse, on paper. Until it is delivered the sales order stays open.
- **Left out by themselves:** test orders, orders that the shop has shipped already, and those of which nothing is left. One
  that the shop has shipped in part asks somebody.

Afterwards:

- **Cancelled at the shop:** the sales order is cancelled if there is no delivery and no invoice for it. Otherwise the page
  says why not.
- **Changed at the shop,** or money given back: the page says what is different from the sales order. Nothing is changed,
  credited or paid by itself. *Dealt with* closes it, for the state that was on the page; what changes later comes up again.
- Cancelling a sales order here does nothing at the shop.

People with `sales.order.create` are told of orders that need somebody, once an hour at most.

## Shipments

Deliveries of these orders that are on their way or have arrived are told to the shop with their tracking number, each as a
parcel of its own, also a part of an order. The worker compares what has left here with what the shop knows to be shipped, and
tells it the difference. So an answer that is lost, or a shipment that somebody has entered there by hand, does not lead to
a second one. The shop sends its customer an email only if that is switched on as well.

What the shop does not wait for, because the order was changed there or a delivery has other goods, is said on the page of the
orders and tried again with growing pauses. Enter it at the shop by hand, and say *The shop knows*.

## Stock

For each mapped product the shop is told how many whole pieces can still be sold, never less than none:

```text
  on hand in the mapped warehouse, without what is on hold for quality
- what confirmed sales orders still wait for, and drafts that came from a shop, with or without a draft of a delivery
- what waits on the page of the orders, of every shop that sells from this warehouse
- what is kept back of each product
```

A product that is not active any more has none. Only what has changed is sent, and everything once a day, so that a number that
somebody has changed at the shop is put right. The place of the shop is chosen by its number; a wrong one is refused with the
ones that it has.

**Too much can still be sold** when an order of the shop has not arrived here yet: its notice is on its way or was lost, or
the worker is about to send a number that it had counted before. That is put right with the next run after the order has
arrived, but the piece is sold. What drafts of sales orders that people enter wait for, and lots that have expired but were
not written off, count as available, too. Keep back a few pieces of what sells fast.

## When the shop does not answer

After a failure a shop is left alone for 2, 4, 8 minutes and so on, an hour at most, or as long as it asks for. The page of the
connection says since when, why, and when it goes on; *Try now* ends the pause. Other shops do not wait for it. A single order,
shipment or product that the shop refuses is tried again by itself with growing pauses, and the others go on. A connection that
is disabled or does not work is not asked at all.

A notice that got lost is not found by itself: the shop repeats those that were not answered for some time, but if one never
comes, its order is not here. Compare the number of orders now and then.

## Data of customers

Names, addresses, phone numbers and notes of those who have ordered are removed 90 days after the last change of an order at the
shop or of its sales order, and after a year from orders that nobody has decided about. The notices themselves are emptied 30
days after they were handled. What was sold, for how much, and the number of the customer at the shop stay.

## After an upgrade

Orders that an earlier release has held (`ecommerce.order.created`) arrive on the page of the orders within some minutes after
the upgrade, as waiting. Updates of them that an earlier release has thrown away do not matter, because the shop is asked before
an order is taken over. Before switching the import on, choose the day with care: orders that were entered by hand, or that the
[import of long ago](../operations/o2c-audit-data-checks.md#orders-created-by-the-live-marketplace-import) has made without
noting their numbers, would come a second time. Leave them out on the page, or begin later.

## Before the first real order

With a development shop of Shopify, look at each of these once, and note the day and the version in the
[feature matrix](../reference/feature-matrix.md):

1. An order arrives, is taken over with the right total, with a discount, with VAT in the price, and with shipping.
2. A part of it is shipped, and the shop shows the parcel with its number and the rest as open.
3. The stock at the place changes at the shop, also down to 0.
4. An order is changed, partly refunded, and cancelled there.
5. The access token is taken away: the page says so, and nothing is lost when it is back.

Shopify keeps a release of its API for about a year: look at the constant `apiVersion` in
`internal/connectors/providers/shopify/client.go` before July 2027. It has said that new work should use its GraphQL interface;
this uses the REST one, which the library of 2026 still has.
