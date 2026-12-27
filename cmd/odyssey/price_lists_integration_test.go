//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// pricing is a company with somebody who writes price lists.
type pricing struct {
	*httpSuite
	company int64
	manager *sweepClient
}

func newPricing(f *httpSuite, company int64) *pricing {
	f.user("prices", company, "sales.price.manage", "sales.order.view", "sales.customer.view", "org.view")
	return &pricing{f, company, f.signIn("prices")}
}

// tell sends a form of the manager and expects what the next page says.
func (p *pricing) tell(path string, form url.Values, says string) {
	p.t.Helper()
	require.Contains(p.t, messages(does(p.manager, path, form)), says)
}

// list makes a list with a first validity from a day on, with lines such as "SKU 10 900", and releases it.
func (p *pricing) list(name, currency string, from time.Time, lines ...string) (list, validity string) {
	p.t.Helper()
	p.tell("/sales/price-lists", url.Values{"name": {name}, "currency": {currency}, "valid_from": {from.Format(time.DateOnly)}}, "The list was made")
	list = fmt.Sprintf("/sales/price-lists/%d", p.id(`SELECT MAX(id) FROM price_lists WHERE company_id=$1`, p.company))
	validity = p.newest(list)
	p.fill(validity, lines...)
	return list, validity
}

func (p *pricing) newest(list string) string {
	return fmt.Sprintf("%s/from/%d", list, p.id(`SELECT MAX(id) FROM price_list_periods WHERE company_id=$1`, p.company))
}

func (p *pricing) fill(validity string, lines ...string) {
	p.t.Helper()
	for _, line := range lines {
		part := strings.Fields(line)
		p.tell(validity+"/prices", url.Values{"product": {part[0]}, "min_quantity": {part[1]}, "price": {part[2]}}, "The price was saved")
	}
	p.tell(validity+"/release", nil, "The prices are released")
}

// next releases new prices from a day on.
func (p *pricing) next(list string, from time.Time, lines ...string) string {
	p.t.Helper()
	p.tell(list+"/from", url.Values{"valid_from": {from.Format(time.DateOnly)}}, "A new validity was made")
	validity := p.newest(list)
	p.fill(validity, lines...)
	return validity
}

