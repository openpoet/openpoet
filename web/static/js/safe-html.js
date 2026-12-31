/**
 * SafeHTML — one place to turn text into markup.
 *
 * Everything the app renders from messages, documents, tool output, file names
 * or cards goes through one of these helpers:
 *   markdown(text)   HTML for innerHTML, or null when it cannot be produced
 *   jsString(value)  a value inside a single-quoted string of an inline handler
 *   color(value)     any CSS color as #rrggbb, for a style attribute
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
                // An id from the text must not answer for one of the app's.
                SANITIZE_NAMED_PROPS: true,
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

    /**
     * Always #rrggbb, so that a caller can append an alpha suffix ("22").
     * Transparency in the value is dropped; what is not a color gives the
     * fallback.
     */
    static color(value, fallback = '#7aa2f7') {
        const text = String(value ?? '').trim();
        const long = /^#([0-9a-f]{6})(?:[0-9a-f]{2})?$/i.exec(text);
        if (long) return `#${long[1]}`;
        const short = /^#([0-9a-f])([0-9a-f])([0-9a-f])[0-9a-f]?$/i.exec(text);
        if (short) return `#${short.slice(1).map(digit => digit + digit).join('')}`;

        // red, rgb(), hsl(), var(): the browser resolves them. The parent has a
        // color no tag uses, so a value that only inherits (an undefined
        // variable, currentColor) is told apart from a color.
        const parent = document.createElement('span');
        const probe = parent.appendChild(document.createElement('span'));
        parent.style.color = 'rgba(1, 2, 3, 0.5)';
        probe.style.color = text;
        if (!probe.style.color || probe.style.color === 'initial') return fallback;
        document.body.appendChild(parent);
        const inherited = getComputedStyle(parent).color;
        const resolved = getComputedStyle(probe).color;
        parent.remove();
        if (resolved === inherited || resolved === 'rgba(0, 0, 0, 0)') return fallback;
        let channels = /^rgba?\((\d+), (\d+), (\d+)/.exec(resolved)?.slice(1).map(Number);
        if (!channels) {
            // oklch(), color() and the like keep their notation: paint one
            // pixel, without the alpha, which would change the channels.
            const canvas = document.createElement('canvas');
            canvas.width = canvas.height = 1;
            const context = canvas.getContext('2d');
            if (!context) return fallback;
            context.fillStyle = resolved.replace(/ \/ [^)]+\)$/, ')');
            context.fillRect(0, 0, 1, 1);
            channels = [...context.getImageData(0, 0, 1, 1).data].slice(0, 3);
        }
        return `#${channels.map(channel => channel.toString(16).padStart(2, '0')).join('')}`;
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
