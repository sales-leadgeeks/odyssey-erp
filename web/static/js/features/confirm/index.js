import { inLanguage } from '../../core/language.js';

let controller;

function init() {
    controller?.abort();
    controller = new AbortController();

    document.addEventListener('submit', (event) => {
        const form = event.target.closest('form[data-confirm]');
        if (!form) return;
        // {name} is what stands in the field of that name.
        const question = inLanguage(form.dataset.confirm).replace(/\{(\w+)\}/g, (all, name) => form.elements[name]?.value ?? all);
        if (window.confirm(question)) return;
        event.preventDefault();
    }, { signal: controller.signal });
}

function destroy() {
    controller?.abort();
    controller = undefined;
}

export const Confirm = { init, destroy };
