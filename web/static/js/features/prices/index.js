/**
 * Shows in the lines of a quotation or an order which price holds, and where it comes from. Who leaves the price empty
 * gets it when the document is saved; the server decides.
 *
 * <div data-lines data-prices="/sales/prices"> in a form with customer_id, currency and order_date or quote_date;
 * <small data-price-from> in each line, and <span data-price-name="GROUP" hidden> for each source.
 */
function init() {
    const lines = document.querySelector('[data-prices]');
    const form = lines?.closest('form');
    if (!form) return;
    const value = (name) => form.elements[name]?.value.trim() || form.querySelector(`[data-${name.replace('_', '-')}]`)?.dataset[name.replace(/_(.)/, (_, c) => c.toUpperCase())] || '';
    const says = (name) => lines.querySelector(`[data-price-name="${name}"]`)?.textContent || '';
    let asked = 0;
    let timer;

    async function ask() {
        const rows = [...lines.querySelectorAll('[data-line]')].filter((row) => row.querySelector('[name=product]').value.trim() && row.querySelector('[name=quantity]').value.trim());
        const query = new URLSearchParams({ customer_id: value('customer_id'), currency: value('currency').toUpperCase(), day: value('order_date') || value('quote_date') });
        if (!rows.length || query.get('currency').length !== 3 || !query.get('day')) return;
        rows.forEach((row) => {
            query.append('product', row.querySelector('[name=product]').value.trim());
            query.append('quantity', row.querySelector('[name=quantity]').value.trim());
            query.append('unit', row.querySelector('[name=unit]')?.value.trim() || '');
        });
        const mine = ++asked;
        const res = await fetch(`${lines.dataset.prices}?${query}`, { credentials: 'same-origin', headers: { Accept: 'application/json' } }).catch(() => null);
        if (!res || !res.ok || mine !== asked) return; // the server says it when the form is saved
        const held = await res.json();
        rows.forEach((row, i) => {
            const from = row.querySelector('[data-price-from]');
            const input = row.querySelector('[name=unit_price]');
            const { known, price, source, list } = held[i];
            input.placeholder = price;
            from.textContent = '';
            if (!known) return;
            from.textContent = price ? `${price} · ${says(source)}${list ? `: ${list}` : ''}` : says('NONE');
        });
    }

    const later = () => { clearTimeout(timer); timer = setTimeout(ask, 300); };
    form.addEventListener('input', later);
    form.addEventListener('change', later);
    later();
}

export const Prices = { init };
