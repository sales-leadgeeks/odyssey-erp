let controller;

function init() {
    controller?.abort();
    controller = new AbortController();

    document.addEventListener('click', (event) => {
        const form = event.target.closest('[data-ap-payment-form]');
        if (!form) return;

        if (event.target.closest('[data-allocation-add]')) {
            addRow(form);
            return;
        }

        const removeButton = event.target.closest('[data-allocation-remove]');
        if (removeButton) removeRow(form, removeButton);
    }, { signal: controller.signal });

    // Choosing an invoice proposes what is left to pay of it, and the payment is the sum.
    document.addEventListener('change', (event) => {
        const form = event.target.closest('[data-ap-payment-form]');
        if (!form) return;

        const invoice = event.target.closest('[data-allocation-invoice]');
        if (invoice) {
            invoice.closest('.allocation-row').querySelector('[data-allocation-amount]').value = invoice.selectedOptions[0]?.dataset.toPay ?? '';
        }
        if (invoice || event.target.closest('[data-allocation-amount]')) addUp(form);
    }, { signal: controller.signal });
}

function addUp(form) {
    const amounts = [...form.querySelectorAll('[data-allocation-amount]')].map((input) => Number(input.value));
    if (amounts.some(Number.isNaN)) return; // the server says what is wrong
    form.querySelector('[data-allocation-total]').value = (Math.round(amounts.reduce((sum, amount) => sum + amount, 0) * 100) / 100).toFixed(2);
}

function addRow(form) {
    const container = form.querySelector('#allocation-rows');
    const source = container?.querySelector('.allocation-row');
    if (!container || !source) return;

    const clone = source.cloneNode(true);
    clone.querySelectorAll('select, input').forEach((control) => {
        control.value = '';
    });
    container.appendChild(clone);
}

function removeRow(form, button) {
    const rows = form.querySelectorAll('.allocation-row');
    if (rows.length <= 1) return;
    button.closest('.allocation-row')?.remove();
    addUp(form);
}

function destroy() {
    controller?.abort();
    controller = undefined;
}

export const APPaymentAllocation = { init, destroy };
