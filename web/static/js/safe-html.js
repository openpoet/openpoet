/**
 * SafeHTML — one place to turn text into markup.
 *
 * Everything the app renders from messages, documents, tool output, file names
 * or cards goes through one of these helpers:
 *   markdown(text)   HTML for innerHTML, or null when it cannot be produced
 *   jsString(value)  a value inside a single-quoted string of an inline handler
 *   color(value)     a hex color inside a style attribute
 *   webURL(value)    an http(s) URL (or app path) to open, or null
 */
class SafeHTML {
    static _purifier = null;

    static _getPurifier() {
        if (SafeHTML._purifier) return SafeHTML._purifier;
        if (typeof DOMPurify === 'undefined') return null;
        const purifier = DOMPurify(window);
        if (!purifier.isSupported) return null;
        // Links may open a new tab, never reuse or name another window.
        purifier.addHook('afterSanitizeAttributes', node => {
            if (!node.hasAttribute?.('target')) return;
            if (node.getAttribute('target') === '_blank') {
                node.setAttribute('rel', 'noopener noreferrer');
            } else {
                node.removeAttribute('target');
            }
        });
        SafeHTML._purifier = purifier;
        return purifier;
    }

    /**
     * Render markdown. Returns null when the libraries are not loaded or the
     * text cannot be parsed: the caller then shows the text as plain text.
     */
    static markdown(text) {
        const purifier = SafeHTML._getPurifier();
        if (!purifier || typeof marked === 'undefined') return null;
        try {
            return purifier.sanitize(marked.parse(String(text ?? '')), {
                // <style> would restyle the whole app; forms would post to it.
                FORBID_TAGS: ['style', 'form'],
                ADD_ATTR: ['target'],
            });
        } catch (e) {
            console.warn('SafeHTML: could not render markdown', e);
            return null;
        }
    }

    /**
     * Escape a value for onclick="fn('…')". The browser decodes the attribute
     * before it parses the script, so the string is escaped for JavaScript
     * first (which also keeps "C:\Users\dev" intact) and for HTML second.
     */
    static jsString(value) {
        return String(value ?? '')
            .replace(/\\/g, '\\\\')
            .replace(/'/g, "\\'")
            .replace(/\n/g, '\\n')
            .replace(/\r/g, '\\r')
            .replace(/\u2028/g, '\\u2028')
            .replace(/\u2029/g, '\\u2029')
            .replace(/&/g, '&amp;')
            .replace(/"/g, '&quot;')
            .replace(/</g, '&lt;')
            .replace(/>/g, '&gt;');
    }

    static color(value, fallback = '#7aa2f7') {
        return /^#[0-9a-f]{3,8}$/i.test(value || '') ? value : fallback;
    }

    static webURL(value) {
        try {
            const url = new URL(value, window.location.origin);
            return url.protocol === 'https:' || url.protocol === 'http:' ? url.href : null;
        } catch (e) {
            return null;
        }
    }
}
window.SafeHTML = SafeHTML;