// TestPricesComeFromTheLists: which price holds for whom, how many, when and in which currency; who may type another; and
// that what was quoted or ordered keeps its price.
func TestPricesComeFromTheLists(t *testing.T) {
	for _, profile := range []string{"full", "v0.11-finance"} {
		t.Run(profile, func(t *testing.T) {
			f := newSalesSuite(t, profile)
			p := newPricing(f.httpSuite, f.company)
			f.user("clerk", f.company, "sales.customer.view", "sales.order.view", "sales.order.create", "sales.order.edit", "sales.quotation.view", "sales.quotation.create", "sales.quotation.edit", "sales.quotation.convert")
			clerk := f.signIn("clerk")
			other := f.id(`INSERT INTO customers(code,name,company_id,country,created_by) VALUES($1,'Other',$2,'ID',$3) RETURNING id`, "O"+f.suffix, f.company, f.seller)
			today := shared.BusinessToday()
			day := func(days int) time.Time { return today.AddDate(0, 0, days) }

			// order sends one line, and changes what differs from a plain one with an empty price.
			form := func(quantity string, changes ...string) url.Values {
				v := url.Values{"lines": {"1"}, "customer_id": {fmt.Sprint(f.customer)}, "currency": {"IDR"}, "order_date": {f.today}, "quote_date": {f.today}, "valid_until": {f.later}, "product": {f.skuBolt},
					"fulfillment_warehouse_id": {fmt.Sprint(f.warehouse)}, "quantity": {quantity}, "unit_price": {""}, "discount_percent": {""}, "tax_percent": {"0"}, "price_reason": {""}, "line_note": {""}}
				for i := 0; i < len(changes); i += 2 {
					v.Set(changes[i], changes[i+1])
				}
				return v
			}
			const from = `SELECT l.unit_price||' '||COALESCE(l.price_source,'')||COALESCE(' '||x.name,'')||COALESCE(' instead of '||l.price_listed,'')||CASE WHEN l.price_reason<>'' THEN ': '||l.price_reason ELSE '' END
				FROM %s l LEFT JOIN price_list_periods v ON v.id=l.price_list_period_id LEFT JOIN price_lists x ON x.id=v.price_list_id WHERE l.%s=$1`
			latest := func(table string) int64 {
				return f.id(`SELECT COALESCE(MAX(id),0) FROM `+table+` WHERE company_id=$1`, f.company)
			}
			priced := func(order int64) string {
				return f.text(fmt.Sprintf(from, "sales_order_lines", "sales_order_id"), order)
			}
			order := func(c *sweepClient, v url.Values) string {
				t.Helper()
				before := latest("sales_orders")
				_, page := c.tell("/sales/orders", v)
				require.Greater(t, latest("sales_orders"), before, messages(page))
				return priced(latest("sales_orders"))
			}
			refused := func(c *sweepClient, v url.Values, why string) {
				t.Helper()
				before := latest("sales_orders")
				w := c.do(http.MethodPost, "/sales/orders", v, nil)
				require.Equal(t, http.StatusBadRequest, w.Code)
				require.Contains(t, w.Body.String(), why)
				require.Equal(t, before, latest("sales_orders"))
			}

			// Without lists everything is as before: the price of the product, or what somebody types.
			require.Equal(t, "1250.50 PRODUCT", order(clerk, form("1")))
			require.Equal(t, "1000.00 TYPED instead of 1250.50", order(f.c, form("1", "unit_price", "1000")))
			refused(clerk, form("1", "unit_price", "1000"), "the price is IDR 1250.50 without a discount; you may not change it")

			general, first := p.list("Umum", "IDR", day(-30), f.skuBolt+" 0 1000", f.skuBolt+" 10 900", f.skuNut+" 0 50")
			require.Equal(t, "1250.50 PRODUCT", order(clerk, form("1")), "nobody has it yet")
			p.tell(general+"/edit", url.Values{"name": {"Umum"}, "is_default": {"1"}}, "was saved")
			require.Equal(t, "1000.00 DEFAULT Umum", order(clerk, form("9.99")))
			require.Equal(t, "900.00 DEFAULT Umum", order(clerk, form("10")))
			require.Equal(t, "50.00 DEFAULT Umum", order(clerk, form("1", "product", f.skuNut)))
			require.Equal(t, "1250.50 PRODUCT", order(clerk, form("1", "order_date", day(-31).Format(time.DateOnly))), "before it began")

			// The group comes before that, and the list of the customer before both, as far as they have the product.
			wholesale, _ := p.list("Grosir", "IDR", today, f.skuBolt+" 0 800")
			p.tell("/sales/customer-groups", url.Values{"name": {"Toko"}, "price_list_id": {strings.TrimPrefix(wholesale, "/sales/price-lists/")}}, "The group was made")
			group := fmt.Sprintf("/sales/customer-groups/%d", f.id(`SELECT MAX(id) FROM customer_groups WHERE company_id=$1`, f.company))
			p.tell(group+"/customers", url.Values{"customer_id": {fmt.Sprint(f.customer)}}, "is in this group")
			own, _ := p.list("Khusus", "IDR", today, f.skuBolt+" 5 700")
			p.tell(own+"/customers", url.Values{"customer_id": {fmt.Sprint(f.customer)}}, "has this list")
			require.Equal(t, "700.00 CUSTOMER Khusus", order(clerk, form("5")))
			require.Equal(t, "800.00 GROUP Grosir", order(clerk, form("4")))
			require.Equal(t, "50.00 DEFAULT Umum", order(clerk, form("4", "product", f.skuNut)))
			require.Equal(t, "900.00 DEFAULT Umum", order(clerk, form("12", "customer_id", fmt.Sprint(other))))
			require.Contains(t, page(p.manager, fmt.Sprintf("/sales/customers/%d", f.customer)), "Khusus")

			// The form can ask beforehand, and says where it is from.
			answer := clerk.do(http.MethodGet, "/sales/prices?"+url.Values{"customer_id": {fmt.Sprint(f.customer)}, "currency": {"IDR"}, "day": {f.today}, "product": {f.skuBolt, "NAIL"}, "quantity": {"5", "1"}}.Encode(), nil, nil)
			require.JSONEq(t, `[{"known":true,"price":"700","source":"CUSTOMER","list":"Khusus"},{"known":false,"price":"","source":"","list":""}]`, answer.Body.String())
			require.Contains(t, page(clerk, "/sales/orders/new"), `data-prices="/sales/prices"`)

			// Nothing is converted.
			refused(clerk, form("5", "currency", "USD"), "there is no price in USD; enter it")
			refused(clerk, form("5", "currency", "USD", "unit_price", "1"), "there is no price in USD, and you may not set one")
			require.Equal(t, "1.00 TYPED", order(f.c, form("5", "currency", "USD", "unit_price", "1")))

			// Another price, and a discount, take the right and a reason.
			require.Equal(t, "700.00 CUSTOMER Khusus", order(clerk, form("5", "unit_price", "700")))
			refused(clerk, form("5", "unit_price", "650", "price_reason", "I want to"), "you may not change it")
			refused(clerk, form("5", "discount_percent", "5"), "you may not change it")
			refused(f.c, form("5", "unit_price", "650"), "price list Khusus has 700.00; say why another price or a discount")
			refused(f.c, form("5", "discount_percent", "5"), "say why another price or a discount")
			require.Equal(t, "650.00 TYPED Khusus instead of 700.00: old promise", order(f.c, form("5", "unit_price", "650", "price_reason", "old promise")))
			typed := fmt.Sprintf("/sales/orders/%d", latest("sales_orders"))
			require.Contains(t, page(clerk, typed), "old promise")
			// So do programs that send numbers of rows.
			program := form("5", "product_id", fmt.Sprint(f.bolt), "uom", f.text(`SELECT u.code FROM products p JOIN units u ON u.id=p.unit_id WHERE p.id=$1`, f.bolt), "unit_price", "650", "discount_percent", "0")
			program.Del("lines")
			refused(clerk, program, "you may not change it")

			// Somebody else can change the rest of it, but not how many get this price.
			edit := form("5", "unit_price", "650", "price_reason", "old promise", "notes", "call first")
			_, body := clerk.tell(typed+"/edit", edit)
			require.Equal(t, "650.00 TYPED Khusus instead of 700.00: old promise", priced(latest("sales_orders")), messages(body))
			require.Equal(t, "call first", f.text(`SELECT notes FROM sales_orders WHERE id=$1`, latest("sales_orders")))
			edit.Set("quantity", "50")
			w := clerk.do(http.MethodPost, typed+"/edit", edit, nil)
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.Contains(t, w.Body.String(), "you may not change it")

			// What was quoted and ordered keeps its price when the list has another.
			order(clerk, form("5"))
			ordered := latest("sales_orders")
			quote := func(quantity string) int64 {
				_, body := clerk.tell("/sales/quotations", form(quantity))
				quotation := latest("quotations")
				require.Equal(t, "700.00 CUSTOMER Khusus", f.text(fmt.Sprintf(from, "quotation_lines", "quotation_id"), quotation), messages(body))
				at := fmt.Sprintf("/sales/quotations/%d", quotation)
				f.c.tell(at+"/submit", nil)
				f.c.tell(at+"/approve", nil)
				return quotation
			}
			quoted := quote("6")
			p.next(own, today, f.skuBolt+" 5 600")
			require.Equal(t, "600.00 CUSTOMER Khusus", order(clerk, form("5")))
			at := fmt.Sprintf("/sales/orders/%d", ordered)
			shown, found := formTo(t, page(clerk, at+"/edit"), at+"/edit")
			require.True(t, found)
			require.Empty(t, shown.Get("unit_price"), "it is not proposed as if somebody had typed it")
			shown.Set("notes", "x")
			clerk.tell(at+"/edit", shown)
			require.Equal(t, "700.00 CUSTOMER Khusus", priced(ordered))
			shown, _ = formTo(t, page(clerk, at+"/edit"), at+"/edit")
			shown.Set("quantity", "7")
			clerk.tell(at+"/edit", shown)
			require.Equal(t, "600.00 CUSTOMER Khusus", priced(ordered), "another quantity is another line")
			_, body = clerk.tell(fmt.Sprintf("/sales/quotations/%d/convert", quoted), url.Values{"fulfillment_warehouse_id": {fmt.Sprint(f.warehouse)}, "order_date": {f.today}})
			require.Equal(t, "700.00 CUSTOMER Khusus", priced(latest("sales_orders")), messages(body))

			// A list that is in use is not rewritten: neither its prices nor yesterday.
			p.tell(first+"/prices", url.Values{"product": {f.skuBolt}, "min_quantity": {"0"}, "price": {"1"}}, "does not change any more")
			p.tell(first+"/days", url.Values{"valid_from": {f.today}}, "does not change any more")
			p.tell(first+"/remove", nil, "does not change any more")
			p.tell(first+"/end", url.Values{"valid_to": {day(-1).Format(time.DateOnly)}}, "The last day is today or later")
			p.tell(general+"/from", url.Values{"valid_from": {day(-1).Format(time.DateOnly)}}, "A new validity was made")
			p.tell(p.newest(general)+"/release", nil, "new ones begin today or later")
			p.tell(p.newest(general)+"/remove", nil, "The draft was removed")

			// One for some days covers the list, and after it the old one counts again.
			p.tell(general+"/from", url.Values{"valid_from": {day(5).Format(time.DateOnly)}, "valid_to": {day(6).Format(time.DateOnly)}}, "A new validity was made")
			promotion := p.newest(general)
			p.fill(promotion, f.skuBolt+" 0 500")
			on := func(days int) string {
				return order(clerk, form("1", "customer_id", fmt.Sprint(other), "order_date", day(days).Format(time.DateOnly)))
			}
			p.tell(promotion+"/withdraw", nil, "it is a draft again")
			require.Equal(t, "1000.00 DEFAULT Umum", on(5), "a draft")
			p.tell(promotion+"/release", nil, "are released")
			require.Equal(t, "1000.00 500.00 500.00 1000.00", strings.Join([]string{on(4)[:7], on(5)[:6], on(6)[:6], on(7)[:7]}, " "))
			p.tell(promotion+"/withdraw", nil, "has these prices already")
			p.tell(first+"/end", url.Values{"valid_to": {day(6).Format(time.DateOnly)}}, "The last day was saved")
			require.Equal(t, "1250.50 PRODUCT", on(7))

			// Taken off the list and out of the group, the customer pays what everybody pays.
			p.tell(fmt.Sprintf("%s/customers/%d/remove", own, f.customer), nil, "no longer has this list")
			require.Equal(t, "800.00 GROUP Grosir", order(clerk, form("5")))
			p.tell(fmt.Sprintf("%s/customers/%d/remove", group, f.customer), nil, "has left this group")
			require.Equal(t, "1000.00 DEFAULT Umum", order(clerk, form("5")))

			// Neither does a deal that becomes a quotation get around it, and what is refused makes no customer.
			f.press("/crm/leads", url.Values{"name": {"Ayu"}, "organization": {"Toko Ayu"}, "email": {"ayu@example.test"}})
			f.press(fmt.Sprintf("/crm/leads/%d/qualify", f.id(`SELECT MAX(id) FROM crm_leads WHERE company_id=$1`, f.company)), url.Values{"expected_value": {"5"}})
			deal := fmt.Sprintf("/crm/opportunities/%d", latest("crm_opportunities"))
			f.press(deal+"/stage", url.Values{"stage_id": {fmt.Sprint(f.id(`SELECT id FROM crm_pipeline_stages WHERE company_id=$1 AND name='Won'`, f.company))}, "reason": {"x"}})
			f.user("closer", f.company, "crm.view", "crm.team.view", "crm.convert", "sales.quotation.view")
			closer, customers := f.signIn("closer"), f.id(`SELECT COUNT(*) FROM customers WHERE company_id=$1`, f.company)
			offer := form("10", "unit_price", "1")
			offer.Del("customer_id")
			answer = closer.do(http.MethodPost, deal+"/convert", offer, nil)
			require.Contains(t, answer.Body.String(), "you may not change it")
			require.Equal(t, customers, f.id(`SELECT COUNT(*) FROM customers WHERE company_id=$1`, f.company))
			offer.Set("unit_price", "")
			closer.tell(deal+"/convert", offer)
			require.Equal(t, customers+1, f.id(`SELECT COUNT(*) FROM customers WHERE company_id=$1`, f.company))
			require.Equal(t, "900.00 DEFAULT Umum", f.text(fmt.Sprintf(from, "quotation_lines", "quotation_id"), latest("quotations")))

			// Only one list is for everybody.
			p.tell(own+"/edit", url.Values{"name": {"umum"}}, "The name is in use")
			p.tell(own+"/edit", url.Values{"name": {"Khusus"}, "is_default": {"1"}}, "was saved")
			require.Equal(t, "Khusus", f.text(`SELECT STRING_AGG(name,',') FROM price_lists WHERE company_id=$1 AND is_default`, f.company))

			// Lists take their right, and another company has nothing of them.
			require.Equal(t, http.StatusForbidden, clerk.do(http.MethodGet, "/sales/price-lists", nil, nil).Code)
			require.Equal(t, http.StatusForbidden, clerk.do(http.MethodPost, general+"/edit", url.Values{"name": {"x"}}, nil).Code)
			elsewhere, theirs, _ := f.httpSuite.company("B")
			_, away := f.everything("away", elsewhere)
			for _, path := range []string{general, first, group} {
				require.Equal(t, http.StatusNotFound, away.do(http.MethodGet, path, nil, nil).Code, path)
			}
			for path, v := range map[string]url.Values{general + "/edit": {"name": {"x"}}, first + "/end": {"valid_to": {f.today}}, group + "/customers": {"customer_id": {fmt.Sprint(theirs)}}} {
				require.Equal(t, http.StatusNotFound, away.do(http.MethodPost, path, v, nil).Code, path)
			}
			require.Contains(t, []int{http.StatusBadRequest, http.StatusNotFound}, p.manager.do(http.MethodPost, own+"/customers", url.Values{"customer_id": {fmt.Sprint(theirs)}}, nil).Code)
			require.Zero(t, f.id(`SELECT COUNT(*) FROM customers WHERE id=$1 AND price_list_id IS NOT NULL`, theirs))
			hidden := away.do(http.MethodGet, "/sales/prices?"+url.Values{"customer_id": {fmt.Sprint(f.customer)}, "currency": {"IDR"}, "day": {f.today}, "product": {f.skuBolt}, "quantity": {"5"}}.Encode(), nil, nil)
			require.JSONEq(t, `[{"known":false,"price":"","source":"","list":""}]`, hidden.Body.String())

			require.Regexp(t, regexp.MustCompile(`customer.group:2 .*customer.price_list:2 .*price_list.changed:2 .*price_list.price_set:\d+ .*price_list.released:`), f.text(`SELECT STRING_AGG(action||':'||n,' ' ORDER BY action) FROM (SELECT action,COUNT(*) n FROM audit_logs WHERE company_id=$1 AND (action LIKE 'price_list.%' OR action LIKE 'customer.%') GROUP BY 1) x`, f.company))
		})
	}
}

