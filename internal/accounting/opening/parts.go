// Package opening takes over what a company has on the day before the first one that it keeps its books here: the trial
// balance, open invoices, stock, fixed assets, banks and leave. People fill in a draft by parts. All of it is posted at
// once, against one account that has nothing left afterwards, and can be undone at once while nothing has used it.
package opening

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/importfile"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Most is how many rows a part can have.
const Most = 5000

// Part is a part of the opening balances. Names are "Indonesian / English".
type Part struct {
	Key, Name, Note string
	Right           string // needed besides those for the ledger
	Columns         []importfile.Column
	keys            []string // the columns that name a row
	check           string   // $1 company, $2 day, $3 rows: what is wrong with each
	insert          string   // the same, and $4 the opening
	doubt           string   // $1 company, $2 opening: the id, name and what is odd about rows that can be posted
	list            string   // $1 company, $2 opening: id, about, and the columns as a file has them
}

func column(key, indonesian, english string, kind importfile.Kind, more ...func(*importfile.Column)) importfile.Column {
	c := importfile.Column{Key: key, Indonesian: indonesian, English: english, Kind: kind}
	for _, change := range more {
		change(&c)
	}
	return c
}

func needed(c *importfile.Column) { c.Needed = true }
func signed(c *importfile.Column) { c.Signed = true }
func digits(n int) func(*importfile.Column) {
	return func(c *importfile.Column) { c.Digits = n }
}
func several(c *importfile.Column) {
	c.Lines, c.Longest = true, 20000
}
func also(names ...string) func(*importfile.Column) {
	return func(c *importfile.Column) { c.Also = names }
}
func such(example, help string) func(*importfile.Column) {
	return func(c *importfile.Column) { c.Example, c.Help = example, help }
}

