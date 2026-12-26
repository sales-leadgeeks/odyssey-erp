//go:build integration

package main

import (
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// printer stands in for Gotenberg: it keeps the page that it was asked to print last.
type printer struct {
	page string
	down bool
}

// newPrinter has to come before the suite that prints on it.
func newPrinter(t *testing.T) *printer {
	p := &printer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		file, _, err := r.FormFile("files")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		page, _ := io.ReadAll(file)
		p.page = html.UnescapeString(string(page))
		_, _ = w.Write([]byte("%PDF-1.7 " + strings.Repeat("x", 2048)))
	}))
	t.Cleanup(server.Close)
	t.Setenv("GOTENBERG_URL", server.URL)
	return p
}

// TestPrintedStockCardAndReceipt: the documents under /report show the goods of the company, to those
// who may see them on their pages.
func TestPrintedStockCardAndReceipt(t *testing.T) {
	paper := newPrinter(t)

	p := newPurchasing(t, "full")
	wire := p.goods(p.company, "WIRE", "")
	product := p.id(`SELECT id FROM products WHERE sku=$1`, wire)
	p.exec(`UPDATE companies SET name='PT Cetak <1>' WHERE id=$1`, p.company)
	p.exec(`WITH tx AS (INSERT INTO inventory_tx(code,tx_type,warehouse_id,posted_at) SELECT 'MOVE-'||n||'-'||$3::text,'IN',$1,NOW()-(700-n)*INTERVAL '1 hour' FROM GENERATE_SERIES(1,600) n RETURNING id,code,posted_at)
		INSERT INTO inventory_cards(warehouse_id,product_id,tx_id,tx_code,tx_type,posted_at,qty_in,qty_out,balance_qty,unit_cost,balance_cost,note)
		SELECT $1,$2,id,SPLIT_PART(code,'-',1)||'-'||SPLIT_PART(code,'-',2),'IN',posted_at,1.5,0,SPLIT_PART(code,'-',2)::int*1.5,20,0,'' FROM tx`, p.warehouse, product, p.suffix)
	card := func(c *sweepClient, path string, query url.Values) *httptest.ResponseRecorder {
		paper.page = ""
		if query == nil {
			query = url.Values{}
		}
		query.Set("warehouse_id", fmt.Sprint(p.warehouse))
		query.Set("product_id", fmt.Sprint(product))
		return c.do(http.MethodGet, path+"?"+query.Encode(), nil, nil)
	}

	// The page shows the latest movements and leads to the paper.page card, which has all of them.
	page := card(p.buyer, "/inventory/stock-card", nil).Body.String()
	require.Contains(t, page, "MOVE-600<")
	require.Contains(t, page, "MOVE-101<")
	require.NotContains(t, page, "MOVE-100<")
	require.Contains(t, page, "Only the last 500 movements")
	require.Contains(t, page, `href="/report/stock-card/pdf?`)
	w := card(p.buyer, "/report/stock-card/pdf", nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "application/pdf", w.Header().Get("Content-Type"))
	require.Contains(t, paper.page, "PT Cetak <1> · ")
	require.Contains(t, paper.page, wire+" — Kabel / Wire")
	require.Contains(t, paper.page, "MOVE-1<")
	require.Contains(t, paper.page, `<td class="num">900</td><td class="num">20.00</td>`)
	require.NotContains(t, paper.page, "No movements")
	w = card(p.buyer, "/report/stock-card/pdf", url.Values{"to": {p.text(`SELECT (CURRENT_DATE-10)::text`)}})
	require.Equal(t, http.StatusOK, w.Code)
	require.NotContains(t, paper.page, "MOVE-600<")
	require.Equal(t, http.StatusBadRequest, card(p.buyer, "/report/stock-card/pdf", url.Values{"to": {"yesterday"}}).Code)
	// Page and paper know the same days: what moved a minute after midnight moved today.
	p.exec(`UPDATE inventory_cards SET posted_at=CURRENT_DATE+INTERVAL '1 minute' WHERE product_id=$1 AND tx_code='MOVE-600'`, product)
	today, yesterday := p.text(`SELECT CURRENT_DATE::text`), p.text(`SELECT (CURRENT_DATE-1)::text`)
	require.Contains(t, card(p.buyer, "/inventory/stock-card", url.Values{"from": {today}, "to": {today}}).Body.String(), "MOVE-600<")
	card(p.buyer, "/report/stock-card/pdf", url.Values{"from": {today}, "to": {today}})
	require.Contains(t, paper.page, "MOVE-600<")
	require.NotContains(t, card(p.buyer, "/inventory/stock-card", url.Values{"to": {yesterday}}).Body.String(), "MOVE-600<")
	card(p.buyer, "/report/stock-card/pdf", url.Values{"to": {yesterday}})
	require.Contains(t, paper.page, "MOVE-590<")
	require.NotContains(t, paper.page, "MOVE-600<")

	// The receipt.
	number := "GRN-" + p.suffix
	receipt := p.id(`INSERT INTO grns(number,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES($1,$2,$3,'POSTED',NOW(),'by the back door',$4) RETURNING id`, number, p.supplier, p.warehouse, p.company)
	p.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,2.5,1500)`, receipt, product)
	path := "/report/grn/pdf?" + url.Values{"number": {number}}.Encode()
	require.Contains(t, p.buyer.do(http.MethodGet, fmt.Sprintf("/procurement/grns/%d", receipt), nil, nil).Body.String(), html.EscapeString(path))
	require.Equal(t, http.StatusOK, p.buyer.do(http.MethodGet, path, nil, nil).Code)
	for _, text := range []string{"PT Cetak <1>", number, "by the back door", wire, `<td class="num">2.5`, "1500"} {
		require.Contains(t, paper.page, text)
	}

	// Those without the permission of the page, and other companies, get neither.
	p.user("reader", p.company, "report.view")
	other, _, _ := p.httpSuite.company("B")
	_, stranger := p.everything("stranger", other)
	for name, who := range map[string]struct {
		c    *sweepClient
		code int
	}{"may only see reports": {p.signIn("reader"), http.StatusForbidden}, "another company": {stranger, http.StatusNotFound}} {
		require.Equal(t, who.code, card(who.c, "/report/stock-card/pdf", nil).Code, name)
		require.Equal(t, who.code, who.c.do(http.MethodGet, path, nil, nil).Code, name)
		require.Empty(t, paper.page, name)
	}
	require.Equal(t, http.StatusNotFound, p.buyer.do(http.MethodGet, "/report/grn/pdf?number=nothing", nil, nil).Code)

	// A printer that is down is no empty document.
	paper.down = true
	w = p.buyer.do(http.MethodGet, path, nil, nil)
	require.Equal(t, http.StatusBadGateway, w.Code)
	require.NotContains(t, w.Header().Get("Content-Type"), "pdf")
}
