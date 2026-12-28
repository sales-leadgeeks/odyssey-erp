# Accounts of automatic journals

Documents post their journals by themselves, to the accounts chosen here. An
account that is not chosen refuses the documents that need it; nothing falls back
to another one, except where the list below says what an empty one means. An
account that is not active any more counts as empty, and the page says so.

- Choose them under Finance, Account mapping (`/accounting/account-mappings`, not
  in `v0.10-core`). What is chosen there holds for every company, so changing it
  takes `org.edit` and an account that all companies use. Each change is audited.
- **For this company only** opens the same list for the active company, for
  whoever has `finance.gl.edit` there. It may choose its own accounts or shared
  ones; what it leaves empty is the account of all companies. If its own account
  is switched off, its documents are refused, or go where the list below says for
  an empty one: they do not go to the account of the others in silence.
- Change `grn.grir` or a receivable or payable account when it is empty: what was
  posted before stays where it is, and the invoice that settles it goes to the
  new account.
- `make seed-phase4` fills them for the chart in `samples/coa.csv`, and
  `make seed-realistic` for its own.
- They are stored in `account_mappings`. The list is
  `internal/accounting/mappings/postings.go`; a test compares it with the code
  that posts and with this page.

### Sales

| Module | Key | Account | Type |
| --- | --- | --- | --- |
| `AR` | `ar.invoice.ar` | Receivables | ASSET |
| `AR` | `ar.invoice.revenue` | Revenue | REVENUE |
| `AR` | `ar.invoice.tax` | Output tax | LIABILITY or ASSET |
| `AR` | `ar.payment.cash` | Cash or bank received | ASSET |
| `AR` | `ar.payment.ar` | Receivables settled | ASSET |
| `AR` | `ar.advance` | [Advances](../guides/advances.md) of customers, an account of their own; empty = none can be recorded | LIABILITY |
| `AR` | `ar.advance.difference` | Exchange difference when an advance of a customer is used; empty = `fx.realized.gain` and `fx.realized.loss` | REVENUE or EXPENSE |
| `AR` | `ar.return.cogs` | Cost of goods that were sold through a delivery order or a till, and of those that come back; empty = `inventory.adjustment.loss` | EXPENSE |
| `POS` | `pos.cash` | Till | ASSET |
| `POS` | `pos.card` | Card money of the till on its way to the bank. Without it, the account of the till | ASSET |
| `POS` | `pos.transfer` | QRIS and transfers of the till on their way to the bank. Without it, the account of the till | ASSET |
| `POS` | `pos.fee` | Charges of the bank on money of the till | EXPENSE |
| `POS` | `pos.difference` | Differences of the drawer | REVENUE, EXPENSE |
| `POS` | `pos.sales` | Point of sale revenue | REVENUE |

### Purchasing

| Module | Key | Account | Type |
| --- | --- | --- | --- |
| `GRN` | `grn.inventory` | Stock received | ASSET |
| `GRN` | `grn.grir` | Goods received not invoiced | LIABILITY |
| `GRN` | `grn.variance` | Difference between receipt and invoice, when somebody [clears it](../guides/procurement.md#barang-diterima-belum-ditagih); empty = nobody can | REVENUE or EXPENSE |
| `AP` | `ap.invoice.ap` | Payables | LIABILITY |
| `AP` | `ap.invoice.expense` | Expense without a receipt | EXPENSE |
| `AP` | `ap.invoice.tax_input` | Input tax | LIABILITY or ASSET |
| `AP` | `ap.invoice.inventory` | Stock, receipt without a journal | ASSET |
| `AP` | `ap.payment.ap` | Payables settled | LIABILITY |
| `AP` | `ap.payment.cash` | Cash or bank paid | ASSET |
| `AP` | `ap.payment.fee` | Bank charges | EXPENSE |
| `AP` | `ap.payment.fx_loss` | Payment exchange difference | REVENUE or EXPENSE |
| `AP` | `ap.advance` | [Advances](../guides/advances.md) to suppliers, an account of their own; empty = none can be recorded | ASSET |
| `AP` | `ap.advance.difference` | Exchange difference when an advance to a supplier is used; empty = `fx.realized.gain` and `fx.realized.loss` | REVENUE or EXPENSE |
| `AP` | `ap.debit_note.ap` | Payables on a debit note | LIABILITY |
| `AP` | `ap.debit_note.expense` | Expense on a debit note | EXPENSE |
| `AP` | `ap.debit_note.inventory` | Stock on a debit note | ASSET |

### Freight

| Module | Key | Account | Type |
| --- | --- | --- | --- |
| `FREIGHT` | `freight.accrued` | Freight that waits for the bill of the carrier; empty = freight is not posted | LIABILITY |
| `FREIGHT` | `freight.difference` | Shares of freight for goods that are gone, and what a bill is more or less | EXPENSE |
| `FREIGHT` | `freight.expense` | Freight to customers | EXPENSE |
| `FREIGHT` | `freight.own` | Costs of own trips, less what becomes part of the cost of goods | EXPENSE |

### Stock

| Module | Key | Account | Type |
| --- | --- | --- | --- |
| `INVENTORY` | `inventory.adjustment.inventory` | Stock | ASSET |
| `INVENTORY` | `inventory.adjustment.gain` | Gain | REVENUE or EXPENSE |
| `INVENTORY` | `inventory.adjustment.loss` | Loss | EXPENSE |
| `INVENTORY` | `inventory.maintenance.expense` | Spare parts that maintenance takes from the stock | EXPENSE |
| `INVENTORY` | `inventory.transfer.in_transit` | Goods on their way between warehouses; empty = `inventory.adjustment.inventory` | ASSET |
| `INVENTORY` | `manufacturing.wip.inventory` | Work in progress | ASSET |
| `INVENTORY` | `manufacturing.finished_goods.inventory` | Finished goods | ASSET |
| `INVENTORY` | `manufacturing.work.absorbed` | Work and machines in the cost of goods. Without it they are left out | EXPENSE or LIABILITY |
| `INVENTORY` | `manufacturing.subcontract.cost` | Steps of production done by suppliers. Without it they are left out of the cost of goods | EXPENSE |
| `INVENTORY` | `manufacturing.variance` | What is left when a production order closes: rounding, and work that became no goods. Without it the two above are left out, too | REVENUE or EXPENSE |

### Opening balances

| Module | Key | Account | Type |
| --- | --- | --- | --- |
| `OPENING` | `opening.clearing` | The other side of all opening balances. Nothing is left on it when they are posted ([guide](../guides/starting-a-company.md#opening-balances)) | EQUITY |

### Exchange rates

| Module | Key | Account | Type |
| --- | --- | --- | --- |
| `FX` | `fx.realized.gain` | Realized gain | REVENUE or EXPENSE |
| `FX` | `fx.realized.loss` | Realized loss | REVENUE or EXPENSE |
| `FX` | `fx.revaluation.gain` | Revaluation gain | REVENUE or EXPENSE |
| `FX` | `fx.revaluation.loss` | Revaluation loss | REVENUE or EXPENSE |

## Where goods are booked

A receipt debits stock and credits goods received and not invoiced. The invoice
for the receipt or its order settles that account, whichever comes first, and a
difference in price stays there until somebody clears it. A receipt of an order in
a foreign currency is converted at the rate of the day it arrived, so a difference
between that rate and the one of the invoice stays there as well.

An invoice debits stock itself only when a receipt of its goods has no journal,
from an earlier release, or was booked without converting it. An order for a
service, and an invoice without an order, is an expense.