// The queries read the rows as text, as they stand in a file. An empty cell is the empty text.
const (
	accountRows = `r AS (SELECT x.line,x.account,COALESCE(NULLIF(x.debit,''),'0')::numeric AS debit,COALESCE(NULLIF(x.credit,''),'0')::numeric AS credit,$2::date AS day,a.id,a.type::text AS type
		FROM JSONB_TO_RECORDSET($3::jsonb) AS x(line int,account text,debit text,credit text)
		LEFT JOIN LATERAL (SELECT a.id,a.type FROM accounts a WHERE a.code=x.account AND a.is_active AND (a.company_id=$1::bigint OR a.company_id IS NULL) ORDER BY a.company_id NULLS LAST LIMIT 1) a ON TRUE) `
	bankRows = `r AS (SELECT x.line,x.account,UPPER(x.currency) AS currency,COALESCE(NULLIF(x.amount,''),'0')::numeric AS amount,$2::date AS day,b.id,b.found,b.initial_balance,b.currency AS money
		FROM JSONB_TO_RECORDSET($3::jsonb) AS x(line int,account text,currency text,amount text)
		LEFT JOIN LATERAL (SELECT MIN(b.id) AS id,COUNT(*) AS found,MIN(b.initial_balance) AS initial_balance,MIN(b.currency) AS currency FROM bank_accounts b WHERE b.company_id=$1::bigint AND b.account_number=x.account AND (x.currency='' OR b.currency=UPPER(x.currency))) b ON TRUE) `
	invoiceRows = `x.line,x.party,x.number,x.rate,x.books,NULLIF(x.issued,'')::date AS issued,COALESCE(NULLIF(x.due,''),x.issued)::date AS due,COALESCE(NULLIF(UPPER(x.currency),''),m.base_currency::text) AS currency,m.base_currency::text AS base,
		COALESCE(NULLIF(x.amount,''),'0')::numeric AS amount,NULLIF(x.rate,'')::numeric AS given_rate,NULLIF(x.books,'')::numeric AS given_books,$2::date AS day
		FROM JSONB_TO_RECORDSET($3::jsonb) AS x(line int,party text,number text,issued text,due text,currency text,rate text,amount text,books text) JOIN companies m ON m.id=$1::bigint`
	valued = `, v AS (SELECT r.*,CASE WHEN r.currency=r.base THEN 1 WHEN r.given_rate>0 THEN r.given_rate WHEN r.given_books>0 AND r.amount>0 THEN ROUND(r.given_books/r.amount,10) END AS worth,
		CASE WHEN r.currency=r.base THEN r.amount WHEN r.given_books>0 THEN r.given_books WHEN r.given_rate>0 THEN ROUND(r.amount*r.given_rate,2) END AS booked FROM r) `
	advanceRows = `x.line,x.party,x.number,x.rate,x.books,NULLIF(x.paid,'')::date AS paid,COALESCE(NULLIF(UPPER(x.currency),''),m.base_currency::text) AS currency,m.base_currency::text AS base,
		COALESCE(NULLIF(x.amount,''),'0')::numeric AS amount,NULLIF(x.rate,'')::numeric AS given_rate,NULLIF(x.books,'')::numeric AS given_books,COALESCE(NULLIF(x.vat,''),'0')::numeric AS vat,$2::date AS day
		FROM JSONB_TO_RECORDSET($3::jsonb) AS x(line int,party text,number text,paid text,currency text,rate text,amount text,books text,vat text) JOIN companies m ON m.id=$1::bigint`
	customersAdvanceRows = `r AS (SELECT c.id AS party_id,` + advanceRows + ` LEFT JOIN customers c ON c.company_id=m.id AND c.code=x.party)` + valued
	suppliersAdvanceRows = `r AS (SELECT s.id AS party_id,` + advanceRows + ` LEFT JOIN LATERAL (SELECT s.id FROM suppliers s WHERE s.code=x.party AND (s.company_id=m.id OR s.company_id IS NULL) ORDER BY s.company_id NULLS LAST LIMIT 1) s ON TRUE)` + valued
	receivableRows       = `r AS (SELECT c.id AS party_id,` + invoiceRows + ` LEFT JOIN customers c ON c.company_id=m.id AND c.code=x.party)` + valued
	payableRows          = `r AS (SELECT s.id AS party_id,` + invoiceRows + ` LEFT JOIN LATERAL (SELECT s.id FROM suppliers s WHERE s.code=x.party AND (s.company_id=m.id OR s.company_id IS NULL) ORDER BY s.company_id NULLS LAST LIMIT 1) s ON TRUE)` + valued
	stockRows            = `r AS (SELECT x.line,x.warehouse,x.product,x.lot,NULLIF(x.expiry,'')::date AS expiry,s.serials,COALESCE(NULLIF(x.quantity,''),'0')::numeric AS quantity,NULLIF(x.value,'')::numeric AS given_value,NULLIF(x.cost,'')::numeric AS given_cost,$2::date AS day,
			w.id AS warehouse_id,p.id AS product_id,p.track_batch,p.track_serial,COALESCE(NULLIF(x.value,'')::numeric,ROUND(NULLIF(x.quantity,'')::numeric*NULLIF(x.cost,'')::numeric,2)) AS value
		FROM JSONB_TO_RECORDSET($3::jsonb) AS x(line int,warehouse text,product text,lot text,expiry text,serials text,quantity text,value text,cost text)
		CROSS JOIN LATERAL (SELECT COALESCE(ARRAY_AGG(BTRIM(n) ORDER BY o),'{}') AS serials FROM REGEXP_SPLIT_TO_TABLE(x.serials,'[\n,;]') WITH ORDINALITY t(n,o) WHERE BTRIM(n)<>'') s
		LEFT JOIN LATERAL (SELECT MIN(w.id) AS id FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE b.company_id=$1::bigint AND w.code=x.warehouse) w ON TRUE
		LEFT JOIN LATERAL (SELECT p.id,p.track_batch,p.track_serial FROM products p WHERE p.sku=x.product AND p.is_active AND p.deleted_at IS NULL AND (p.company_id=$1::bigint OR p.company_id IS NULL) ORDER BY p.company_id NULLS LAST LIMIT 1) p ON TRUE) `
	assetRows = `r AS (SELECT x.line,x.number,x.name,x.category,NULLIF(x.acquired,'')::date AS acquired,COALESCE(NULLIF(x.in_service,''),x.acquired)::date AS in_service,COALESCE(NULLIF(x.cost,''),'0')::numeric AS cost,
			COALESCE(NULLIF(x.residual,'')::numeric,ROUND(NULLIF(x.cost,'')::numeric*c.residual_rate/100,2),0) AS residual,COALESCE(NULLIF(x.life,'')::int,c.useful_life_months) AS life,COALESCE(NULLIF(x.depreciated,''),'0')::numeric AS depreciated,$2::date AS day,c.id AS category_id
		FROM JSONB_TO_RECORDSET($3::jsonb) AS x(line int,number text,name text,category text,acquired text,in_service text,cost text,residual text,life text,depreciated text)
		LEFT JOIN fixed_asset_categories c ON c.company_id=$1::bigint AND c.code=x.category AND c.is_active) `
	leaveRows = `r AS (SELECT x.line,x.employee,x.type,NULLIF(x.year,'')::int AS year,COALESCE(NULLIF(x.entitled,''),'0')::numeric AS entitled,COALESCE(NULLIF(x.used,''),'0')::numeric AS used,$2::date AS day,e.id AS employee_id,t.id AS type_id
		FROM JSONB_TO_RECORDSET($3::jsonb) AS x(line int,employee text,type text,year text,entitled text,used text)
		LEFT JOIN hr_employees e ON e.company_id=$1::bigint AND e.employee_number=x.employee
		LEFT JOIN LATERAL (SELECT t.id FROM hr_leave_types t WHERE t.code=x.type AND t.is_active AND (t.company_id=$1::bigint OR t.company_id IS NULL) ORDER BY t.company_id NULLS LAST LIMIT 1) t ON TRUE) `

	whatIsWrong = `r.line,ARRAY_REMOVE(ARRAY[`
	moneyOf     = `CASE WHEN r.amount<=0 THEN 'Jumlah harus lebih dari nol; kelebihan bayar tetap di neraca saldo, dan uang muka ada di bagian sendiri / The amount has to be more than zero; credit balances stay in the trial balance, and advances have a part of their own' END,
		CASE WHEN r.issued IS NULL THEN 'Tanggal faktur wajib diisi / The date of the invoice is needed' WHEN r.issued>r.day THEN 'Tanggal faktur sesudah hari saldo awal / The invoice is dated after the opening day' END,
		CASE WHEN r.due<r.issued THEN 'Jatuh tempo sebelum tanggal faktur / It is due before its date' END,
		CASE WHEN r.currency=r.base AND (COALESCE(r.given_rate,1)<>1 OR COALESCE(r.given_books,r.amount)<>r.amount) THEN 'Faktur dalam mata uang perusahaan tidak punya kurs / An invoice in the currency of the company has no rate' END,
		` + worthOf
	advanceOf = `CASE WHEN r.amount<=0 THEN 'Jumlah harus lebih dari nol / The amount has to be more than zero' END,
		CASE WHEN r.paid IS NULL THEN 'Tanggal pembayaran wajib diisi / The day of the payment is needed' WHEN r.paid>r.day THEN 'Dibayar sesudah hari saldo awal / It was paid after the opening day' END,
		CASE WHEN r.vat<0 OR r.vat>=r.amount THEN 'PPN tidak boleh kurang dari nol atau sebesar jumlahnya / VAT cannot be less than zero or as much as the amount' WHEN r.vat>0 AND (r.base<>'IDR' OR r.currency<>'IDR') THEN 'PPN hanya untuk uang muka dalam rupiah / VAT is only for advances in rupiah'
			WHEN r.vat<>ROUND(r.vat) THEN 'PPN dalam rupiah tanpa sen / VAT in rupiah has no cents' WHEN r.amount+r.vat>=1000000000000 OR r.booked+r.vat*r.worth>=1000000000000 THEN 'Jumlah dengan PPN-nya terlalu besar / The amount with its VAT is too much' END,
		CASE WHEN r.currency=r.base AND (COALESCE(r.given_rate,1)<>1 OR COALESCE(r.given_books,r.amount)<>r.amount) THEN 'Uang muka dalam mata uang perusahaan tidak punya kurs / An advance in the currency of the company has no rate' END,
		` + worthOf
	worthOf = `CASE WHEN r.currency<>r.base AND r.worth IS NULL THEN 'Isi kurs atau nilai di pembukuan lama / Give the rate, or the amount in the old books' END,
		CASE WHEN r.currency<>r.base AND r.given_rate>0 AND r.given_books>0 AND ROUND(r.amount*r.given_rate,2)<>r.given_books THEN 'Kurs dan nilai di pembukuan tidak cocok; isi salah satu / The rate and the amount in the books do not agree; give one of them' END,
		CASE WHEN r.booked<=0 OR r.worth<=0 THEN 'Nilainya nol dalam mata uang perusahaan / It is worth nothing in the currency of the company' WHEN r.booked>=1000000000000 OR r.worth>=10000000000 THEN 'Nilainya terlalu besar dalam mata uang perusahaan; satu jurnal menampung sampai 999.999.999.999,99 / It is worth too much in the currency of the company; an entry holds up to 999,999,999,999.99' END],NULL)
		FROM v r ORDER BY r.line`
)

