package tax

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

func completeInvoice() CoretaxInvoice {
	return CoretaxInvoice{Number: "INV-1", Customer: "PT <Beli> & Co", Day: time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC), Base: 300000, VAT: 33000, Code: "04", BuyerKind: "TIN", BuyerNumber: "0123456789012345", BuyerNITKU: "0123456789012345000000", Country: "IDN",
		Address: "Jl. Satu\n 2", Factor: "1", Rate: "11", SellerNPWP: "9876543210987654", SellerNITKU: "9876543210987654000000",
		Lines: []CoretaxLine{{Name: "Baut", UnitCode: "UM.0021", Code: "000000", Quantity: "3", Price: "100000", Subtotal: "300000", TaxPct: "11"}}}
}

// TestAnInvoiceAsCoretaxReadsIt: 11% of the price is 12% of 11/12 of it.
func TestAnInvoiceAsCoretaxReadsIt(t *testing.T) {
	i := completeInvoice()
	out := i.written(fx.MustDecimal("12"))
	require.Empty(t, i.Problems)
	require.Equal(t, cxGood{Opt: "A", Code: "000000", Name: "Baut", Unit: "UM.0021", Price: "100000.00", Qty: "3", TotalDiscount: "0.00", TaxBase: "300000.00", OtherTaxBase: "275000.00", VATRate: "12", VAT: "33000.00", STLGRate: "0", STLG: "0.00"}, out.Goods[0])
	require.Equal(t, "Jl. Satu 2", out.BuyerAdress)
	content, err := renderCoretaxInvoices(i.SellerNPWP, []cxInvoice{out})
	require.NoError(t, err)
	require.Contains(t, string(content), `<TaxInvoiceBulk xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:noNamespaceSchemaLocation="TaxInvoice.xsd">`)
	require.Contains(t, string(content), "<BuyerName>PT &lt;Beli&gt; &amp; Co</BuyerName>")
	require.Contains(t, string(content), "<TIN>9876543210987654</TIN>")

	// In a foreign currency, with a discount and a price that does not come out even.
	i = completeInvoice()
	i.Factor, i.Base, i.VAT = "16000.5", 4747348, 522208
	i.Lines = []CoretaxLine{{Name: "Mur", UnitCode: "UM.0021", Code: "000000", Service: true, Quantity: "7", Price: "47.0975", Subtotal: "296.7", TaxPct: "11"}}
	out = i.written(fx.MustDecimal("12"))
	require.Empty(t, i.Problems)
	require.Equal(t, "B", out.Goods[0].Opt)
	price, discount, base := fx.MustDecimal(out.Goods[0].Price), fx.MustDecimal(out.Goods[0].TotalDiscount), fx.MustDecimal(out.Goods[0].TaxBase)
	require.Zero(t, price.Mul(fx.MustDecimal("7")).Sub(discount).Cmp(base), "price times quantity less discount is the base")

	// Without lines all of it is one thing.
	i = completeInvoice()
	i.Lines, i.Description = nil, "Sewa gudang Januari"
	out = i.written(fx.MustDecimal("12"))
	require.Empty(t, i.Problems)
	require.Equal(t, "Sewa gudang Januari", out.Goods[0].Name)
	require.Equal(t, "33000.00", out.Goods[0].VAT)

	i = completeInvoice()
	i.BuyerKind, i.BuyerNumber = "Passport", "X1"
	out = i.written(fx.MustDecimal("12"))
	require.Equal(t, []string{"0000000000000000", "Passport", "X1"}, []string{out.BuyerTin, out.BuyerDocument, out.BuyerDocumentNumber})
}

