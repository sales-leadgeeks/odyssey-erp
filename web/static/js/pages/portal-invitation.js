// An invitation to the portal arrives as /auth/login#invitation=<token>. What stands behind the # reaches
// no server log and no other site; the token goes out only with the password.
import { inLanguage } from '../core/language.js';

const card = document.getElementById('invitation');
const signIn = document.getElementById('sign-in');
const form = card.querySelector('form');
const password = form.elements.password;
const alert = card.querySelector('[role="alert"]');
let token = null;

function complain(text) {
    alert.firstElementChild.textContent = inLanguage(text);
    alert.hidden = false;
}

// leave shows the sign-in form again and takes the token out of the address.
function leave() {
    token = null;
    window.history.replaceState(null, '', window.location.pathname);
    card.hidden = true;
    signIn.hidden = false;
}

function open() {
    token = new URLSearchParams(window.location.hash.slice(1)).get('invitation');
    if (!token) return;
    form.reset();
    password.type = 'password';
    alert.hidden = true;
    card.hidden = false;
    signIn.hidden = true;
    password.focus();
}

document.getElementById('invitation-show').addEventListener('change', (event) => {
    password.type = event.target.checked ? 'text' : 'password';
});
document.getElementById('invitation-leave').addEventListener('click', (event) => {
    event.preventDefault();
    leave();
});

form.addEventListener('submit', async (event) => {
    event.preventDefault();
    const button = form.querySelector('button');
    button.disabled = true;
    alert.hidden = true;
    try {
        const response = await fetch('/portal/invitations/accept', {
            method: 'POST',
            credentials: 'same-origin',
            headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': signIn.querySelector('[name="csrf_token"]').value },
            body: JSON.stringify({ token: token, password: password.value })
        });
        if (response.status === 429) {
            complain('Terlalu banyak percobaan. Tunggu satu menit. / Too many attempts. Wait a minute.');
        } else if (!response.ok) {
            complain((await response.text()).trim());
        } else {
            const account = await response.json();
            leave();
            document.getElementById('accepted').hidden = false;
            document.getElementById('email').value = account.email;
            document.getElementById('password').focus();
        }
    } catch (_) {
        complain('Tidak ada sambungan. Coba lagi. / No connection. Try again.');
    }
    button.disabled = false;
});

window.addEventListener('hashchange', open);
open();
