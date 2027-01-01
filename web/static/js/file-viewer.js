// File Viewer - displays text files in an overlay with Markdown rendering or line numbers
class FileViewer {
    static BINARY_EXTENSIONS = new Set([
        // Executables and libraries
        '.exe', '.dll', '.so', '.dylib', '.bin', '.com',
        // Object files and compiled code
        '.o', '.obj', '.a', '.lib', '.class', '.pyc', '.pyo', '.wasm',
        // Archives and compressed
        '.zip', '.tar', '.gz', '.bz2', '.xz', '.7z', '.rar', '.jar', '.war', '.ear', '.zst', '.lz4', '.lzma',
        // Disk images and installers
        '.dmg', '.iso', '.img', '.msi', '.deb', '.rpm', '.apk', '.ipa', '.pkg', '.cab', '.snap', '.flatpak',
        // Binary documents
        '.pdf', '.doc', '.docx', '.xls', '.xlsx', '.ppt', '.pptx', '.odt', '.ods', '.odp',
        // Databases
        '.sqlite', '.db', '.mdb', '.sqlite3',
        // Audio
        '.mp3', '.wav', '.ogg', '.flac', '.aac', '.wma', '.m4a', '.opus',
        // Video
        '.mp4', '.avi', '.mov', '.wmv', '.flv', '.mkv', '.webm', '.m4v', '.3gp',
        // Fonts
        '.ttf', '.otf', '.woff', '.woff2', '.eot',
        // Design files
        '.psd', '.ai', '.sketch', '.fig', '.xd',
        // Package formats
        '.crx', '.nupkg', '.gem', '.egg', '.whl',
        // Misc binary
        '.dat',
    ]);

    static MARKDOWN_EXTENSIONS = new Set(['.md', '.markdown']);
    static HTML_EXTENSIONS = new Set(['.html', '.htm']);

    static IMAGE_EXTENSIONS = new Set([
        '.png', '.jpg', '.jpeg', '.gif', '.webp', '.svg',
        '.bmp', '.ico', '.avif', '.apng', '.tiff', '.tif',
    ]);

    constructor() {
        this.overlay = document.getElementById('file-viewer-overlay');
        this.nameEl = document.getElementById('file-viewer-name');
        this.sizeEl = document.getElementById('file-viewer-size');
        this.contentEl = document.getElementById('file-viewer-content');
        this.loadingEl = document.getElementById('file-viewer-loading');
        this.errorEl = document.getElementById('file-viewer-error');
        this.errorMsgEl = document.getElementById('file-viewer-error-msg');
        this.markdownEl = document.getElementById('file-viewer-markdown');
        this.codeEl = document.getElementById('file-viewer-code');
        this.codeBodyEl = document.getElementById('file-viewer-code-body');
        this.imageContainerEl = document.getElementById('file-viewer-image');
        this.imageEl = document.getElementById('file-viewer-image-el');
        this.htmlContainerEl = document.getElementById('file-viewer-html');
        this.htmlFrameEl = document.getElementById('file-viewer-html-frame');

        this.currentPath = '';
        this.imageZoom = 1;
        this.imagePanX = 0;
        this.imagePanY = 0;
        this._pinchStartDist = 0;
        this._pinchStartZoom = 1;
        this._panStartX = 0;
        this._panStartY = 0;
        this._panStartPanX = 0;
        this._panStartPanY = 0;
        this._isPanning = false;
        this.setupEventListeners();
        this.setupImageZoom();
    }

    setupEventListeners() {
        // Close button
        document.getElementById('file-viewer-close')?.addEventListener('click', () => this.hide());

        // Download button
        document.getElementById('file-viewer-download')?.addEventListener('click', () => this.download());

        // Error download button
        document.getElementById('file-viewer-error-download')?.addEventListener('click', () => this.download());

        // Click on overlay background to close
        this.overlay?.addEventListener('click', (e) => {
            if (e.target === this.overlay) {
                this.hide();
            }
        });

        // Escape key to close
        document.addEventListener('keydown', (e) => {
            if (e.key === 'Escape' && this.overlay && !this.overlay.classList.contains('hidden')) {
                this.hide();
            }
        });
    }