var parts = []Part{
	{Key: "accounts", Name: "Neraca saldo / Trial balance",
		Note: "Saldo semua akun pada akhir hari itu, juga piutang, utang, persediaan dan aset tetap: yang ini dibandingkan dengan rinciannya. / The balances of all accounts at the end of the day, those of receivables, payables, stock and fixed assets as well: these are compared with their parts.",
		Columns: []importfile.Column{
			column("account", "Kode akun", "Account code", importfile.Text, needed, also("Kode", "Code"), such("1101", "")),
			column("name", "Nama akun", "Account name", importfile.Text, also("Nama", "Name"), such("Kas kecil", "Hanya untuk dibaca / Only to read")),
			column("debit", "Debit", "Debit", importfile.Money, signed, such("2500000", "")),
			column("credit", "Kredit", "Credit", importfile.Money, signed, such("", "")),
		},
		keys: []string{"account"},
		check: `WITH ` + accountRows + `SELECT ` + whatIsWrong + `CASE WHEN r.id IS NULL THEN 'Akun "'||r.account||'" tidak ada atau tidak aktif / There is no active account "'||r.account||'"' END,
			CASE WHEN r.debit<0 OR r.credit<0 THEN 'Saldo tidak boleh kurang dari nol; pakai kolom yang lain / A balance cannot be less than zero; use the other column' WHEN r.debit<>0 AND r.credit<>0 THEN 'Isi debit atau kredit, bukan keduanya / Give a debit or a credit, not both' END,
			CASE WHEN r.type IN ('REVENUE','EXPENSE') AND r.debit<>r.credit AND EXTRACT(MONTH FROM r.day+1)=(SELECT m.fiscal_year_start_month FROM companies m WHERE m.id=$1::bigint) THEN 'Hari itu akhir tahun buku: laba tahun itu dan tahun sebelumnya masuk ke akun laba ditahan (ekuitas), bukan akun pendapatan atau beban / That day ends a fiscal year: the result of it goes to the account for earnings of earlier years (equity), not to revenue and expenses' END],NULL)
			FROM r ORDER BY r.line`,
		insert: `WITH ` + accountRows + `INSERT INTO opening_accounts(opening_id,company_id,account_id,debit,credit) SELECT $4,$1::bigint,r.id,r.debit,r.credit FROM r WHERE r.debit<>r.credit ORDER BY r.line`,
		list: `SELECT o.id,a.name,JSONB_BUILD_OBJECT('account',a.code,'name',a.name,'debit',CASE WHEN o.debit<>0 THEN o.debit::text ELSE '' END,'credit',CASE WHEN o.credit<>0 THEN o.credit::text ELSE '' END)::text
			FROM opening_accounts o JOIN accounts a ON a.id=o.account_id WHERE o.company_id=$1 AND o.opening_id=$2 ORDER BY a.code,o.id`},
	{Key: "banks", Name: "Rekening bank / Bank accounts",
		Note: "Saldo menurut bank, dalam mata uang rekening. Nilainya di pembukuan ada di neraca saldo. / What is on the account, in its currency. What it is worth in the books is in the trial balance.",
		Columns: []importfile.Column{
			column("account", "Nomor rekening", "Account number", importfile.Text, needed, such("5230012345", "Rekening dibuat dahulu di Perbankan / Add the account under Banking first")),
			column("currency", "Mata uang", "Currency", importfile.Text, such("IDR", "Hanya bila nomor yang sama ada dalam dua mata uang / Only if the same number is there in two currencies")),
			column("amount", "Saldo", "Balance", importfile.Money, needed, signed, such("125000000", "")),
		},
		keys: []string{"account", "currency"},
		check: `WITH ` + bankRows + `SELECT ` + whatIsWrong + `CASE WHEN r.found=0 THEN 'Rekening "'||r.account||'" tidak ada / There is no bank account "'||r.account||'"' WHEN r.found>1 THEN 'Nomor ini ada dalam beberapa mata uang; isi mata uangnya / This number is there in several currencies; give the currency' END,
			CASE WHEN r.initial_balance<>0 AND r.initial_balance<>r.amount THEN 'Rekening ini sudah bersaldo awal '||r.initial_balance||', bukan '||r.amount||' / This account has the opening balance '||r.initial_balance||' already, not '||r.amount END,
			CASE WHEN r.initial_balance=0 AND r.amount<>0 AND EXISTS (SELECT 1 FROM bank_transactions t WHERE t.bank_account_id=r.id) THEN 'Rekening ini sudah punya transaksi tanpa saldo awal / This account has transactions already, without an opening balance' END,
			CASE WHEN EXISTS (SELECT 1 FROM bank_transactions t WHERE t.bank_account_id=r.id AND t.date<=r.day) THEN 'Ada transaksi bank pada atau sebelum hari itu / There are bank transactions on or before that day' END],NULL)
			FROM r ORDER BY r.line`,
		insert: `WITH ` + bankRows + `INSERT INTO opening_banks(opening_id,company_id,bank_account_id,amount) SELECT $4,$1::bigint,r.id,r.amount FROM r ORDER BY r.line`,
		list: `SELECT o.id,b.name,JSONB_BUILD_OBJECT('account',b.account_number,'currency',b.currency,'amount',o.amount::text)::text
			FROM opening_banks o JOIN bank_accounts b ON b.id=o.bank_account_id AND b.company_id=o.company_id WHERE o.company_id=$1 AND o.opening_id=$2 ORDER BY b.name,o.id`},
	{Key: "receivables", Name: "Faktur pelanggan yang terbuka / Open invoices of customers",
		Note:    "Yang masih harus dibayar. Tidak menyentuh pendapatan maupun PPN. / What is still to be paid. It touches neither revenue nor VAT.",
		Columns: invoiceColumns("Kode pelanggan", "Customer code", "PT-MAJU", "INV-2025-118"),
		keys:    []string{"number"},
		check: `WITH ` + receivableRows + `SELECT ` + whatIsWrong + `CASE WHEN r.party_id IS NULL THEN 'Pelanggan "'||r.party||'" tidak ada / There is no customer "'||r.party||'"' END,
			CASE WHEN EXISTS (SELECT 1 FROM ar_invoices i WHERE i.company_id=$1::bigint AND i.number=r.number) THEN 'Faktur "'||r.number||'" sudah ada / There is an invoice "'||r.number||'" already' END,
			` + moneyOf,
		insert: `WITH ` + receivableRows + `INSERT INTO opening_invoices(opening_id,company_id,side,customer_id,number,issued_on,due_on,currency,rate,amount,base_amount) SELECT $4,$1::bigint,'ar',r.party_id,r.number,r.issued,r.due,r.currency,r.worth,r.amount,r.booked FROM v r ORDER BY r.line`,
		list:   `SELECT o.id,c.name,` + invoiceList + `'party',c.code)::text FROM opening_invoices o JOIN customers c ON c.id=o.customer_id AND c.company_id=o.company_id WHERE o.company_id=$1 AND o.opening_id=$2 AND o.side='ar' ORDER BY o.id`},
	{Key: "payables", Name: "Faktur pemasok yang terbuka / Open invoices of suppliers",
		Note:    "Yang masih harus dibayar, tanpa pajak yang sudah dipotong. / What is still to be paid, without the tax that was withheld already.",
		Columns: invoiceColumns("Kode pemasok", "Supplier code", "SUP-01", "F/2025/0093"),
		keys:    []string{"party", "number"},
		check: `WITH ` + payableRows + `SELECT ` + whatIsWrong + `CASE WHEN r.party_id IS NULL THEN 'Pemasok "'||r.party||'" tidak ada / There is no supplier "'||r.party||'"' END,
			CASE WHEN EXISTS (SELECT 1 FROM ap_invoices i WHERE i.supplier_id=r.party_id AND i.supplier_document_number=r.number AND i.status<>'VOID') THEN 'Faktur "'||r.number||'" dari pemasok ini sudah ada / There is an invoice "'||r.number||'" of this supplier already' END,
			` + moneyOf,
		insert: `WITH ` + payableRows + `INSERT INTO opening_invoices(opening_id,company_id,side,supplier_id,number,issued_on,due_on,currency,rate,amount,base_amount) SELECT $4,$1::bigint,'ap',r.party_id,r.number,r.issued,r.due,r.currency,r.worth,r.amount,r.booked FROM v r ORDER BY r.line`,
		list:   `SELECT o.id,s.name,` + invoiceList + `'party',s.code)::text FROM opening_invoices o JOIN suppliers s ON s.id=o.supplier_id WHERE o.company_id=$1 AND o.opening_id=$2 AND o.side='ap' ORDER BY o.id`},
	{Key: "customer_advances", Name: "Uang muka pelanggan / Advances of customers",
		Note:    "Yang sudah dibayar pelanggan dan belum dipakai untuk faktur, tanpa PPN, seperti di neraca saldo. PPN dari faktur pajak uang muka ada di kolom sendiri: faktur nanti dikurangi keduanya. / What customers have paid and no invoice has used, without VAT, as in the trial balance. VAT of a tax invoice for the advance has a column of its own: later invoices are less both.",
		Columns: advanceColumns("Kode pelanggan", "Customer code", "PT-MAJU", "UM-2025-004"),
		keys:    []string{"number"},
		check: `WITH ` + customersAdvanceRows + `SELECT ` + whatIsWrong + `CASE WHEN r.party_id IS NULL THEN 'Pelanggan "'||r.party||'" tidak ada / There is no customer "'||r.party||'"' END,
			CASE WHEN EXISTS (SELECT 1 FROM ar_payments p WHERE p.company_id=$1::bigint AND p.number=r.number) THEN 'Pembayaran "'||r.number||'" sudah ada / There is a payment "'||r.number||'" already' END,
			` + advanceOf,
		insert: `WITH ` + customersAdvanceRows + `INSERT INTO opening_advances(opening_id,company_id,side,customer_id,number,paid_on,currency,rate,amount,base_amount,vat) SELECT $4,$1::bigint,'ar',r.party_id,r.number,r.paid,r.currency,r.worth,r.amount,r.booked,r.vat FROM v r ORDER BY r.line`,
		list:   `SELECT o.id,c.name,` + advanceList + `'party',c.code)::text FROM opening_advances o JOIN customers c ON c.id=o.customer_id AND c.company_id=o.company_id WHERE o.company_id=$1 AND o.opening_id=$2 AND o.side='ar' ORDER BY o.id`},
	{Key: "supplier_advances", Name: "Uang muka kepada pemasok / Advances to suppliers",
		Note:    "Yang sudah dibayar kepada pemasok dan belum dipakai untuk tagihan, tanpa PPN, seperti di neraca saldo. PPN dari faktur pajak uang muka ada di kolom sendiri. / What suppliers have got and no invoice has used, without VAT, as in the trial balance. VAT of a tax invoice for the advance has a column of its own.",
		Columns: advanceColumns("Kode pemasok", "Supplier code", "SUP-01", "UMP-2025-011"),
		keys:    []string{"number"},
		check: `WITH ` + suppliersAdvanceRows + `SELECT ` + whatIsWrong + `CASE WHEN r.party_id IS NULL THEN 'Pemasok "'||r.party||'" tidak ada / There is no supplier "'||r.party||'"' END,
			CASE WHEN EXISTS (SELECT 1 FROM ap_payments p WHERE p.company_id=$1::bigint AND p.number=r.number) THEN 'Pembayaran "'||r.number||'" sudah ada / There is a payment "'||r.number||'" already' END,
			` + advanceOf,
		insert: `WITH ` + suppliersAdvanceRows + `INSERT INTO opening_advances(opening_id,company_id,side,supplier_id,number,paid_on,currency,rate,amount,base_amount,vat) SELECT $4,$1::bigint,'ap',r.party_id,r.number,r.paid,r.currency,r.worth,r.amount,r.booked,r.vat FROM v r ORDER BY r.line`,
		list:   `SELECT o.id,s.name,` + advanceList + `'party',s.code)::text FROM opening_advances o JOIN suppliers s ON s.id=o.supplier_id WHERE o.company_id=$1 AND o.opening_id=$2 AND o.side='ap' ORDER BY o.id`},
	{Key: "stock", Name: "Persediaan / Stock",
		Note: "Per gudang, produk dan lot. Yang dibukukan adalah nilai baris. / By warehouse, product and lot. What is posted is the value of the row.",
		Columns: []importfile.Column{
			column("warehouse", "Kode gudang", "Warehouse code", importfile.Text, needed, such("GDG-1", "")),
			column("product", "SKU", "SKU", importfile.Text, needed, such("BAUT-08", "")),
			column("lot", "Nomor lot", "Lot number", importfile.Text, such("", "Untuk produk yang dilacak per lot / For products that are tracked by lot")),
			column("expiry", "Kedaluwarsa", "Expiry date", importfile.Date, such("", "")),
			column("serials", "Nomor seri", "Serial numbers", importfile.Text, several, such("", "Dipisah dengan koma atau baris baru / Separated by commas or new lines")),
			column("quantity", "Jumlah", "Quantity", importfile.Quantity, digits(10), needed, such("200", "Dalam satuan dasar produk / In the base unit of the product")),
			column("value", "Nilai", "Value", importfile.Money, such("300000", "Dari seluruh baris / Of the whole row")),
			column("cost", "Harga pokok per satuan", "Unit cost", importfile.Quantity, digits(10), such("", "Bila nilai tidak diisi / If there is no value")),
		},
		keys: []string{"warehouse", "product", "lot"},
		check: `WITH ` + stockRows + `SELECT ` + whatIsWrong + `CASE WHEN r.warehouse_id IS NULL THEN 'Gudang "'||r.warehouse||'" tidak ada / There is no warehouse "'||r.warehouse||'"' END,
			CASE WHEN r.product_id IS NULL THEN 'Produk "'||r.product||'" tidak ada atau tidak aktif / There is no active product "'||r.product||'"' END,
			CASE WHEN r.quantity<=0 THEN 'Jumlah harus lebih dari nol / The quantity has to be more than zero' WHEN SUM(r.quantity) OVER (PARTITION BY r.warehouse,r.product)>=10000000000 THEN 'Jumlah produk ini di gudang itu terlalu besar / There is too much of this product in that warehouse' END,
			CASE WHEN r.value>=1000000000000 OR r.quantity>0 AND r.value/r.quantity>=10000000000 THEN 'Nilainya, atau nilai per satuan, terlalu besar / The value, or that of one unit, is too large' END,
			CASE WHEN r.given_value IS NULL AND r.given_cost IS NULL THEN 'Isi nilai atau harga pokok per satuan / Give the value or the unit cost' WHEN r.given_value IS NOT NULL AND r.given_cost IS NOT NULL THEN 'Isi nilai atau harga pokok per satuan, bukan keduanya / Give the value or the unit cost, not both' WHEN r.value<0 THEN 'Nilai tidak boleh kurang dari nol / The value cannot be less than zero' END,
			CASE WHEN r.track_batch AND r.lot='' THEN 'Produk ini dilacak per lot: isi nomornya / This product is tracked by lot: give its number' WHEN NOT r.track_batch AND r.lot<>'' THEN 'Produk ini tidak dilacak per lot / This product is not tracked by lot' WHEN r.lot='' AND r.expiry IS NOT NULL THEN 'Tanggal kedaluwarsa milik sebuah lot / An expiry date belongs to a lot' END,
			CASE WHEN r.track_serial AND CARDINALITY(r.serials)<>r.quantity THEN 'Produk ini perlu satu nomor seri per satuan: ada '||CARDINALITY(r.serials)||' / This product needs a serial number for each unit: there are '||CARDINALITY(r.serials) WHEN NOT r.track_serial AND CARDINALITY(r.serials)>0 THEN 'Produk ini tidak dilacak per nomor seri / This product is not tracked by serial number' END,
			CASE WHEN r.track_serial THEN (SELECT 'Nomor seri "'||MIN(n.n)||'" ada dua kali atau sudah dikenal / The serial number "'||MIN(n.n)||'" is there twice or is known already' FROM UNNEST(r.serials) n(n) WHERE (SELECT COUNT(*) FROM r o CROSS JOIN UNNEST(o.serials) x(n) WHERE o.product_id=r.product_id AND x.n=n.n)>1 OR EXISTS (SELECT 1 FROM inventory_serials k WHERE k.product_id=r.product_id AND k.serial_number=n.n AND k.status<>'VOID') HAVING COUNT(*)>0) END,
			CASE WHEN EXISTS (SELECT 1 FROM inventory_cards c JOIN inventory_tx t ON t.id=c.tx_id WHERE c.warehouse_id=r.warehouse_id AND c.product_id=r.product_id AND (t.ref_module<>'OPENING' OR t.code NOT LIKE '%-BACK' AND NOT EXISTS (SELECT 1 FROM inventory_tx b WHERE b.code=t.code||'-BACK'))) THEN 'Produk ini sudah bergerak di gudang itu / This product has moved in that warehouse already' END],NULL)
			FROM r ORDER BY r.line`,
		insert: `WITH ` + stockRows + `INSERT INTO opening_stock(opening_id,company_id,warehouse_id,product_id,lot,expiry,serials,quantity,value) SELECT $4,$1::bigint,r.warehouse_id,r.product_id,r.lot,r.expiry,r.serials,r.quantity,r.value FROM r ORDER BY r.line`,
		list: `SELECT o.id,p.name,JSONB_BUILD_OBJECT('warehouse',w.code,'product',p.sku,'lot',o.lot,'expiry',COALESCE(o.expiry::text,''),'serials',ARRAY_TO_STRING(o.serials,E'\n'),'quantity',TRIM_SCALE(o.quantity)::text,'value',o.value::text,'cost','')::text
			FROM opening_stock o JOIN warehouses w ON w.id=o.warehouse_id JOIN branches b ON b.id=w.branch_id AND b.company_id=o.company_id JOIN products p ON p.id=o.product_id WHERE o.company_id=$1 AND o.opening_id=$2 ORDER BY o.id`},
	{Key: "assets", Name: "Aset tetap / Fixed assets",
		Note: "Dengan penyusutan sampai dan termasuk bulan itu. Penyusutan berjalan terus dari bulan berikutnya. / With the depreciation up to and including that month. It goes on with the next one.",
		Columns: []importfile.Column{
			column("number", "Nomor", "Number", importfile.Text, needed, such("KND-001", "")),
			column("name", "Nama", "Name", importfile.Text, needed, such("Truk boks", "")),
			column("category", "Kode kategori", "Category code", importfile.Text, needed, such("KENDARAAN", "")),
			column("acquired", "Tanggal perolehan", "Acquired on", importfile.Date, needed, such("2023-04-12", "")),
			column("in_service", "Mulai dipakai", "In service since", importfile.Date, such("", "Kosong = tanggal perolehan / Empty = the day it was acquired")),
			column("cost", "Harga perolehan", "Cost", importfile.Money, needed, such("240000000", "")),
			column("residual", "Nilai sisa", "Residual value", importfile.Money, such("", "Kosong = menurut kategori / Empty = as the category says")),
			column("life", "Umur manfaat (bulan)", "Useful life (months)", importfile.Whole, such("", "Seluruhnya, bukan sisanya; kosong = menurut kategori / All of it, not what is left; empty = as the category says")),
			column("depreciated", "Akumulasi penyusutan", "Depreciation so far", importfile.Money, such("80000000", "")),
		},
		keys: []string{"number"},
		doubt: `SELECT o.id,o.number||' '||o.name,ARRAY['Sudah dipakai sejak '||TO_CHAR(o.in_service_on,'DD-MM-YYYY')||', tetapi belum ada penyusutan. Bila benar, seluruhnya disusutkan mulai sekarang / In service since '||TO_CHAR(o.in_service_on,'DD-MM-YYYY')||', but nothing has been depreciated. If that is right, all of it is depreciated from now on']
			FROM opening_assets o JOIN company_openings p ON p.id=o.opening_id AND p.company_id=o.company_id WHERE o.company_id=$1 AND o.opening_id=$2 AND o.depreciated=0 AND o.cost>o.residual AND o.in_service_on<DATE_TRUNC('month',p.day) ORDER BY o.id LIMIT 100`,
		check: `WITH ` + assetRows + `SELECT ` + whatIsWrong + `CASE WHEN r.name='' THEN 'Nama wajib diisi / A name is needed' END,
			CASE WHEN r.category_id IS NULL THEN 'Kategori aset "'||r.category||'" tidak ada / There is no asset category "'||r.category||'"' END,
			CASE WHEN EXISTS (SELECT 1 FROM fixed_assets a WHERE a.company_id=$1::bigint AND a.number=r.number) THEN 'Aset "'||r.number||'" sudah ada / There is an asset "'||r.number||'" already' END,
			CASE WHEN r.acquired IS NULL THEN 'Tanggal perolehan wajib diisi / The day it was acquired is needed' WHEN r.acquired>r.day THEN 'Aset ini diperoleh sesudah hari saldo awal / This asset was acquired after the opening day' WHEN r.in_service<r.acquired THEN 'Dipakai sebelum diperoleh / In service before it was acquired' END,
			CASE WHEN r.cost<=0 THEN 'Harga perolehan harus lebih dari nol / The cost has to be more than zero' WHEN r.residual<0 OR r.depreciated<0 THEN 'Nilai sisa dan penyusutan tidak boleh kurang dari nol / Residual value and depreciation cannot be less than zero' WHEN r.depreciated>r.cost-r.residual THEN 'Penyusutan melebihi harga perolehan dikurangi nilai sisa / There is more depreciation than the cost less the residual value' END,
			CASE WHEN r.life<=0 THEN 'Umur manfaat harus lebih dari nol / The useful life has to be more than zero' END,
			CASE WHEN r.in_service>r.day AND r.depreciated<>0 THEN 'Aset yang belum dipakai belum disusutkan / An asset that is not in service yet has no depreciation' END],NULL)
			FROM r ORDER BY r.line`,
		insert: `WITH ` + assetRows + `INSERT INTO opening_assets(opening_id,company_id,category_id,number,name,acquired_on,in_service_on,cost,residual,life_months,depreciated) SELECT $4,$1::bigint,r.category_id,r.number,r.name,r.acquired,r.in_service,r.cost,r.residual,r.life,r.depreciated FROM r ORDER BY r.line`,
		list: `SELECT o.id,o.name,JSONB_BUILD_OBJECT('number',o.number,'name',o.name,'category',c.code,'acquired',o.acquired_on::text,'in_service',o.in_service_on::text,'cost',o.cost::text,'residual',o.residual::text,'life',o.life_months::text,'depreciated',o.depreciated::text)::text
			FROM opening_assets o JOIN fixed_asset_categories c ON c.id=o.category_id AND c.company_id=o.company_id WHERE o.company_id=$1 AND o.opening_id=$2 ORDER BY o.id`},
	{Key: "leave", Name: "Cuti / Leave", Right: shared.PermHRLeaveAdmin,
		Note: "Hak dan yang sudah diambil, per tahun. Tidak dibukukan. / What people are entitled to and have taken, by year. Nothing of it is posted.",
		Columns: []importfile.Column{
			column("employee", "Nomor karyawan", "Employee number", importfile.Text, needed, such("K-0007", "")),
			column("type", "Kode jenis cuti", "Leave type code", importfile.Text, needed, such("ANNUAL", "")),
			column("year", "Tahun", "Year", importfile.Whole, needed, such("2026", "")),
			column("entitled", "Hak (hari)", "Entitled (days)", importfile.Money, needed, such("12", "")),
			column("used", "Sudah diambil (hari)", "Taken (days)", importfile.Money, such("0", "")),
		},
		keys: []string{"employee", "type", "year"},
		check: `WITH ` + leaveRows + `SELECT ` + whatIsWrong + `CASE WHEN r.employee_id IS NULL THEN 'Karyawan "'||r.employee||'" tidak ada / There is no employee "'||r.employee||'"' END,
			CASE WHEN r.type_id IS NULL THEN 'Jenis cuti "'||r.type||'" tidak ada / There is no leave type "'||r.type||'"' END,
			CASE WHEN r.year IS NULL OR r.year NOT IN (EXTRACT(YEAR FROM r.day),EXTRACT(YEAR FROM r.day)+1) THEN 'Tahun harus tahun hari itu atau tahun berikutnya / The year has to be that of the day or the next one' END,
			CASE WHEN r.entitled<0 OR r.used<0 THEN 'Hari tidak boleh kurang dari nol / Days cannot be less than zero' WHEN r.used>r.entitled THEN 'Lebih banyak yang diambil daripada haknya / More was taken than there is' WHEN r.entitled>=100000 THEN 'Terlalu banyak hari / Too many days' END,
			CASE WHEN EXISTS (SELECT 1 FROM hr_leave_balances b WHERE b.employee_id=r.employee_id AND b.leave_type_id=r.type_id AND b.year=r.year) THEN 'Karyawan ini sudah punya saldo untuk tahun itu / This employee has a balance for that year already' END],NULL)
			FROM r ORDER BY r.line`,
		insert: `WITH ` + leaveRows + `INSERT INTO opening_leave(opening_id,company_id,employee_id,leave_type_id,year,entitled,used) SELECT $4,$1::bigint,r.employee_id,r.type_id,r.year,r.entitled,r.used FROM r ORDER BY r.line`,
		list: `SELECT o.id,e.name,JSONB_BUILD_OBJECT('employee',e.employee_number,'type',t.code,'year',o.year::text,'entitled',o.entitled::text,'used',o.used::text)::text
			FROM opening_leave o JOIN hr_employees e ON e.id=o.employee_id AND e.company_id=o.company_id JOIN hr_leave_types t ON t.id=o.leave_type_id WHERE o.company_id=$1 AND o.opening_id=$2 ORDER BY e.employee_number,t.code,o.id`},
}

