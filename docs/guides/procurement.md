# Procurement Operations

## Tujuan
Menjamin alur pengadaan PR → PO → GRN → AP berjalan konsisten, terdokumentasi, dan dapat diaudit.

## Prasyarat
* Role dengan `procurement.edit` untuk permintaan dan pesanan, dan `procurement.receive` untuk penerimaan
  (`v0.10-core`: `procurement.edit` untuk semuanya).
* Master data (produk, supplier, gudang) sudah tersedia.
* Session CSRF aktif via aplikasi web.

## Langkah Operasional
1. **Permintaan pembelian (PR)**, `/procurement/prs`
   - Tulis kode atau nama produk, jumlah, dan untuk apa. **Tambah baris** untuk produk lain. Produk yang dibeli per karton
     dapat ditulis per karton di semua dokumen pembelian: lihat [Units per product](units.md).
   - Permintaan disimpan sebagai draf atas nama yang membuatnya. Tekan **Ajukan** setelah lengkap.
   - Tombol di dasbor persediaan membuat permintaan untuk stok di bawah minimum, per pemasok
     pilihan, dikurangi yang sudah diminta atau dipesan dan belum datang.

2. **Pesanan (PO)**, `/procurement/pos/new`
   - Dari permintaan yang diajukan (**Buat pesanan**) atau tanpa permintaan. Satu permintaan menjadi
     satu pesanan.
   - Isi harga dan pajak setiap baris. Harga terakhir dari pemasok itu diusulkan; pajak mengikuti
     produk kecuali dipilih lain. Tandai pesanan jasa: tidak ada barang yang diterima.
   - Draf dapat diubah atau dibatalkan. **Ajukan** meminta persetujuan menurut kebijakan di
     `/approvals`; nilainya dibandingkan dalam mata uang perusahaan, tanpa pajak. Pesanan tanpa
     harga ditolak.
   - Setelah disetujui: kirim ke pemasok, terima barang, masukkan faktur, atau **Tutup** jika sisanya
     tidak akan datang.
   - Mata uang lain membutuhkan kurs di menu kurs.
   - Profil `v0.10-core` tidak memiliki halaman per pesanan; ajukan dan setujui dari daftar, dan isi
     harganya langsung: pesanan tanpa harga ditolak karena tidak dapat diubah lagi.

3. **Penerimaan barang (GRN)**, `/procurement/grns/new?po_id=…`
   - Pilih pesanan. Yang belum datang diusulkan dengan harga pesanan; isi 0 untuk yang tidak datang.
   - Produk yang dilacak per lot membutuhkan nomor lot (satu baris per lot); produk berseri satu
     nomor seri per unit.
   - Biaya yang dikosongkan adalah harga pesanan; tulis 0 untuk barang gratis. Pesanan lama tanpa harga
     meminta biayanya diisi.
   - Draf yang salah dapat dibatalkan dari halamannya (tidak pada `v0.10-core`); barangnya lalu
     dapat diterima lagi.
   - Periksa, lalu **Posting ke stok**: jumlah dan biaya persediaan bertambah, dalam mata uang
     perusahaan menurut kurs hari penerimaan.
   - Penerimaan memerlukan `procurement.receive`. Orang gudang yang hanya memegang hak itu tidak melihat
     harga; yang berlaku adalah harga pesanan. Role yang dahulu memegang `procurement.edit` mendapat
     keduanya saat upgrade: pisahkan keduanya bila yang memesan tidak boleh mencatat penerimaannya.

