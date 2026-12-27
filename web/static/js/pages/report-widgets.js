// Puts the reports of a user on the home page. Each is fetched by itself, so that a slow one holds up nobody.
(function () {
    const board = document.getElementById('report-widgets');
    if (!board) return;

    async function fill(element, url) {
        const response = await fetch(url, { credentials: 'same-origin', headers: { Accept: 'text/html' } });
        if (!response.ok || response.redirected) throw new Error(url + ' answered ' + response.status);
        element.innerHTML = await response.text();
        element.dispatchEvent(new CustomEvent('odyssey:added', { bubbles: true }));
    }

    fill(board, board.dataset.src).then(async () => {
        if (!board.childElementCount) return;
        board.hidden = false;
        for (const widget of board.querySelectorAll('[data-report-widget]')) {
            await fill(widget, widget.dataset.reportWidget).catch(() => {
                widget.textContent = 'Laporan tidak dapat dimuat / The report could not be loaded';
                widget.dispatchEvent(new CustomEvent('odyssey:added', { bubbles: true }));
            });
        }
    }).catch(() => { /* whoever may not make reports has none here */ });
})();
