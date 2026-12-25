package tax

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

func completeInvoice() CoretaxInvoice {
	return CoretaxInvoice{Number: "INV-1", Customer: "PT <Beli> & Co", Day: time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC), Base: 300000, VAT: 33000, Code: "04", BuyerKind: "TIN", BuyerNumber: "0123456789012345", BuyerNITKU: "0123456789012345000000", Country: "IDN",
		Address: "Jl. Satu\n 2", Factor: "1", SellerNPWP: "9876543210987654", SellerNITKU: "9876543210987654000000",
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
