# Supply Chain Management

## Current status

**Partial.** Odyssey provides WMS/fulfillment foundations and loads from the warehouse to
their stops, but not a complete transportation-management suite.

## Supported scope

- Company-scoped warehouses and WMS bins.
- Barcode aliases, pick waves, pick tasks, and scans.
- Procurement-to-receipt and delivery-to-inventory links.
- Supplier master data and warehouse isolation.
- Shipping/delivery orders and tracking fields where provided by the delivery module.
- Loads of deliveries and transfers that leave together, with rules, trips or carriers, and
  arrival by stop; see [Loads and transfer orders](distribution.md).
- Carriers, vehicles, drivers and trips; see [Carriers, vehicles and trips](logistics.md).
- Freight that becomes part of the cost of goods or an expense, up to the bill of the carrier;
  see [Freight](freight.md).

## Gaps

Distance-based route optimization, proof of delivery, and external
carrier execution remain incomplete.
