/**
 * Odyssey ERP - POS Cashier Terminal Application
 * Follows frontend-standards and state-driven architecture.
 */

(function () {
    'use strict';

    // State
    const state = {
        catalog: [],
        categories: [],
        activeCategory: null,
        searchQuery: '',
        cart: [],
        terminals: [],
        warehouses: [],
        terminal: null, // the one this cashier has open
        cashier: { id: 0, name: '', manages: false },
        company: { id: 0, name: '' },
        currency: 'IDR',
        pending: null, // a ticket whose payment has no known outcome yet
        heldOrders: [],
        payment: {
            method: 'CASH',
            tenderedCents: 0
        },
        activeTicket: null,
        soundMuted: false
    };

    const CART_STORAGE_KEY = 'odyssey.pos.draft_cart';
    const HELD_STORAGE_KEY = 'odyssey.pos.held_orders';
    const PENDING_STORAGE_KEY = 'odyssey.pos.pending_sale';

    // Audio effects via Web Audio API (no external asset dependencies)
    const audio = {
        ctx: null,
        init() {
            if (!this.ctx && (window.AudioContext || window.webkitAudioContext)) {
                this.ctx = new (window.AudioContext || window.webkitAudioContext)();
            }
        },
        beep(freq = 800, duration = 0.08, type = 'sine') {
            if (state.soundMuted) return;
            try {
                this.init();
                if (!this.ctx) return;
                const osc = this.ctx.createOscillator();
                const gain = this.ctx.createGain();
                osc.type = type;
                osc.frequency.setValueAtTime(freq, this.ctx.currentTime);
                gain.gain.setValueAtTime(0.15, this.ctx.currentTime);
                gain.gain.exponentialRampToValueAtTime(0.001, this.ctx.currentTime + duration);
                osc.connect(gain);
                gain.connect(this.ctx.destination);
                osc.start();
                osc.stop(this.ctx.currentTime + duration);
            } catch (_) {}
        },
        success() {
            this.beep(880, 0.1);
            setTimeout(() => this.beep(1320, 0.15), 100);
        },
        error() {
            this.beep(300, 0.2, 'square');
        }
    };

    // Currency Formatter
    function formatMoney(cents, currency = state.currency) {
        const amount = (cents || 0) / 100;
        if (currency === 'IDR') {
            return 'Rp ' + amount.toLocaleString('id-ID', { minimumFractionDigits: 0, maximumFractionDigits: 0 });
        }
        return new Intl.NumberFormat('en-US', { style: 'currency', currency: currency || 'USD' }).format(amount);
    }

    // Names come from product data; they are text, never markup.
    function esc(value) {
        const span = document.createElement('span');
        span.textContent = value == null ? '' : String(value);
        return span.innerHTML.replace(/"/g, '&quot;');
    }

    // Sends JSON and returns the answer, or throws what the server says. An error
    // without a status means that the outcome is not known.
    async function send(path, payload) {
        const res = await fetch(path, {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrfToken() },
            body: JSON.stringify(payload)
        });
        if (!res.ok) {
            const text = (await res.text()).trim();
            const error = new Error(text || `Permintaan ditolak (${res.status})`);
            error.status = res.status;
            throw error;
        }
        return res.json();
    }

    function csrfToken() {
        return document.querySelector('meta[name="csrf-token"]')?.content || '';
    }

    // Local Storage Persistence
    function saveCartLocal() {
        try {
            localStorage.setItem(CART_STORAGE_KEY, JSON.stringify(state.cart));
        } catch (_) {}
    }

    function loadCartLocal() {
        try {
            const raw = localStorage.getItem(CART_STORAGE_KEY);
            if (raw) {
                const parsed = JSON.parse(raw);
                if (Array.isArray(parsed)) state.cart = parsed;
            }
            const rawHeld = localStorage.getItem(HELD_STORAGE_KEY);
            if (rawHeld) {
                const parsedHeld = JSON.parse(rawHeld);
                if (Array.isArray(parsedHeld)) state.heldOrders = parsedHeld;
            }
            state.pending = JSON.parse(localStorage.getItem(PENDING_STORAGE_KEY) || 'null');
        } catch (_) {}
    }

    // Prices and taxes are those of the catalog, also for what was put into a cart
    // before it was loaded. What is no longer sold is taken out.
    function reprice(cart) {
        return cart
            .map(item => ({ ...item, product: state.catalog.find(p => p.id === item.product.id) }))
            .filter(item => item.product);
    }

    // Catalog & Session Loader
    async function loadCatalog() {
        const res = await fetch('/pos/catalog', { credentials: 'same-origin', headers: { Accept: 'application/json' } }).catch(() => null);
        if (!res || !res.ok) {
            alert('Katalog tidak dapat dimuat. Muat ulang halaman ini.');
            return;
        }
        const data = await res.json();
        state.catalog = data.products || [];
        state.categories = data.categories || [];
        state.terminals = data.terminals || [];
        state.warehouses = data.warehouses || [];
        state.cashier = data.cashier;
        state.company = data.company;
        state.currency = data.currency;
        state.terminal = state.terminals.find(t => t.session_id && t.cashier_id === state.cashier.id) || null;
        state.cart = reprice(state.cart);
        state.heldOrders.forEach(order => { order.cart = reprice(order.cart); });

        renderHeader();
        renderCategories();
        renderProducts();
        renderCart();
        if (!state.terminal) openSessionModal();
    }

    // Opening and closing the till
    function openSessionModal() {
        const list = document.getElementById('posTerminalList');
        list.innerHTML = state.terminals.length === 0
            ? '<p class="pos-form-label">Belum ada terminal. Pengelola dapat membuatnya di bawah.</p>'
            : state.terminals.map(t => `
                <div class="pos-terminal-row">
                    <div><strong>${esc(t.code)}</strong> ${esc(t.name)}${t.session_id ? `<br><small>Dipakai ${esc(t.cashier)}</small>` : ''}</div>
                    ${t.session_id
                        ? (state.cashier.manages ? `<button class="btn pos-action-btn" data-close-session="${t.session_id}" data-cashier="${esc(t.cashier)}">Tutup sesi</button>` : '')
                        : `<button class="btn pos-action-btn" data-open-terminal="${t.id}">Buka</button>`}
                </div>`).join('');
        document.getElementById('posNewTerminal').hidden = !state.cashier.manages;
        document.getElementById('posNewTerminalWarehouse').innerHTML = '<option value="">Tanpa gudang (stok tidak berkurang)</option>'
            + state.warehouses.map(w => `<option value="${w.id}">${esc(w.name)}</option>`).join('');
        document.getElementById('posSessionModal').classList.add('is-open');
    }

    async function openTerminal(id) {
        const float = Number(document.getElementById('posOpeningFloat').value || 0);
        try {
            await send(`/pos/terminals/${id}/open`, { opening_float: float });
            closeModals();
        } catch (err) {
            alert(err.message);
        }
        await loadCatalog();
    }

    async function createTerminal() {
        const warehouse = document.getElementById('posNewTerminalWarehouse').value;
        try {
            await send('/pos/terminals', {
                code: document.getElementById('posNewTerminalCode').value.trim(),
                name: document.getElementById('posNewTerminalName').value.trim(),
                warehouse_id: warehouse ? Number(warehouse) : null
            });
        } catch (err) {
            alert(err.message);
        }
        await loadCatalog();
    }

    async function closeSession(sessionID, cashier) {
        const counted = prompt(`Uang tunai di laci ${cashier || ''} (hasil hitung):`);
        if (counted === null || counted.trim() === '' || Number.isNaN(Number(counted))) return;
        try {
            const closed = await send(`/pos/sessions/${sessionID}/close`, { closing_amount: Number(counted) });
            const variance = closed.variance_cents || 0;
            alert(`Seharusnya ${formatMoney(closed.expected_cents)}, dihitung ${formatMoney(closed.closing_cents)}. Selisih ${variance < 0 ? '-' : ''}${formatMoney(Math.abs(variance))}.`);
        } catch (err) {
            alert(err.message);
        }
        await loadCatalog();
    }

    // Recent tickets, which a manager can refund
    async function openTicketsModal() {
        const res = await fetch('/pos/tickets/recent', { credentials: 'same-origin', headers: { Accept: 'application/json' } }).catch(() => null);
        const tickets = res && res.ok ? await res.json() : [];
        const refundable = t => state.cashier.manages && (t.status === 'COMPLETED' || (t.status === 'DRAFT' && t.paid_cents > 0));
        document.getElementById('posTicketList').innerHTML = tickets.length === 0
            ? '<p class="pos-form-label">Belum ada tiket.</p>'
            : tickets.map(t => `
                <div class="pos-terminal-row">
                    <div><strong>${esc(t.number)}</strong><br><small>${esc(new Date(t.created_at).toLocaleString('id-ID'))} · ${esc(t.status)}</small></div>
                    <div>${formatMoney(t.total_cents)} ${refundable(t) ? `<button class="btn pos-action-btn" data-refund="${t.id}">Refund</button>` : ''}</div>
                </div>`).join('');
        document.getElementById('posTicketsModal').classList.add('is-open');
    }

    async function refundTicket(id) {
        const reason = prompt('Alasan pengembalian uang:');
        if (!reason || !reason.trim()) return;
        try {
            await send(`/pos/tickets/${id}/refund`, { reason: reason.trim() });
        } catch (err) {
            alert(err.message);
        }
        await openTicketsModal();
    }

    // Render Header Info & Digital Clock
    function renderHeader() {
        const elTerminal = document.getElementById('posTerminalBadge');
        if (elTerminal) elTerminal.textContent = state.terminal ? `${state.terminal.code} - ${state.terminal.name}` : 'Kasir belum dibuka';
        document.getElementById('posSessionBtn').textContent = state.terminal ? 'Tutup kasir' : 'Buka kasir';

        const elCashier = document.getElementById('posCashierName');
        if (elCashier) elCashier.textContent = state.cashier.name;

        const elCompany = document.getElementById('posCompanyName');
        if (elCompany) elCompany.textContent = state.company.name;
    }

    function updateClock() {
        const clockEl = document.getElementById('posClock');
        if (!clockEl) return;
        const now = new Date();
        clockEl.textContent = now.toLocaleTimeString('id-ID', { hour: '2-digit', minute: '2-digit', second: '2-digit' });
    }

    // Render Categories
    function renderCategories() {
        const container = document.getElementById('posCategoryList');
        if (!container) return;

        const allActive = state.activeCategory === null ? 'is-active' : '';
        let html = `<button class="pos-chip ${allActive}" data-cat-id="all">Semua Produk</button>`;

        state.categories.forEach(cat => {
            const active = state.activeCategory === cat.id ? 'is-active' : '';
            html += `<button class="pos-chip ${active}" data-cat-id="${cat.id}">${esc(cat.name)}</button>`;
        });

        container.innerHTML = html;
    }

    // Render Products Grid
    function renderProducts() {
        const grid = document.getElementById('posProductGrid');
        if (!grid) return;

        let filtered = state.catalog;

        if (state.activeCategory !== null) {
            filtered = filtered.filter(p => p.category_id === state.activeCategory);
        }

        if (state.searchQuery.trim()) {
            const q = state.searchQuery.toLowerCase().trim();
            filtered = filtered.filter(p =>
                (p.name && p.name.toLowerCase().includes(q)) ||
                (p.sku && p.sku.toLowerCase().includes(q)) ||
                (p.barcode && p.barcode.toLowerCase().includes(q))
            );
        }

        if (filtered.length === 0) {
            grid.innerHTML = `
                <div style="grid-column: 1 / -1; text-align: center; padding: 3rem 1rem; color: var(--pos-text-muted);">
                    <svg width="48" height="48" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" style="margin-bottom:0.5rem; opacity:0.5;"><circle cx="11" cy="11" r="8"/><line x1="21" y1="21" x2="16.65" y2="16.65"/></svg>
                    <p style="margin:0; font-weight: 500;">Tidak ada produk yang cocok</p>
                    <small>Coba gunakan kata kunci atau kode barcode lain</small>
                </div>
            `;
            return;
        }

        grid.innerHTML = filtered.map(p => `
            <button type="button" class="pos-card" data-product-id="${p.id}">
                <span>
                    <span class="pos-card__category">${esc(p.category_name || 'Umum')}</span>
                    <span class="pos-card__title">${esc(p.name)}</span>
                    <span class="pos-card__sku">${esc(p.sku)}</span>
                </span>
                <span class="pos-card__footer">
                    <span class="pos-card__price">${formatMoney(p.price_cents)}</span>
                    <span class="pos-card__badge">${p.tax_basis_points === null ? 'tanpa pajak' : esc(p.unit || 'pcs')}</span>
                </span>
            </button>
        `).join('');
    }

    // Cart Calculation. The server decides; this is the same sum for the screen.
    function calculateTotals() {
        let subtotalCents = 0;
        let taxCents = 0;
        state.cart.forEach(item => {
            const net = item.quantity * item.product.price_cents;
            subtotalCents += net;
            taxCents += Math.floor((net * (item.product.tax_basis_points || 0) + 5000) / 10000);
        });
        return { subtotalCents, taxCents, totalCents: subtotalCents + taxCents };
    }

    // Render Cart
    function renderCart() {
        const container = document.getElementById('posCartItems');
        const countBadge = document.getElementById('posCartCount');
        const payBtn = document.getElementById('posPayBtn');

        const { subtotalCents, taxCents, totalCents } = calculateTotals();

        const totalItems = state.cart.reduce((sum, item) => sum + item.quantity, 0);
        if (countBadge) countBadge.textContent = String(totalItems);

        document.getElementById('posSubtotal').textContent = formatMoney(subtotalCents);
        document.getElementById('posTax').textContent = formatMoney(taxCents);
        document.getElementById('posTotal').textContent = formatMoney(totalCents);

        if (payBtn) {
            payBtn.disabled = state.cart.length === 0 || !state.terminal;
            payBtn.innerHTML = `
                <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5"><polyline points="20 6 9 17 4 12"/></svg>
                <span>Bayar ${formatMoney(totalCents)} [F9]</span>
            `;
        }

        if (state.cart.length === 0) {
            container.innerHTML = `
                <div class="pos-cart-empty">
                    <svg width="48" height="48" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5"><circle cx="9" cy="21" r="1"/><circle cx="20" cy="21" r="1"/><path d="M1 1h4l2.68 13.39a2 2 0 0 0 2 1.61h9.72a2 2 0 0 0 2-1.61L23 6H6"/></svg>
                    <p style="margin: 0; font-weight: 500;">Keranjang Masih Kosong</p>
                    <small>Klik produk atau pindai barcode untuk menambahkan item</small>
                </div>
            `;
            saveCartLocal();
            return;
        }

        container.innerHTML = state.cart.map((item, index) => {
            const lineTotal = item.quantity * item.product.price_cents;
            return `
                <div class="pos-cart-item" data-index="${index}">
                    <div class="pos-cart-item__top">
                        <div>
                            <div class="pos-cart-item__name">${esc(item.product.name)}</div>
                            <div class="pos-cart-item__price">${formatMoney(item.product.price_cents)} / ${esc(item.product.unit || 'pcs')}</div>
                        </div>
                        <div class="pos-cart-item__total">${formatMoney(lineTotal)}</div>
                    </div>
                    <div class="pos-cart-item__bottom">
                        <div class="pos-stepper">
                            <button class="pos-stepper-btn" data-action="dec" data-index="${index}">−</button>
                            <span class="pos-stepper-val">${item.quantity}</span>
                            <button class="pos-stepper-btn" data-action="inc" data-index="${index}">+</button>
                        </div>
                        <button class="pos-item-del" data-action="del" data-index="${index}" title="Hapus Item">
                            <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="3 6 5 6 21 6"/><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"/></svg>
                        </button>
                    </div>
                </div>
            `;
        }).join('');

        saveCartLocal();
    }

    // Cart Operations
    function addToCart(product) {
        if (!product) return;
        if (product.tax_basis_points === null) {
            audio.error();
            alert(`${product.name} belum memiliki pajak. Pilih pajaknya di data produk, 0% bila tidak kena pajak.`);
            return;
        }
        const existing = state.cart.find(item => item.product.id === product.id);
        if (existing) {
            existing.quantity += 1;
        } else {
            state.cart.push({
                product,
                quantity: 1
            });
        }
        audio.beep(900, 0.06);
        renderCart();
    }

    function updateItemQty(index, delta) {
        if (!state.cart[index]) return;
        state.cart[index].quantity += delta;
        if (state.cart[index].quantity <= 0) {
            state.cart.splice(index, 1);
        }
        audio.beep(800, 0.05);
        renderCart();
    }

    function removeItem(index) {
        if (!state.cart[index]) return;
        state.cart.splice(index, 1);
        renderCart();
    }

    function clearCart() {
        if (state.cart.length === 0) return;
        if (confirm('Kosongkan keranjang belanja?')) {
            state.cart = [];
            renderCart();
        }
    }

    // Scan Barcode Logic
    function handleBarcodeScanned(code) {
        const clean = code.trim().toLowerCase();
        if (!clean) return;

        const found = state.catalog.find(p =>
            (p.barcode && p.barcode.toLowerCase() === clean) ||
            (p.sku && p.sku.toLowerCase() === clean)
        );

        if (found) {
            addToCart(found);
            const scannerInput = document.getElementById('posScannerInput');
            if (scannerInput) scannerInput.value = '';
        } else {
            audio.error();
            alert(`Produk dengan kode "${code}" tidak ditemukan!`);
        }
    }

    // Hold & Resume Orders
    function holdOrder() {
        if (state.cart.length === 0) {
            alert('Keranjang kosong, tidak ada order untuk ditunda.');
            return;
        }
        const order = {
            id: 'HOLD-' + Date.now().toString().slice(-6),
            time: new Date().toLocaleTimeString('id-ID'),
            cart: [...state.cart],
            totalCents: calculateTotals().totalCents
        };
        state.heldOrders.push(order);
        state.cart = [];
        try {
            localStorage.setItem(HELD_STORAGE_KEY, JSON.stringify(state.heldOrders));
        } catch (_) {}
        renderCart();
        audio.beep(750, 0.1);
        alert(`Order ${order.id} berhasil ditunda.`);
    }

    function openHeldOrdersModal() {
        const modal = document.getElementById('posHeldModal');
        const list = document.getElementById('posHeldList');
        if (!modal || !list) return;

        if (state.heldOrders.length === 0) {
            list.innerHTML = '<p style="text-align:center; color:var(--pos-text-muted); padding: 2rem;">Tidak ada order yang sedang ditunda.</p>';
        } else {
            list.innerHTML = state.heldOrders.map((h, i) => `
                <div style="display:flex; justify-content:space-between; align-items:center; padding:0.75rem; border:1px solid var(--pos-border); border-radius:8px; margin-bottom:0.5rem;">
                    <div>
                        <strong>${h.id}</strong> - <small>${h.time}</small>
                        <div style="color:var(--pos-text-muted); font-size:0.85rem;">${h.cart.length} item · ${formatMoney(h.totalCents)}</div>
                    </div>
                    <button class="pos-action-btn" data-resume-index="${i}" style="height:32px; padding:0 0.75rem;">Lanjutkan</button>
                </div>
            `).join('');
        }
        modal.classList.add('is-open');
    }

    function resumeHeldOrder(index) {
        if (!state.heldOrders[index]) return;
        if (state.cart.length > 0 && !confirm('Ganti keranjang aktif dengan order yang ditunda?')) return;
        state.cart = state.heldOrders[index].cart;
        state.heldOrders.splice(index, 1);
        try {
            localStorage.setItem(HELD_STORAGE_KEY, JSON.stringify(state.heldOrders));
        } catch (_) {}
        renderCart();
        closeModals();
        audio.beep(900, 0.08);
    }

    // Payment Modal & Calculations
    function openPaymentModal() {
        const { totalCents } = calculateTotals();
        if (totalCents <= 0) return;

        state.payment.method = 'CASH';
        state.payment.tenderedCents = totalCents;

        document.getElementById('posPayTotalDisplay').textContent = formatMoney(totalCents);
        const tenderInput = document.getElementById('posTenderInput');
        if (tenderInput) {
            tenderInput.value = (totalCents / 100).toString();
        }

        updateChangeDisplay();
        renderPaymentMethods();

        const modal = document.getElementById('posPaymentModal');
        if (modal) {
            modal.classList.add('is-open');
            setTimeout(() => {
                if (tenderInput) tenderInput.focus();
            }, 100);
        }
    }

    function updateChangeDisplay() {
        const { totalCents } = calculateTotals();
        const tendered = state.payment.tenderedCents;
        const change = Math.max(0, tendered - totalCents);

        const changeEl = document.getElementById('posChangeDisplay');
        if (changeEl) changeEl.textContent = formatMoney(change);

        const submitBtn = document.getElementById('posConfirmPayBtn');
        if (submitBtn) {
            if (state.payment.method === 'CASH') {
                submitBtn.disabled = tendered < totalCents;
            } else {
                submitBtn.disabled = false;
            }
        }
    }

    function renderPaymentMethods() {
        document.querySelectorAll('.pos-pm-btn').forEach(btn => {
            btn.classList.toggle('is-active', btn.dataset.method === state.payment.method);
        });

        const cashSection = document.getElementById('posCashSection');
        if (cashSection) {
            cashSection.hidden = state.payment.method !== 'CASH';
        }
    }

    // One ticket and one payment key until the outcome is known: pressing again
    // after a lost answer asks for the same payment and does not sell twice.
    function rememberPending(pending) {
        state.pending = pending;
        try {
            if (pending) localStorage.setItem(PENDING_STORAGE_KEY, JSON.stringify(pending));
            else localStorage.removeItem(PENDING_STORAGE_KEY);
        } catch (_) {}
    }

    async function processTransaction() {
        const { totalCents } = calculateTotals();
        if (totalCents <= 0 || state.cart.length === 0 || !state.terminal) return;
        if (state.payment.method === 'CASH' && state.payment.tenderedCents < totalCents) return;

        const confirmBtn = document.getElementById('posConfirmPayBtn');
        if (confirmBtn.disabled) return;
        confirmBtn.disabled = true;
        confirmBtn.textContent = 'Memproses...';

        const lines = state.cart.map(item => ({
            product_id: item.product.id,
            quantity: item.quantity,
            unit_price_cents: item.product.price_cents
        }));
        const contents = JSON.stringify([state.terminal.session_id, lines]);
        try {
            if (!state.pending || state.pending.contents !== contents) {
                const ticket = await send('/pos/tickets', { session_id: state.terminal.session_id, lines });
                rememberPending({ contents, ticket, key: `pay-${ticket.id}-${Date.now()}` });
            }
            const { ticket, key } = state.pending;
            await send(`/pos/tickets/${ticket.id}/payments`, {
                method: state.payment.method,
                amount_cents: ticket.total_cents,
                reference: ticket.number,
                idempotency_key: key
            });
            const tendered = state.payment.method === 'CASH' ? state.payment.tenderedCents : ticket.total_cents;
            audio.success();
            showReceiptModal({
                ticketNumber: ticket.number,
                date: new Date().toLocaleString('id-ID'),
                cashier: state.cashier.name,
                terminal: state.terminal.name,
                company: state.company.name,
                items: [...state.cart],
                subtotal: ticket.subtotal_cents,
                tax: ticket.tax_cents,
                total: ticket.total_cents,
                tendered,
                change: Math.max(0, tendered - ticket.total_cents),
                method: state.payment.method
            });
            rememberPending(null);
            state.cart = [];
            saveCartLocal();
            renderCart();
        } catch (err) {
            audio.error();
            alert(err.status ? err.message : 'Sambungan terputus. Tekan Konfirmasi sekali lagi; pembayaran yang sama tidak dicatat dua kali.');
            if (err.status === 409) {
                closeModals();
                await loadCatalog();
            }
        } finally {
            confirmBtn.disabled = false;
            confirmBtn.textContent = 'Konfirmasi & Cetak Struk [Enter]';
        }
    }

    // Receipt Modal & Thermal Printer Layout
    function showReceiptModal(data) {
        closeModals();
        state.activeTicket = data;

        const modal = document.getElementById('posReceiptModal');
        const preview = document.getElementById('posReceiptPreview');
        const printContainer = document.getElementById('posReceiptPrint');

        const lineItemsText = data.items.map(i => {
            const lTotal = (i.quantity * i.product.price_cents) / 100;
            return `${i.product.name.slice(0, 18).padEnd(18)} ${String(i.quantity).padStart(2)}x ${lTotal.toLocaleString('id-ID').padStart(9)}`;
        }).join('\n');

        const receiptText = `
========================================
             ${data.company.toUpperCase()}
           ${data.terminal}
========================================
No. Transaksi : ${data.ticketNumber}
Waktu         : ${data.date}
Kasir         : ${data.cashier}
----------------------------------------
ITEM                QTY    TOTAL (IDR)
----------------------------------------
${lineItemsText}
----------------------------------------
Subtotal          : ${formatMoney(data.subtotal)}
Pajak             : ${formatMoney(data.tax)}
TOTAL             : ${formatMoney(data.total)}
----------------------------------------
Pembayaran (${data.method}): ${formatMoney(data.tendered)}
Kembalian         : ${formatMoney(data.change)}
========================================
   Terima Kasih Atas Kunjungan Anda!
========================================
        `.trim();

        if (preview) preview.textContent = receiptText;
        if (printContainer) printContainer.textContent = receiptText;

        if (modal) modal.classList.add('is-open');
    }

    function closeModals() {
        document.querySelectorAll('.pos-modal-backdrop').forEach(m => m.classList.remove('is-open'));
    }

    // Event Delegation & Global Handlers
    function setupEventListeners() {
        // Digital Clock
        setInterval(updateClock, 1000);
        updateClock();

        // Search bar
        const searchInput = document.getElementById('posScannerInput');
        if (searchInput) {
            searchInput.addEventListener('input', e => {
                state.searchQuery = e.target.value;
                renderProducts();
            });

            searchInput.addEventListener('keydown', e => {
                if (e.key === 'Enter') {
                    e.preventDefault();
                    handleBarcodeScanned(e.target.value);
                }
            });
        }

        // Category clicks
        document.getElementById('posCategoryList')?.addEventListener('click', e => {
            const btn = e.target.closest('[data-cat-id]');
            if (!btn) return;
            const catId = btn.dataset.catId;
            state.activeCategory = catId === 'all' ? null : Number(catId);
            renderCategories();
            renderProducts();
        });

        // Product grid clicks
        document.getElementById('posProductGrid')?.addEventListener('click', e => {
            const card = e.target.closest('[data-product-id]');
            if (!card) return;
            const id = Number(card.dataset.productId);
            const product = state.catalog.find(p => p.id === id);
            if (product) addToCart(product);
        });

        // Cart item actions
        document.getElementById('posCartItems')?.addEventListener('click', e => {
            const btn = e.target.closest('[data-action]');
            if (!btn) return;
            const action = btn.dataset.action;
            const index = Number(btn.dataset.index);

            if (action === 'inc') updateItemQty(index, 1);
            else if (action === 'dec') updateItemQty(index, -1);
            else if (action === 'del') removeItem(index);
        });

        // Pay button
        document.getElementById('posPayBtn')?.addEventListener('click', openPaymentModal);

        // Clear cart button
        document.getElementById('posClearCartBtn')?.addEventListener('click', clearCart);

        // Hold order buttons
        document.getElementById('posHoldBtn')?.addEventListener('click', holdOrder);
        document.getElementById('posResumeHeldBtn')?.addEventListener('click', openHeldOrdersModal);
        document.getElementById('posHeldList')?.addEventListener('click', e => {
            const btn = e.target.closest('[data-resume-index]');
            if (btn) resumeHeldOrder(Number(btn.dataset.resumeIndex));
        });

        // Opening and closing the till, terminals and refunds
        document.getElementById('posTerminalList')?.addEventListener('click', e => {
            const open = e.target.closest('[data-open-terminal]');
            if (open) openTerminal(Number(open.dataset.openTerminal));
            const close = e.target.closest('[data-close-session]');
            if (close) closeSession(Number(close.dataset.closeSession), close.dataset.cashier);
        });
        document.getElementById('posNewTerminalBtn')?.addEventListener('click', createTerminal);
        document.getElementById('posSessionBtn')?.addEventListener('click', () => {
            if (state.terminal) closeSession(state.terminal.session_id, state.cashier.name);
            else openSessionModal();
        });
        document.getElementById('posTicketsBtn')?.addEventListener('click', openTicketsModal);
        document.getElementById('posTicketList')?.addEventListener('click', e => {
            const btn = e.target.closest('[data-refund]');
            if (btn) refundTicket(Number(btn.dataset.refund));
        });

        // Modal Close buttons
        document.querySelectorAll('[data-modal-close]').forEach(btn => {
            btn.addEventListener('click', closeModals);
        });

        // Payment Method Selector
        document.querySelectorAll('.pos-pm-btn').forEach(btn => {
            btn.addEventListener('click', () => {
                state.payment.method = btn.dataset.method;
                renderPaymentMethods();
                updateChangeDisplay();
            });
        });

        // Cash presets
        document.querySelectorAll('[data-preset]').forEach(btn => {
            btn.addEventListener('click', () => {
                const { totalCents } = calculateTotals();
                const val = btn.dataset.preset;
                if (val === 'exact') {
                    state.payment.tenderedCents = totalCents;
                } else {
                    state.payment.tenderedCents = Number(val) * 100;
                }
                const input = document.getElementById('posTenderInput');
                if (input) input.value = (state.payment.tenderedCents / 100).toString();
                updateChangeDisplay();
            });
        });

        // Tender input
        document.getElementById('posTenderInput')?.addEventListener('input', e => {
            const val = parseFloat(e.target.value) || 0;
            state.payment.tenderedCents = Math.round(val * 100);
            updateChangeDisplay();
        });

        // Submit Payment
        document.getElementById('posConfirmPayBtn')?.addEventListener('click', processTransaction);

        // Print receipt
        document.getElementById('posPrintBtn')?.addEventListener('click', () => {
            window.print();
        });

        // New Sale from receipt modal
        document.getElementById('posNewSaleBtn')?.addEventListener('click', () => {
            closeModals();
            document.getElementById('posScannerInput')?.focus();
        });

        // Fullscreen Toggle
        document.getElementById('posFullscreenBtn')?.addEventListener('click', () => {
            if (!document.fullscreenElement) {
                document.documentElement.requestFullscreen().catch(() => {});
            } else {
                document.exitFullscreen().catch(() => {});
            }
        });

        // Theme Toggle (integrated with Odyssey theme system)
        document.getElementById('posThemeToggleBtn')?.addEventListener('click', () => {
            const isDark = document.documentElement.getAttribute('data-theme') === 'dark';
            const next = isDark ? 'light' : 'dark';
            if (next === 'dark') {
                document.documentElement.setAttribute('data-theme', 'dark');
            } else {
                document.documentElement.removeAttribute('data-theme');
            }
            try {
                localStorage.setItem('odyssey.theme', next);
                const token = csrfToken();
                if (token) {
                    const body = new URLSearchParams();
                    body.append('theme', next);
                    body.append('csrf_token', token);
                    fetch('/settings', {
                        method: 'POST',
                        headers: {
                            'Content-Type': 'application/x-www-form-urlencoded',
                            'X-CSRF-Token': token,
                            'Accept': 'application/json'
                        },
                        body: body.toString(),
                        credentials: 'same-origin'
                    }).catch(() => {});
                }
            } catch (_) {}
        });

        // Keyboard Shortcuts
        document.addEventListener('keydown', e => {
            // Ignore if active inside an input (unless specific hotkey)
            if (e.key === 'Escape') {
                closeModals();
                return;
            }

            if (e.key === 'F2') {
                e.preventDefault();
                document.getElementById('posScannerInput')?.focus();
                return;
            }

            if (e.key === 'F4') {
                e.preventDefault();
                clearCart();
                return;
            }

            if (e.key === 'F8') {
                e.preventDefault();
                holdOrder();
                return;
            }

            if (e.key === 'F9') {
                e.preventDefault();
                const payModal = document.getElementById('posPaymentModal');
                if (payModal && payModal.classList.contains('is-open')) {
                    processTransaction();
                } else {
                    openPaymentModal();
                }
                return;
            }

            if (e.ctrlKey && e.key.toLowerCase() === 'n') {
                e.preventDefault();
                closeModals();
                document.getElementById('posScannerInput')?.focus();
            }
        });
    }

    // Initialize POS
    document.addEventListener('DOMContentLoaded', () => {
        loadCartLocal();
        setupEventListeners();
        loadCatalog();
    });

})();
