# Booking a carrier (DHL Express)

The page of a [load](distribution.md#loads) has DHL Express take its parcels: it books, keeps the label, has a courier come,
and records on the load what happens to the parcels. Everything is off until somebody switches it on. It is served by the
release profile `full` only.

**Nobody has tried this against DHL yet.** The paths and fields are those of the MyDHL API as the types that are generated from
its public description have them (`@babbiorsetto/dhl-typescript-fetch-client` 0.0.2, `@myorb/dhl-express` 1.0.0 of version 2.4.0
of the description). The site of DHL for developers could not be read from here. What that leaves open is under
[Before you rely on it](#before-you-rely-on-it).

## Set up

1. Ask DHL Express for access to the [MyDHL API](https://developer.dhl.com/api-reference/dhl-express-mydhl-api) with the number of
   your account.
2. Under `/settings/integrations`, connect DHL:
   `{"api_key": "…", "api_secret": "…", "account_number": "…", "test": true}`. With `test` it is the system for trying out;
   without it, real couriers come and real bills follow. `base_url` replaces the address of either.
3. On the page of the connection, choose the [carrier](logistics.md#carriers) that stands for DHL here, and what is on:

| Switch | What it does |
| --- | --- |
| Loads can be booked from their page | Whoever may choose the carrier of a load (`distribution.loads.create` or `.dispatch`) books |
| Follow the parcels | Every hour DHL is asked how it goes, and the load is brought up to date |

The code of the service is `N` within the country and `P` abroad. DHL says which ones your account may use.

## Book

Give the load to the carrier. Its page then offers "Book" for each place where the load goes: one booking for all documents of
that place. The form knows the customer and the weight; the sender is remembered for each warehouse. Within a minute the worker
asks DHL, and the page shows the number and the label.

- Each delivery order leaves with the number of its own parcels. A load whose booking has no answer yet does not leave.
- What is booked stays on the load, and the load with its carrier. Cancel the booking first.
- To another country, DHL makes the invoice for customs from the lines and prices of the sales orders. That needs whole pieces,
  one currency and the net weight of each product. Transfers and samples go through the site of DHL; enter their number on the
  load.

## When no answer comes

DHL does not notice that it is asked twice for the same. So a booking is sent once:

| What happened | What the program does |
| --- | --- |
| DHL refuses | The reason is on the page; correct it and book again |
| DHL was not reached, does not let us in, or wants to be left alone | It was not asked, so it is asked again later, up to an hour after the last time |
| Anything else: no answer, or an error of DHL | The booking is **not clear**, and nobody books these goods again |

For a booking that is not clear, the program asks DHL for a week whether it knows the reference. That it does not know it yet
proves nothing. Look for the reference on MyDHL+: either enter the number that you find there, with the label from there, or say
that DHL does not have it. The same holds for a courier that was asked for.

## A courier, and cancelling

A courier is asked for with the booking or later, and can be cancelled with a reason. DHL has no way to cancel a shipment: an
unused label is simply not used. So cancelling a booking sends the courier away and frees the goods here. If DHL has the parcels
nevertheless, the load says so. If it refuses to send the courier away, the page says that as well; call DHL then.

## On the way

| What DHL says | On the load |
| --- | --- |
| Delivered (`OK`), all parcels of the booking | The delivery is complete, with the time of DHL, by the system user. Not earlier than the load has left |
| Not at home, wrong address, held, refused and similar | "Did not get there" with the words of DHL; the load is under "Did not get there" in the list until it arrives |
| On its way back (`RT`) | The same. When the goods are here, somebody records that they came back |
| Anything else | Only the history of the parcels |

News can come late, twice or in any order: the time that DHL gives them counts. A transfer to an own warehouse is never received by
itself, because somebody has to count it. A load that nobody has sent off here waits for that, and its page says so.

DHL can also send notices to the address on the page of the connection, signed over the body with `webhook_secret` (HMAC-SHA256 in
`X-DHL-Signature`). Nothing in them is believed; the program only asks DHL at once. They are not needed.

## The price

What DHL answers as price is an estimate. It is shown to those who may see [freight](freight.md) and is in no ledger. Once the load
has left, a link fills it into a new freight charge, which somebody saves, corrects by the bill, and posts.

## Personal data

A booking has the name, address and phone of who gets the parcels, and its label as well. Both are deleted 90 days after it is over,
with the name of who signed. The number and what happened stay.

## What it does not do

- Prices are not asked before booking, and services cannot be chosen for each booking.
- Shipments of [earlier releases](logistics.md#shipments) are not booked: they end with their load.
- Other carriers. They need an adapter that implements `connectors.Carrier`.

## Before you rely on it

With `"test": true`, look at each of these once, and note the day in the
[operator handoff](../releases/operator-handoff.md):

- one booking within Indonesia and one abroad: the services of your account, the label on A4, the invoice for customs, the price;
- whether DHL finds a shipment by its reference soon after booking (`/tracking` with `shipmentReference`);
- a courier who is asked for and cancelled;
- the codes of what happens: the ones that count as a problem are in `internal/parcels/worker.go`, from a program of others
  (`shipit` 1.2.0);
- whether times come with their zone. Without one they are taken for Jakarta time;
- the signature of notices, if you want them: DHL's description of its notices could not be read.

## Tests

`internal/connectors/providers/dhl` against a server on the same machine; `internal/parcels`; and
`cmd/odyssey/parcels_integration_test.go`, over HTTP: `PG_DSN=<local server> make integration-test`. They cover lost answers,
outages, refusals, two workers and two people at once, news in any order, and wrong signatures.
