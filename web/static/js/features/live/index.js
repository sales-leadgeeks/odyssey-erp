/**
 * A page that shows what others do meanwhile. It asks every few seconds whether one of its parts is new.
 *
 * <div data-live="/address"><section data-live-part="name" data-live-mark="abc">…</section><p data-live-ended hidden>…</p></div>
 *
 * The answer is 204, or the parts that have another mark: {parts: [{name, mark, html}]}. The server decides each time
 * who may see them, so the page stops when it says no. Nobody asks for a page in the background.
 */
const FASTEST = 5000, SLOWEST = 15000, RESTING = 120000; // after something new, after a while without, after an error

function init(localize) {
    const page = document.querySelector('[data-live]');
    if (!page) return;
    let wait = FASTEST, timer, asking = false, ended = false;

    const parts = () => [...page.querySelectorAll('[data-live-part]')];

    // What somebody has typed or opened stays.
    const replace = (part, mark, html) => {
        const typed = new Map([...part.querySelectorAll('select, textarea, input:not([type="hidden"])')].map((field) => [field.name, field.value]));
        const opened = [...part.querySelectorAll('details[open][id]')].map((details) => details.id);
        const focus = part.contains(document.activeElement) ? document.activeElement.name : '';
        part.innerHTML = html;
        part.dataset.liveMark = mark;
        localize(part);
        typed.forEach((value, name) => {
            const field = name && part.querySelector(`[name="${name}"]:not([type="hidden"])`);
            if (!field) return;
            field.value = value;
            if (name === focus) field.focus();
        });
        opened.forEach((id) => part.querySelector(`#${id}`)?.setAttribute('open', ''));
    };

    const end = (hide) => {
        ended = true;
        if (hide) parts().forEach((part) => part.replaceChildren());
        page.querySelectorAll('[data-live-ended]').forEach((note) => { note.hidden = false; });
    };

    const ask = async () => {
        clearTimeout(timer);
        if (asking || ended || document.hidden) return;
        asking = true;
        try {
            const marks = parts().map((part) => `${part.dataset.livePart}:${part.dataset.liveMark}`).join(' ');
            const answer = await fetch(page.dataset.live, { credentials: 'same-origin', redirect: 'manual', headers: { Accept: 'application/json', 'X-Live-Marks': marks } });
            if (answer.status === 200) {
                (await answer.json()).parts.forEach(({ name, mark, html }) => {
                    const part = parts().find((candidate) => candidate.dataset.livePart === name);
                    if (part) replace(part, mark, html);
                });
                wait = FASTEST;
            } else if (answer.status === 204) {
                wait = Math.min(wait + 1000, SLOWEST);
            } else if (answer.status === 429 || answer.status >= 500) {
                wait = Math.min(wait * 2, RESTING);
            } else {
                end(true); // signed out, or no longer allowed to see it
            }
        } catch {
            wait = Math.min(wait * 2, RESTING); // no connection
        }
        asking = false;
        if (!ended) timer = setTimeout(ask, wait);
    };

    document.addEventListener('visibilitychange', () => {
        wait = FASTEST;
        ask();
    });
    timer = setTimeout(ask, FASTEST);
}

export const Live = { init };