4. **Buat Invoice AP**
   - Buka `/finance/ap/invoices/new`, pilih GRN atau PO beserta nomornya, dan isi tanggal jatuh
     tempo. Draf mengambil harga dan tarif pajak dari PO. Dari GRN jumlahnya sama dengan yang
     diterima; dari PO jumlahnya adalah yang belum ditagih.
   - GRN harus berasal dari PO, dan produknya harus ada di PO itu.
   - Draf langsung dicocokkan. Lihat [Pencocokan faktur](#pencocokan-faktur).

5. **Catat Pembayaran**
   - Form `/procurement/ap/payments` mencatat pembayaran terhadap invoice.
   - Jika jumlah bayar ≥ total invoice maka status diubah menjadi `PAID`.

6. **Laporan PDF**
   - Tombol **PDF** di halaman kartu stok dan di halaman penerimaan. Perlu izin `report.view`
     selain izin halamannya. Kartu stok memuat paling banyak 2.000 pergerakan terakhir.
   - Langsung: `GET /report/stock-card/pdf?warehouse_id=...&product_id=...&from=...&to=...` dan
     `GET /report/grn/pdf?number=...`.

## Requests for quotation

`/procurement/rfqs` (not in `v0.10-core`, see below).

1. **Ask.** Start from a submitted purchase request (**Minta penawaran** in the list of requests) or by
   hand: goods, the last day for an answer, terms, and the suppliers. The note of a line goes to the
   suppliers, also one that comes from the purchase request. It is a draft until you send it. Goods whose
   purchase request has been ordered meanwhile can be neither saved in it nor sent; the page names the request.
2. **Send.** Every supplier with an email address gets the request as a PDF without prices, the same way
   as purchase orders. The page names those without an address; the request can be sent again to one
   supplier. Nothing of it changes after that. Suppliers with portal access see it there as well, once it
   was sent; a price that they propose there is shown where the answer is entered.
3. **Enter the answers.** For each supplier: the day, currency, validity, terms, and for each line the
   price and the days of delivery. Leave out what is not offered, or note that the supplier declined.
   An answer can be corrected until the award. Everybody who has written into one is remembered.
4. **Compare.** The offers stand side by side in the currency of the company at the rate of the day, with
   the cheapest marked. An offer whose validity is over does not count. Without a rate for one of the
   currencies nothing is awarded.
5. **Award** once all have answered or the last day is over: everything to one supplier, or line by line.
   Lines without a choice get no supplier; goods that are still needed are requested again. If any choice
   is not the cheapest, a reason is needed. The rates of that day are kept. The award makes, for each supplier, a draft order (and closes the
   purchase request; one that somebody has ordered meanwhile stops the award) or a draft contract with the
   quantity as what was agreed (the purchase request stays open). Both are approved as usual. An order
   whose supplier, currency, price, quantity or goods are changed after that says so next to the request it came from.

| Step | Permission |
| --- | --- |
| See requests | `procurement.rfq.view` |
| Ask, send, enter answers, call off with a reason | `procurement.rfq.manage` |
| Award | `procurement.rfq.award`, and never somebody who has entered an answer to that request |

### Routes for programs in `v0.10-core`

That release has no pages for this. It serves form-encoded routes that answer in JSON and need a valid CSRF
token; other profiles do not serve them.

1. Create an RFQ with `POST /procurement/rfqs`. Provide the company-scoped supplier
   IDs, product lines, RFC3339 response deadline, and optional comparison weights.
   The default weighting is price 50%, lead time 20%, commercial terms 10%, and
   supplier rating 20%.
2. Issue it with `POST /procurement/rfqs/{id}/issue`. The application queues an email
   to each invited supplier that has an email address and freezes the RFQ into
   `ISSUED` status.
3. Record each supplier response with `POST /procurement/rfq-bids`, then submit it
   using `POST /procurement/rfq-bids/{id}/submit`. Bid lines retain original-currency
   prices plus the supplied FX snapshot, tax, freight, MOQ, lead time, and source
   reference.
4. Close the RFQ using `POST /procurement/rfqs/{id}/close`, then create a persisted
   comparison snapshot via `POST /procurement/rfqs/{id}/comparison`.
5. Create a full or split award with `POST /procurement/rfq-awards`, then submit it
   through `POST /procurement/rfq-awards/{id}/submit`. The shared approval engine
   decides the `RFQ_AWARD` request. Approval creates one draft PO per supplier and
   links PO lines back to the award; rejection leaves no POs.

An award that was submitted there and still waits for its approval after an upgrade is decided in
`/approvals` as before. One that was made there and never submitted counts for nothing: the request is
awarded on its page, or called off.

## Kontrol & Audit
* Semua mutasi inventory menulis log ke `audit_logs` dengan entity `inventory_tx`.
* Approval PO tersimpan di tabel `approvals` dan dapat ditelusur berdasarkan UUID referensi.
* Idempotency key diterapkan pada GRN posting dan transaksi inventory untuk mencegah duplikasi saat retry.
* Permintaan penawaran, jawaban, pemenang, kontrak, penerimaan selisih, penilaian pemasok, dan aturan
  pengadaan mencatat siapa dan kapan di `audit_logs`, dalam transaksi yang sama.

## Troubleshooting
* **Error 403** – pastikan role memiliki permission yang sesuai.
* **Biaya persediaan tidak sesuai** – periksa cost method produk dan baris GRN untuk unit cost yang salah.
* **PDF kosong** – pastikan layanan Gotenberg berjalan dan endpoint `/report/ping` mengembalikan status OK.

## Mengembalikan barang ke pemasok

Tersedia di `v0.11-finance` dan `full`.

1. Buka penerimaan barang yang sudah diposting, pilih **Kembalikan barang**, isi jumlah dan alasan.
   Jumlah tidak dapat melebihi sisa penerimaan itu; pengembalian lain yang belum dikonfirmasi
   ikut dihitung.
2. Pilih **Barang sudah keluar** saat barang meninggalkan gudang. Stok berkurang dari lot
   penerimaan itu dengan biaya rata-rata. Akun barang diterima belum ditagih (GR/IR) didebit
   sebesar biaya penerimaan; selisihnya menjadi laba atau rugi penyesuaian stok. Barang yang
   sudah terjual atau ditahan QMS tidak dapat dikembalikan.
3. Jika barang itu sudah difakturkan, pilih **Buat nota debit** pada halaman pengembalian (izin
   `finance.ap.debit_note.create`), lalu posting nota debit itu di utang usaha. Kolom
   **Kredit** pada `/procurement/returns` menunjukkan pengembalian yang belum memiliki nota.

Pengembalian yang belum dikonfirmasi dapat dibatalkan.

## Barang diterima belum ditagih

`/finance/ap/received` (*Diterima belum ditagih*, izin `finance.ap.view`; tidak ada di profil
`v0.10-core`) menunjukkan sisa setiap pesanan, dan setiap penerimaan tanpa pesanan, pada akun
`grn.grir`: yang diterima, diretur, ditagih setelah nota debit, dan dibersihkan. Angkanya berasal dari
buku besar sendiri, sehingga jumlahnya dapat dibandingkan dengan saldo akun di bagian atas; jurnal yang
dibuat dengan tangan tidak milik pesanan mana pun dan ditunjukkan terpisah.

- **Menunggu tagihan**: ada barang yang sudah datang dan belum ditagih. Pada akhir bulan inilah utang
  yang belum ada tagihannya.
- **Menunggu barang atau nota**: yang ditagih lebih banyak daripada yang ada, karena fakturnya datang
  lebih dulu atau barangnya dikembalikan dan nota debitnya belum ada.
- **Selisih**: yang ditagih sama banyak dengan yang ada, tetapi harga atau kursnya lain.
- **Diterima pada akun lain**: pemetaan `grn.grir` diganti di antara penerimaan dan tagihan. Pindahkan
  nilainya dengan jurnal.

Yang juga berizin `finance.gl.edit` memilih pesanan dan membersihkannya, dengan alasan dan tanggal
jurnal. Sisanya pindah ke akun pemetaan `grn.variance`. Selama perusahaan belum memilih akun itu tidak
ada yang dapat dibersihkan, dan tidak pernah ada yang dibersihkan sendiri oleh program. Pesanan yang
masih menunggu perlu tanda centang bahwa yang ditunggu tidak akan datang. Jika datang juga,
pesanan itu muncul lagi dengan nilai di bawah nol: batalkan pembersihannya. Tanggalnya tidak boleh
sebelum dokumen terakhir pesanan, dan periodenya harus terbuka.

Barang yang datang tanpa pesanan belum dapat ditagih di dalam program; catat tagihan pemasoknya tanpa
penerimaan, dan bersihkan penerimaannya.

## Kontrak pemasok

`/procurement/contracts` (tidak ada di profil `v0.10-core`, yang tetap hanya menjawab program dengan
JSON). Kontrak menyebut pemasok, mata uang, masa berlaku, hari pemberitahuan, dan untuk setiap produk:
harga, mulai jumlah berapa harga itu berlaku, lama pengiriman, jumlah atau nilai yang disepakati, dan
toleransi harga. Dokumen yang ditandatangani disebut dengan nomornya di pustaka dokumen.

| Langkah | Izin (`procurement.contract.*`) |
| --- | --- |
| Melihat | `view` |
| Membuat, mengubah draf, membatalkan draf, membuat versi baru | `create` atau `manage` |
| Mengajukan | `submit` atau `manage` |
| Menyetujui atau mengembalikan dengan alasan | `approve`; bukan siapa pun yang pernah menulis di dalamnya, administrator pun tidak |
| Menarik kembali yang sudah diajukan menjadi draf | `create`, `submit` atau `manage`, juga siapa yang menulisnya |
| Mengakhiri dengan alasan | `terminate` atau `manage` |

Siapa pun yang menyimpan formulir kontrak ikut menulisnya, dan begitu pula yang mencatat jawaban pemasok
yang menjadi kontrak. Bila di perusahaan kecil tidak ada lagi yang boleh memutuskan, kontrak ditarik
kembali dan dibatalkan, lalu satu orang menulis yang baru.

- **Versi baru** menyalin kontrak yang berlaku menjadi draf dengan nomor yang sama. Setelah disetujui,
  versi lama berakhir sehari sebelum versi baru mulai. Jika versi baru diakhiri sebelum mulai, versi lama
  tetap berakhir pada hari itu; halamannya mengatakannya, dan versi lama dapat diberi versi baru lagi.
- **Pesanan** mengambil harga dan hari pengiriman dari kontrak pemasoknya saat produk dipilih, juga jika
  harganya dikosongkan. Jika beberapa kontrak berlaku, yang bermata uang sama dan paling baru mulai
  yang dipakai; harga bertingkat dipilih menurut jumlah produk itu dalam seluruh pesanan.
- **Selisih**: pesanan yang lebih mahal dari harga kontrak ditambah toleransinya, atau dibeli dari
  pemasok lain padahal ada kontrak untuk produk dan jumlah itu, mengatakannya di halamannya. Mata uang
  yang berbeda dibandingkan dalam mata uang perusahaan menurut kurs hari itu.
- **Aturan perusahaan** ada di `/procurement/settings` (izin `approvals.policy.admin`): *jangan
  dibandingkan*, *peringatkan* (bawaan: pesanan disetujui hanya setelah seseorang menerima selisihnya
  dengan alasan), atau *hentikan* (pesanan seperti itu tidak dapat diajukan). Yang menerima selisih
  memerlukan `procurement.variance.approve` dan bukan siapa pun yang pernah menulis atau mengajukan pesanan itu. Aturan
  ini berlaku saat pesanan diajukan; persetujuan ditolak juga dari `/approvals`.
- `/procurement/differences` memuat pesanan yang menunggu selisihnya diterima, dan yang sudah.
- Halaman kontrak menunjukkan berapa dari jumlah atau nilai yang disepakati sudah dipesan, dari semua
  versi. Pesanan dihitung sejak diajukan; yang ditutup dihitung sebanyak yang diterima. Memesan lebih
  dari yang disepakati ditandai dan tidak dicegah.

**Sebelum berakhir**: worker (`procurement:watch`, setiap malam lewat tengah malam Jakarta) memberi tahu
pemegang `procurement.contract.manage` di perusahaan itu tentang kontrak yang berakhir dalam hari
pemberitahuannya, satu kali untuk setiap kontrak dan hari terakhir; kontrak yang sudah ada versi
penggantinya tidak. Kontrak yang hari terakhirnya lewat menjadi *berakhir*.

## Nilai pemasok

`/procurement/scorecards` (tidak ada di profil `v0.10-core`). Pada awal bulan worker membuat satu penilaian
untuk setiap pemasok yang memiliki dokumen pada bulan sebelumnya. Pemasok tanpa dokumen tidak mendapat
penilaian, dan bagian tanpa dokumen tidak mendapat nilai, juga bukan nol.

| Bagian | Dihitung dari | Baik jika |
| --- | --- | --- |
| Tepat waktu dan lengkap | Pesanan barang yang diharapkan pada bulan itu | Semuanya diterima paling lambat hari itu. Pesanan yang baru disetujui setelah hari itu tidak dihitung |
| Tidak ditolak atau dikembalikan | Penerimaan bulan itu | Bagian yang tidak dikembalikan, rata-rata per baris; nol jika pemeriksaan mutu menemukan yang tidak sesuai |
| Harga | Pesanan yang disetujui bulan itu, per baris | Tidak lebih mahal dari kontrak dengan toleransinya, atau tanpa kontrak dari harga terakhir pemasok itu dalam mata uang yang sama. Baris tanpa pembanding tidak dihitung |
| Menjawab permintaan penawaran | Permintaan yang berakhir bulan itu dan dikirim ke pemasok itu | Ada jawaban, juga jika jawabannya tidak, atau harga yang diusulkan di portal. Tanpa email dari program sebelum hari terakhir dan tanpa jawaban tidak dihitung. Email yang diantre dianggap terkirim, juga bila server email kemudian menolaknya |
| Penilaian orang | Nilai 0–100 dengan alasan | — |

Nilai keseluruhan adalah rata-rata bagian yang memiliki nilai menurut bobot perusahaan
(`/procurement/settings`, jumlahnya 100; bawaan 35, 25, 20, 10, 10). Halamannya menyebut setiap dokumen
dan alasannya. Selama masih draf, **Hitung lagi** membaca dokumen sekali lagi, misalnya setelah barang
dikembalikan; penilaian orang tetap. Menilai dan menghitung lagi memerlukan
`procurement.supplier_rating.create`, menerbitkan `procurement.supplier_rating.publish`; `…manage` boleh
keduanya. Yang diterbitkan tidak berubah lagi dan tampil per bulan di halaman pemasok bagi yang boleh
melihat penilaian (`…view`). Penilaian yang dibuat program lewat rilis lama tetap di tabel tetapi tidak
ditampilkan: isinya nol yang tidak pernah diukur.

## Pencocokan faktur

Halaman `/finance/ap/matching/{id}` (tidak ada di profil `v0.10-core`) membandingkan faktur
pemasok dengan PO dan penerimaannya. Isi nomor, jumlah, harga, dan pajak seperti yang tertulis di
faktur pemasok, lalu tekan **Simpan dan cocokkan**.

| Yang dibandingkan | Aturan |
| --- | --- |
| Jumlah | Per produk dalam satu PO: yang ditagih sebelumnya ditambah yang ditagih sekarang tidak melebihi yang dipesan dan yang diterima. Barang yang dikembalikan tidak dihitung sebagai diterima. Jasa tidak perlu diterima. Jika satu produk ada di beberapa baris PO, setiap baris juga hanya sampai jumlahnya sendiri |
| Harga dan tarif pajak | Sama dengan baris PO. Lebih murah juga selisih. PO tanpa harga selalu selisih |
| Nilai faktur | Sama dengan jumlah yang ditagih dikali harga dan pajak PO |

Menagih sebagian boleh; faktur berikutnya mengambil sisanya. Isi 0 untuk barang yang tidak ada di
faktur ini. Faktur bernilai nol tidak dapat diposting.

**Toleransi** diatur di `/finance/ap/matching-policies` (izin `approvals.policy.admin`), untuk satu
pemasok atau semua. Kebijakan pemasok didahulukan, lalu yang terakhir mulai berlaku. Kebijakan baru
menuntut kecocokan tepat, menuntut penerimaan barang, dan tidak memposting sendiri. Tanpa kebijakan
faktur tidak dapat diposting. Kebijakan yang sudah ada sebelum halaman ini tetap memposting faktur
yang cocok secara otomatis; akhiri kebijakan itu dan buat yang baru jika tidak dikehendaki.

Kebijakan yang diakhiri tidak berlaku lagi sejak saat itu juga; faktur yang dicocokkan dengannya
dicocokkan lagi saat diposting.

**Selisih** diputuskan oleh orang lain daripada yang membuat atau pernah mengisi faktur (izin
`procurement.p2p_exception.resolve`), dengan alasan. Setelah diterima, faktur dapat diposting oleh
yang berizin `finance.ap.post`. Setelah ditolak, perbaiki faktur dan cocokkan lagi. Setiap
pencocokan baru memerlukan keputusan baru. Tombol **Posting** mencocokkan lagi jika faktur atau PO
berubah sejak pencocokan terakhir, atau jika barang yang kurang sudah datang; yang diposting selalu
sama dengan yang dicocokkan.

**Pajak masukan** dibukukan ke akun `ap.invoice.tax_input`, sisanya ke persediaan, GR/IR, atau beban.
Tanpa akun itu faktur yang berpajak tidak dapat diposting. Nota debit mengurangi pajak yang sama;
nilainya adalah yang ditagih lebih dari yang disimpan, per baris penerimaan atau, untuk faktur
yang hanya menyebut pesanan, per produk dari pesanan itu. Jika barangnya ditagih pada beberapa
faktur, setiap faktur mendapat nota sendiri. Untuk barang yang dikembalikan sebelum ditagih, nota
debit tidak diperlukan dan ditolak.
