// The link in the email is /auth/new-password#token=<token>. What stands behind the # reaches no server log and no other site;
// the token goes out only with the new password.
const form = document.getElementById('new-password');
const token = new URLSearchParams(window.location.hash.slice(1)).get('token');
if (token) {
    form.elements.token.value = token;
    window.history.replaceState(null, '', window.location.pathname);
}
document.getElementById('no-token').hidden = form.elements.token.value !== '';