const invoiceList = `JSONB_BUILD_OBJECT('number',o.number,'issued',o.issued_on::text,'due',o.due_on::text,'currency',o.currency,'rate','','amount',o.amount::text,'books',CASE WHEN o.currency=(SELECT m.base_currency FROM companies m WHERE m.id=o.company_id) THEN '' ELSE o.base_amount::text END,`

const advanceList = `JSONB_BUILD_OBJECT('number',o.number,'paid',o.paid_on::text,'currency',o.currency,'rate','','amount',o.amount::text,'vat',CASE WHEN o.vat=0 THEN '' ELSE o.vat::text END,'books',CASE WHEN o.currency=(SELECT m.base_currency FROM companies m WHERE m.id=o.company_id) THEN '' ELSE o.base_amount::text END,`

func advanceColumns(indonesian, english, party, number string) []importfile.Column {
	return []importfile.Column{
		column("party", indonesian, english, importfile.Text, needed, such(party, "")),
		column("number", "Nomor bukti", "Payment number", importfile.Text, needed, func(c *importfile.Column) { c.Longest = 100 }, such(number, "")),
		column("paid", "Tanggal bayar", "Paid on", importfile.Date, needed, such("2025-12-03", "")),
		column("currency", "Mata uang", "Currency", importfile.Text, such("", "Kosong = mata uang perusahaan / Empty = the currency of the company")),
		column("rate", "Kurs", "Rate", importfile.Rate, digits(10), such("", "Kurs di pembukuan lama / That of the old books")),
		column("amount", "Belum dipakai, tanpa PPN", "Not used yet, without VAT", importfile.Money, needed, also("Belum dipakai", "Not used yet"), such("25000000", "")),
		column("vat", "PPN uang muka", "VAT of the advance", importfile.Money, such("", "Hanya bila faktur pajaknya sudah dibuat / Only if it has had its tax invoice")),
		column("books", "Nilai di pembukuan", "Amount in the books", importfile.Money, such("", "Pengganti kurs / Instead of a rate")),
	}
}

