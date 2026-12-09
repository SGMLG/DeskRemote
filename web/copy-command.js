// Accessible declarative copy button handler using Invoker Commands (command="--copy" commandfor="<id>")
// with a single-path click fallback when CommandEvent is unsupported, plus legacyCopy fallback for LAN HTTP.

const feedbackTimers = new WeakMap();
let lastAnnouncement = '';

function legacyCopy(text) {
    const previousFocus = document.activeElement;
    const field = Object.assign(document.createElement('textarea'), { value: text });
    field.setAttribute('readonly', '');
    field.style.cssText = 'position:fixed;inset-block-start:0;opacity:0';
    document.body.append(field);
    field.select();
    try {
        return document.execCommand('copy');
    } catch {
        return false;
    } finally {
        field.remove();
        if (previousFocus && typeof previousFocus.focus === 'function') {
            previousFocus.focus({ preventScroll: true });
        }
    }
}

function reportCopyOutcome(button, ok) {
    const tip = button.nextElementSibling;
    clearTimeout(feedbackTimers.get(button));
    button.removeAttribute('data-copied');
    button.removeAttribute('data-failed');
    let message = ok ? 'Скопировано' : 'Не удалось скопировать';
    if (message === lastAnnouncement) {
        message += '\u00A0';
    }
    lastAnnouncement = message;
    if (tip) tip.textContent = '';
    void button.offsetWidth;
    button.setAttribute(ok ? 'data-copied' : 'data-failed', '');
    if (tip) {
        requestAnimationFrame(() => {
            tip.textContent = message;
        });
    }
    feedbackTimers.set(button, setTimeout(() => {
        button.removeAttribute('data-copied');
        button.removeAttribute('data-failed');
        if (tip) tip.textContent = '';
    }, 2000));
}

async function copyFromTarget(button, target) {
    const raw = target.matches('input, textarea') ? target.value : (target.innerText || target.textContent || '');
    const text = target.dataset.copyValue ? target.dataset.copyValue.trim() : raw.trim();
    if (!text) return;
    try {
        if (!navigator.clipboard || typeof navigator.clipboard.writeText !== 'function') {
            throw new Error('Clipboard API unavailable');
        }
        await navigator.clipboard.writeText(text);
        reportCopyOutcome(button, true);
    } catch {
        reportCopyOutcome(button, legacyCopy(text));
    }
}

export function bindCopyCommands(root = document) {
    if (!root || typeof root.addEventListener !== 'function') return;
    if ('CommandEvent' in window) {
        root.addEventListener('command', (event) => {
            if (event.command === '--copy' && event.source && event.target) {
                copyFromTarget(event.source, event.target);
            }
        }, true);
    } else {
        root.addEventListener('click', (event) => {
            if (event.defaultPrevented) return;
            const button = event.target && event.target.closest ? event.target.closest('button[command="--copy"]') : null;
            if (!button) return;
            const targetId = button.getAttribute('commandfor');
            const target = targetId ? document.getElementById(targetId) : null;
            if (target) copyFromTarget(button, target);
        });
    }
}
