package tax

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// The file that Coretax imports for output tax invoices. Its elements are those of the template that the tax office
// publishes; a file is only written once somebody has uploaded that template and it has the same elements.

type cxFile struct {
	XMLName xml.Name    `xml:"TaxInvoiceBulk"`
	XSI     string      `xml:"xmlns:xsi,attr"`
	Schema  string      `xml:"xsi:noNamespaceSchemaLocation,attr"`
	TIN     string      `xml:"TIN"`
	List    []cxInvoice `xml:"ListOfTaxInvoice>TaxInvoice"`
}

type cxInvoice struct {
	TaxInvoiceDate, TaxInvoiceOpt, TrxCode, AddInfo, CustomDoc, CustomDocMonthYear, RefDesc, FacilityStamp string
	SellerIDTKU, BuyerTin, BuyerDocument, BuyerCountry, BuyerDocumentNumber, BuyerName                     string
	BuyerAdress                                                                                            string // spelled so in the template
	BuyerEmail, BuyerIDTKU                                                                                 string
	Goods                                                                                                  []cxGood `xml:"ListOfGoodService>GoodService"`
}

type cxGood struct {
	Opt, Code, Name, Unit, Price, Qty, TotalDiscount, TaxBase, OtherTaxBase, VATRate, VAT, STLGRate, STLG string
}

// Kinds of identity of a buyer, as Coretax calls them.
var BuyerKinds = []string{"TIN", "National ID", "Passport", "Other ID"}

// TransactionCodes are the codes of invoices that can be written here. Those of facilities, 07 and 08, need documents
// that we do not have: enter such invoices in Coretax, and their numbers here.
var TransactionCodes = []string{"01", "02", "03", "04", "05", "06", "09", "10"}

// CoretaxInvoice is an output invoice that has no number yet, with everything the file needs, and what is missing.
type CoretaxInvoice struct {
	DocumentID, InvoiceID, CustomerID           int64
	Number, Customer                            string
	Day                                         time.Time
	Base, VAT                                   Money
	Code                                        string // of the transaction
	Usual                                       bool   // the code is that of the company
	Description                                 string // of an invoice without lines
	Service                                     bool
	BuyerKind, BuyerNumber, BuyerNITKU, Country string
	TaxID, Address, Email                       string
	Factor                                      string // what a unit of its currency is worth in rupiah
	Tax                                         string // in its currency, if that is not the rupiah
	Rate                                        string // of the tax code that its record has
	SellerNPWP, SellerNITKU                     string
	FileID                                      int64
	Advances                                    Money // VAT of advances that it has used, which had tax invoices of their own
	Lines                                       []CoretaxLine
	Problems                                    []string
	Notes                                       []string // what somebody should look at, and may be right
}

// CoretaxLine is a line of it.
type CoretaxLine struct {
	InvoiceID, ProductID, UnitID      int64
	Name, Unit, UnitCode, Code        string
	Service                           bool
	Quantity, Price, Subtotal, TaxPct string
}

func problem(indonesian, english string) string { return indonesian + " / " + english }

// amount2 writes an amount with two decimals.
func amount2(d fx.Decimal) string {
	text := d.Round(2).String()
	whole, cents, _ := strings.Cut(text, ".")
	return whole + "." + (cents + "00")[:2]
}

// plain writes a number without zeros at its end.
func plain(d fx.Decimal) string {
	text := d.String()
	if strings.Contains(text, ".") {
		text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
	}
	return text
}