func TestWhatKeepsAnInvoiceFromCoretax(t *testing.T) {
	for want, change := range map[string]func(*CoretaxInvoice){
		"data of the buyer":              func(i *CoretaxInvoice) { i.BuyerKind = "" },
		"no address":                     func(i *CoretaxInvoice) { i.Address = " " },
		"company has to have 16":         func(i *CoretaxInvoice) { i.SellerNPWP = "123456789012345" },
		"entered in Coretax itself":      func(i *CoretaxInvoice) { i.Code = "07" },
		"has no code yet":                func(i *CoretaxInvoice) { i.Lines[0].UnitCode = "" },
		"describe what it is for":        func(i *CoretaxInvoice) { i.Lines = nil },
		"without VAT":                    func(i *CoretaxInvoice) { i.Lines[0].TaxPct = "0" },
		"go with transaction code 01":    func(i *CoretaxInvoice) { i.Code = "01" },
		"go with transaction code 04":    func(i *CoretaxInvoice) { i.Lines[0].TaxPct = "12" },
		"do not add up to its tax recor": func(i *CoretaxInvoice) { i.VAT = 33005 },
		"value in rupiah is not known":   func(i *CoretaxInvoice) { i.Factor = "0" },
	} {
		i := completeInvoice()
		change(&i)
		i.written(fx.MustDecimal("12"))
		require.Contains(t, strings.Join(i.Problems, "\n"), want)
	}
}

func TestTheOfficialFileHasTheSameElements(t *testing.T) {
	i := completeInvoice()
	sample, err := renderCoretaxInvoices("1", []cxInvoice{i.written(fx.MustDecimal("12")), {}})
	require.NoError(t, err)
	require.NoError(t, sameTemplate(sample))
	for want, file := range map[string]string{
		"not XML":            "PK\x03\x04",
		"know yet: BuyerFax": strings.Replace(string(sample), "<BuyerEmail>", "<BuyerFax>1</BuyerFax><BuyerEmail>", 1),
		"lacks elements that the program writes: RefDesc": strings.ReplaceAll(strings.ReplaceAll(string(sample), "<RefDesc>INV-1</RefDesc>", ""), "<RefDesc></RefDesc>", ""),
		"in another order": strings.Replace(string(sample), "<TaxInvoiceOpt>Normal</TaxInvoiceOpt>\n      <TrxCode>04</TrxCode>", "<TrxCode>04</TrxCode><TaxInvoiceOpt>Normal</TaxInvoiceOpt>", 1),
	} {
		require.ErrorContains(t, sameTemplate([]byte(file)), want)
	}

	// A schema that describes it, with a type of its own for the invoice.
	paths, err := elementsOf([]byte(`<xs:schema xmlns:xs="http://www.w3.org/2001/XMLSchema">
		<xs:element name="A"><xs:complexType><xs:sequence><xs:element name="B" type="T"/></xs:sequence></xs:complexType></xs:element>
		<xs:complexType name="T"><xs:sequence><xs:element name="C" type="xs:string"/><xs:element name="D" type="T"/></xs:sequence></xs:complexType></xs:schema>`))
	require.NoError(t, err)
	require.Equal(t, []string{"A", "A/B", "A/B/C", "A/B/D"}, paths[:4], "also if a type contains itself")
}

// TestAnInvoiceInAnotherCurrency: its tax was rounded in cents of that currency, which is up to a hundred rupiah.
func TestAnInvoiceInAnotherCurrency(t *testing.T) {
	const factor = 16300
	for cents := int64(1); cents <= 300000; cents += 37 {
		vat := (cents*11 + 50) / 100
		i := completeInvoice()
		i.Factor, i.Rate, i.Base, i.VAT = "16300", "11", Money(cents*factor/100), Money(vat*factor/100)
		amount := fmt.Sprintf("%d.%02d", cents/100, cents%100)
		i.Lines = []CoretaxLine{{Name: "Baut", UnitCode: "UM.0021", Code: "000000", Quantity: "1", Price: amount, Subtotal: amount, TaxPct: "11"}}
		out := i.written(fx.MustDecimal("12"))
		require.Empty(t, i.Problems, amount)
		require.Equal(t, "0.00", out.Goods[0].TotalDiscount)
		if vat > 0 {
			i.Lines, i.Description = nil, "Jasa"
			i.written(fx.MustDecimal("12"))
			require.Empty(t, i.Problems, "without lines, %s", amount)
		}
	}
	// Sixty lines, and one of them with a tax that is wrong.
	many := completeInvoice()
	many.Factor, many.Tax, many.Lines = "16300", "6.90", nil
	for range 60 {
		many.Lines = append(many.Lines, CoretaxLine{Name: "Baut", UnitCode: "UM.0021", Code: "000000", Quantity: "1", Price: "1.00", Subtotal: "1.00", TaxPct: "11"})
	}
	many.Base, many.VAT = 60*16300, Money(690*163)
	many.written(fx.MustDecimal("12"))
	require.Contains(t, strings.Join(many.Problems, "\n"), "The tax of its lines is not that of the invoice")
	many.Tax, many.VAT = "6.60", Money(660*163)
	many.written(fx.MustDecimal("12"))
	require.Empty(t, many.Problems)
	// Rounded up in its currency: no discount below zero.
	i := completeInvoice()
	i.Factor, i.Base, i.VAT = "16300", 1630000, 179300
	i.Lines = []CoretaxLine{{Name: "Baut", UnitCode: "UM.0021", Code: "000000", Quantity: "3", Price: "33.3332", Subtotal: "100.00", TaxPct: "11"}}
	out := i.written(fx.MustDecimal("12"))
	require.Empty(t, i.Problems)
	require.Equal(t, []string{"543333.34", "0.02", "1630000.00"}, []string{out.Goods[0].Price, out.Goods[0].TotalDiscount, out.Goods[0].TaxBase})
}

