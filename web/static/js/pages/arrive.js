// Somebody has come from another site. The browser sends the cookie of their session only when a page of ours opens
// the address, so this one opens it again, with what stands behind the #. See internal/app/arrive.go.
document.addEventListener('DOMContentLoaded', () => {
    window.location.replace(document.getElementById('arrive').getAttribute('href') + window.location.hash);
});
