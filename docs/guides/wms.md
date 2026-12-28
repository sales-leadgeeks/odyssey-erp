# Warehouse operations

`/wms/operations` is the page for picking, put-away, cross-docking and bins. The code is in `internal/wms`.
Looking takes `wms.view`, doing takes `wms.manage`. Scanners and other programs send the same requests as JSON.

## Picking

1. **Make a wave** for a warehouse. Its number is automatic if none is given.
2. **Add delivery orders** of that warehouse, drafts or confirmed ones; each product becomes a task. A delivery
   order is in one wave at a time. A product can be added alone, by its SKU. If the delivery order changes, the
   page says so and renews its tasks; what was picked beyond it goes back first.
3. **Release** the wave. Scans count only from then on.
4. **Scan** the SKU or a registered barcode with the quantity. Without a quantity it is all that is left. The barcode of a
   further [unit](units.md) counts what is in it: one carton without a quantity, and so many cartons with one. One submission counts once, however often it
   is sent, and several people can pick the same task.
5. **Pack**, or end the task as **short** if less was found; a task of which nothing was found is cancelled.
6. **Ship**. The goods of a delivery order leave the stock when that is confirmed, so it has to be confirmed
   first. The goods of a single product leave the stock here.
7. **Complete** the wave once every task is shipped or cancelled, or packed for a delivery order. A wave of
   which nothing was picked can be cancelled.

What was picked short does not change the delivery order; correct its quantity before it is confirmed.

## Bins, put-away, cross-docking and machines

Bins belong to a warehouse. A barcode stands for a product or for a bin. A put-away says which goods go to
which bin; the page then shows that bin to whoever picks the product. A cross-docking plan passes goods of
a receipt on to a sales order. These, and the state of the machines, are not in `v0.10-core`.

Bins hold no quantities of their own: stock is kept by warehouse. Put-away and cross-docking are therefore
tasks to tick off and move no stock.

## Not covered

Planning waves automatically, choosing bins by rules, stock by bin, and connections to machines.