// TestAPriceIsNotHadFromAnotherDayOrDocument: somebody who may not type prices gets the one of the day that the document
// has in the end, whatever it had before, and what they send is stored as it is summed up.
func TestAPriceIsNotHadFromAnotherDayOrDocument(t *testing.T) {
	f := newSalesSuite(t, "full")
	p := newPricing(f.httpSuite, f.company)
	f.user("clerk", f.company, "sales.order.view", "sales.order.create", "sales.order.edit", "sales.quotation.view", "sales.quotation.create", "sales.quotation.edit", "sales.quotation.convert")
	clerk := f.signIn("clerk")
	day := func(days int) string { return shared.BusinessToday().AddDate(0, 0, days).Format(time.DateOnly) }
	list, _ := p.list("Umum", "IDR", shared.BusinessToday().AddDate(0, 0, -30), f.skuBolt+" 0 500")
	p.next(list, shared.BusinessToday(), f.skuBolt+" 0 1000")
	p.next(list, shared.BusinessToday().AddDate(0, 0, 20), f.skuBolt+" 0 400")
	p.tell(list+"/edit", url.Values{"name": {"Umum"}, "is_default": {"1"}}, "was saved")

	type document struct{ path, table, lines, parent, date string }
	order := document{"/sales/orders", "sales_orders", "sales_order_lines", "sales_order_id", "order_date"}
	quotation := document{"/sales/quotations", "quotations", "quotation_lines", "quotation_id", "quote_date"}
	form := func(changes ...string) url.Values {
		v := url.Values{"lines": {"1"}, "customer_id": {fmt.Sprint(f.customer)}, "currency": {"IDR"}, "order_date": {f.today}, "quote_date": {f.today}, "valid_until": {day(60)}, "product": {f.skuBolt},
			"fulfillment_warehouse_id": {fmt.Sprint(f.warehouse)}, "quantity": {"1"}, "unit_price": {""}, "discount_percent": {""}, "tax_percent": {"0"}, "price_reason": {""}, "line_note": {""}}
		for i := 0; i < len(changes); i += 2 {
			v.Set(changes[i], changes[i+1])
		}
		return v
	}
	latest := func(d document) int64 {
		return f.id(`SELECT COALESCE(MAX(id),0) FROM `+d.table+` WHERE company_id=$1`, f.company)
	}
	price := func(d document, id int64) string {
		return f.text(`SELECT l.unit_price||' '||l.price_source||' '||d.total_amount FROM `+d.lines+` l JOIN `+d.table+` d ON d.id=l.`+d.parent+` WHERE d.id=$1`, id)
	}
	make := func(c *sweepClient, d document, v url.Values) (int64, string) {
		t.Helper()
		before := latest(d)
		_, page := c.tell(d.path, v)
		require.Greater(t, latest(d), before, messages(page))
		return latest(d), price(d, latest(d))
	}
	// edit opens the form of a draft and changes some of it.
	edit := func(c *sweepClient, d document, id int64, changes ...string) string {
		t.Helper()
		at := fmt.Sprintf("%s/%d/edit", d.path, id)
		v, found := formTo(t, page(c, at), at)
		require.True(t, found)
		for i := 0; i < len(changes); i += 2 {
			v.Set(changes[i], changes[i+1])
		}
		code, said := c.tell(at, v)
		require.Equal(t, http.StatusSeeOther, code, messages(said))
		return price(d, id)
	}

	for _, d := range []document{order, quotation} {
		for from, want := range map[int]string{-1: "500.00 DEFAULT 500.00", 20: "400.00 DEFAULT 400.00", -31: "1250.50 PRODUCT 1250.50"} {
			id, was := make(clerk, d, form(d.date, day(from)))
			require.Equal(t, want, was, d.table)
			require.Equal(t, want, edit(clerk, d, id, "notes", "x"), "%s: the same day", d.table)
			require.Equal(t, "1000.00 DEFAULT 1000.00", edit(clerk, d, id, d.date, f.today), "%s from day %d", d.table, from)
			// A program that sends nothing but the day.
			id, _ = make(clerk, d, form(d.date, day(from)))
			clerk.tell(fmt.Sprintf("%s/%d/edit", d.path, id), url.Values{d.date: {f.today}})
			require.Equal(t, "1000.00 DEFAULT 1000.00", price(d, id), "%s from day %d by a program", d.table, from)
		}
		// What somebody with the right has typed stays.
		id, _ := make(f.c, d, form("unit_price", "650", "price_reason", "promised"))
		require.Equal(t, "650.00 TYPED 650.00", edit(clerk, d, id, d.date, day(20)))
		clerk.tell(fmt.Sprintf("%s/%d/edit", d.path, id), url.Values{d.date: {day(1)}})
		require.Equal(t, "650.00 TYPED 650.00", price(d, id))
	}

	// So does what was quoted, on whatever day the order is; another quantity was not quoted.
	approved := func(c *sweepClient, v url.Values) int64 {
		id, _ := make(c, quotation, v)
		f.c.tell(fmt.Sprintf("/sales/quotations/%d/submit", id), nil)
		f.c.tell(fmt.Sprintf("/sales/quotations/%d/approve", id), nil)
		return id
	}
	quoted := approved(clerk, form("quote_date", day(-1)))
	clerk.tell(fmt.Sprintf("/sales/quotations/%d/convert", quoted), url.Values{"fulfillment_warehouse_id": {fmt.Sprint(f.warehouse)}, "order_date": {f.today}})
	require.Equal(t, "500.00 DEFAULT 500.00", price(order, latest(order)))
	require.Equal(t, "500.00 DEFAULT 500.00", edit(clerk, order, latest(order), "order_date", day(1)))
	require.Equal(t, "2000.00", strings.Fields(edit(clerk, order, latest(order), "quantity", "2"))[2])

	// The numbers of a quotation in dollars are no prices in rupiah.
	dollars := approved(f.c, form("currency", "USD", "unit_price", "2"))
	refused := func(v url.Values, why string) {
		t.Helper()
		before := latest(order)
		w := clerk.do(http.MethodPost, "/sales/orders", v, nil)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), why)
		require.Equal(t, before, latest(order))
	}
	refused(form("quotation_id", fmt.Sprint(dollars), "unit_price", "2"), "The quotation is in another currency")
	require.Equal(t, "APPROVED", f.text(`SELECT status::text FROM quotations WHERE id=$1`, dollars))

	// What is almost the price is the price, and what is almost no discount is none.
	_, was := make(clerk, order, form("quantity", "99", "unit_price", "999.9951", "discount_percent", "0.004"))
	require.Equal(t, "1000.00 DEFAULT 99000.00", was)
	refused(form("quantity", "1.00001"), "the quantity has at most four decimals")
	refused(form("unit", "CARTON", "unit_of", f.skuBolt), "this product is sold by B")
	unit := f.text(`SELECT u.code FROM products p JOIN units u ON u.id=p.unit_id WHERE p.id=$1`, f.bolt)
	program := form("product_id", fmt.Sprint(f.bolt), "uom", "GROSS", "unit_price", "1000", "discount_percent", "0")
	program.Del("lines")
	refused(program, "this product is sold by "+unit+", not GROSS")
	program.Set("uom", unit)
	_, was = make(clerk, order, program)
	require.Equal(t, "1000.00 DEFAULT 1000.00", was)
	// A draft keeps the unit that it was written with.
	other := f.id(`INSERT INTO units(code,name) VALUES($1,'Other') RETURNING id`, "N"+f.suffix[8:])
	f.exec(`UPDATE products SET unit_id=$2 WHERE id=$1`, f.bolt, other)
	require.Equal(t, "2000.00", strings.Fields(edit(clerk, order, latest(order), "quantity", "2"))[2])
	require.Equal(t, unit, f.text(`SELECT uom FROM sales_order_lines WHERE sales_order_id=$1`, latest(order)))
}

