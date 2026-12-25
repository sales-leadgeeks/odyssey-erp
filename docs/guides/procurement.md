# Procurement Operations

## Tujuan
Menjamin alur pengadaan PR → PO → GRN → AP berjalan konsisten, terdokumentasi, dan dapat diaudit.

## Prasyarat
* Role dengan permission `procurement.edit` dan `inventory.edit` untuk operasi create/post.
* Master data (produk, supplier, gudang) sudah tersedia.
* Session CSRF aktif via aplikasi web.

## Langkah Operasional
1. **Buat Purchase Request (PR)**
   - Navigasi ke `/procurement/prs` dan isi form PR minimal satu baris.
   - Submit form untuk menyimpan PR dengan status `DRAFT`.
   - Ajukan PR menggunakan endpoint `POST /procurement/prs/{id}/submit` agar status berubah ke `SUBMITTED`.

2. **Konversi ke Purchase Order (PO)**
   - Buka `/procurement/pos` dan isi nomor PR yang akan dikonversi.
   - Sistem menyalin baris PR ke PO baru dengan status `DRAFT`.
   - Gunakan endpoint `POST /procurement/pos/{id}/submit` untuk masuk ke tahap approval.
   - Approver mengeksekusi `POST /procurement/pos/{id}/approve`; approval dicatat di tabel `approvals`.

3. **Terima Barang (GRN)**
   - Form di `/procurement/grns` memungkinkan input gudang, supplier, dan rincian barang.
   - Setelah form tersimpan, status GRN `DRAFT`.
   - Tekan tombol/endpoint `POST /procurement/grns/{id}/post` untuk mem-posting.
   - Posting GRN memanggil service inventory (`PostInbound`) sehingga qty dan biaya persediaan diperbarui.
   - Produk yang dilacak batch wajib memiliki nomor lot; produk serial wajib
     memiliki satu nomor serial untuk setiap unit yang diterima.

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
   - Stock card: `GET /report/stock-card/pdf?warehouse_id=...&product_id=...`.
   - GRN: `GET /report/grn/pdf?number=...`.

## RFQ sourcing foundation

RFQ sourcing is available as a secured, form-encoded backend workflow. A dedicated
SSR workbench is still planned; use the endpoints below from an internal form or
integration with a valid CSRF token.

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

Required permissions are `procurement.rfq.view`, `procurement.rfq.manage`, and
`procurement.rfq.award`. The migration seeds these only for administrator roles.

## Kontrol & Audit
* Semua mutasi inventory menulis log ke `audit_logs` dengan entity `inventory_tx`.
* Approval PO tersimpan di tabel `approvals` dan dapat ditelusur berdasarkan UUID referensi.
* Idempotency key diterapkan pada GRN posting dan transaksi inventory untuk mencegah duplikasi saat retry.
* RFQ issue, bid submission, comparison, award, approval, and generated POs record
  audit entries. Award approval and PO generation are idempotent.

## Troubleshooting
* **Error 403** – pastikan role memiliki permission yang sesuai.
* **Biaya persediaan tidak sesuai** – periksa cost method produk dan baris GRN untuk unit cost yang salah.
* **PDF kosong** – pastikan layanan Gotenberg berjalan dan endpoint `/report/ping` mengembalikan status OK.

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

Kebijakan yang diakhiri tidak berlaku lagi sejak saat itu juga.

**Selisih** diputuskan oleh orang lain daripada yang membuat atau pernah mengisi faktur (izin
`procurement.p2p_exception.resolve`), dengan alasan. Setelah diterima, faktur dapat diposting oleh
yang berizin `finance.ap.post`. Setelah ditolak, perbaiki faktur dan cocokkan lagi. Setiap
pencocokan baru memerlukan keputusan baru. Tombol **Posting** mencocokkan lagi jika faktur atau PO
berubah sejak pencocokan terakhir, atau jika barang yang kurang sudah datang; yang diposting selalu
sama dengan yang dicocokkan.

**Pajak masukan** dibukukan ke akun `ap.invoice.tax_input`, sisanya ke persediaan, GR/IR, atau beban.
Tanpa akun itu faktur yang berpajak tidak dapat diposting. Nota debit mengurangi pajak yang sama;
untuk barang yang dikembalikan sebelum ditagih, nota debit tidak diperlukan dan ditolak.