// written works out what the file says about an invoice, and what keeps it from being written. rate is the VAT rate
// that the template names: a line at 11% has a base of 11/12 at a rate of 12%.
func (i *CoretaxInvoice) written(rate fx.Decimal) cxInvoice {
	i.Problems, i.Notes = nil, nil
	misses := func(indonesian, english string) { i.Problems = append(i.Problems, problem(indonesian, english)) }
	out := cxInvoice{TaxInvoiceDate: i.Day.Format(time.DateOnly), TaxInvoiceOpt: "Normal", TrxCode: i.Code, RefDesc: i.Number, SellerIDTKU: i.SellerNITKU,
		BuyerDocument: i.BuyerKind, BuyerCountry: i.Country, BuyerName: strings.TrimSpace(i.Customer), BuyerAdress: strings.Join(strings.Fields(i.Address), " "), BuyerEmail: strings.TrimSpace(i.Email), BuyerIDTKU: i.BuyerNITKU}
	if len(i.SellerNPWP) != 16 {
		misses("NPWP perusahaan harus 16 angka", "The tax number of the company has to have 16 digits")
	}
	if i.Advances != 0 {
		misses(fmt.Sprintf("Memakai uang muka dengan PPN %d; buat faktur pajak pelunasannya langsung di Coretax", i.Advances), fmt.Sprintf("It uses advances with VAT of %d; enter its tax invoice for the rest in Coretax itself", i.Advances))
	}
	if !slices.Contains(TransactionCodes, i.Code) {
		misses("Kode transaksi "+i.Code+" dibuat langsung di Coretax", "Transaction code "+i.Code+" is entered in Coretax itself")
	}
	switch i.BuyerKind {
	case "":
		misses("Lengkapi data pembeli", "Complete the data of the buyer")
	case "TIN":
		out.BuyerTin = i.BuyerNumber
		if recorded := digits(i.TaxID, 15, 16); recorded != "" && strings.TrimLeft(recorded, "0") != strings.TrimLeft(i.BuyerNumber, "0") {
			i.Notes = append(i.Notes, problem("Catatan pajaknya memakai NPWP "+recorded, "Its tax record has the tax number "+recorded))
		}
	default:
		out.BuyerTin, out.BuyerDocumentNumber = strings.Repeat("0", 16), i.BuyerNumber
	}
	if out.BuyerAdress == "" {
		misses("Alamat pelanggan belum ada", "The customer has no address")
	}
	factor, err := fx.ParseDecimal(i.Factor)
	if err != nil || factor.Cmp(fx.Decimal{}) <= 0 {
		misses("Nilai rupiahnya tidak diketahui", "Its value in rupiah is not known")
		return out
	}
	hundred, cent, half := fx.MustDecimal("100"), fx.MustDecimal("0.01"), fx.MustDecimal("0.005")
	// Our record is in whole rupiah, and its tax was rounded in the currency of the invoice, line by line.
	far := func(sum fx.Decimal, record Money, slack fx.Decimal) bool {
		difference := sum.Sub(fx.MustDecimal(fmt.Sprint(int64(record))))
		if difference.Cmp(fx.Decimal{}) < 0 {
			difference = fx.Decimal{}.Sub(difference)
		}
		return difference.Cmp(fx.MustDecimal("1").Add(slack)) > 0
	}
	slack := cent
	if factor.Cmp(fx.MustDecimal("1")) != 0 {
		slack = cent.Add(half.Mul(factor))
	}
	lines := i.Lines
	if len(lines) == 0 {
		if strings.TrimSpace(i.Description) == "" {
			misses("Faktur tanpa baris: tulis uraiannya", "An invoice without lines: describe what it is for")
		}
		// All of it is one thing, at the rate of its tax record or that of the template.
		whole, share := fx.MustDecimal(fmt.Sprint(int64(i.Base))), fx.Decimal{}
		rates := []fx.Decimal{rate}
		if recorded, err := fx.ParseDecimal(i.Rate); err == nil {
			rates = append(rates, recorded)
		}
		if i.Code != "01" {
			slices.Reverse(rates)
		}
		for _, try := range rates {
			if share.IsZero() && !far(whole.Mul(try).Div(hundred), i.VAT, slack) {
				share = try
			}
		}
		if share.IsZero() && i.Base > 0 { // another one, such as 1.1%
			share = fx.MustDecimal(fmt.Sprint(int64(i.VAT))).Mul(hundred).Div(whole).Round(2)
		}
		if share.IsZero() {
			misses("Tarif PPN-nya tidak dapat diketahui; buat faktur ini di Coretax", "Its VAT rate cannot be told; enter this invoice in Coretax itself")
			return out
		}
		factor = fx.MustDecimal("1")
		lines = []CoretaxLine{{Name: strings.TrimSpace(i.Description), UnitCode: "UM.0033", Code: "000000", Service: i.Service, Quantity: "1", Price: fmt.Sprint(int64(i.Base)), Subtotal: fmt.Sprint(int64(i.Base)), TaxPct: share.String()}}
	}
	base, vat, theirs := fx.Decimal{}, fx.Decimal{}, fx.Decimal{} // theirs: the tax in the currency of the invoice
	for _, line := range lines {
		quantity, err1 := fx.ParseDecimal(line.Quantity)
		price, err2 := fx.ParseDecimal(line.Price)
		net, err3 := fx.ParseDecimal(line.Subtotal)
		taxed, err4 := fx.ParseDecimal(line.TaxPct)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || quantity.Cmp(fx.Decimal{}) <= 0 {
			misses("Jumlah atau harga baris tidak dapat dipakai: "+line.Name, "Quantity or price of a line cannot be used: "+line.Name)
			continue
		}
		if line.UnitCode == "" {
			misses("Satuan "+line.Unit+" belum punya kode", "The unit "+line.Unit+" has no code yet")
		}
		free := net.IsZero() // given away, or with a discount of all of it
		if !free && taxed.Cmp(fx.Decimal{}) <= 0 {
			misses("Baris tanpa PPN dibuat langsung di Coretax: "+line.Name, "A line without VAT is entered in Coretax itself: "+line.Name)
		}
		theirs = theirs.Add(net.Mul(taxed).Div(hundred).Round(2))
		price, net = price.Mul(factor).Round(2), net.Mul(factor).Round(2)
		// Price times quantity less discount is the base. A price that was rounded down would need a discount below
		// zero, and so would a line that was rounded up in its currency.
		if price.Mul(quantity).Round(2).Cmp(net) < 0 {
			if price = net.Div(quantity).Round(2); price.Mul(quantity).Round(2).Cmp(net) < 0 {
				price = price.Add(cent)
			}
		}
		discount := price.Mul(quantity).Round(2).Sub(net)
		other := net.Mul(taxed).Div(rate).Round(2)
		tax := other.Mul(rate).Div(hundred).Round(2)
		if equal := other.Cmp(net) == 0; !free && equal != (i.Code == "01") && (i.Code == "01" || i.Code == "04") {
			misses("Tarif baris tidak sesuai dengan kode transaksi "+i.Code+": "+line.Name, "The rate of a line does not go with transaction code "+i.Code+": "+line.Name)
		}
		base, vat = base.Add(net), vat.Add(tax)
		opt := "A"
		if line.Service {
			opt = "B"
		}
		out.Goods = append(out.Goods, cxGood{Opt: opt, Code: line.Code, Name: strings.TrimSpace(line.Name), Unit: line.UnitCode, Price: amount2(price), Qty: plain(quantity), TotalDiscount: amount2(discount), TaxBase: amount2(net), OtherTaxBase: amount2(other), VATRate: plain(rate), VAT: amount2(tax), STLGRate: "0", STLG: "0.00"})
	}
	// Compared where it was worked out, a wrong line cannot hide behind the rounding of the others.
	if recorded, err := fx.ParseDecimal(i.Tax); err == nil && len(i.Lines) > 0 && len(i.Problems) == 0 {
		if difference := theirs.Sub(recorded); difference.Cmp(cent) > 0 || difference.Cmp(fx.Decimal{}.Sub(cent)) < 0 {
			misses("Pajak barisnya tidak sama dengan pajak fakturnya", "The tax of its lines is not that of the invoice")
		}
	}
	count := fx.MustDecimal(fmt.Sprint(len(lines)))
	if len(i.Problems) == 0 && (far(base, i.Base, cent.Mul(count)) || far(vat, i.VAT, slack.Mul(count))) {
		misses("Jumlah barisnya tidak sama dengan catatan pajaknya", "Its lines do not add up to its tax record")
	}
	return out
}

