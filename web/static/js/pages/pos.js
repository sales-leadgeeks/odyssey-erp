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
        cartId: '', // told apart from other carts, also in other tabs
        selling: false, // a payment is on its way
        settling: null,
        heldOrders: [],
        payment: {
            method: 'CASH',
            tenderedCents: 0
        },
        activeTicket: null,
        soundMuted: false
    };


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

    function newID() {
        return crypto.randomUUID ? crypto.randomUUID() : `${Date.now()}-${Math.random()}`;
    }

    function readStored(key, fallback) {
        try {
            return JSON.parse(localStorage.getItem(key)) ?? fallback;
        } catch (_) {
            return fallback;
        }
    }

    function store(key, value) {
        try {
            localStorage.setItem(key, JSON.stringify(value));
        } catch (_) {}
    }

    // Sends JSON and returns the answer, or throws what the server says. Only an
    // error that is known means that nothing has happened.
    async function send(path, payload) {
        const res = await fetch(path, {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrfToken() },
            body: JSON.stringify(payload)
        });
        if (!res.ok) {
            let text = (await res.text()).trim();
            try {
                const body = JSON.parse(text);
                text = body.reason ? `Barang ditahan oleh kontrol mutu: ${body.reason}` : body.error;
            } catch (_) {}
            const error = new Error(text || `Permintaan ditolak (${res.status})`);
            error.known = res.status < 500;
            error.status = res.status;
            throw error;
        }
        return res.json();
    }

    function csrfToken() {
        return document.querySelector('meta[name="csrf-token"]')?.content || '';
    }

    // Local Storage Persistence, apart for each company
    function storageKey(name) {
        return `odyssey.pos.${name}.${state.company.id}`;
    }

    function saveCartLocal() {
        store(storageKey('cart'), { id: state.cartId, items: state.cart });
    }

    function loadCartLocal() {
        const cart = readStored(storageKey('cart'), null);
        state.cartId = cart?.id || newID();
        state.cart = Array.isArray(cart?.items) ? cart.items : [];
        let held = readStored(storageKey('held'), null);
        if (!held) { // where an earlier release kept them, for every company
            held = readStored('odyssey.pos.held_orders', []);
            store(storageKey('held'), held);
            try {
                localStorage.removeItem('odyssey.pos.held_orders');
            } catch (_) {}
        }
        state.heldOrders = Array.isArray(held) ? held : [];
    }

    function newCart(items = []) {
        state.cartId = newID();
        state.cart = items;
        renderCart();
    }

    // Prices and taxes are those of the catalog, also for what was put into a cart
    // before it was loaded. What is no longer sold is taken out, and gone tells which.
    function reprice(cart, gone) {
        return cart.map(item => {
            let product = state.catalog.find(p => p.id === item.product.id);
            if (item.unit && !(product?.units || []).some(u => u.name === item.unit)) product = undefined;
            if (!product) gone.add(item.unit ? `${item.product.name} per ${item.unit}` : item.product.name);
            return { ...item, product };
        }).filter(item => item.product);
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
        if (state.company.id !== data.company.id) {
            state.company = data.company;
            loadCartLocal();
        }
        state.currency = data.currency;
        state.terminal = state.terminals.find(t => t.session_id && t.cashier_id === state.cashier.id) || null;
        const gone = new Set();
        state.cart = reprice(state.cart, gone);
        state.heldOrders.forEach(order => { order.cart = reprice(order.cart, gone); });

        renderHeader();
        renderCategories();
        renderProducts();
        renderCart();
        if (gone.size > 0) alert(`Tidak dijual lagi dan dikeluarkan dari keranjang: ${[...gone].join(', ')}`);
        if (!state.terminal) openSessionModal();
    }

    // Opening and closing the till
    function openSessionModal() {
        const list = document.getElementById('posTerminalList');
        const action = t => {
            if (t.session_id && t.cashier_id === state.cashier.id) return `<button class="btn pos-action-btn" data-close-session="${t.session_id}" data-terminal="${esc(t.name)}">Tutup kasir</button>`;
            if (t.session_id) return state.cashier.manages ? `<button class="btn pos-action-btn" data-close-session="${t.session_id}" data-terminal="${esc(t.name)}">Tutup sesi</button>` : '';
            return state.terminal ? '' : `<button class="btn pos-action-btn" data-open-terminal="${t.id}">Buka</button>`;
        };
        document.getElementById('posOpeningFloatGroup').hidden = Boolean(state.terminal);
        list.innerHTML = state.terminals.length === 0
            ? '<p class="pos-form-label">Belum ada terminal. Pengelola dapat membuatnya di bawah.</p>'
            : state.terminals.map(t => `
                <div class="pos-terminal-row">
                    <div><strong>${esc(t.code)}</strong> ${esc(t.name)}${t.session_id ? `<br><small>Dipakai ${esc(t.cashier)}</small>` : ''}</div>
                    ${action(t)}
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
            document.getElementById('posNewTerminalCode').value = '';
            document.getElementById('posNewTerminalName').value = '';
        } catch (err) {
            alert(err.message);
        }
        await loadCatalog();
    }

    function openCloseModal(sessionID, terminal) {
        closeModals();
        document.getElementById('posCloseTerminal').textContent = terminal;
        document.getElementById('posCountedCash').value = '';
        document.getElementById('posCountedCashText').textContent = formatMoney(0);
        document.getElementById('posCloseBtn').dataset.session = sessionID;
        document.getElementById('posCloseModal').classList.add('is-open');
        document.getElementById('posCountedCash').focus();
    }

    async function closeSession() {
        const input = document.getElementById('posCountedCash');
        const counted = input.valueAsNumber;
        if (Number.isNaN(counted) || counted < 0) {
            alert('Isi jumlah uang tunai hasil hitung, tanpa titik pemisah ribuan.');
            return;
        }
        if (!confirm(`Uang tunai di laci ${formatMoney(Math.round(counted * 100))}. Tutup kasir ini?`)) return;
        try {
            const closed = await send(`/pos/sessions/${document.getElementById('posCloseBtn').dataset.session}/close`, { closing_amount: counted });
            const variance = closed.variance_cents;
            alert(`Seharusnya ${formatMoney(closed.expected_cents)}, dihitung ${formatMoney(closed.closing_cents)}. Selisih ${variance < 0 ? '-' : ''}${formatMoney(Math.abs(variance))}.`);
            closeModals();
        } catch (err) {
            alert(err.message);
        }
        await loadCatalog();
    }

    // Tickets: the last ones, those paid in part, or those with a number
    async function findTickets(number) {
        try {
            const res = await fetch(`/pos/tickets/recent?number=${encodeURIComponent(number)}`, { credentials: 'same-origin', headers: { Accept: 'application/json' } });
            return res.ok ? await res.json() : null;
        } catch (_) {
            return null; // no answer, or not one of the till
        }
    }

    async function showTickets() {
        const tickets = await findTickets(document.getElementById('posTicketSearch').value.trim());
        // The page of a ticket takes single lines back; not every release has it.
        const list = document.getElementById('posTicketList');
        const name = t => (list.dataset.history && state.cashier.manages
            ? `<a href="${esc(list.dataset.history)}${t.id}" target="_blank" rel="noopener">${esc(t.number)}</a>` : esc(t.number));
        const refundable = t => state.cashier.manages && (t.status === 'COMPLETED' || (t.status === 'DRAFT' && t.paid_cents > 0));
        const status = t => (t.status === 'DRAFT' && t.paid_cents > 0 ? `DIBAYAR SEBAGIAN ${formatMoney(t.paid_cents)}`
            : `${t.status}${t.returned_cents > 0 ? ` · dikembalikan ${formatMoney(t.returned_cents)}` : ''}`);
        list.innerHTML = !tickets || tickets.length === 0
            ? `<p class="pos-form-label">${tickets ? 'Tidak ada tiket.' : 'Tiket tidak dapat dimuat.'}</p>`
            : tickets.map(t => `
                <div class="pos-terminal-row">
                    <div><strong>${name(t)}</strong><br><small>${esc(new Date(t.created_at).toLocaleString('id-ID'))} · ${esc(status(t))}</small></div>
                    <div>${formatMoney(t.total_cents)} ${refundable(t) ? `<button class="btn pos-action-btn" data-refund="${t.id}" data-left="${t.paid_cents - t.returned_cents}">Refund ${formatMoney(t.paid_cents - t.returned_cents)}</button>` : ''}</div>
                </div>`).join('');
    }

    async function openTicketsModal() {
        document.getElementById('posTicketSearch').value = '';
        await showTickets();
        document.getElementById('posTicketsModal').classList.add('is-open');
    }

    async function refundTicket(id, left) {
        const reason = prompt(`Alasan pengembalian ${formatMoney(left)}:`);
        if (!reason || !reason.trim()) return;
        try {
            const names = { CASH: 'tunai', CARD: 'kartu, di mesinnya', BANK: 'QRIS atau transfer' };
            const refunded = await send(`/pos/tickets/${id}/refund`, { reason: reason.trim() });
            alert(`Kembalikan ${(refunded.returned || []).map(part => `${formatMoney(part.cents)} ${names[part.method]}`).join(', ')}.`);
        } catch (err) {
            alert(err.message);
        }
        await showTickets();
    }

    // Render Header Info & Digital Clock
    function renderHeader() {
        const elTerminal = document.getElementById('posTerminalBadge');
        if (elTerminal) elTerminal.textContent = state.terminal ? `${state.terminal.code} - ${state.terminal.name}` : 'Kasir belum dibuka';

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
                (p.barcode && p.barcode.toLowerCase().includes(q)) ||
                (p.units || []).some(u => u.barcode && u.barcode.toLowerCase().includes(q))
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

    // What one piece, or one carton, costs in a quantity: the last step of the price list that is reached.
    function priceOf(item) {
        const sold = unitOf(item) || item.product;
        const step = (sold.prices || []).filter(p => p.from <= item.quantity).pop();
        return step || { cents: sold.price_cents, list: '' };
    }

    // The further unit that a line of the cart is in, such as a carton; none is the base unit.
    function unitOf(item) {
        return item.unit ? (item.product.units || []).find(u => u.name === item.unit) : undefined;
    }

    function unitName(item) {
        return item.unit || item.product.unit || 'pcs';
    }

    // Cart Calculation. The server decides; this is the same sum for the screen.
    function calculateTotals() {
        let subtotalCents = 0;
        let taxCents = 0;
        state.cart.forEach(item => {
            const net = item.quantity * priceOf(item).cents;
            subtotalCents += net;
            taxCents += Math.floor((net * (item.product.tax_basis_points || 0) + 5000) / 10000);
        });
        return { subtotalCents, taxCents, totalCents: subtotalCents + taxCents };
    }

    // Render Cart
    function renderCart(save = true) {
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
            if (save) saveCartLocal();
            return;
        }

        container.innerHTML = state.cart.map((item, index) => {
            const price = priceOf(item);
            const lineTotal = item.quantity * price.cents;
            return `
                <div class="pos-cart-item" data-index="${index}">
                    <div class="pos-cart-item__top">
                        <div>
                            <div class="pos-cart-item__name">${esc(item.product.name)}</div>
                            <div class="pos-cart-item__price">${formatMoney(price.cents)} / ${esc(unitName(item))}${price.list ? ` · ${esc(price.list)}` : ''}</div>
                        </div>
                        <div class="pos-cart-item__total">${formatMoney(lineTotal)}</div>
                    </div>
                    <div class="pos-cart-item__bottom">
                        <div class="pos-stepper">
                            <button class="pos-stepper-btn" data-action="dec" data-index="${index}">−</button>
                            <span class="pos-stepper-val">${item.quantity}</span>
                            <button class="pos-stepper-btn" data-action="inc" data-index="${index}">+</button>
                        </div>
                        ${(item.product.units || []).length ? `<select class="pos-unit" data-unit-of="${index}" aria-label="Satuan ${esc(item.product.name)}"><option value="">${esc(item.product.unit || 'pcs')}</option>${item.product.units.map(u => `<option value="${esc(u.name)}"${u.name === item.unit ? ' selected' : ''}>${esc(u.name)} = ${esc(u.is)}</option>`).join('')}</select>` : ''}
                        <button class="pos-item-del" data-action="del" data-index="${index}" title="Hapus Item">
                            <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="3 6 5 6 21 6"/><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"/></svg>
                        </button>
                    </div>
                </div>
            `;
        }).join('');

        if (save) saveCartLocal();
    }

    // Cart Operations. The cart stays as it is while nobody knows whether it has
    // been paid.
    async function changeCart(change) {
        if (state.selling) {
            audio.error(); // the cart is being paid
            return;
        }
        if (await settle() && !state.selling) change();
    }

    function addToCart(product, unit = '') {
        if (!product) return;
        if (product.tax_basis_points === null) {
            audio.error();
            alert(`${product.name} belum memiliki pajak. Pilih pajaknya di data produk, 0% bila tidak kena pajak.`);
            return;
        }
        const existing = state.cart.find(item => item.product.id === product.id && (item.unit || '') === unit);
        if (existing) {
            existing.quantity += 1;
        } else {
            state.cart.push({
                product,
                unit,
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

    function changeUnit(index, unit) {
        const item = state.cart[index];
        if (!item) return;
        const same = state.cart.find(other => other !== item && other.product.id === item.product.id && (other.unit || '') === unit);
        if (same) {
            same.quantity += item.quantity;
            state.cart.splice(index, 1);
        } else {
            item.unit = unit;
        }
        renderCart();
    }

    function removeItem(index) {
        if (!state.cart[index]) return;
        state.cart.splice(index, 1);
        renderCart();
    }

    function clearCart() {
        if (state.cart.length === 0) return;
        if (confirm('Kosongkan keranjang belanja?')) newCart();
    }

    // Scan Barcode Logic
    function handleBarcodeScanned(code) {
        const clean = code.trim().toLowerCase();
        if (!clean) return;

        const found = state.catalog.find(p =>
            (p.barcode && p.barcode.toLowerCase() === clean) ||
            (p.sku && p.sku.toLowerCase() === clean) ||
            (p.units || []).some(u => u.barcode && u.barcode.toLowerCase() === clean)
        );

        if (found) {
            // The barcode of a carton adds one carton.
            const pack = (found.units || []).find(u => u.barcode && u.barcode.toLowerCase() === clean);
            if (state.selling) {
                audio.error(); // scan it again when the payment is done
                return;
            }
            changeCart(() => addToCart(found, pack ? pack.name : ''));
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
        store(storageKey('held'), state.heldOrders);
        newCart();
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
        const [order] = state.heldOrders.splice(index, 1);
        store(storageKey('held'), state.heldOrders);
        newCart(order.cart);
        closeModals();
        audio.beep(900, 0.08);
    }

    // Payment Modal & Calculations
    function openPaymentModal() {
        const { totalCents } = calculateTotals();
        if (totalCents <= 0) return;

        state.payment.method = 'CASH';
        state.payment.tenderedCents = totalCents;
        state.payment.totalCents = totalCents;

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

    // A payment is remembered before it is sent, by the cart it belongs to, until
    // its outcome is known. An answer can get lost after the money was recorded,
    // and the server may still be at work for as long as it works on a request:
    // APP_REQUEST_TIMEOUT, 30 seconds unless it has been raised.
    const SERVER_WORKS_MS = 35000;

    function pendingSale() {
        return readStored(storageKey('pending'), {})[state.cartId] || null;
    }

    function rememberSale(cartID, sale) {
        const sales = readStored(storageKey('pending'), {});
        if (sale) sales[cartID] = sale;
        else delete sales[cartID];
        store(storageKey('pending'), sales);
    }

    function finishSale(sale, method) {
        rememberSale(sale.cartId, null);
        const tendered = method === 'CASH' && sale.method === 'CASH' ? sale.tendered : sale.ticket.total_cents;
        audio.success();
        showReceiptModal({
            ticketNumber: sale.ticket.number,
            date: new Date().toLocaleString('id-ID'),
            cashier: state.cashier.name,
            terminal: sale.terminal,
            company: state.company.name,
            items: sale.items,
            subtotal: sale.ticket.subtotal_cents,
            tax: sale.ticket.tax_cents,
            total: sale.ticket.total_cents,
            tendered,
            change: Math.max(0, tendered - sale.ticket.total_cents),
            method
        });
        // Another tab may have started the next cart since.
        if (readStored(storageKey('cart'), {}).id === sale.cartId) newCart();
        else {
            loadCartLocal();
            renderCart(false);
        }
    }

    // Finds out what became of the payment of this cart. False while nobody knows:
    // then only the same payment can be sent again.
    function settle() {
        state.settling ??= askForSale().finally(() => { state.settling = null; });
        return state.settling;
    }

    async function askForSale() {
        const sale = pendingSale();
        if (!sale) return true;
        const found = await findTickets(sale.ticket.number);
        const wait = Math.ceil((sale.sentAt + SERVER_WORKS_MS - Date.now()) / 1000);
        if (!found || found.length === 0) {
            audio.error();
            alert(`Belum pasti apakah pembayaran ${sale.ticket.number} tercatat, dan server tidak menjawab. Periksa sambungan lalu coba lagi; keranjang tidak diubah.`);
            return false;
        }
        if (found[0].status === 'COMPLETED') {
            finishSale(sale, found[0].method);
            return true;
        }
        if (found[0].status === 'DRAFT' && wait > 0) {
            audio.error();
            alert(`Pembayaran ${sale.ticket.number} mungkin masih diproses. Tekan Bayar sekali lagi, atau ubah keranjang setelah ${wait} detik.`);
            return false;
        }
        rememberSale(sale.cartId, null);
        alert(`Pembayaran ${sale.ticket.number} tidak tercatat. Keranjang masih ada; catat pembayarannya sekali lagi.`);
        return true;
    }

    async function processTransaction() {
        const { totalCents } = calculateTotals();
        if (state.selling || state.settling || totalCents <= 0 || state.cart.length === 0 || !state.terminal) return;
        if (state.payment.method === 'CASH' && state.payment.tenderedCents < totalCents) return;
        if (readStored(storageKey('cart'), {}).id !== state.cartId || state.payment.totalCents !== totalCents) {
            loadCartLocal();
            closeModals();
            renderCart(false);
            alert('Keranjang ini sudah diselesaikan atau diubah. Periksa isinya, lalu tekan Bayar lagi.');
            return;
        }
        const confirmBtn = document.getElementById('posConfirmPayBtn');
        state.selling = true;
        confirmBtn.disabled = true;
        confirmBtn.textContent = 'Memproses...';
        try {
            await sell(totalCents);
        } finally {
            state.selling = false;
            confirmBtn.disabled = false;
            confirmBtn.textContent = 'Konfirmasi & Cetak Struk [Enter]';
        }
    }

    async function sell(totalCents) {
        let sale = pendingSale();
        if (sale && sale.ticket.total_cents !== totalCents) { // a price has changed since
            if (!(await settle())) return;
            if (state.cart.length === 0) return; // it had been paid
            sale = null;
        }
        try {
            if (!sale) {
                const ticket = await send('/pos/tickets', {
                    session_id: state.terminal.session_id,
                    lines: state.cart.map(item => ({ product_id: item.product.id, unit: item.unit || undefined, quantity: item.quantity, unit_price_cents: priceOf(item).cents }))
                });
                sale = {
                    cartId: state.cartId,
                    attempts: 0,
                    ticket: { id: ticket.id, number: ticket.number, subtotal_cents: ticket.subtotal_cents, tax_cents: ticket.tax_cents, total_cents: ticket.total_cents },
                    terminal: state.terminal.name,
                    items: state.cart.map(item => ({ product: { name: item.product.name, price_cents: priceOf(item).cents }, unit: item.unit || '', quantity: item.quantity }))
                };
            }
        } catch (err) {
            audio.error();
            alert(err.known ? err.message : 'Sambungan terputus; belum ada yang tercatat. Coba lagi.');
            await reloadAfter(err);
            return;
        }
        if (readStored(storageKey('cart'), {}).id !== sale.cartId || (sale.attempts === 0 && pendingSale())) {
            alert('Keranjang ini sedang dibayar di tab lain.');
            closeModals();
            loadCartLocal();
            renderCart(false);
            return;
        }
        if (sale.ticket.total_cents !== totalCents) {
            alert(`Totalnya sekarang ${formatMoney(sale.ticket.total_cents)}, karena harga atau pajak berubah. Periksa, lalu tekan Bayar lagi.`);
            closeModals();
            await loadCatalog();
            return;
        }
        Object.assign(sale, { method: state.payment.method, tendered: state.payment.tenderedCents, attempts: sale.attempts + 1, sentAt: Date.now() });
        rememberSale(sale.cartId, sale);
        try {
            const paid = await send(`/pos/tickets/${sale.ticket.id}/payments`, {
                method: sale.method,
                amount_cents: sale.ticket.total_cents,
                reference: sale.ticket.number,
                idempotency_key: `sale-${sale.ticket.id}`
            });
            if (paid.ticket_status === 'COMPLETED') {
                finishSale(sale, paid.method);
                return;
            }
            rememberSale(sale.cartId, null);
            alert(`Tiket ${sale.ticket.number} sudah dibatalkan atau dikembalikan. Keranjang masih ada; catat pembayarannya sekali lagi.`);
        } catch (err) {
            audio.error();
            if (!err.known) {
                alert('Belum pasti apakah pembayaran tercatat. Tekan Konfirmasi sekali lagi; pembayaran yang sama tidak dicatat dua kali.');
                return;
            }
            alert(err.message);
            // This attempt was refused. What came of one before it, only the
            // server knows.
            if (sale.attempts > 1) await settle();
            else rememberSale(sale.cartId, null);
            await reloadAfter(err);
        }
    }

    async function reloadAfter(err) {
        if (err.status !== 409) return;
        closeModals();
        await loadCatalog();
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
            const line = `${i.product.name.slice(0, 18).padEnd(18)} ${String(i.quantity).padStart(2)}x ${lTotal.toLocaleString('id-ID').padStart(9)}`;
            return i.unit ? `${line}\n  per ${i.unit}` : line;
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
            if (product) changeCart(() => addToCart(product));
        });

        // Cart item actions
        document.getElementById('posCartItems')?.addEventListener('click', e => {
            const btn = e.target.closest('[data-action]');
            if (!btn) return;
            const action = btn.dataset.action;
            const index = Number(btn.dataset.index);

            changeCart(() => {
                if (action === 'inc') updateItemQty(index, 1);
                else if (action === 'dec') updateItemQty(index, -1);
                else if (action === 'del') removeItem(index);
            });
        });

        document.getElementById('posCartItems')?.addEventListener('change', e => {
            const select = e.target.closest('[data-unit-of]');
            if (select) changeCart(() => changeUnit(Number(select.dataset.unitOf), select.value));
        });

        // Pay button
        document.getElementById('posPayBtn')?.addEventListener('click', openPaymentModal);

        // Clear cart button
        document.getElementById('posClearCartBtn')?.addEventListener('click', () => changeCart(clearCart));

        // Hold order buttons
        document.getElementById('posHoldBtn')?.addEventListener('click', () => changeCart(holdOrder));
        document.getElementById('posResumeHeldBtn')?.addEventListener('click', openHeldOrdersModal);
        document.getElementById('posHeldList')?.addEventListener('click', e => {
            const btn = e.target.closest('[data-resume-index]');
            if (btn) changeCart(() => resumeHeldOrder(Number(btn.dataset.resumeIndex)));
        });

        // Opening and closing the till, terminals and refunds
        document.getElementById('posTerminalList')?.addEventListener('click', e => {
            const open = e.target.closest('[data-open-terminal]');
            if (open) openTerminal(Number(open.dataset.openTerminal));
            const close = e.target.closest('[data-close-session]');
            if (close) openCloseModal(close.dataset.closeSession, close.dataset.terminal);
        });
        document.getElementById('posNewTerminalBtn')?.addEventListener('click', createTerminal);
        document.getElementById('posSessionBtn')?.addEventListener('click', openSessionModal);
        document.getElementById('posCloseBtn')?.addEventListener('click', closeSession);
        document.getElementById('posCountedCash')?.addEventListener('input', e => {
            document.getElementById('posCountedCashText').textContent = formatMoney(Math.round((e.target.valueAsNumber || 0) * 100));
        });
        document.getElementById('posTicketSearch')?.addEventListener('input', () => {
            clearTimeout(state.ticketSearch);
            state.ticketSearch = setTimeout(showTickets, 300);
        });

        // Another tab has changed the cart
        window.addEventListener('storage', e => {
            if (state.selling || ![storageKey('cart'), storageKey('held')].includes(e.key)) return;
            loadCartLocal();
            renderCart(false);
            document.getElementById('posPaymentModal').classList.remove('is-open');
        });
        document.getElementById('posTicketsBtn')?.addEventListener('click', openTicketsModal);
        document.getElementById('posTicketList')?.addEventListener('click', e => {
            const btn = e.target.closest('[data-refund]');
            if (btn) refundTicket(Number(btn.dataset.refund), Number(btn.dataset.left));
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
                changeCart(clearCart);
                return;
            }

            if (e.key === 'F8') {
                e.preventDefault();
                changeCart(holdOrder);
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
        setupEventListeners();
        loadCatalog();
    });

})();