func invoiceColumns(indonesian, english, party, number string) []importfile.Column {
	return []importfile.Column{
		column("party", indonesian, english, importfile.Text, needed, such(party, "")),
		column("number", "Nomor faktur", "Invoice number", importfile.Text, needed, func(c *importfile.Column) { c.Longest = 100 }, such(number, "")),
		column("issued", "Tanggal faktur", "Invoice date", importfile.Date, needed, such("2025-11-20", "")),
		column("due", "Jatuh tempo", "Due date", importfile.Date, such("2025-12-20", "Kosong = tanggal faktur / Empty = the date of the invoice")),
		column("currency", "Mata uang", "Currency", importfile.Text, such("", "Kosong = mata uang perusahaan / Empty = the currency of the company")),
		column("rate", "Kurs", "Rate", importfile.Rate, digits(10), such("", "Kurs di pembukuan lama / That of the old books")),
		column("amount", "Jumlah terbuka", "Open amount", importfile.Money, needed, such("11100000", "")),
		column("books", "Nilai di pembukuan", "Amount in the books", importfile.Money, such("", "Pengganti kurs / Instead of a rate")),
	}
}

// partOf finds a part by its key.
func partOf(key string) (Part, bool) {
	at := slices.IndexFunc(parts, func(p Part) bool { return p.Key == key })
	if at < 0 {
		return Part{}, false
	}
	return parts[at], true
}