    setupImageZoom() {
        const container = this.imageContainerEl;
        const img = this.imageEl;
        if (!container || !img) return;

        // Keyboard zoom (+, -, 0)
        this._keyHandler = (e) => {
            if (this.overlay.classList.contains('hidden')) return;
            if (this.imageContainerEl.classList.contains('hidden')) return;
            if (e.key === '+' || e.key === '=') { this.zoomImage(1.25); e.preventDefault(); }
            else if (e.key === '-') { this.zoomImage(0.8); e.preventDefault(); }
            else if (e.key === '0') { this.resetImageZoom(); e.preventDefault(); }
        };
        document.addEventListener('keydown', this._keyHandler);

        // Mouse wheel zoom
        container.addEventListener('wheel', (e) => {
            e.preventDefault();
            const factor = e.deltaY < 0 ? 1.1 : 0.9;
            this.zoomImage(factor);
        }, { passive: false });

        // Double-click to toggle zoom
        img.addEventListener('dblclick', (e) => {
            e.preventDefault();
            if (this.imageZoom > 1.05) {
                this.resetImageZoom();
            } else {
                this.zoomImage(2.5);
            }
        });

        // Pinch-to-zoom (mobile)
        container.addEventListener('touchstart', (e) => {
            if (e.touches.length === 2) {
                e.preventDefault();
                this._pinchStartDist = this._touchDist(e.touches);
                this._pinchStartZoom = this.imageZoom;
            } else if (e.touches.length === 1 && this.imageZoom > 1.05) {
                this._isPanning = true;
                this._panStartX = e.touches[0].clientX;
                this._panStartY = e.touches[0].clientY;
                this._panStartPanX = this.imagePanX;
                this._panStartPanY = this.imagePanY;
            }
        }, { passive: false });

        container.addEventListener('touchmove', (e) => {
            if (e.touches.length === 2) {
                e.preventDefault();
                const dist = this._touchDist(e.touches);
                const scale = dist / this._pinchStartDist;
                this.setImageZoom(this._pinchStartZoom * scale);
            } else if (e.touches.length === 1 && this._isPanning) {
                e.preventDefault();
                const dx = e.touches[0].clientX - this._panStartX;
                const dy = e.touches[0].clientY - this._panStartY;
                this.imagePanX = this._panStartPanX + dx;
                this.imagePanY = this._panStartPanY + dy;
                this.applyImageTransform();
            }
        }, { passive: false });

        container.addEventListener('touchend', (e) => {
            if (e.touches.length < 2) {
                this._pinchStartDist = 0;
            }
            if (e.touches.length === 0) {
                this._isPanning = false;
            }
        });

        // Mouse drag to pan when zoomed (desktop)
        container.addEventListener('mousedown', (e) => {
            if (this.imageZoom <= 1.05) return;
            e.preventDefault();
            this._isPanning = true;
            this._panStartX = e.clientX;
            this._panStartY = e.clientY;
            this._panStartPanX = this.imagePanX;
            this._panStartPanY = this.imagePanY;
            container.style.cursor = 'grabbing';
        });

        document.addEventListener('mousemove', (e) => {
            if (!this._isPanning) return;
            const dx = e.clientX - this._panStartX;
            const dy = e.clientY - this._panStartY;
            this.imagePanX = this._panStartPanX + dx;
            this.imagePanY = this._panStartPanY + dy;
            this.applyImageTransform();
        });

        document.addEventListener('mouseup', () => {
            if (this._isPanning) {
                this._isPanning = false;
                container.style.cursor = this.imageZoom > 1.05 ? 'grab' : '';
            }
        });
    }

    _touchDist(touches) {
        const dx = touches[0].clientX - touches[1].clientX;
        const dy = touches[0].clientY - touches[1].clientY;
        return Math.sqrt(dx * dx + dy * dy);
    }

    zoomImage(factor) {
        this.setImageZoom(this.imageZoom * factor);
    }

    setImageZoom(newZoom) {
        this.imageZoom = Math.max(0.5, Math.min(10, newZoom));
        if (this.imageZoom <= 1.05 && this.imageZoom >= 0.95) {
            this.imageZoom = 1;
            this.imagePanX = 0;
            this.imagePanY = 0;
        }
        this.applyImageTransform();
        this.imageContainerEl.style.cursor = this.imageZoom > 1.05 ? 'grab' : '';
    }

    resetImageZoom() {
        this.imageZoom = 1;
        this.imagePanX = 0;
        this.imagePanY = 0;
        this.applyImageTransform();
        this.imageContainerEl.style.cursor = '';
    }

    applyImageTransform() {
        this.imageEl.style.transform = `translate(${this.imagePanX}px, ${this.imagePanY}px) scale(${this.imageZoom})`;
    }

    static isViewable(filename) {
        if (!filename) return false;
        if (FileViewer.isImage(filename)) return true;
        const lower = filename.toLowerCase();
        const baseName = lower.split('/').pop();
        const lastDotIdx = baseName.lastIndexOf('.');
        if (lastDotIdx >= 0) {
            const ext = baseName.substring(lastDotIdx);
            if (FileViewer.BINARY_EXTENSIONS.has(ext)) return false;
        }
        // Default: attempt to view. Backend null-byte check is the safety net.
        return true;
    }