// TestPricesComeFromAFile: a draft is filled at once or not at all, and shows its prices in pages.
func TestPricesComeFromAFile(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("A")
		elsewhere, _, _ := f.company("B")
		p := newPricing(f, company)
		_, away := f.everything("away", elsewhere)
		f.product(company, "P")
		f.exec(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) SELECT 'F-'||LPAD(n::text,4,'0'),'Part '||n,p.category_id,p.unit_id,1,p.company_id FROM products p,GENERATE_SERIES(1,1500) n WHERE p.company_id=$1 AND p.sku LIKE 'P%'`, company)
		theirs := f.product(elsewhere, "Theirs")
		p.tell("/sales/price-lists", url.Values{"name": {"File"}, "currency": {"IDR"}, "valid_from": {shared.BusinessToday().Format(time.DateOnly)}}, "The list was made")
		list := fmt.Sprintf("/sales/price-lists/%d", f.id(`SELECT MAX(id) FROM price_lists WHERE company_id=$1`, company))
		draft := p.newest(list)
		stored := func() string {
			return f.text(`SELECT COUNT(*)||' '||COALESCE(SUM(price),0) FROM price_list_lines WHERE company_id=$1`, company)
		}
		for _, format := range []string{"xlsx", "csv"} {
			require.Equal(t, http.StatusOK, p.manager.do(http.MethodGet, "/sales/price-lists/template?format="+format, nil, nil).Code)
		}

		// One wrong row, and nothing is taken.
		w := p.manager.send(t, draft+"/file", "prices.csv", "Product code,From quantity,Price\nF-0001,,10\n"+f.text(`SELECT sku FROM products WHERE id=$1`, theirs)+",,10\nF-0002,,0\nF-0001,0,11\nF-0003,1.23456,5\n", nil)
		require.Equal(t, http.StatusUnprocessableEntity, w.Code)
		for _, says := range []string{"Row 3: There is no product", "Row 4: Enter a price above zero", "Row 5: This product and quantity are in the file already", "Row 6:", "4 rows are wrong"} {
			require.Contains(t, w.Body.String(), says)
		}
		require.Equal(t, "0 0", stored())
		require.Equal(t, http.StatusUnprocessableEntity, p.manager.send(t, draft+"/file", "prices.csv", "Something,Else\n1,2\n", nil).Code)

		var file strings.Builder
		file.WriteString("Kode produk;Mulai jumlah;Harga\n")
		for i := 1; i <= 1500; i++ {
			fmt.Fprintf(&file, "F-%04d;;10\n", i)
		}
		p.manager.quiet()
		require.Equal(t, http.StatusSeeOther, p.manager.send(t, draft+"/file", "prices.csv", file.String(), nil).Code)
		require.Contains(t, messages(page(p.manager, draft)), "1500 prices were filled in")
		require.Equal(t, "1500 15000.00", stored())
		// Others are added or replaced, or are all that is left.
		p.manager.send(t, draft+"/file", "prices.csv", "SKU,From quantity,Price\nF-0001,0,20\nF-0001,10,15.50\n", nil)
		require.Equal(t, "1501 15025.50", stored())

		first, last := page(p.manager, draft), page(p.manager, draft+"?page=16")
		require.Contains(t, first, "F-0001 ·")
		require.NotContains(t, first, "F-0100 ·")
		require.Contains(t, first, "Page 1 of 16")
		require.NotContains(t, first, `list="product-choices"`, "nor all the products to choose from")
		require.Less(t, len(first), 150_000)
		require.Contains(t, last, "F-1500 ·")
		require.Contains(t, page(p.manager, draft+"?q=part+77"), "F-0777 ·")
		require.NotContains(t, page(p.manager, draft+"?q=f-0777"), "F-0001 ·")

		p.manager.send(t, draft+"/file", "prices.csv", "SKU,Price\nF-0002,7\n", map[string]string{"instead": "1"})
		require.Equal(t, "1 7.00", stored())
		require.EqualValues(t, 3, f.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND action='price_list.filled_from_file'`, company))
		require.Equal(t, http.StatusNotFound, away.send(t, draft+"/file", "prices.csv", "SKU,Price\nF-0002,7\n", nil).Code)
		f.user("clerk", company, "sales.order.view", "sales.order.create")
		require.Equal(t, http.StatusForbidden, f.signIn("clerk").send(t, draft+"/file", "prices.csv", "SKU,Price\nF-0002,7\n", nil).Code)
		p.tell(draft+"/release", nil, "The prices are released")
		p.manager.quiet()
		p.manager.send(t, draft+"/file", "prices.csv", "SKU,Price\nF-0002,8\n", nil)
		require.Contains(t, messages(page(p.manager, draft)), "does not change any more")
		require.Equal(t, "1 7.00", stored())
	})
}