func TestALineThatIsFree(t *testing.T) {
	i := completeInvoice()
	i.Lines = append(i.Lines, CoretaxLine{Name: "Bonus", UnitCode: "UM.0021", Code: "000000", Quantity: "1", Price: "5000", Subtotal: "0", TaxPct: "11"}, CoretaxLine{Name: "Contoh", UnitCode: "UM.0021", Code: "000000", Quantity: "1", Price: "0", Subtotal: "0", TaxPct: "0"})
	out := i.written(fx.MustDecimal("12"))
	require.Empty(t, i.Problems)
	require.Equal(t, []string{"5000.00", "5000.00", "0.00", "0.00"}, []string{out.Goods[1].Price, out.Goods[1].TotalDiscount, out.Goods[1].TaxBase, out.Goods[1].VAT})
}

// TestTheRateOfASmallAmount is not guessed from what rounding has left of it.
func TestTheRateOfASmallAmount(t *testing.T) {
	for base := int64(20); base < 12000; base += 7 {
		for code, rate := range map[string]int64{"04": 11, "01": 12} {
			i := completeInvoice()
			i.Code, i.Rate, i.Base, i.VAT, i.Lines, i.Description = code, "11", Money(base), Money((base*rate+50)/100), nil, "Jasa"
			out := i.written(fx.MustDecimal("12"))
			require.Empty(t, i.Problems, "%d at %s", base, code)
			want := fx.MustDecimal(fmt.Sprint(base * rate)).Div(fx.MustDecimal("12")).Round(2)
			require.Equal(t, amount2(want), out.Goods[0].OtherTaxBase, "%d at %s", base, code)
		}
	}
}

func TestTheBuyerOfTheRecord(t *testing.T) {
	i := completeInvoice()
	i.TaxID = "12.345.678.9-012.345"
	i.written(fx.MustDecimal("12"))
	require.Empty(t, i.Notes, "15 digits are the same number without the zero in front")
	i.TaxID = "99.345.678.9-012.345"
	i.written(fx.MustDecimal("12"))
	require.Empty(t, i.Problems)
	require.Len(t, i.Notes, 1)
}

// TestAFileMeantToKeepTheServerBusy is refused at once.
func TestAFileMeantToKeepTheServerBusy(t *testing.T) {
	began := time.Now()
	paths, err := elementsOf([]byte(`<schema><element name="r" type="T"/><complexType name="T"><element name="a" type="T"/><element name="b" type="T"/></complexType></schema>`))
	require.NoError(t, err)
	require.Equal(t, []string{"r", "r/a", "r/b"}, paths)
	var types, many strings.Builder
	for i := range 40 { // each type has the next one twice
		fmt.Fprintf(&types, `<complexType name="T%d"><element name="a" type="T%d"/><element name="b" type="T%d"/></complexType>`, i, i+1, i+1)
	}
	_, err = elementsOf([]byte(`<schema><element name="r" type="T0"/>` + types.String() + `</schema>`))
	require.ErrorContains(t, err, "too many")
	for i := range 150000 {
		fmt.Fprintf(&many, "<e%d/>", i)
	}
	_, err = elementsOf([]byte("<r>" + many.String() + "</r>"))
	require.ErrorContains(t, err, "too many")
	require.Less(t, time.Since(began), 5*time.Second)
}