func renderCoretaxInvoices(npwp string, invoices []cxInvoice) ([]byte, error) {
	var out bytes.Buffer
	out.WriteString(xml.Header)
	encoder := xml.NewEncoder(&out)
	encoder.Indent("", "  ")
	if err := encoder.Encode(cxFile{XSI: "http://www.w3.org/2001/XMLSchema-instance", Schema: "TaxInvoice.xsd", TIN: npwp, List: invoices}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// mostElements is far more than a template has.
const mostElements = 500

// elementsOf returns the elements of an XML file as paths, each once and in the order in which they come: those of the
// file itself, or those that it describes if it is a schema. A type that contains itself is described once.
func elementsOf(content []byte) ([]string, error) {
	type node struct {
		name     xml.Name
		attr     map[string]string
		children []*node
	}
	var root *node
	var open []*node
	decoder := xml.NewDecoder(bytes.NewReader(content))
	decoder.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := token.(type) {
		case xml.StartElement:
			n := &node{name: t.Name, attr: map[string]string{}}
			for _, a := range t.Attr {
				n.attr[a.Name.Local] = a.Value
			}
			if len(open) == 0 {
				root = n
			} else {
				open[len(open)-1].children = append(open[len(open)-1].children, n)
			}
			if open = append(open, n); len(open) > 50 {
				return nil, fmt.Errorf("tax: XML is nested too deeply")
			}
		case xml.EndElement:
			open = open[:len(open)-1]
		}
	}
	if root == nil {
		return nil, fmt.Errorf("tax: no XML")
	}
	var paths []string
	seen := map[string]bool{}
	add := func(path string) bool {
		if seen[path] || len(paths) > mostElements {
			return false
		}
		seen[path], paths = true, append(paths, path)
		return true
	}
	finish := func() ([]string, error) {
		if len(paths) > mostElements {
			return nil, fmt.Errorf("tax: XML has too many different elements")
		}
		return paths, nil
	}
	var walk func(n *node, path string)
	walk = func(n *node, path string) {
		path = strings.TrimPrefix(path+"/"+n.name.Local, "/")
		add(path)
		for _, child := range n.children {
			walk(child, path)
		}
	}
	if root.name.Local != "schema" {
		walk(root, "")
		return finish()
	}
	types := map[string]*node{}
	for _, n := range root.children {
		if n.name.Local == "complexType" {
			types[n.attr["name"]] = n
		}
	}
	within := map[*node]bool{}
	var describe func(n *node, path string)
	describe = func(n *node, path string) {
		if n.name.Local == "element" && n.attr["name"] != "" {
			path = strings.TrimPrefix(path+"/"+n.attr["name"], "/")
			if !add(path) {
				return
			}
			_, local, found := strings.Cut(n.attr["type"], ":")
			if !found {
				local = n.attr["type"]
			}
			if named := types[local]; named != nil && !within[named] {
				within[named] = true
				describe(named, path)
				within[named] = false
			}
		}
		for _, child := range n.children {
			describe(child, path)
		}
	}
	for _, n := range root.children {
		if n.name.Local == "element" {
			describe(n, "")
		}
	}
	return finish()
}

// sameTemplate compares an official file with what is written here, and says what is different.
func sameTemplate(official []byte) error {
	theirs, err := elementsOf(official)
	if err != nil {
		return invalid("Berkas ini bukan XML yang dapat dibaca", "This file is not XML that can be read")
	}
	sample, err := renderCoretaxInvoices("0", []cxInvoice{{Goods: []cxGood{{}}}})
	if err != nil {
		return err
	}
	ours, err := elementsOf(sample)
	if err != nil {
		return err
	}
	last := func(paths []string) string {
		names := make([]string, 0, 6)
		for _, path := range paths[:min(len(paths), 6)] {
			names = append(names, path[strings.LastIndex(path, "/")+1:])
		}
		return strings.Join(names, ", ")
	}
	without := func(a, b []string) []string {
		return slices.DeleteFunc(slices.Clone(a), func(path string) bool { return slices.Contains(b, path) })
	}
	if unknown := without(theirs, ours); len(unknown) > 0 {
		return invalid("Berkas resmi ini punya elemen yang belum dikenal program: "+last(unknown), "This official file has elements that the program does not know yet: "+last(unknown))
	}
	if missing := without(ours, theirs); len(missing) > 0 {
		return invalid("Berkas resmi ini tidak punya elemen yang ditulis program: "+last(missing), "This official file lacks elements that the program writes: "+last(missing))
	}
	if !slices.Equal(theirs, ours) {
		return invalid("Urutan elemen berkas resmi ini berbeda dari yang ditulis program", "The elements of this official file come in another order than the program writes them")
	}
	return nil
}

var (
	// ErrNoTemplate says that nobody has uploaded and reviewed the file of the tax office.
	ErrNoTemplate  = shared.NewValidationError("", "Unggah dahulu templat resmi Coretax, dan minta orang lain meninjaunya / Upload the official template of Coretax first, and have somebody else review it")
	ErrNoneReady   = shared.NewValidationError("", "Tidak ada faktur yang lengkap dan belum ada di berkas / No invoice is complete and not in a file yet")
	ErrFileGone    = shared.NewValidationError("", "Berkas ini sudah dibatalkan / This file was withdrawn before")
	ErrFileNumbers = shared.NewValidationError("", "Sebagian faktur di berkas ini sudah punya nomor / Some invoices of this file have their number already")
)