// Row is a row of a part: as a file has it, or as it is stored.
type Row struct {
	Line     int64 // of the file, or the id of what is stored
	About    string
	Values   map[string]string
	Problems []string
}

type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// encoded gives the rows to a query, numbered by their place.
func encoded(p Part, rows []Row) (string, error) {
	list := make([]map[string]any, len(rows))
	for i, row := range rows {
		one := map[string]any{"line": i}
		for _, c := range p.Columns {
			one[c.Key] = row.Values[c.Key]
		}
		list[i] = one
	}
	text, err := json.Marshal(list)
	return string(text), err
}

// examine fills in what is wrong with the rows now, and returns how many of them are.
func (p Part) examine(ctx context.Context, db querier, company int64, day time.Time, rows []Row) (wrong int, err error) {
	if len(rows) == 0 {
		return 0, nil
	}
	first := map[string]int64{}
	for i, row := range rows {
		names := make([]string, len(p.keys))
		for j, key := range p.keys {
			names[j] = row.Values[key]
		}
		if key := strings.Join(names, "\x00"); first[key] != 0 {
			rows[i].Problems = append(rows[i].Problems, fmt.Sprintf("Sudah ada di baris %d / Row %d has this one already", first[key], first[key]))
		} else {
			first[key] = row.Line
		}
		if len(rows[i].Problems) == 0 { // a cell that cannot be read has said so
			for _, c := range p.Columns {
				if c.Needed && row.Values[c.Key] == "" {
					rows[i].Problems = append(rows[i].Problems, c.Indonesian+" wajib diisi / "+c.English+" is needed")
				}
			}
		}
		if currency := row.Values["currency"]; currency != "" && !shared.CurrencyInUse(strings.ToUpper(currency)) {
			rows[i].Problems = append(rows[i].Problems, fmt.Sprintf("Mata uang %q tidak dikenal / The currency %q is not known", currency, currency))
		}
	}
	text, err := encoded(p, rows)
	if err != nil {
		return 0, err
	}
	found, err := db.Query(ctx, p.check, company, day, text)
	if err != nil {
		return 0, fmt.Errorf("opening: check %s: %w", p.Key, err)
	}
	var line int
	var problems []string
	if _, err := pgx.ForEachRow(found, []any{&line, &problems}, func() error {
		rows[line].Problems = append(rows[line].Problems, problems...)
		return nil
	}); err != nil {
		return 0, fmt.Errorf("opening: check %s: %w", p.Key, err)
	}
	for _, row := range rows {
		if len(row.Problems) > 0 {
			wrong++
		}
	}
	return wrong, nil
}

