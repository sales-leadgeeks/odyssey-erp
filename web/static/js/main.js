/**
 * Odyssey ERP - Main JavaScript Entry Point
 * Initializes all modules following state-driven architecture
 */

// Core modules
import { inLanguage } from './core/language.js';
import { Loading } from './core/toast.js';
import { Shortcuts } from './core/shortcuts.js';
import { DevTools } from './core/store.js';

// Feature modules (state-driven architecture)
import { Theme } from './features/theme/index.js';
import { Sidebar, Navigation } from './features/sidebar/index.js';
import { Header } from './features/header/index.js';
import { Menu } from './features/menu/index.js';
import { Modal } from './features/modal/index.js';
import { Toast } from './features/toast/index.js';
import { Lookup } from './features/lookup/index.js';
import { DateRangePicker } from './features/datepicker/index.js';
import { TableEdit } from './features/table-edit/index.js';
import { Tabs } from './features/tabs/index.js';
import { Upload } from './features/upload/index.js';
import { Slideout } from './features/slideout/index.js';
import { Form } from './features/form/index.js';
import { ComboBox } from './features/combobox/index.js';
import { GlobalSearch } from './features/global-search/index.js';
import { StockTake } from './features/inventory/stock-take.js';
import { Confirm } from './features/confirm/index.js';
import { APPaymentAllocation } from './features/ap-payment-allocation/index.js';
import { Lines } from './features/lines/index.js';
import { Prices } from './features/prices/index.js';
import { OrderTerms } from './features/order-terms/index.js';
import { Pick } from './features/pick/index.js';
import { Live } from './features/live/index.js';
import './pages/finance-payment-operations.js';

// Component modules
import { Inspector } from './components/inspector.js';
import { DataTable } from './features/datatable/index.js';
import { FilterBar } from './components/filterbar.js';
import { Forms } from './components/forms.js';
import { Export } from './components/export.js';
import { Charts } from './components/charts.js';
import { Progress } from './components/progress.js';

// An address that was opened again for somebody from another site (internal/app/arrive.go) goes without the mark: with
// it, it would not be opened again for whoever gets a copy.
if (/[?&]arrived=1(&|$)/.test(window.location.search)) {
    const search = window.location.search.replace(/([?&])arrived=1(&|$)/, (_, before, after) => (after ? before : ''));
    window.history.replaceState(window.history.state, '', window.location.pathname + search + window.location.hash);
}

const FLASH_KIND_TO_TOAST_VARIANT = {
    'success': 'success',
    'error': 'error',
    'danger': 'error',
    'warning': 'warning',
    'info': 'info',
    'neutral': 'info'
};

function bridgeServerFlashToToast() {
    const flashEl = document.getElementById('server-flash');
    if (!flashEl) return;

    const message = inLanguage(flashEl.dataset.flashMessage || '');
    const kind = flashEl.dataset.flashKind;
    
    if (!message) return;

    const variant = FLASH_KIND_TO_TOAST_VARIANT[kind] || 'info';
    
    switch (variant) {
        case 'success':
            Toast.success(message);
            break;
        case 'error':
            Toast.error(message);
            break;
        case 'warning':
            Toast.warning(message);
            break;
        default:
            Toast.info(message);
    }
    
    flashEl.remove();
}

// Texts of a page have both languages. Options are often names, so only those that are marked are
// texts; lines that a form adds come from a template.
function localizeBilingualContent(language, root = document.body) {
    const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT, {
        acceptNode(node) {
            const parent = node.parentElement;
            // What people wrote is not a text in two languages, whatever stands in it.
            if (parent?.closest('[data-verbatim]')) return NodeFilter.FILTER_REJECT;
            if (!parent || ['SCRIPT', 'STYLE', 'TEXTAREA'].includes(parent.tagName)) return NodeFilter.FILTER_REJECT;
            if (parent.tagName === 'OPTION' && !parent.hasAttribute('data-bilingual')) return NodeFilter.FILTER_REJECT;
            return node.nodeValue.includes(' / ') ? NodeFilter.FILTER_ACCEPT : NodeFilter.FILTER_REJECT;
        }
    });

    const nodes = [];
    while (walker.nextNode()) nodes.push(walker.currentNode);
    nodes.forEach((node) => {
        node.nodeValue = inLanguage(node.nodeValue, language);
    });
    root.querySelectorAll('[placeholder*=" / "], [aria-label*=" / "], [data-tooltip*=" / "]').forEach((element) => {
        ['placeholder', 'aria-label', 'data-tooltip'].forEach((name) => {
            const text = element.getAttribute(name);
            if (text?.includes(' / ')) element.setAttribute(name, inLanguage(text, language));
        });
    });
    root.querySelectorAll('template').forEach((template) => localizeBilingualContent(language, template.content));
}

