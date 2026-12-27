package main

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// seedPhase14InventoryWMS seeds inventory balances for all 20 catalog products across the 6 warehouses,
// inventory transactions & lines, inventory card history (IN, OUT, TRANSFER, ADJUST),
// 2 stock takes (1 POSTED with variances, 1 DRAFT), 2 inventory adjustments (1 POSTED, 1 DRAFT),
// and 14+ WMS storage bins across zones A-D.
func seedPhase14InventoryWMS(ctx context.Context, sctx *SeedContext) error {
	return ExecInTx(ctx, sctx.Pool, "Phase 14: Inventory & WMS Management", func(tx pgx.Tx) error {
		adminID := sctx.UserIDs["budi.santoso@nusantarateknik.co.id"]
		if adminID == 0 {
			return fmt.Errorf("admin user budi.santoso@nusantarateknik.co.id not found")
		}
		warehouseLeadID := sctx.UserIDs["dewi.lestari@nusantarateknik.co.id"]
		if warehouseLeadID == 0 {
			warehouseLeadID = adminID
		}

		whJktRaw := sctx.WarehouseIDs["WH-JKT-RAW"]
		whJktFG := sctx.WarehouseIDs["WH-JKT-FG"]
		whJktWIP := sctx.WarehouseIDs["WH-JKT-WIP"]
		whSbyDist := sctx.WarehouseIDs["WH-SBY-DIST"]
		whCkrDist := sctx.WarehouseIDs["WH-CKR-DIST"]
		whBdgHub := sctx.WarehouseIDs["WH-BDG-HUB"]

		if whJktRaw == 0 || whJktFG == 0 || whJktWIP == 0 || whSbyDist == 0 || whCkrDist == 0 || whBdgHub == 0 {
			return fmt.Errorf("one or more warehouses not found in SeedContext")
		}

		allWarehouses := []int64{whJktRaw, whJktFG, whJktWIP, whSbyDist, whCkrDist, whBdgHub}

		// -------------------------------------------------------------------------
		// 1. Inventory Balances (All 20 Products x 6 Warehouses >= 0)
		// -------------------------------------------------------------------------
		type stockKey struct {
			whCode  string
			sku     string
			qty     float64
			avgCost float64
		}

		// Curated stock levels representing realistic distribution
		curatedStock := []stockKey{
			// Raw Materials in WH-JKT-RAW
			{"WH-JKT-RAW", "RM-ENC-IP67", 450.00, 68000.00},
			{"WH-JKT-RAW", "RM-PCB-GW01", 850.00, 24000.00},
			{"WH-JKT-RAW", "CMP-MDM-4G", 600.00, 150000.00},
			{"WH-JKT-RAW", "CMP-MCU-ESP32", 1200.00, 62000.00},
			{"WH-JKT-RAW", "CMP-PWR-SMPS", 350.00, 28000.00},
			{"WH-JKT-RAW", "RM-ANT-LORA", 500.00, 75000.00},
			{"WH-JKT-RAW", "RM-CON-M12", 400.00, 18000.00},
			{"WH-JKT-RAW", "RM-BAT-LIION", 350.00, 58000.00},
			{"WH-JKT-RAW", "RM-PKG-BOX01", 1200.00, 8500.00},
			{"WH-JKT-RAW", "CMP-SEN-BME680", 250.00, 95000.00},

			// Raw Materials & Components in WH-CKR-DIST (Cikarang Central Distribution)
			{"WH-CKR-DIST", "RM-ENC-IP67", 300.00, 68000.00},
			{"WH-CKR-DIST", "RM-PCB-GW01", 500.00, 24000.00},
			{"WH-CKR-DIST", "CMP-MDM-4G", 400.00, 150000.00},
			{"WH-CKR-DIST", "CMP-MCU-ESP32", 800.00, 62000.00},
			{"WH-CKR-DIST", "CMP-PWR-SMPS", 250.00, 28000.00},
			{"WH-CKR-DIST", "RM-ANT-LORA", 300.00, 75000.00},

			// Subassemblies & Components in WH-JKT-WIP (Pulogadung Transit & WIP)
			{"WH-JKT-WIP", "RM-PCB-GW01", 100.00, 24000.00},
			{"WH-JKT-WIP", "CMP-MCU-ESP32", 150.00, 62000.00},
			{"WH-JKT-WIP", "CMP-MDM-4G", 120.00, 150000.00},
			{"WH-JKT-WIP", "CMP-SEN-BME680", 80.00, 95000.00},

			// Finished Goods in WH-JKT-FG (Main Sales Warehouse)
			{"WH-JKT-FG", "FG-IOT-GW01", 120.00, 2250000.00},
			{"WH-JKT-FG", "FG-IOT-ENV01", 85.00, 1450000.00},
			{"WH-JKT-FG", "FG-IOT-PWR01", 160.00, 1150000.00},
			{"WH-JKT-FG", "FG-IOT-WTR01", 90.00, 1650000.00},
			{"WH-JKT-FG", "FG-IOT-AGR01", 75.00, 1950000.00},
			{"WH-JKT-FG", "FG-IOT-FLT01", 220.00, 750000.00},
			// Trading Goods in WH-JKT-FG
			{"WH-JKT-FG", "TRD-SVR-EDG01", 15.00, 14500000.00},
			{"WH-JKT-FG", "TRD-SW-IND08", 30.00, 4800000.00},
			{"WH-JKT-FG", "TRD-UPS-IND01", 20.00, 2600000.00},
			{"WH-JKT-FG", "TRD-SEN-RAD01", 10.00, 9500000.00},

			// Finished Goods & Trading in WH-CKR-DIST (Cikarang Central Distribution)
			{"WH-CKR-DIST", "FG-IOT-GW01", 60.00, 2250000.00},
			{"WH-CKR-DIST", "FG-IOT-ENV01", 40.00, 1450000.00},
			{"WH-CKR-DIST", "FG-IOT-PWR01", 75.00, 1150000.00},
			{"WH-CKR-DIST", "FG-IOT-WTR01", 45.00, 1650000.00},
			{"WH-CKR-DIST", "FG-IOT-AGR01", 40.00, 1950000.00},
			{"WH-CKR-DIST", "FG-IOT-FLT01", 100.00, 750000.00},
			{"WH-CKR-DIST", "TRD-SVR-EDG01", 8.00, 14500000.00},
			{"WH-CKR-DIST", "TRD-SW-IND08", 15.00, 4800000.00},
			{"WH-CKR-DIST", "TRD-UPS-IND01", 10.00, 2600000.00},
			{"WH-CKR-DIST", "TRD-SEN-RAD01", 5.00, 9500000.00},

			// Finished Goods & Trading in WH-SBY-DIST (East Java Regional Hub)
			{"WH-SBY-DIST", "FG-IOT-GW01", 35.00, 2250000.00},
			{"WH-SBY-DIST", "FG-IOT-ENV01", 25.00, 1450000.00},
			{"WH-SBY-DIST", "FG-IOT-PWR01", 45.00, 1150000.00},
			{"WH-SBY-DIST", "FG-IOT-WTR01", 20.00, 1650000.00},
			{"WH-SBY-DIST", "FG-IOT-AGR01", 30.00, 1950000.00},
			{"WH-SBY-DIST", "FG-IOT-FLT01", 50.00, 750000.00},
			{"WH-SBY-DIST", "TRD-SVR-EDG01", 4.00, 14500000.00},
			{"WH-SBY-DIST", "TRD-SW-IND08", 8.00, 4800000.00},
			{"WH-SBY-DIST", "TRD-UPS-IND01", 5.00, 2600000.00},
			{"WH-SBY-DIST", "TRD-SEN-RAD01", 3.00, 9500000.00},

			// Finished Goods & Trading in WH-BDG-HUB (Bandung Hub Distribution)
			{"WH-BDG-HUB", "FG-IOT-GW01", 20.00, 2250000.00},
			{"WH-BDG-HUB", "FG-IOT-ENV01", 15.00, 1450000.00},
			{"WH-BDG-HUB", "FG-IOT-PWR01", 25.00, 1150000.00},
			{"WH-BDG-HUB", "FG-IOT-WTR01", 10.00, 1650000.00},
			{"WH-BDG-HUB", "FG-IOT-AGR01", 15.00, 1950000.00},
			{"WH-BDG-HUB", "FG-IOT-FLT01", 30.00, 750000.00},
			{"WH-BDG-HUB", "TRD-SVR-EDG01", 2.00, 14500000.00},
			{"WH-BDG-HUB", "TRD-SW-IND08", 5.00, 4800000.00},
			{"WH-BDG-HUB", "TRD-UPS-IND01", 3.00, 2600000.00},
			{"WH-BDG-HUB", "TRD-SEN-RAD01", 2.00, 9500000.00},
		}

		curatedMap := make(map[string]stockKey)
		for _, cs := range curatedStock {
			key := fmt.Sprintf("%s:%s", cs.whCode, cs.sku)
			curatedMap[key] = cs
		}

		// Product default base costs
		skuBaseCosts := map[string]float64{
			"RM-PCB-GW01":    24000.00,
			"RM-ENC-IP67":    68000.00,
			"RM-ANT-LORA":    75000.00,
			"RM-CON-M12":     18000.00,
			"RM-BAT-LIION":   58000.00,
			"RM-PKG-BOX01":   8500.00,
			"CMP-MCU-ESP32":  62000.00,
			"CMP-MDM-4G":     150000.00,
			"CMP-PWR-SMPS":   28000.00,
			"CMP-SEN-BME680": 95000.00,
			"FG-IOT-GW01":    2250000.00,
			"FG-IOT-ENV01":   1450000.00,
			"FG-IOT-PWR01":   1150000.00,
			"FG-IOT-WTR01":   1650000.00,
			"FG-IOT-AGR01":   1950000.00,
			"FG-IOT-FLT01":   750000.00,
			"TRD-SVR-EDG01":  14500000.00,
			"TRD-SW-IND08":   4800000.00,
			"TRD-UPS-IND01":  2600000.00,
			"TRD-SEN-RAD01":  9500000.00,
		}

		allWHCodes := map[int64]string{
			whJktRaw:  "WH-JKT-RAW",
			whJktFG:   "WH-JKT-FG",
			whJktWIP:  "WH-JKT-WIP",
			whSbyDist: "WH-SBY-DIST",
			whCkrDist: "WH-CKR-DIST",
			whBdgHub:  "WH-BDG-HUB",
		}

		// Ensure all 20 products x 6 warehouses have valid non-negative balances
		for sku, prodID := range sctx.ProductIDs {
			baseCost := skuBaseCosts[sku]
			if baseCost == 0 {
				baseCost = 100000.00
			}

			for _, whID := range allWarehouses {
				whCode := allWHCodes[whID]
				mapKey := fmt.Sprintf("%s:%s", whCode, sku)

				qty := 10.00 // Default baseline positive quantity
				avgCost := baseCost

				if cs, exists := curatedMap[mapKey]; exists {
					qty = cs.qty
					avgCost = cs.avgCost
				}

				_, err := tx.Exec(ctx, `
					INSERT INTO inventory_balances (warehouse_id, product_id, qty, avg_cost, updated_at)
					VALUES ($1, $2, $3, $4, NOW())
					ON CONFLICT (warehouse_id, product_id) DO UPDATE SET
						qty = EXCLUDED.qty,
						avg_cost = EXCLUDED.avg_cost,
						updated_at = NOW()`,
					whID, prodID, qty, avgCost,
				)
				if err != nil {
					return fmt.Errorf("upsert inventory balance for %s at wh %d: %w", sku, whID, err)
				}
			}
		}

		// -------------------------------------------------------------------------
		// 2. Inventory Transactions (IN, OUT, TRANSFER, ADJUST)
		// -------------------------------------------------------------------------
		type txLineDef struct {
			sku      string
			qty      float64
			unitCost float64
			srcWH    *int64
			dstWH    *int64
		}

		type txDef struct {
			code     string
			txType   string
			whID     *int64
			refMod   string
			note     string
			postedAt time.Time
			lines    []txLineDef
		}

		whJktRawPtr := &whJktRaw
		whJktFGPtr := &whJktFG
		whSbyDistPtr := &whSbyDist
		whCkrDistPtr := &whCkrDist

		inventoryTxs := []txDef{
			{
				code:     "ITX-202603-0001",
				txType:   "IN",
				whID:     whJktRawPtr,
				refMod:   "PROCUREMENT.GRN",
				note:     "Goods Receipt initial batch for Quectel 4G modules & ESP32-S3 MCUs (GRN-202603-00001)",
				postedAt: time.Date(2026, 3, 5, 10, 30, 0, 0, time.UTC),
				lines: []txLineDef{
					{sku: "CMP-MDM-4G", qty: 300, unitCost: 150000.00, srcWH: nil, dstWH: whJktRawPtr},
					{sku: "CMP-MCU-ESP32", qty: 500, unitCost: 62000.00, srcWH: nil, dstWH: whJktRawPtr},
				},
			},
			{
				code:     "ITX-202603-0002",
				txType:   "OUT",
				whID:     whJktFGPtr,
				refMod:   "SALES.DO",
				note:     "Delivery Order fulfillment for PT Telkom Infrastruktur (DO-202603-00001)",
				postedAt: time.Date(2026, 3, 25, 9, 15, 0, 0, time.UTC),
				lines: []txLineDef{
					{sku: "FG-IOT-GW01", qty: 50, unitCost: 2250000.00, srcWH: whJktFGPtr, dstWH: nil},
					{sku: "RM-ANT-LORA", qty: 50, unitCost: 75000.00, srcWH: whJktFGPtr, dstWH: nil},
				},
			},
			{
				code:     "ITX-202604-0003",
				txType:   "TRANSFER",
				whID:     whJktFGPtr,
				refMod:   "LOGISTICS.TRANSFER",
				note:     "Inter-warehouse replenishment transfer Jakarta FG to Surabaya Distribution Hub",
				postedAt: time.Date(2026, 4, 15, 14, 0, 0, 0, time.UTC),
				lines: []txLineDef{
					{sku: "FG-IOT-GW01", qty: 25, unitCost: 2250000.00, srcWH: whJktFGPtr, dstWH: whSbyDistPtr},
					{sku: "FG-IOT-PWR01", qty: 30, unitCost: 1150000.00, srcWH: whJktFGPtr, dstWH: whSbyDistPtr},
				},
			},
			{
				code:     "ITX-202605-0004",
				txType:   "IN",
				whID:     whCkrDistPtr,
				refMod:   "MRP.WORK_ORDER",
				note:     "Completed manufacturing production run for IoT Gateways and Power Meters (WO-202605-001)",
				postedAt: time.Date(2026, 5, 20, 16, 45, 0, 0, time.UTC),
				lines: []txLineDef{
					{sku: "FG-IOT-GW01", qty: 40, unitCost: 2250000.00, srcWH: nil, dstWH: whCkrDistPtr},
					{sku: "FG-IOT-PWR01", qty: 60, unitCost: 1150000.00, srcWH: nil, dstWH: whCkrDistPtr},
				},
			},
			{
				code:     "ITX-202606-0005",
				txType:   "ADJUST",
				whID:     whJktFGPtr,
				refMod:   "INVENTORY.ADJUSTMENT",
				note:     "Mid-year physical stock audit variance adjustment (ADJ-202606-001)",
				postedAt: time.Date(2026, 6, 30, 17, 0, 0, 0, time.UTC),
				lines: []txLineDef{
					{sku: "FG-IOT-GW01", qty: -2, unitCost: 2250000.00, srcWH: whJktFGPtr, dstWH: nil},
					{sku: "FG-IOT-ENV01", qty: 2, unitCost: 1450000.00, srcWH: nil, dstWH: whJktFGPtr},
				},
			},
			{
				code:     "ITX-202607-0006",
				txType:   "OUT",
				whID:     whJktFGPtr,
				refMod:   "SALES.DO",
				note:     "Delivery Order fulfillment for PT PLN Nusantara Power (DO-202603-00002)",
				postedAt: time.Date(2026, 7, 10, 11, 30, 0, 0, time.UTC),
				lines: []txLineDef{
					{sku: "FG-IOT-PWR01", qty: 100, unitCost: 1150000.00, srcWH: whJktFGPtr, dstWH: nil},
					{sku: "FG-IOT-ENV01", qty: 40, unitCost: 1450000.00, srcWH: whJktFGPtr, dstWH: nil},
				},
			},
			{
				code:     "ITX-202608-0007",
				txType:   "TRANSFER",
				whID:     whJktRawPtr,
				refMod:   "LOGISTICS.TRANSFER",
				note:     "Raw materials staging transfer from Central Warehouse Jakarta to Cikarang Assembly Plant",
				postedAt: time.Date(2026, 8, 5, 9, 0, 0, 0, time.UTC),
				lines: []txLineDef{
					{sku: "RM-PCB-GW01", qty: 200, unitCost: 24000.00, srcWH: whJktRawPtr, dstWH: whCkrDistPtr},
					{sku: "CMP-MCU-ESP32", qty: 200, unitCost: 62000.00, srcWH: whJktRawPtr, dstWH: whCkrDistPtr},
				},
			},
		}

		// The receipt whose freight waits to be posted, under the name that the program gives its movements, and what
		// production has used of it since.
		var receiptID, connectors, antennas int64
		if err := tx.QueryRow(ctx, `SELECT g.id, MAX(l.id) FILTER (WHERE p.sku = 'RM-CON-M12'), MAX(l.id) FILTER (WHERE p.sku = 'RM-ANT-LORA')
			FROM grns g JOIN grn_lines l ON l.grn_id = g.id JOIN products p ON p.id = l.product_id WHERE g.company_id = $1 AND g.number = 'GRN-202606-0006' GROUP BY g.id`, sctx.CompanyNTPID).Scan(&receiptID, &connectors, &antennas); err != nil {
			return fmt.Errorf("receipt with freight: %w", err)
		}
		arrived := time.Date(2026, 6, 5, 13, 15, 0, 0, time.UTC)
		inventoryTxs = append(inventoryTxs,
			txDef{code: fmt.Sprintf("GRN-%d-%d", receiptID, connectors), txType: "IN", whID: whJktRawPtr, refMod: "PROCUREMENT", note: "GRN GRN-202606-0006", postedAt: arrived, lines: []txLineDef{{sku: "RM-CON-M12", qty: 1000, unitCost: 18000, dstWH: whJktRawPtr}}},
			txDef{code: fmt.Sprintf("GRN-%d-%d", receiptID, antennas), txType: "IN", whID: whJktRawPtr, refMod: "PROCUREMENT", note: "GRN GRN-202606-0006", postedAt: arrived, lines: []txLineDef{{sku: "RM-ANT-LORA", qty: 400, unitCost: 75000, dstWH: whJktRawPtr}}},
			txDef{code: "ITX-202607-0008", txType: "OUT", whID: whJktRawPtr, refMod: "MRP.WORK_ORDER", note: "Connectors for the assembly of gateways", postedAt: arrived.AddDate(0, 1, 0), lines: []txLineDef{{sku: "RM-CON-M12", qty: 600, unitCost: 18000, srcWH: whJktRawPtr}}},
		)

		// Track running balances for inventory cards
		runningCardBal := make(map[string]float64)

		for _, txItem := range inventoryTxs {
			var itxID int64
			err := tx.QueryRow(ctx, `
				INSERT INTO inventory_tx (
					code, tx_type, warehouse_id, ref_module, note, posted_at, created_by, created_at
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $6)
				ON CONFLICT (code) DO UPDATE SET
					tx_type = EXCLUDED.tx_type,
					warehouse_id = EXCLUDED.warehouse_id,
					ref_module = EXCLUDED.ref_module,
					note = EXCLUDED.note,
					posted_at = EXCLUDED.posted_at
				RETURNING id`,
				txItem.code, txItem.txType, txItem.whID, txItem.refMod, txItem.note, txItem.postedAt, warehouseLeadID,
			).Scan(&itxID)
			if err != nil {
				return fmt.Errorf("upsert inventory_tx %q: %w", txItem.code, err)
			}

			// Clean existing lines and cards for idempotency
			_, _ = tx.Exec(ctx, `DELETE FROM inventory_tx_lines WHERE tx_id = $1`, itxID)
			_, _ = tx.Exec(ctx, `DELETE FROM inventory_cards WHERE tx_id = $1`, itxID)

			for _, l := range txItem.lines {
				prodID := sctx.ProductIDs[l.sku]
				if prodID == 0 {
					return fmt.Errorf("product %q for tx %q not found", l.sku, txItem.code)
				}

				// Insert line
				_, err := tx.Exec(ctx, `
					INSERT INTO inventory_tx_lines (
						tx_id, product_id, qty, unit_cost, src_warehouse_id, dst_warehouse_id
					)
					VALUES ($1, $2, $3, $4, $5, $6)`,
					itxID, prodID, l.qty, l.unitCost, l.srcWH, l.dstWH,
				)
				if err != nil {
					return fmt.Errorf("insert inventory_tx_lines for %s in %s: %w", l.sku, txItem.code, err)
				}

				// Generate Inventory Card Ledger entry
				targetWH := whJktFG
				if txItem.whID != nil {
					targetWH = *txItem.whID
				}
				cardKey := fmt.Sprintf("%d:%d", targetWH, prodID)
				curBal := runningCardBal[cardKey]
				if curBal == 0 {
					curBal = 100.00 // Default baseline
				}

				var qtyIn, qtyOut float64
				if l.qty >= 0 {
					if txItem.txType == "OUT" {
						qtyOut = l.qty
						curBal -= l.qty
					} else {
						qtyIn = l.qty
						curBal += l.qty
					}
				} else {
					qtyOut = -l.qty
					curBal += l.qty
				}
				runningCardBal[cardKey] = curBal
				balCost := curBal * l.unitCost

				_, err = tx.Exec(ctx, `
					INSERT INTO inventory_cards (
						warehouse_id, product_id, tx_id, tx_code, tx_type,
						qty_in, qty_out, balance_qty, unit_cost, balance_cost,
						posted_at, note, created_at
					)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, NOW())`,
					targetWH, prodID, itxID, txItem.code, txItem.txType,
					qtyIn, qtyOut, curBal, l.unitCost, balCost,
					txItem.postedAt, txItem.note,
				)
				if err != nil {
					return fmt.Errorf("insert inventory_card for %s in %s: %w", l.sku, txItem.code, err)
				}
			}
		}

		// What the stock was before these movements, so that all of them together lead to it.
		if _, err := tx.Exec(ctx, `WITH stock AS (
				SELECT b.warehouse_id, b.product_id, b.avg_cost, br.company_id, 'OPEN-' || b.warehouse_id || '-' || b.product_id AS code,
					b.qty - COALESCE((SELECT SUM(c.qty_in - c.qty_out) FROM inventory_cards c WHERE c.warehouse_id = b.warehouse_id AND c.product_id = b.product_id AND c.tx_code NOT LIKE 'OPEN-%'), 0) AS qty
				FROM inventory_balances b JOIN warehouses w ON w.id = b.warehouse_id JOIN branches br ON br.id = w.branch_id WHERE w.id = ANY($1)
			), opened AS (
				INSERT INTO inventory_tx (code, tx_type, warehouse_id, note, posted_at, created_by, company_id)
				SELECT code, 'ADJUST', warehouse_id, 'Saldo awal', '2026-01-01', $2, company_id FROM stock ON CONFLICT (code) DO UPDATE SET note = EXCLUDED.note RETURNING id, code
			), gone AS (
				DELETE FROM inventory_cards c USING opened o WHERE c.tx_id = o.id RETURNING c.id
			), no_lines AS (
				DELETE FROM inventory_tx_lines l USING opened o WHERE l.tx_id = o.id RETURNING l.id
			), lines AS (
				INSERT INTO inventory_tx_lines (tx_id, product_id, qty, unit_cost, dst_warehouse_id) SELECT o.id, s.product_id, s.qty, s.avg_cost, s.warehouse_id FROM opened o JOIN stock s USING (code)
			)
			INSERT INTO inventory_cards (warehouse_id, product_id, tx_id, tx_code, tx_type, qty_in, qty_out, balance_qty, unit_cost, balance_cost, posted_at, note)
			SELECT s.warehouse_id, s.product_id, o.id, o.code, 'ADJUST', GREATEST(s.qty, 0), GREATEST(-s.qty, 0), s.qty, s.avg_cost, s.avg_cost, '2026-01-01', 'Saldo awal' FROM opened o JOIN stock s USING (code)`, allWarehouses, warehouseLeadID); err != nil {
			return fmt.Errorf("opening stock: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory_cards c SET balance_qty = r.qty, balance_cost = r.avg_cost FROM (
				SELECT c.id, b.avg_cost, SUM(c.qty_in - c.qty_out) OVER (PARTITION BY c.warehouse_id, c.product_id ORDER BY c.posted_at, c.id) AS qty
				FROM inventory_cards c JOIN inventory_balances b ON b.warehouse_id = c.warehouse_id AND b.product_id = c.product_id WHERE c.warehouse_id = ANY($1)
			) r WHERE r.id = c.id`, allWarehouses); err != nil {
			return fmt.Errorf("stock cards: %w", err)
		}

		// -------------------------------------------------------------------------
		// 3. Inventory Stock Takes (1 POSTED with Variances, 1 DRAFT)
		// -------------------------------------------------------------------------
		type stockTakeLineDef struct {
			sku         string
			systemQty   float64
			physicalQty float64
			note        string
		}

		type stockTakeDef struct {
			number   string
			whID     int64
			status   string
			note     string
			takenAt  time.Time
			postedAt *time.Time
			lines    []stockTakeLineDef
		}

		tStockPosted1 := time.Date(2026, 6, 30, 16, 0, 0, 0, time.UTC)

		stockTakes := []stockTakeDef{
			{
				number:   "STK-202606-001",
				whID:     whJktFG,
				status:   "POSTED",
				note:     "End-of-Q2 physical inventory count audit at Finished Goods Warehouse Jakarta",
				takenAt:  time.Date(2026, 6, 28, 9, 0, 0, 0, time.UTC),
				postedAt: &tStockPosted1,
				lines: []stockTakeLineDef{
					{sku: "FG-IOT-GW01", systemQty: 122.00, physicalQty: 120.00, note: "2 units missing at staging rack A-01-02 (damaged casing)"},
					{sku: "FG-IOT-ENV01", systemQty: 83.00, physicalQty: 85.00, note: "2 extra units located during recount in rack B-01-01"},
					{sku: "FG-IOT-PWR01", systemQty: 160.00, physicalQty: 160.00, note: "Physical match 100% verified"},
					{sku: "FG-IOT-WTR01", systemQty: 90.00, physicalQty: 90.00, note: "Physical match 100% verified"},
					{sku: "FG-IOT-FLT01", systemQty: 220.00, physicalQty: 220.00, note: "Physical match 100% verified"},
				},
			},
			{
				number:   "STK-202608-002",
				whID:     whCkrDist,
				status:   "DRAFT",
				note:     "Cycle count for raw material electronics buffer at Cikarang Manufacturing Plant",
				takenAt:  time.Date(2026, 8, 25, 14, 0, 0, 0, time.UTC),
				postedAt: nil,
				lines: []stockTakeLineDef{
					{sku: "RM-PCB-GW01", systemQty: 500.00, physicalQty: 498.00, note: "Count in progress on SMD reel feeder rack"},
					{sku: "CMP-MCU-ESP32", systemQty: 800.00, physicalQty: 800.00, note: "Full reels intact in moisture barrier bags"},
					{sku: "CMP-MDM-4G", systemQty: 400.00, physicalQty: 400.00, note: "Full reels intact in dry storage cabinet"},
				},
			},
		}

		for _, st := range stockTakes {
			var postedBy *int64
			if st.status == "POSTED" {
				postedBy = &warehouseLeadID
			}

			var stID int64
			err := tx.QueryRow(ctx, `
				INSERT INTO inventory_stock_takes (
					number, warehouse_id, status, note, taken_at,
					created_by, posted_by, posted_at, created_at
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $5)
				ON CONFLICT (number) DO UPDATE SET
					warehouse_id = EXCLUDED.warehouse_id,
					status = EXCLUDED.status,
					note = EXCLUDED.note,
					taken_at = EXCLUDED.taken_at,
					posted_by = EXCLUDED.posted_by,
					posted_at = EXCLUDED.posted_at
				RETURNING id`,
				st.number, st.whID, st.status, st.note, st.takenAt,
				warehouseLeadID, postedBy, st.postedAt,
			).Scan(&stID)
			if err != nil {
				return fmt.Errorf("upsert inventory_stock_takes %q: %w", st.number, err)
			}

			// Clean existing lines
			_, _ = tx.Exec(ctx, `DELETE FROM inventory_stock_take_lines WHERE stock_take_id = $1`, stID)

			for _, l := range st.lines {
				prodID := sctx.ProductIDs[l.sku]
				if prodID == 0 {
					return fmt.Errorf("product %q for stock take %q not found", l.sku, st.number)
				}

				_, err := tx.Exec(ctx, `
					INSERT INTO inventory_stock_take_lines (
						stock_take_id, product_id, system_qty, physical_qty, note
					)
					VALUES ($1, $2, $3, $4, $5)`,
					stID, prodID, l.systemQty, l.physicalQty, l.note,
				)
				if err != nil {
					return fmt.Errorf("insert stock take line for %s in %s: %w", l.sku, st.number, err)
				}
			}
		}

		// -------------------------------------------------------------------------
		// 4. Inventory Adjustments (1 POSTED Write-off/Gain, 1 DRAFT)
		// -------------------------------------------------------------------------
		type adjLineDef struct {
			sku  string
			qty  float64
			note string
		}

		type adjDef struct {
			number   string
			whID     int64
			status   string
			note     string
			adjAt    time.Time
			postedAt *time.Time
			lines    []adjLineDef
		}

		tAdjPosted1 := time.Date(2026, 6, 30, 17, 0, 0, 0, time.UTC)

		adjustments := []adjDef{
			{
				number:   "ADJ-202606-001",
				whID:     whJktFG,
				status:   "POSTED",
				note:     "Reconciliation adjustment for physical variances identified during Q2 stock take STK-202606-001",
				adjAt:    time.Date(2026, 6, 30, 16, 30, 0, 0, time.UTC),
				postedAt: &tAdjPosted1,
				lines: []adjLineDef{
					{sku: "FG-IOT-GW01", qty: -2.00, note: "Write-off 2 damaged units during packing (approved by Warehouse Lead)"},
					{sku: "FG-IOT-ENV01", qty: 2.00, note: "Inventory gain 2 units found during staging recount"},
				},
			},
			{
				number:   "ADJ-202608-002",
				whID:     whJktRaw,
				status:   "DRAFT",
				note:     "Draft adjustment for raw material enclosure surface scratch during unboxing",
				adjAt:    time.Date(2026, 8, 28, 11, 0, 0, 0, time.UTC),
				postedAt: nil,
				lines: []adjLineDef{
					{sku: "RM-ENC-IP67", qty: -1.00, note: "Minor cosmetic flaw rejection pending supervisor approval"},
				},
			},
		}

		for _, adj := range adjustments {
			var postedBy *int64
			if adj.status == "POSTED" {
				postedBy = &warehouseLeadID
			}

			var adjID int64
			err := tx.QueryRow(ctx, `
				INSERT INTO inventory_adjustments (
					number, warehouse_id, status, note, adjustment_at,
					created_by, posted_by, posted_at, created_at
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $5)
				ON CONFLICT (number) DO UPDATE SET
					warehouse_id = EXCLUDED.warehouse_id,
					status = EXCLUDED.status,
					note = EXCLUDED.note,
					adjustment_at = EXCLUDED.adjustment_at,
					posted_by = EXCLUDED.posted_by,
					posted_at = EXCLUDED.posted_at
				RETURNING id`,
				adj.number, adj.whID, adj.status, adj.note, adj.adjAt,
				warehouseLeadID, postedBy, adj.postedAt,
			).Scan(&adjID)
			if err != nil {
				return fmt.Errorf("upsert inventory_adjustments %q: %w", adj.number, err)
			}

			// Clean existing lines
			_, _ = tx.Exec(ctx, `DELETE FROM inventory_adjustment_lines WHERE adjustment_id = $1`, adjID)

			for _, l := range adj.lines {
				prodID := sctx.ProductIDs[l.sku]
				if prodID == 0 {
					return fmt.Errorf("product %q for adjustment %q not found", l.sku, adj.number)
				}

				_, err := tx.Exec(ctx, `
					INSERT INTO inventory_adjustment_lines (
						adjustment_id, product_id, qty, note
					)
					VALUES ($1, $2, $3, $4)`,
					adjID, prodID, l.qty, l.note,
				)
				if err != nil {
					return fmt.Errorf("insert adjustment line for %s in %s: %w", l.sku, adj.number, err)
				}
			}
		}

		// -------------------------------------------------------------------------
		// 5. WMS Storage Bins (14+ Bins Spanning Zones A-D across Warehouses)
		// -------------------------------------------------------------------------
		type binDef struct {
			companyID   int64
			warehouseID int64
			code        string
			name        string
			capacity    float64
			active      bool
		}

		wmsBins := []binDef{
			// WH-JKT-FG Bins (PT NTP)
			{sctx.CompanyNTPID, whJktFG, "BIN-JKT-A-01-01", "Zone A Rack 01 Shelf 01 - Finished Goods Staging", 500.00, true},
			{sctx.CompanyNTPID, whJktFG, "BIN-JKT-A-01-02", "Zone A Rack 01 Shelf 02 - IoT Gateways High Bay", 300.00, true},
			{sctx.CompanyNTPID, whJktFG, "BIN-JKT-A-02-01", "Zone A Rack 02 Shelf 01 - Smart Power Meters Storage", 400.00, true},
			{sctx.CompanyNTPID, whJktFG, "BIN-JKT-B-01-01", "Zone B Rack 01 Shelf 01 - Environmental Monitors", 250.00, true},
			{sctx.CompanyNTPID, whJktFG, "BIN-JKT-B-02-01", "Zone B Rack 02 Shelf 01 - Ultrasonic Water Level Sensors", 200.00, true},
			{sctx.CompanyNTPID, whJktFG, "BIN-JKT-C-01-01", "Zone C Rack 01 Shelf 01 - Advantech Industrial Edge Servers", 50.00, true},
			{sctx.CompanyNTPID, whJktFG, "BIN-JKT-C-02-01", "Zone C Rack 02 Shelf 01 - Moxa Managed Switches", 100.00, true},
			{sctx.CompanyNTPID, whJktFG, "BIN-JKT-D-01-01", "Zone D Rack 01 Shelf 01 - Bulk Pallet Heavy Storage", 2000.00, true},

			// WH-JKT-RAW Bins (PT NTP)
			{sctx.CompanyNTPID, whJktRaw, "BIN-JKT-RM-A01", "Raw Materials Zone A Shelf 01 - PCB Blank Stock", 2000.00, true},
			{sctx.CompanyNTPID, whJktRaw, "BIN-JKT-RM-B01", "Raw Materials Zone B Shelf 01 - MCU & 4G SMD Reels", 5000.00, true},
			{sctx.CompanyNTPID, whJktRaw, "BIN-JKT-RM-C01", "Raw Materials Zone C Shelf 01 - Aluminium Enclosures", 1000.00, true},

			// WH-CKR-DIST Bins (PT NDM)
			{sctx.CompanyNDMID, whCkrDist, "BIN-CKR-A-01-01", "SMT Feeder Line Component Reel Rack A1", 3000.00, true},
			{sctx.CompanyNDMID, whCkrDist, "BIN-CKR-B-01-01", "SMT Feeder Line Component Reel Rack B1", 3000.00, true},
			{sctx.CompanyNDMID, whCkrDist, "BIN-CKR-C-01-01", "Subassembly PCBA Staging Rack C1", 500.00, true},

			// WH-SBY-DIST Bins (PT NTP)
			{sctx.CompanyNTPID, whSbyDist, "BIN-SBY-A-01-01", "East Java Fast-Moving Distribution Bay A1", 600.00, true},

			// WH-BDG-HUB Bins (PT NDM)
			{sctx.CompanyNDMID, whBdgHub, "BIN-BDG-A-01-01", "Bandung Hub Distribution Bay A1", 600.00, true},
		}

		for _, b := range wmsBins {
			_, err := tx.Exec(ctx, `
				INSERT INTO wms_bins (
					company_id, warehouse_id, code, name, capacity, active,
					created_by, created_at, updated_at
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, NOW(), NOW())
				ON CONFLICT (company_id, warehouse_id, code) DO UPDATE SET
					name = EXCLUDED.name,
					capacity = EXCLUDED.capacity,
					active = EXCLUDED.active,
					updated_at = NOW()`,
				b.companyID, b.warehouseID, b.code, b.name, b.capacity, b.active, adminID,
			)
			if err != nil {
				return fmt.Errorf("upsert wms_bin %q at wh %d: %w", b.code, b.warehouseID, err)
			}
		}

		// Transfers to Surabaya: one that is on a load, one that waits for one, and one that somebody else has to approve
		// first. Nothing has moved with any of them yet.
		for _, transfer := range []struct {
			number, status, notes string
			sku                   string
			quantity              float64
			days                  int
		}{
			{"TO-2608-00001", "APPROVED", "Stok untuk peluncuran di Surabaya / Stock for the launch in Surabaya", "FG-IOT-GW01", 20, 2},
			{"TO-2608-00002", "DRAFT", "Pengisian ulang bulanan / Monthly replenishment", "FG-IOT-FLT01", 40, 7},
			{"TO-2608-00003", "APPROVED", "Cadangan garansi / Spares for the warranty", "FG-IOT-PWR01", 5, 3},
		} {
			if _, err := tx.Exec(ctx, `WITH t AS (
					INSERT INTO transfer_orders(company_id, transfer_number, from_warehouse_id, to_warehouse_id, status, planned_dispatch_date, planned_arrival_date, notes, created_by, approved_by, approved_at)
					SELECT $1, $2, $3, $4, $5, CURRENT_DATE + $6::int, CURRENT_DATE + $6::int + 2, $7, $8, CASE WHEN $5 = 'APPROVED' THEN $9::bigint END, CASE WHEN $5 = 'APPROVED' THEN NOW() END
					WHERE NOT EXISTS (SELECT 1 FROM transfer_orders WHERE company_id = $1 AND transfer_number = $2) RETURNING id)
				INSERT INTO transfer_order_lines(company_id, transfer_order_id, product_id, quantity_requested) SELECT $1, t.id, p.id, $11 FROM t JOIN products p ON p.sku = $10`,
				sctx.CompanyNTPID, transfer.number, whJktFG, whSbyDist, transfer.status, transfer.days, transfer.notes, warehouseLeadID, adminID, transfer.sku, transfer.quantity); err != nil {
				return fmt.Errorf("transfer order %s: %w", transfer.number, err)
			}
		}

		// Loads: one that is over, and one that waits for its trip, with what the warehouse asks of it.
		for sku, volume := range map[string]float64{"FG-IOT-GW01": 0.012, "FG-IOT-PWR01": 0.008} {
			if _, err := tx.Exec(ctx, `UPDATE products SET volume_cbm = $3::numeric WHERE company_id = $1 AND sku = $2 AND volume_cbm IS NULL`, sctx.CompanyNTPID, sku, volume); err != nil {
				return fmt.Errorf("volume of %s: %w", sku, err)
			}
		}
		for _, statement := range []string{
			`INSERT INTO loads(company_id, load_number, status, origin_warehouse_id, carrier_id, carrier_service_type, planned_pickup_date, actual_dispatch_at, notes, created_by)
				SELECT $1, 'LD-2604-00001', 'IN_TRANSIT', $2, c.id, 'STANDARD', '2026-04-18', '2026-04-18 08:30+07', 'Dua proyek, satu kali jalan', $3 FROM carriers c WHERE c.company_id = $1 AND c.carrier_code = 'CARRIER-JNE' ON CONFLICT DO NOTHING`,
			`INSERT INTO load_documents(company_id, load_id, delivery_order_id, stop) SELECT l.company_id, l.id, o.id, ROW_NUMBER() OVER (ORDER BY o.id) FROM loads l JOIN delivery_orders o ON o.company_id = l.company_id AND o.doc_number IN ('DO-202604-00003', 'DO-202604-00004')
				WHERE l.company_id = $1 AND l.origin_warehouse_id = $2 AND l.created_by = $3 AND l.load_number = 'LD-2604-00001' ON CONFLICT DO NOTHING`,
			`INSERT INTO loads(company_id, load_number, status, origin_warehouse_id, planned_pickup_date, total_weight_kg, total_volume_cbm, notes, created_by) VALUES ($1, 'LD-2608-00001', 'PLANNED', $2, CURRENT_DATE + 2, 40, 0.24, 'Untuk peluncuran di Surabaya', $3) ON CONFLICT DO NOTHING`,
			`INSERT INTO load_documents(company_id, load_id, transfer_order_id, stop) SELECT l.company_id, l.id, t.id, 1 FROM loads l JOIN transfer_orders t ON t.company_id = l.company_id AND t.transfer_number = 'TO-2608-00001'
				WHERE l.company_id = $1 AND l.origin_warehouse_id = $2 AND l.created_by = $3 AND l.load_number = 'LD-2608-00001' ON CONFLICT DO NOTHING`,
			`INSERT INTO trips(company_id, trip_number, vehicle_id, driver_id, fleet_id, origin_warehouse_id, planned_start_at, planned_end_at, notes, created_by)
				SELECT $1, 'TRP-2608-00003', v.id, (SELECT MIN(d.id) FROM drivers d WHERE d.company_id = $1 AND d.status = 'ACTIVE'), v.fleet_id, $2, CURRENT_DATE + 2 + TIME '07:00', CURRENT_DATE + 4 + TIME '18:00', 'Jakarta ke Surabaya', $3 FROM vehicles v WHERE v.company_id = $1 AND v.vehicle_registration = 'VEH-VAN-001' ON CONFLICT DO NOTHING`,
			`INSERT INTO trip_stops(company_id, trip_id, stop_sequence, stop_type, load_id) SELECT t.company_id, t.id, 1, 'DELIVERY', l.id FROM trips t JOIN loads l ON l.company_id = t.company_id AND l.load_number = 'LD-2608-00001'
				WHERE t.company_id = $1 AND t.origin_warehouse_id = $2 AND t.created_by = $3 AND t.trip_number = 'TRP-2608-00003' ON CONFLICT DO NOTHING`,
			`INSERT INTO planning_rules(company_id, warehouse_id, rule_name, rule_type, max_load_weight_kg, effect, created_by) SELECT $1, $2, 'Lantai muat', 'WEIGHT', 4000, 'BLOCK', $3 WHERE NOT EXISTS (SELECT 1 FROM planning_rules WHERE company_id = $1 AND warehouse_id = $2 AND rule_type = 'WEIGHT')`,
			`INSERT INTO planning_rules(company_id, warehouse_id, rule_name, rule_type, time_window_start, time_window_end, effect, created_by) SELECT $1, $2, 'Jam muat', 'TIME_WINDOW', '06:00', '16:00', 'WARN', $3 WHERE NOT EXISTS (SELECT 1 FROM planning_rules WHERE company_id = $1 AND warehouse_id = $2 AND rule_type = 'TIME_WINDOW')`,
		} {
			if _, err := tx.Exec(ctx, statement, sctx.CompanyNTPID, whJktFG, warehouseLeadID); err != nil {
				return fmt.Errorf("loads: %w", err)
			}
		}
		for warehouse, at := range map[int64][2]float64{whJktFG: {-6.2047, 106.9104}, whSbyDist: {-7.3300, 112.7680}} {
			if _, err := tx.Exec(ctx, `INSERT INTO delivery_places(company_id, warehouse_id, latitude, longitude, updated_by) VALUES ($1, $2, $3::float8::numeric, $4::float8::numeric, $5) ON CONFLICT (warehouse_id) DO NOTHING`, sctx.CompanyNTPID, warehouse, at[0], at[1], warehouseLeadID); err != nil {
				return fmt.Errorf("where a warehouse is: %w", err)
			}
		}

		return nil
	})
}