    static isImage(filename) {
        if (!filename) return false;
        const lower = filename.toLowerCase();
        const lastDotIdx = lower.lastIndexOf('.');
        if (lastDotIdx >= 0) {
            return FileViewer.IMAGE_EXTENSIONS.has(lower.substring(lastDotIdx));
        }
        return false;
    }

    static isMarkdown(filename) {
        if (!filename) return false;
        const lower = filename.toLowerCase();
        const lastDotIdx = lower.lastIndexOf('.');
        if (lastDotIdx >= 0) {
            return FileViewer.MARKDOWN_EXTENSIONS.has(lower.substring(lastDotIdx));
        }
        return false;
    }

    static isHtml(filename) {
        if (!filename) return false;
        const lower = filename.toLowerCase();
        const lastDotIdx = lower.lastIndexOf('.');
        if (lastDotIdx >= 0) {
            return FileViewer.HTML_EXTENSIONS.has(lower.substring(lastDotIdx));
        }
        return false;
    }

    static encodePath(path) {
        return String(path || '')
            .split('/')
            .map(part => encodeURIComponent(part))
            .join('/');
    }

    async show(filePath) {
        this.currentPath = filePath;
        const sessionId = app.currentSession;
        if (!sessionId) return;

        // Show overlay with loading
        this.overlay.classList.remove('hidden');
        this.showState('loading');

        // Set filename
        const filename = filePath.split('/').pop();
        this.nameEl.textContent = filename;
        this.sizeEl.textContent = '';

        // Images: use the download endpoint directly as img src
        if (FileViewer.isImage(filename)) {
            const url = `/api/sessions/${sessionId}/files/${FileViewer.encodePath(filePath)}`;
            this.renderImage(url);
            return;
        }

        if (FileViewer.isHtml(filename)) {
            const url = `/api/sessions/${sessionId}/files/preview/${FileViewer.encodePath(filePath)}`;
            this.renderHtml(url);
            return;
        }

        try {
            const response = await fetch(`/api/sessions/${sessionId}/files/view/${filePath}`);

            if (!response.ok) {
                const ct = response.headers.get('content-type') || '';
                let errorMsg = 'Failed to load file';
                if (ct.includes('application/json')) {
                    const err = await response.json();
                    errorMsg = err.error || errorMsg;
                }

                if (response.status === 413) {
                    errorMsg = 'File is too large to view (max 2MB). Use download instead.';
                } else if (response.status === 415) {
                    errorMsg = 'Binary file cannot be viewed. Use download instead.';
                }

                this.showError(errorMsg);
                return;
            }

            const data = await response.json();

            // Update header info
            this.nameEl.textContent = data.name;
            this.sizeEl.textContent = this.formatSize(data.size);

            // Render content
            if (FileViewer.isMarkdown(data.name)) {
                const dir = filePath.includes('/') ? filePath.substring(0, filePath.lastIndexOf('/')) : '';
                const rawBase = dir ? `/api/sessions/${sessionId}/files/${dir}` : `/api/sessions/${sessionId}/files`;
                this.renderMarkdown(data.content, rawBase);
            } else {
                this.renderCode(data.content);
            }
        } catch (error) {
            console.error('FileViewer error:', error);
            this.showError('Failed to load file: ' + error.message);
        }
    }

    async showForProject(projectId, filePath) {
        this.currentPath = filePath;
        this._currentProjectId = projectId;

        this.overlay.classList.remove('hidden');
        this.showState('loading');

        const filename = filePath.split('/').pop();
        this.nameEl.textContent = filename;
        this.sizeEl.textContent = '';

        if (FileViewer.isImage(filename)) {
            const url = `/api/projects/${projectId}/files/raw/${FileViewer.encodePath(filePath)}`;
            this.renderImage(url);
            return;
        }

        if (FileViewer.isHtml(filename)) {
            const url = `/api/projects/${projectId}/files/preview/${FileViewer.encodePath(filePath)}`;
            this.renderHtml(url);
            return;
        }

        try {
            const response = await fetch(`/api/projects/${projectId}/files/view/${filePath}`);
            if (!response.ok) {
                const ct = response.headers.get('content-type') || '';
                let errorMsg = 'Failed to load file';
                if (ct.includes('application/json')) {
                    const err = await response.json();
                    errorMsg = err.error || errorMsg;
                }
                if (response.status === 413) {
                    errorMsg = 'File is too large to view (max 2MB). Use download instead.';
                } else if (response.status === 415) {
                    errorMsg = 'Binary file cannot be viewed. Use download instead.';
                }
                this.showError(errorMsg);
                return;
            }

            const data = await response.json();
            this.nameEl.textContent = data.name;
            this.sizeEl.textContent = this.formatSize(data.size);

            if (FileViewer.isMarkdown(data.name)) {
                const dir = filePath.includes('/') ? filePath.substring(0, filePath.lastIndexOf('/')) : '';
                const rawBase = dir ? `/api/projects/${projectId}/files/raw/${dir}` : `/api/projects/${projectId}/files/raw`;
                this.renderMarkdown(data.content, rawBase);
            } else {
                this.renderCode(data.content);
            }
        } catch (error) {
            console.error('FileViewer error:', error);
            this.showError('Failed to load file: ' + error.message);
        }
    }

