/**
 * Lines of a form that can be added and removed.
 *
 * <section data-lines>
 *   <table><tbody data-lines-body><tr data-line>…<button type="button" data-line-remove>…</tr></tbody></table>
 *   <template data-line-template><tr data-line>…</tr></template>
 *   <button type="button" data-line-add hidden>…</button>
 * </section>
 */
function init() {
    document.querySelectorAll('[data-line-add], [data-line-remove]').forEach((button) => { button.hidden = false; });
    document.addEventListener('click', (event) => {
        const lines = event.target.closest('[data-lines]');
        if (!lines) return;
        const body = lines.querySelector('[data-lines-body]');
        if (event.target.closest('[data-line-add]')) {
            body.append(lines.querySelector('[data-line-template]').content.cloneNode(true));
            const line = body.lastElementChild;
            line.querySelectorAll('[data-line-remove]').forEach((button) => { button.hidden = false; });
            line.querySelector('input, select')?.focus();
        }
        const remove = event.target.closest('[data-line-remove]');
        if (remove) {
            remove.closest('[data-line]').remove();
            lines.querySelector('[data-line-add]')?.focus();
        }
    });
}

export const Lines = { init };