function applyShellLanguage(language) {
    const normalized = language === 'en' ? 'en' : 'id';
    document.documentElement.lang = normalized;
    document.documentElement.dataset.uiLanguage = normalized;
    const dictionary = {
        id: { create: 'Buat Baru', profile: 'Profil', settings: 'Pengaturan', logout: 'Keluar' },
        en: { create: 'Create New', profile: 'Profile', settings: 'Settings', logout: 'Sign out' }
    };
    document.querySelectorAll('[data-i18n]').forEach((element) => {
        const value = dictionary[normalized][element.dataset.i18n];
        if (value) element.textContent = value;
    });
}

function applyReleaseProfileVisibility(workspace) {
    const allowedPathPrefixes = Array.isArray(workspace?.allowedPathPrefixes)
        ? workspace.allowedPathPrefixes.filter((path) => typeof path === 'string' && path.startsWith('/'))
        : (Array.isArray(workspace?.allowedPaths) ? workspace.allowedPaths.filter((path) => typeof path === 'string' && path.startsWith('/')) : []);
    const allowedExactPaths = Array.isArray(workspace?.allowedExactPaths)
        ? workspace.allowedExactPaths.filter((path) => typeof path === 'string' && path.startsWith('/'))
        : [];
    const blockedPathPrefixes = Array.isArray(workspace?.blockedPathPrefixes)
        ? workspace.blockedPathPrefixes.filter((path) => typeof path === 'string' && path.startsWith('/'))
        : [];
    if (allowedPathPrefixes.length === 0 && allowedExactPaths.length === 0) return;

    const isAllowed = (href) => {
        let pathname;
        try {
            pathname = new URL(href, window.location.origin).pathname;
        } catch (_) {
            return true;
        }
        if (blockedPathPrefixes.some((prefix) => pathname === prefix || pathname.startsWith(`${prefix}/`))) return false;
        if (allowedExactPaths.includes(pathname)) return true;
        if (allowedPathPrefixes.includes('/')) return true;
        return allowedPathPrefixes.some((prefix) => pathname === prefix || pathname.startsWith(`${prefix}/`));
    };

    document.querySelectorAll('.sidebar-nav a[href]').forEach((link) => {
        link.hidden = !isAllowed(link.getAttribute('href') || '');
    });
    document.querySelectorAll('.sidebar-nav details').forEach((menu) => {
        menu.hidden = !menu.querySelector('a[href]:not([hidden])');
    });
    document.querySelectorAll('.sidebar-nav > .sidebar-section').forEach((section) => {
        section.hidden = !section.querySelector('a[href]:not([hidden])');
    });
    document.querySelectorAll('.sidebar-nav > a[href], .sidebar-nav > .sidebar-section-title').forEach((element) => {
        if (element.matches('a[href]')) {
            element.hidden = !isAllowed(element.getAttribute('href') || '');
        } else if (!element.nextElementSibling?.matches('a[href]:not([hidden]), details:not([hidden])')) {
            element.hidden = true;
        }
    });
}

function applyInitialLanguage() {
    const language = document.documentElement.dataset.uiLanguage || 'id';
    localizeBilingualContent(language);
    applyShellLanguage(language);
    document.documentElement.dataset.uiLocalized = 'true';
    // What a script adds later says so, see js/pages/report-widgets.js.
    document.addEventListener('odyssey:added', (event) => localizeBilingualContent(language, event.target));
}