    renderImage(url) {
        this.resetImageZoom();
        this.imageEl.onload = () => {
            this.sizeEl.textContent = `${this.imageEl.naturalWidth} × ${this.imageEl.naturalHeight}`;
        };
        this.imageEl.onerror = () => {
            this.showError('Failed to load image.');
        };
        this.imageEl.src = url;
        this.showState('image');
    }

    renderHtml(url) {
        if (!this.htmlFrameEl) {
            this.showError('HTML preview is not available.');
            return;
        }
        this.htmlFrameEl.src = url;
        this.sizeEl.textContent = 'HTML preview';
        this.showState('html');
    }

    renderMarkdown(content, rawBaseUrl) {
        FileViewer._initMarked();
        const html = window.SafeHTML?.markdown(content) ?? null;
        if (html !== null) {
            this.markdownEl.innerHTML = html;
            // Rewrite relative image src to go through the file API
            if (rawBaseUrl) {
                this.markdownEl.querySelectorAll('img').forEach(img => {
                    const src = img.getAttribute('src');
                    if (src && !src.startsWith('http://') && !src.startsWith('https://') && !src.startsWith('data:') && !src.startsWith('/')) {
                        img.src = rawBaseUrl + '/' + src;
                    }
                });
            }
            FileViewer.renderMermaid(this.markdownEl);
        } else {
            // Fallback: render as code if markdown cannot be rendered
            this.renderCode(content);
            return;
        }
        this.showState('markdown');
    }

    static _markedInitialized = false;

    static _initMarked() {
        if (FileViewer._markedInitialized || typeof marked === 'undefined') return;
        FileViewer._markedInitialized = true;
        const renderer = new marked.Renderer();
        const originalCode = renderer.code.bind(renderer);
        renderer.code = function (code, language, escaped) {
            if (language === 'mermaid' || language === 'mermaid-shard') {
                // Mermaid reads the source back from the decoded text.
                const source = code.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
                return `<div class="mermaid">${source}</div>`;
            }
            return originalCode(code, language, escaped);
        };
        marked.setOptions({ renderer, breaks: true, gfm: true });
    }

    static renderMermaid(container) {
        if (typeof mermaid !== 'undefined' && container.querySelector('.mermaid')) {
            mermaid.run({ nodes: container.querySelectorAll('.mermaid') });
        }
    }

    renderCode(content) {
        const lines = content.split('\n');
        // Remove trailing empty line if file ends with newline
        if (lines.length > 1 && lines[lines.length - 1] === '') {
            lines.pop();
        }

        let html = '';
        for (let i = 0; i < lines.length; i++) {
            html += `<tr><td class="line-number">${i + 1}</td><td class="line-content">${this.escapeHtml(lines[i])}</td></tr>`;
        }
        this.codeBodyEl.innerHTML = html;
        this.showState('code');
    }

    showState(state) {
        this.loadingEl.classList.add('hidden');
        this.errorEl.classList.add('hidden');
        this.markdownEl.classList.add('hidden');
        this.codeEl.classList.add('hidden');
        this.imageContainerEl.classList.add('hidden');
        this.htmlContainerEl?.classList.add('hidden');

        switch (state) {
            case 'loading':
                this.loadingEl.classList.remove('hidden');
                break;
            case 'error':
                this.errorEl.classList.remove('hidden');
                break;
            case 'markdown':
                this.markdownEl.classList.remove('hidden');
                break;
            case 'code':
                this.codeEl.classList.remove('hidden');
                break;
            case 'image':
                this.imageContainerEl.classList.remove('hidden');
                break;
            case 'html':
                this.htmlContainerEl?.classList.remove('hidden');
                break;
        }
    }

