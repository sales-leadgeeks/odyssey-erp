/**
 * What a contract with the supplier says about a product, as soon as it is chosen for an order: its price and days go
 * into the form unless somebody has typed something else. The server does the same with a price that is left empty.
 *
 * <form data-order-terms="/procurement/pos/terms"> … <tr data-line> … <small data-line-terms></small>
 */
import { inLanguage } from '../../core/language.js';

const proposed = new WeakMap(); // inputs with what this wrote into them

function propose(input, value) {
    if (!input || (input.value !== '' && input.value !== proposed.get(input))) return;
    input.value = value;
    proposed.set(input, value);
}

function inDays(days) {
    const day = new Date();
    day.setDate(day.getDate() + days);
    return `${day.getFullYear()}-${String(day.getMonth() + 1).padStart(2, '0')}-${String(day.getDate()).padStart(2, '0')}`;
}

async function ask(form, line) {
    const text = line.querySelector('[data-line-terms]');
    const value = (name) => (line.querySelector(`[name="${name}"]`) || form.elements[name])?.value.trim() || '';
    const question = new URLSearchParams(['supplier_id', 'currency', 'product', 'qty', 'unit'].map((name) => [name, value(name)])).toString();
    if (!text || line.dataset.asked === question) return;
    line.dataset.asked = question;
    let answer = {};
    if (value('supplier_id') && value('product')) {
        try {
            const response = await fetch(`${form.dataset.orderTerms}?${question}`, { credentials: 'same-origin', headers: { Accept: 'application/json' } });
            if (response.ok) answer = await response.json();
        } catch (_) { /* the server looks again when the order is saved */ }
    }
    if (line.dataset.asked !== question) return; // something else has been chosen meanwhile
    text.textContent = answer.text ? inLanguage(answer.text) : '';
    propose(line.querySelector('[name="price"]'), answer.price || '');
    line.dataset.days = answer.price ? answer.days : '';
    const days = [...form.querySelectorAll('[data-line]')].map((one) => one.dataset.days).filter(Boolean).map(Number);
    if (!form.dataset.dated) propose(form.elements.expected_date, days.length ? inDays(Math.max(...days)) : '');
}

export const OrderTerms = {
    init() {
        document.querySelectorAll('form[data-order-terms]').forEach((form) => {
            const all = () => form.querySelectorAll('[data-lines-body] [data-line]').forEach((line) => ask(form, line));
            if (form.elements.expected_date?.value) form.dataset.dated = 'yes';
            form.addEventListener('change', (event) => {
                const line = event.target.closest('[data-line]');
                if (line) ask(form, line);
                else if (['supplier_id', 'currency'].includes(event.target.name)) all();
            });
            all();
        });
    }
};