// TestTheTillSellsAtTheGeneralList: the catalog has the steps of the list, the ticket the price that was reached.
func TestTheTillSellsAtTheGeneralList(t *testing.T) {
	f := newTillSuite(t)
	p := newPricing(f.httpSuite, f.company)
	sku := f.text(`SELECT sku FROM products WHERE id=$1`, f.a)
	list, _ := p.list("Toko", "IDR", shared.BusinessToday(), sku+" 0 90", sku+" 2.5 80")
	session := f.open(f.cashier, f.terminal, "0")
	price := func(ticket int64) string {
		return f.text(`SELECT unit_price||' '||COALESCE(price_source,'') FROM pos_ticket_lines WHERE ticket_id=$1`, ticket)
	}
	require.Equal(t, "100.00 PRODUCT", price(f.sell(f.cashier, session, f.line(f.a, 3))), "nobody has the list")
	p.tell(list+"/edit", url.Values{"name": {"Toko"}, "is_default": {"1"}}, "was saved")

	catalog := page(f.cashier, "/pos/catalog")
	require.Contains(t, catalog, `"price_cents":9000`)
	require.Contains(t, catalog, `"prices":[{"from":1,"cents":9000,"list":"Toko"},{"from":3,"cents":8000,"list":"Toko"}]`)
	require.Equal(t, "90.00 DEFAULT", price(f.sell(f.cashier, session, f.line(f.a, 2))))
	ticket := f.sell(f.cashier, session, fmt.Sprintf(`{"product_id":%d,"quantity":3,"unit_price_cents":8000}`, f.a))
	require.Equal(t, "80.00 DEFAULT", price(ticket))
	require.Contains(t, page(f.manager, fmt.Sprintf("/pos/history/tickets/%d", ticket)), "Toko")
	f.refused(f.cashier, http.StatusConflict, "", "/tickets", fmt.Sprintf(`{"session_id":%d,"lines":[{"product_id":%d,"quantity":3,"unit_price_cents":9000}]}`, session, f.a))
	require.Equal(t, "5.00 PRODUCT", price(f.sell(f.cashier, session, f.line(f.b, 1))))
}