    showError(message) {
        this.errorMsgEl.textContent = message;
        this.showState('error');
    }

    download() {
        if (!this.currentPath) return;

        // For markdown with rendered images, download as self-contained HTML
        if (FileViewer.isMarkdown(this.currentPath) && !this.markdownEl.classList.contains('hidden')) {
            this.downloadMarkdownWithImages();
            return;
        }

        if (this._currentProjectId) {
            const url = `/api/projects/${this._currentProjectId}/files/raw/${this.currentPath}`;
            window.open(url, '_blank');
            return;
        }
        const sessionId = app.currentSession;
        if (!sessionId) return;

        const url = `/api/sessions/${sessionId}/files/${this.currentPath}`;
        window.open(url, '_blank');
    }

    async downloadMarkdownWithImages() {
        const clone = this.markdownEl.cloneNode(true);
        const images = clone.querySelectorAll('img');

        // Convert all images to base64 data URIs
        for (const img of images) {
            const src = img.getAttribute('src');
            if (!src || src.startsWith('data:')) continue;
            try {
                const response = await fetch(src);
                const blob = await response.blob();
                const dataUri = await new Promise((resolve) => {
                    const reader = new FileReader();
                    reader.onloadend = () => resolve(reader.result);
                    reader.readAsDataURL(blob);
                });
                img.src = dataUri;
            } catch (e) {
                console.warn('Failed to embed image:', src, e);
            }
        }

        const title = this.escapeHtml(this.nameEl.textContent);
        const filename = this.currentPath.split('/').pop().replace(/\.(md|markdown)$/i, '.html');
        const html = `<!DOCTYPE html>
<html>
<head>
<meta charset="utf-8">
<title>${title}</title>
<style>
body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif; max-width: 800px; margin: 40px auto; padding: 0 20px; line-height: 1.6; color: #333; }
img { max-width: 100%; }
pre { background: #f5f5f5; padding: 12px; border-radius: 4px; overflow-x: auto; }
code { background: #f5f5f5; padding: 2px 4px; border-radius: 3px; font-size: 0.9em; }
pre code { background: none; padding: 0; }
table { border-collapse: collapse; width: 100%; }
th, td { border: 1px solid #ddd; padding: 8px; text-align: left; }
th { background: #f5f5f5; }
blockquote { border-left: 4px solid #ddd; margin: 0; padding-left: 16px; color: #666; }
h1, h2, h3, h4, h5, h6 { margin-top: 1.5em; margin-bottom: 0.5em; }
</style>
</head>
<body>
${clone.innerHTML}
</body>
</html>`;

        const blob = new Blob([html], { type: 'text/html' });
        const url = URL.createObjectURL(blob);
        const a = document.createElement('a');
        a.href = url;
        a.download = filename;
        a.click();
        URL.revokeObjectURL(url);
    }

    showPlanContent(content, title) {
        this.overlay.classList.remove('hidden');
        this.currentPath = '';
        this.nameEl.textContent = title || 'Plan';
        this.sizeEl.textContent = this.formatSize(content.length);
        this.renderMarkdown(content);
    }

    hide() {
        this.overlay?.classList.add('hidden');
        // Clean up content
        this.markdownEl.innerHTML = '';
        this.codeBodyEl.innerHTML = '';
        this.imageEl.src = '';
        this.imageEl.onload = null;
        this.imageEl.onerror = null;
        if (this.htmlFrameEl) {
            this.htmlFrameEl.src = 'about:blank';
        }
        this.resetImageZoom();
        this.currentPath = '';
        this._currentProjectId = null;

        // Refocus terminal
        if (window.terminalManager) {
            window.terminalManager.focus();
        }
    }

    formatSize(bytes) {
        if (bytes === 0) return '0 B';
        const k = 1024;
        const sizes = ['B', 'KB', 'MB', 'GB'];
        const i = Math.floor(Math.log(bytes) / Math.log(k));
        return parseFloat((bytes / Math.pow(k, i)).toFixed(1)) + ' ' + sizes[i];
    }

    // Escape for BOTH text and attribute contexts: the textContent -> innerHTML
    // trick this used to do does NOT escape the double quote, so interpolating
    // into an attribute truncated the value at the first `"` it contained.
    escapeHtml(text) {
        if (text === null || text === undefined) return '';
        return String(text)
            .replace(/&/g, '&amp;')
            .replace(/</g, '&lt;')
            .replace(/>/g, '&gt;')
            .replace(/"/g, '&quot;')
            .replace(/'/g, '&#39;');
    }
}

// Initialize file viewer
window.fileViewer = new FileViewer();
