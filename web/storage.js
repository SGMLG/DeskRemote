// Safe sessionStorage wrappers and HTML escaping utilities.

export function safeStorageSet(key, value) {
    try {
        sessionStorage.setItem(key, value);
    } catch (e) {}
}

export function safeStorageGet(key) {
    try {
        return sessionStorage.getItem(key);
    } catch (e) {
        return null;
    }
}

export function safeStorageRemove(key) {
    try {
        sessionStorage.removeItem(key);
    } catch (e) {}
}

export function escapeHtml(str) {
    if (!str) return '';
    return String(str)
        .replace(/&/g, '&amp;')
        .replace(/</g, '&lt;')
        .replace(/>/g, '&gt;')
        .replace(/"/g, '&quot;')
        .replace(/'/g, '&#39;');
}

export function escapeAttr(str) {
    if (!str) return '';
    return String(str)
        .replace(/\\/g, '\\\\')
        .replace(/'/g, "\\'")
        .replace(/"/g, '&quot;');
}
