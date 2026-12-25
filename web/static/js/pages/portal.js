// Portal app (/portal/app) behavior. Served as a static file because the
// CSP is script-src 'self': inline <script> blocks and inline on*= handlers
// are blocked. A module, so the DOM is parsed before this runs. The page shows
// one view at a time, so a form may be absent.
import { inLanguage } from '../core/language.js';

// postJSON is the only network call site on this page. It sends the
// session CSRF token (rejected with 403 otherwise), same-origin
// credentials, and JSON headers. Omit body for GET requests; a file goes in a
// FormData, whose headers the browser writes. It
// resolves to the parsed JSON response (or null) and throws an Error
// carrying the server's {"error": ...} message on non-2xx responses.
async function postJSON(url, body, method) {
    const meta = document.querySelector('meta[name="csrf-token"]');
    const opts = {
        method: method || 'POST',
        credentials: 'same-origin',
        headers: {
            'Accept': 'application/json',
            'X-CSRF-Token': meta ? meta.getAttribute('content') : ''
        }
    };
    if (body instanceof FormData) {
        opts.body = body;
    } else if (body !== undefined) {
        opts.headers['Content-Type'] = 'application/json';
        opts.body = JSON.stringify(body);
    }
    const res = await fetch(url, opts);
    const text = await res.text();
    let data = null;
    if (text) {
        try { data = JSON.parse(text); } catch (_) { data = null; }
    }
    if (!res.ok) {
        const msg = (data && data.error) ? data.error : (text || res.statusText);
        const err = new Error(msg);
        err.status = res.status;
        throw err;
    }
    return data;
}

// Counting visits must never get in the way of a visitor.
function trackEvent(eventType, metadata = {}) {
    postJSON('/portal/analytics/event', { event_type: eventType, metadata: metadata }).catch(() => {});
}

// onSubmit sends a form and says under it how that went.
function onSubmit(form, send) {
    if (!form) return;
    const note = form.querySelector('[role="status"]');
    const button = form.querySelector('button[type="submit"]');
    form.addEventListener('submit', async (e) => {
        e.preventDefault();
        button.disabled = true;
        show(note, 'Mengirim… / Sending…');
        try {
            show(note, await send(form), 'ok');
        } catch (err) {
            show(note, err.message, 'error');
        } finally {
            button.disabled = false;
        }
    });
}

onSubmit(document.getElementById('profileForm'), async () => {
    await postJSON('/portal/profile', { display_name: val('profName'), phone: val('profPhone') }, 'PUT');
    trackEvent('profile_updated');
    return 'Tersimpan / Saved';
});

onSubmit(document.getElementById('chatForm'), async (form) => {
    const input = document.getElementById('chatMsg');
    const chat = document.getElementById('chat');
    await postJSON('/portal/chat', { context: form.dataset.context, message: input.value });
    if (!chat.querySelector('.portal-chat__message')) chat.replaceChildren();
    const item = mk('li', null, 'portal-chat__message portal-chat__message--mine');
    item.append(mk('p', input.value.trim()), mk('time', inLanguage('Baru saja / Just now')));
    chat.appendChild(item);
    item.scrollIntoView({ block: 'nearest' });
    form.reset();
    trackEvent('chat_sent');
    return 'Terkirim / Sent';
});

document.querySelectorAll('[data-offer]').forEach((form) => onSubmit(form, async () => {
    // Sent as the text that was typed, so that no digit is lost; the server reads it.
    await postJSON('/portal/rfq/negotiate', { rfq_id: Number(form.dataset.offer), price: form.elements.price.value.trim() });
    trackEvent('rfq_negotiated', { rfq_id: Number(form.dataset.offer) });
    setTimeout(() => window.location.reload(), 800);
    return 'Penawaran terkirim / Your offer was sent';
}));

onSubmit(document.getElementById('uploadForm'), async (form) => {
    await postJSON(form.dataset.url, new FormData(form));
    trackEvent('document_sent');
    setTimeout(() => window.location.reload(), 800);
    return 'Dokumen terkirim / The document was sent';
});

// ---- Employee self-service (all network access goes through postJSON) ----
function mk(tag, text, cls) {
    const n = document.createElement(tag);
    if (text !== undefined && text !== null) n.textContent = String(text);
    if (cls) n.className = cls;
    return n;
}
function setMsg(id, text, kind) {
    show(document.getElementById(id), text, kind);
}
// show writes a message, which may have both languages.
function show(n, text, kind) {
    n.textContent = inLanguage(text || '');
    n.className = 'portal-message' + (kind ? ' portal-message--' + kind : '');
}
const t = (text) => inLanguage(text);
const STATES = { PENDING: 'Menunggu / Pending', APPROVED: 'Disetujui / Approved', REJECTED: 'Ditolak / Rejected', CANCELLED: 'Dibatalkan / Cancelled', PAID: 'Dibayar / Paid' };
function val(id) { return document.getElementById(id).value.trim(); }

