// Fills the home page. The API leaves out every figure the user may not see;
// those cards, rows and panels stay hidden.
(function () {
    const money = (amount, currency) =>
        new Intl.NumberFormat('id-ID', { style: 'currency', currency: currency || 'IDR', maximumFractionDigits: 0 }).format(amount);
    const shown = (value) => value !== undefined && value !== null;

    function cell(text, className) {
        const td = document.createElement('td');
        if (className) td.className = className;
        td.textContent = text;
        return td;
    }

    function load(url) {
        return fetch(url, { headers: { Accept: 'application/json' } }).then((r) => {
            if (!r.ok) throw new Error(url + ' answered ' + r.status);
            return r.json();
        });
    }

    function fail(message) {
        const box = document.getElementById('dashboard-error');
        if (!box) return;
        box.textContent = message;
        box.hidden = false;
    }

    function fillFigures(data) {
        document.querySelectorAll('[data-kpi]').forEach((el) => {
            const value = data[el.dataset.kpi];
            const card = el.closest('[data-kpi-card]');
            if (!shown(value)) return;
            el.textContent = el.dataset.kpiFormat === 'money' ? money(value) : String(value);
            if (card) card.hidden = card.dataset.kpiCard === 'nonzero' && !value;
        });
        const actions = document.getElementById('action-items');
        if (actions && actions.querySelector('[data-kpi-card]:not([hidden])')) {
            document.getElementById('action-items-empty').hidden = true;
        }
    }

    function fillOrders(orders) {
        const panel = document.getElementById('recent-orders-panel');
        if (!panel || !orders) return;
        panel.hidden = false;
        const body = document.getElementById('recent-orders');
        orders.forEach((o) => {
            const row = document.createElement('tr');
            const ref = document.createElement('td');
            const link = document.createElement('a');
            link.href = '/sales/orders/' + encodeURIComponent(o.id);
            link.className = 'doc-link font-mono';
            link.textContent = o.number;
            ref.append(link);
            row.append(ref, cell(o.customer), cell(o.status), cell(money(o.total, o.currency), 'col-amount text-right font-mono numeric'));
            body.append(row);
        });
    }

    load('/api/dashboard/kpis')
        .then((data) => {
            fillFigures(data);
            fillOrders(data.recent_orders);
        })
        .catch(() => fail('Ringkasan tidak dapat dimuat. Muat ulang halaman untuk mencoba lagi.'));

    const activity = document.getElementById('recent-activity');
    if (activity) {
        load('/api/dashboard/activity')
            .then((entries) => {
                if (!entries || entries.length === 0) return;
                document.getElementById('recent-activity-empty').hidden = true;
                entries.forEach((a) => {
                    const item = document.createElement('li');
                    item.className = 'pending-item';
                    const content = document.createElement('div');
                    content.className = 'pending-content';
                    const text = document.createElement('span');
                    text.className = 'pending-text';
                    text.textContent = a.action + ' ' + a.entity + ' ' + a.entity_id;
                    const when = document.createElement('small');
                    when.textContent = new Date(a.at).toLocaleString('id-ID');
                    content.append(text, when);
                    item.append(content);
                    activity.append(item);
                });
            })
            .catch(() => fail('Aktivitas terakhir tidak dapat dimuat.'));
    }
})();