// doubts are the rows of an opening that can be posted, but look as if something was forgotten.
func (p Part) doubts(ctx context.Context, db querier, company int64, o Opening) ([]Row, error) {
	found, err := db.Query(ctx, p.doubt, company, o.ID)
	if err != nil {
		return nil, fmt.Errorf("opening: look at %s: %w", p.Key, err)
	}
	return pgx.CollectRows(found, func(row pgx.CollectableRow) (r Row, err error) {
		return r, row.Scan(&r.Line, &r.About, &r.Problems)
	})
}

// stored returns the rows of an opening.
func (p Part) stored(ctx context.Context, db querier, company, opening int64) ([]Row, error) {
	found, err := db.Query(ctx, p.list, company, opening)
	if err != nil {
		return nil, fmt.Errorf("opening: %s: %w", p.Key, err)
	}
	return pgx.CollectRows(found, func(row pgx.CollectableRow) (Row, error) {
		var r Row
		var values string
		if err := row.Scan(&r.Line, &r.About, &values); err != nil {
			return r, err
		}
		return r, json.Unmarshal([]byte(values), &r.Values)
	})
}

// replace puts the rows in the place of those that a part has. They have been examined.
func (p Part) replace(ctx context.Context, db querier, company, opening int64, day time.Time, rows []Row) error {
	if _, err := db.Exec(ctx, clearing[p.Key], company, opening); err != nil || len(rows) == 0 {
		return err
	}
	text, err := encoded(p, rows)
	if err != nil {
		return err
	}
	if _, err := db.Exec(ctx, p.insert, company, day, text, opening); err != nil {
		return fmt.Errorf("opening: store %s: %w", p.Key, err)
	}
	return nil
}