// renderList fills a <ul> with one row per item: a label, a status
// badge and a Cancel button for PENDING rows. Only textContent is used.
function renderList(listId, items, labelFn, cancelUrlFn, reload) {
    const ul = document.getElementById(listId);
    ul.replaceChildren();
    if (!items.length) {
        ul.appendChild(mk('li', t('Belum ada pengajuan / Nothing submitted yet')));
        return;
    }
    items.forEach(item => {
        const li = mk('li');
        li.appendChild(mk('span', labelFn(item)));
        const right = mk('span');
        right.appendChild(mk('span', t(STATES[item.status] || item.status), 'badge ' + ({ PENDING: 'badge--warning', APPROVED: 'badge--success', PAID: 'badge--success', REJECTED: 'badge--error' }[item.status] || 'badge--neutral')));
        if (item.status === 'PENDING') {
            const btn = mk('button', t('Batalkan / Cancel'), 'btn btn--secondary btn--sm');
            btn.type = 'button';
            btn.addEventListener('click', async () => {
                btn.disabled = true;
                try {
                    await postJSON(cancelUrlFn(item), {});
                    await reload();
                } catch (err) {
                    btn.disabled = false;
                    window.alert(t(err.message));
                }
            });
            right.appendChild(btn);
        }
        li.appendChild(right);
        ul.appendChild(li);
    });
}

let hrHolidays = {};
let hrHolidayYears = {};

async function loadHolidays(year) {
    if (hrHolidayYears[year]) return;
    hrHolidayYears[year] = true;
    try {
        const data = await postJSON('/portal/employee/holidays?year=' + encodeURIComponent(year), undefined, 'GET');
        ((data && data.holidays) || []).forEach(h => { hrHolidays[h.date] = h.name; });
    } catch (_) { hrHolidayYears[year] = false; }
}

async function updateHolidayHint() {
    const hint = document.getElementById('leave-holiday-hint');
    const start = val('leaveStart'), end = val('leaveEnd');
    hint.hidden = true;
    if (!start || !end || end < start) return;
    const years = new Set([start.slice(0, 4), end.slice(0, 4)]);
    for (const y of years) { await loadHolidays(y); }
    const hits = Object.keys(hrHolidays).filter(d => d >= start && d <= end).sort();
    if (hits.length) {
        hint.textContent = t('Hari libur dalam masa ini (tidak dihitung): / Public holidays in range (not counted): ') + ' ' + hits.map(d => d + ' ' + hrHolidays[d]).join(', ');
        hint.hidden = false;
    }
}

async function loadLeave() {
    const data = await postJSON('/portal/employee/leave', undefined, 'GET');
    const sel = document.getElementById('leaveType');
    const prev = sel.value;
    sel.replaceChildren();
    (data.leave_types || []).forEach(t => {
        const o = mk('option', t.name);
        o.value = t.id;
        sel.appendChild(o);
    });
    if (prev) sel.value = prev;
    document.getElementById('leave-balances').textContent = (data.balances || []).length
        ? t('Sisa cuti / Balances') + ' ' + data.year + ': ' + data.balances.map(b => b.type_name + ' ' + b.available).join(', ')
        : '';
    renderList('leave-list', data.leave || [],
        x => x.type_name + ' ' + x.start_date + ' – ' + x.end_date + ' (' + x.days + ' ' + t('hari / days')
            + (x.start_half_day ? t(', hari pertama setengah / , start half-day') : '') + (x.end_half_day ? t(', hari terakhir setengah / , end half-day') : '') + ')',
        x => '/portal/employee/leave/' + x.id + '/cancel', loadLeave);
}

async function loadOvertime() {
    const data = await postJSON('/portal/employee/overtime', undefined, 'GET');
    renderList('overtime-list', data.overtime || [],
        x => x.worked_on + ': ' + x.minutes + ' ' + t('menit / min') + (x.reason ? ' - ' + x.reason : ''),
        x => '/portal/employee/overtime/' + x.id + '/cancel', loadOvertime);
}

async function loadExpenses() {
    const data = await postJSON('/portal/employee/expenses', undefined, 'GET');
    document.getElementById('exCategories').replaceChildren(...(data.categories || []).map((name) => {
        const option = mk('option');
        option.value = name;
        return option;
    }));
    renderList('expense-list', data.expenses || [],
        x => x.claim_date + ': ' + x.category + ' ' + x.currency + ' ' + x.amount,
        x => '/portal/employee/expenses/' + x.id + '/cancel', loadExpenses);
}

