/**
 * Rows of a table with a checkbox each: one box chooses all of them, and the form shows what the chosen ones add up
 * to. The server adds up again.
 *
 *   <table data-pick="IDR"> <input type="checkbox" data-pick-all>
 *     <input type="checkbox" name="money" data-amount="1250.75">
 *   <span data-pick-sum></span>   in the same form
 */
const cents = text => {
    const sign = text.startsWith('-') ? -1n : 1n;
    const [whole, rest = ''] = text.replace('-', '').split('.');
    return sign * (BigInt(whole || '0') * 100n + BigInt(rest.padEnd(2, '0').slice(0, 2)));
};

function written(value) {
    const all = value < 0n ? -value : value;
    const whole = (all / 100n).toString().replace(/\B(?=(\d{3})+$)/g, '.');
    return `${value < 0n ? '-' : ''}${whole},${(all % 100n).toString().padStart(2, '0')}`;
}

function addUp(table) {
    const boxes = [...table.querySelectorAll('input[data-amount]')];
    const chosen = boxes.filter(box => box.checked);
    const all = table.querySelector('input[data-pick-all]');
    if (all) {
        all.checked = boxes.length > 0 && chosen.length === boxes.length;
        all.indeterminate = chosen.length > 0 && !all.checked;
    }
    const sum = table.closest('form')?.querySelector('[data-pick-sum]');
    if (sum) sum.textContent = `${table.dataset.pick} ${written(chosen.reduce((total, box) => total + cents(box.dataset.amount), 0n))}`;
}

export const Pick = {
    init() {
        document.querySelectorAll('table[data-pick]').forEach(addUp); // the browser may have kept choices
        document.addEventListener('change', e => {
            const table = e.target.closest?.('table[data-pick]');
            if (!table) return;
            if (e.target.matches('[data-pick-all]')) {
                table.querySelectorAll('input[data-amount]').forEach(box => { box.checked = e.target.checked; });
            }
            addUp(table);
        });
    }
};