async function applyWorkspacePreferences() {
    try {
        const response = await fetch('/api/me', { credentials: 'same-origin', headers: { Accept: 'application/json' } });
        if (!response.ok) return;

        const workspace = await response.json();
        applyReleaseProfileVisibility(workspace);
        const user = workspace.user;
        const name = user.name || user.email || 'Pengguna';
        const initial = Array.from(name.trim())[0] || 'U';
        document.querySelectorAll('[data-current-user-name]').forEach((element) => { element.textContent = name; });
        document.querySelectorAll('[data-current-user-email]').forEach((element) => { element.textContent = user.email || '—'; });
        document.querySelectorAll('[data-current-user-avatar]').forEach((element) => { element.textContent = initial.toUpperCase(); });
        document.querySelectorAll('[data-notification-control]').forEach((element) => { element.hidden = !user.notifications; });

        const companySelect = document.querySelector('[data-active-company]');
        if (companySelect) {
            companySelect.replaceChildren();
            (workspace.companies || []).forEach((company) => {
                const option = new Option(company.name, String(company.id), false, company.id === workspace.activeCompanyID);
                companySelect.add(option);
            });
            if (companySelect.options.length === 0) {
                companySelect.add(new Option('Tidak ada perusahaan yang ditugaskan', '', true, true));
                companySelect.disabled = true;
            } else {
                companySelect.disabled = false;
            }
            companySelect.addEventListener('change', () => companySelect.form?.requestSubmit(), { once: true });
        }

        const language = user.language === 'en' ? 'en' : 'id';
        const renderedLanguage = document.documentElement.dataset.uiLanguage || 'id';
        localStorage.setItem('odyssey.language', language);
        if (language !== renderedLanguage) {
            window.location.reload();
            return;
        }
        applyShellLanguage(language);

        const savedTheme = localStorage.getItem('odyssey.theme');
        if (savedTheme === 'dark' || savedTheme === 'light') {
            Theme.apply(savedTheme);
        } else {
            const preference = user.theme || 'system';
            const theme = preference === 'system'
                ? (window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light')
                : preference;
            Theme.apply(theme);
        }
    } catch (_) {
        // The shell remains usable with its safe default values.
    }
}

function persistLanguagePreferenceOnSubmit() {
    const form = document.querySelector('form[action="/settings"]');
    const language = form?.querySelector('[name="language"]');
    form?.addEventListener('submit', () => {
        if (language?.value === 'id' || language?.value === 'en') {
            localStorage.setItem('odyssey.language', language.value);
        }
    });
}

function csrfToken() {
    return document.querySelector('meta[name="csrf-token"]')?.content || '';
}

function escapeNotificationText(value) {
    const span = document.createElement('span');
    span.textContent = value || '';
    return span.innerHTML.replaceAll('"', '&quot;');
}

function safeNotificationURL(value) {
    return typeof value === 'string' && value.startsWith('/') && !value.startsWith('//') ? value : '#';
}

async function refreshNotifications() {
    const badge = document.querySelector('[data-notification-count]');
    const list = document.querySelector('[data-notification-list]');
    if (!badge || !list) return;
    const [countResponse, listResponse] = await Promise.all([
        fetch('/api/notifications/unread-count', { credentials: 'same-origin', headers: { Accept: 'application/json' } }),
        fetch('/api/notifications?limit=10', { credentials: 'same-origin', headers: { Accept: 'application/json' } })
    ]);
    if (!countResponse.ok || !listResponse.ok) return;
    const count = (await countResponse.json()).count || 0;
    const notifications = (await listResponse.json()).notifications || [];
    badge.textContent = count > 99 ? '99+' : String(count);
    badge.hidden = count === 0;
    // What is loaded after the page has both languages as well. Each line of a text is one, or a name.
    const line = (text) => escapeNotificationText(inLanguage(text));
    const focused = list.contains(document.activeElement);
    list.innerHTML = notifications.length === 0
        ? `<p class="notification-empty">${line('Tidak ada notifikasi / No notices')}</p>`
        : notifications.map((item) => `<a class="notification-item${item.readAt ? '' : ' notification-item--unread'}" href="${escapeNotificationText(safeNotificationURL(item.url))}" data-notification-id="${Number(item.id)}"><strong>${line(item.title)}</strong>${(item.body || '').split('\n').map((text) => `<span>${line(text)}</span>`).join('')}</a>`).join('');
    if (focused) list.querySelector('a')?.focus({ preventScroll: true });
}

function markNotificationRead(id) {
    // The browser is about to leave the page for the notice.
    return fetch(`/api/notifications/${id}/read`, { method: 'POST', credentials: 'same-origin', keepalive: true, headers: { 'X-CSRF-Token': csrfToken() } });
}

// The header opens and closes the list, as it does the menu of the user. Here is what stands in it.
function initNotifications() {
    document.addEventListener('click', (event) => {
        const item = event.target.closest('[data-notification-id]');
        if (item) markNotificationRead(item.dataset.notificationId).catch(() => {});
    });
    document.querySelector('[data-notification-trigger]')?.addEventListener('click', () => {
        refreshNotifications().catch(() => {});
    });
    document.querySelector('[data-notification-read-all]')?.addEventListener('click', async () => {
        await fetch('/api/notifications/read-all', { method: 'POST', credentials: 'same-origin', headers: { 'X-CSRF-Token': csrfToken() } });
        await refreshNotifications();
    });
    refreshNotifications().catch(() => {});
}

// Initialize all modules on DOMContentLoaded
document.addEventListener('DOMContentLoaded', () => {
    // Features (state-driven architecture)
    Theme.init();
    applyInitialLanguage();
    applyWorkspacePreferences();
    persistLanguagePreferenceOnSubmit();
	initNotifications();
    Sidebar.init();
    Navigation.init();
    Header.init();
    Menu.init();
    Modal.init();
    Toast.init();
    Lookup.init();
    DateRangePicker.init();
    TableEdit.init();
    Tabs.init();
    Upload.init();
    Slideout.init();
    Form.init();
    ComboBox.init();
    DataTable.init();
    StockTake.init();
    Confirm.init();
    APPaymentAllocation.init();
    Lines.init();
    Prices.init();
    OrderTerms.init();
    Pick.init();
    Live.init((part) => localizeBilingualContent(document.documentElement.dataset.uiLanguage, part));

    // Core
    Shortcuts.init();
    Loading.init();

    // Components
    Inspector.init();
    FilterBar.init();
    Forms.init();
    Export.init();
    Charts.init();
    Progress.init();
    
    bridgeServerFlashToToast();

    // Register stores with DevTools for inspection
    DevTools.register('theme', Theme);
    DevTools.register('modal', Modal);
    DevTools.register('toast', Toast);
    DevTools.register('form', Form);
    DevTools.register('combobox', ComboBox);
    DevTools.register('tabs', Tabs);
    DevTools.register('upload', Upload);
    DevTools.register('slideout', Slideout);
    DevTools.register('datatable', DataTable);

    // Expose globally for inline usage
    window.OdysseyToast = Toast;
    window.OdysseyLoading = Loading;
    window.OdysseyModal = Modal;
    window.OdysseyMenu = Menu;
    window.OdysseyInspector = Inspector;
    window.OdysseyDataTable = DataTable;
    window.OdysseyTheme = Theme;
    window.OdysseySidebar = Sidebar;
    window.OdysseyHeader = Header;
    window.OdysseyLookup = Lookup;
    window.OdysseyDateRangePicker = DateRangePicker;
    window.OdysseyTableEdit = TableEdit;
    window.OdysseyExport = Export;
    window.OdysseyCharts = Charts;
    window.OdysseyTabs = Tabs;
    window.OdysseyUpload = Upload;
    window.OdysseySlideout = Slideout;
    window.OdysseyProgress = Progress;
    window.OdysseyForm = Form;
    window.OdysseyComboBox = ComboBox;

    console.log('Odyssey ERP initialized');
    console.log('Tip: Run OdysseyDevTools.enable() for debug mode');
});
