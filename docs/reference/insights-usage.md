# Panduan Finance Insights

Halaman `/insights` menyediakan perbandingan Net dan Revenue dalam rentang waktu bulanan.

## Filter Awal
- **from** dan **to** (`YYYY-MM`): default 12 bulan terakhir jika tidak diisi.
- **company_id** dan **branch_id**: opsional, mengikuti akses user.

## Catatan Implementasi
- Grafik menggunakan renderer SVG multi-seri tanpa dependensi JS.
- Data dibaca langsung dari jurnal melalui view `monthly_results`, dan disimpan hingga sepuluh menit.
- Respons fallback "no data" apabila tidak ada catatan pada rentang yang diminta.

The current route and export surface is maintained in the
[reporting catalog](reporting-catalog.md).