// clearing empties a part, and removing takes one row out of it.
var clearing = map[string]string{
	"accounts":    `DELETE FROM opening_accounts WHERE company_id=$1 AND opening_id=$2`,
	"banks":       `DELETE FROM opening_banks WHERE company_id=$1 AND opening_id=$2`,
	"receivables": `DELETE FROM opening_invoices WHERE company_id=$1 AND opening_id=$2 AND side='ar'`,
	"payables":    `DELETE FROM opening_invoices WHERE company_id=$1 AND opening_id=$2 AND side='ap'`,
	"stock":       `DELETE FROM opening_stock WHERE company_id=$1 AND opening_id=$2`,

	"customer_advances": `DELETE FROM opening_advances WHERE company_id=$1 AND opening_id=$2 AND side='ar'`,
	"supplier_advances": `DELETE FROM opening_advances WHERE company_id=$1 AND opening_id=$2 AND side='ap'`,

	"assets": `DELETE FROM opening_assets WHERE company_id=$1 AND opening_id=$2`,
	"leave":  `DELETE FROM opening_leave WHERE company_id=$1 AND opening_id=$2`,
}

var removing = map[string]string{
	"accounts":    `DELETE FROM opening_accounts WHERE company_id=$1 AND opening_id=$2 AND id=$3`,
	"banks":       `DELETE FROM opening_banks WHERE company_id=$1 AND opening_id=$2 AND id=$3`,
	"receivables": `DELETE FROM opening_invoices WHERE company_id=$1 AND opening_id=$2 AND side='ar' AND id=$3`,
	"payables":    `DELETE FROM opening_invoices WHERE company_id=$1 AND opening_id=$2 AND side='ap' AND id=$3`,
	"stock":       `DELETE FROM opening_stock WHERE company_id=$1 AND opening_id=$2 AND id=$3`,

	"customer_advances": `DELETE FROM opening_advances WHERE company_id=$1 AND opening_id=$2 AND side='ar' AND id=$3`,
	"supplier_advances": `DELETE FROM opening_advances WHERE company_id=$1 AND opening_id=$2 AND side='ap' AND id=$3`,

	"assets": `DELETE FROM opening_assets WHERE company_id=$1 AND opening_id=$2 AND id=$3`,
	"leave":  `DELETE FROM opening_leave WHERE company_id=$1 AND opening_id=$2 AND id=$3`,
}