async function loadProfile() {
    const data = await postJSON('/portal/employee/profile', undefined, 'GET');
    const p = data.profile || {};
    document.getElementById('profile-current').textContent =
        [p.name, p.address_line1, p.city].filter(Boolean).join(', ');
    // Prefill the ADDRESS change form with the employee's own current values so
    // an edit starts from them. defaultValue keeps form.reset() on the prefill,
    // and fields the user already edited are left alone.
    ['address_line1', 'address_line2', 'city', 'province', 'postal_code', 'country', 'phone'].forEach(f => {
        const el = document.getElementById('pc-' + f);
        if (!el) return;
        const next = p[f] || '';
        if (el.value === el.defaultValue) el.value = next;
        el.defaultValue = next;
    });
    const sel = document.getElementById('pc-contact_id');
    sel.replaceChildren();
    const blank = mk('option', t('Kontak baru / New contact'));
    blank.value = '';
    sel.appendChild(blank);
    (data.emergency_contacts || []).forEach(c => {
        const o = mk('option', c.name + ' (' + c.relationship + ')');
        o.value = c.id;
        sel.appendChild(o);
    });
}

async function loadProfileChanges() {
    const data = await postJSON('/portal/employee/profile-changes', undefined, 'GET');
    // Payload values (bank numbers etc.) are deliberately not rendered.
    renderList('profile-change-list', data.profile_changes || [],
        x => t({ ADDRESS: 'Alamat / Address', BANK: 'Rekening bank / Bank account', EMERGENCY_CONTACT: 'Kontak darurat / Emergency contact' }[x.change_type] || x.change_type) + ' #' + x.id,
        x => '/portal/employee/profile-changes/' + x.id + '/cancel', loadProfileChanges);
}

async function loadHR() {
    const loaders = [loadLeave, loadOvertime, loadExpenses, loadProfile, loadProfileChanges];
    const results = await Promise.allSettled(loaders.map(fn => fn()));
    const failed = results.find(r => r.status === 'rejected');
    const note = document.getElementById('hr-unavailable');
    if (failed) {
        note.textContent = failed.reason && failed.reason.status === 401
            ? t('Akun Anda tidak terhubung dengan data karyawan. / Your account is not linked to an employee record.')
            : t('Sebagian data tidak dapat dimuat: / Some data could not be loaded:') + ' ' + t(failed.reason && failed.reason.message || '');
        note.hidden = false;
    } else {
        note.hidden = true;
    }
}

function bindSubmit(formId, msgId, build, url, reload) {
    document.getElementById(formId).addEventListener('submit', async (e) => {
        e.preventDefault();
        const btn = e.target.querySelector('button[type="submit"]');
        btn.disabled = true;
        setMsg(msgId, 'Mengirim… / Sending…');
        try {
            await postJSON(url, build());
            e.target.reset();
            setMsg(msgId, 'Diajukan untuk disetujui / Submitted for approval', 'ok');
            await reload();
        } catch (err) {
            setMsg(msgId, err.message, 'error');
        } finally {
            btn.disabled = false;
        }
    });
}

if (document.getElementById('leaveForm')) {
    bindSubmit('leaveForm', 'leave-msg', () => ({
        leave_type_id: parseInt(document.getElementById('leaveType').value, 10),
        start_date: val('leaveStart'),
        end_date: val('leaveEnd'),
        reason: val('leaveReason'),
        start_half_day: document.getElementById('leaveStartHalf').checked,
        end_half_day: document.getElementById('leaveEndHalf').checked
    }), '/portal/employee/leave', loadLeave);

    bindSubmit('overtimeForm', 'overtime-msg', () => ({
        worked_on: val('otDate'),
        minutes: parseInt(val('otMinutes'), 10),
        reason: val('otReason')
    }), '/portal/employee/overtime', loadOvertime);

    bindSubmit('expenseForm', 'expense-msg', () => {
        const body = {
            claim_date: val('exDate'),
            category: val('exCategory'),
            description: val('exDescription'),
            amount: val('exAmount')
        };
        const doc = val('exDocument');
        if (doc) body.document_id = parseInt(doc, 10);
        return body;
    }, '/portal/employee/expenses', loadExpenses);

    bindSubmit('profileChangeForm', 'profile-change-msg', () => {
        const type = document.getElementById('pcType').value;
        const payload = {};
        document.querySelectorAll('[data-pc-type="' + type + '"] [data-field]').forEach(inp => {
            if (inp.type === 'checkbox') {
                payload[inp.dataset.field] = inp.checked ? 'true' : 'false';
            } else if (inp.value.trim() !== '' || inp.dataset.field !== 'contact_id') {
                payload[inp.dataset.field] = inp.value.trim();
            }
        });
        return { change_type: type, payload: payload };
    }, '/portal/employee/profile-changes', loadProfileChanges);

    function showProfileChangeFields() {
        const type = document.getElementById('pcType').value;
        document.querySelectorAll('[data-pc-type]').forEach(n => { n.hidden = n.dataset.pcType !== type; });
    }
    document.getElementById('pcType').addEventListener('change', showProfileChangeFields);
    ['leaveStart', 'leaveEnd'].forEach(id => document.getElementById(id).addEventListener('change', updateHolidayHint));
    showProfileChangeFields();
    loadHR();
}

document.querySelector('.portal-nav [aria-current]')?.scrollIntoView({ block: 'nearest', inline: 'center' });
trackEvent('page_view', { page: new URLSearchParams(window.location.search).get('view') || 'start' });
