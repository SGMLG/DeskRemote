// Declarative event delegation binder compatible with strict CSP (zero inline on*= attributes).

export function bindDeclarativeActions(root, { click = {}, change = {}, input = {}, enter = {} } = {}) {
    if (!root || typeof root.addEventListener !== 'function') return;

    root.addEventListener('click', (event) => {
        const el = event.target && event.target.closest ? event.target.closest('[data-action]') : null;
        if (!el) return;
        const fn = click[el.dataset.action];
        if (fn) fn(el, event, el.dataset.arg);
    });

    root.addEventListener('change', (event) => {
        const el = event.target && event.target.closest ? event.target.closest('[data-change-action]') : null;
        if (!el) return;
        const fn = change[el.dataset.changeAction];
        if (fn) fn(el, event, el.dataset.arg);
    });

    root.addEventListener('input', (event) => {
        const el = event.target && event.target.closest ? event.target.closest('[data-input-action]') : null;
        if (!el) return;
        const fn = input[el.dataset.inputAction];
        if (fn) fn(el, event, el.dataset.arg);
    });

    root.addEventListener('keydown', (event) => {
        if (event.key !== 'Enter' || event.isComposing) return;
        const el = event.target && event.target.closest ? event.target.closest('[data-enter-action]') : null;
        if (!el) return;
        const fn = enter[el.dataset.enterAction];
        if (fn) fn(el, event, el.dataset.arg);
    });
}
