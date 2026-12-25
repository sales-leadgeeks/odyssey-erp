// An invitation to the portal arrives as /auth/login#invitation=<token>. What stands behind the # reaches
// no server log and no other site; the token goes out only with the password.
import { inLanguage } from '../core/language.js';

const token = new URLSearchParams(window.location.hash.slice(1)).get('invitation');
const card = document.getElementById('invitation');
const signIn = document.getElementById('sign-in');

if (token && card && signIn) {
    const form = card.querySelector('form');
    const button = form.querySelector('button');
    const alert = card.querySelector('[role="alert"]');
    const complain = (text) => {
        alert.firstElementChild.textContent = inLanguage(text);
        alert.hidden = false;
    };
    card.hidden = false;
    signIn.hidden = true;
    form.elements.password.focus();

    form.addEventListener('submit', async (event) => {
        event.preventDefault();
        button.disabled = true;
        alert.hidden = true;
        try {
            const response = await fetch('/portal/invitations/accept', {
                method: 'POST',
                credentials: 'same-origin',
                headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': signIn.querySelector('[name="csrf_token"]').value },
                body: JSON.stringify({ token: token, password: form.elements.password.value })
            });
            if (response.status === 429) {
                complain('Terlalu banyak percobaan. Tunggu satu menit. / Too many attempts. Wait a minute.');
            } else if (!response.ok) {
                complain((await response.text()).trim());
            } else {
                window.history.replaceState(null, '', window.location.pathname);
                card.hidden = true;
                signIn.hidden = false;
                document.getElementById('accepted').hidden = false;
                document.getElementById('email').focus();
            }
        } catch (_) {
            complain('Tidak ada sambungan. Coba lagi. / No connection. Try again.');
        }
        button.disabled = false;
    });
}
