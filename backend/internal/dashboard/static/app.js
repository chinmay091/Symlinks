// Symlinks Dashboard — vanilla JS
(function () {
    'use strict';

    const API_BASE = window.location.origin;
    const WS_URL = `ws://${window.location.host}/api/ws`;

    let ws = null;
    let liveEvents = [];
    const MAX_LIVE_EVENTS = 100;

    // --- Navigation ---
    document.querySelectorAll('.nav-link').forEach(link => {
        link.addEventListener('click', (e) => {
            e.preventDefault();
            const page = link.dataset.page;
            document.querySelectorAll('.nav-link').forEach(l => l.classList.remove('active'));
            link.classList.add('active');
            document.querySelectorAll('.page').forEach(p => p.classList.remove('active'));
            document.getElementById(`page-${page}`).classList.add('active');

            if (page === 'rules') loadRules();
            if (page === 'history') loadHistory();
        });
    });

    // --- API Fetching ---
    async function fetchJSON(endpoint) {
        const res = await fetch(`${API_BASE}${endpoint}`);
        return res.json();
    }

    async function loadStatus() {
        try {
            const data = await fetchJSON('/api/status');
            document.getElementById('statProcessed').textContent = data.files_processed;
            document.getElementById('statFailed').textContent = data.files_failed;
            document.getElementById('statSkipped').textContent = data.files_skipped;
            document.getElementById('statBytes').textContent = formatBytes(data.bytes_moved);
            document.getElementById('statUptime').textContent = data.uptime;
            document.getElementById('statRules').textContent = data.rules_count;
        } catch (e) {
            console.error('Failed to load status:', e);
        }
    }

    async function loadRules() {
        try {
            const rules = await fetchJSON('/api/rules');
            const container = document.getElementById('rulesList');
            if (!rules || rules.length === 0) {
                container.innerHTML = '<div class="empty-state">No rules configured</div>';
                return;
            }
            container.innerHTML = rules.map(renderRuleCard).join('');
        } catch (e) {
            console.error('Failed to load rules:', e);
        }
    }

    async function loadHistory() {
        try {
            const events = await fetchJSON('/api/events/history?limit=200');
            const container = document.getElementById('historyEvents');
            if (!events || events.length === 0) {
                container.innerHTML = '<div class="empty-state">No events recorded yet</div>';
                return;
            }
            container.innerHTML = events.map(renderHistoryItem).join('');
        } catch (e) {
            console.error('Failed to load history:', e);
        }
    }

    // --- WebSocket ---
    function connectWebSocket() {
        ws = new WebSocket(WS_URL);

        ws.onopen = () => {
            document.getElementById('connectionDot').classList.add('connected');
            document.getElementById('connectionStatus').textContent = 'Connected';
        };

        ws.onclose = () => {
            document.getElementById('connectionDot').classList.remove('connected');
            document.getElementById('connectionStatus').textContent = 'Reconnecting...';
            setTimeout(connectWebSocket, 3000);
        };

        ws.onerror = () => {
            ws.close();
        };

        ws.onmessage = (e) => {
            const event = JSON.parse(e.data);
            handleLiveEvent(event);
        };
    }

    function handleLiveEvent(event) {
        liveEvents.unshift(event);
        if (liveEvents.length > MAX_LIVE_EVENTS) {
            liveEvents = liveEvents.slice(0, MAX_LIVE_EVENTS);
        }

        // Update live feed
        const liveContainer = document.getElementById('liveEvents');
        const html = liveEvents.map(renderEventItem).join('');
        liveContainer.innerHTML = html || '<div class="empty-state">Waiting for events...</div>';

        // Update recent events on overview (last 10)
        const recentContainer = document.getElementById('recentEvents');
        const recentHtml = liveEvents.slice(0, 10).map(renderEventItem).join('');
        recentContainer.innerHTML = recentHtml || '<div class="empty-state">No events yet</div>';

        // Refresh stats
        loadStatus();
    }

    // --- Renderers ---
    function renderEventItem(event) {
        let icon, iconClass;
        if (event.error) {
            icon = '❌'; iconClass = 'error';
        } else if (event.method === 'skip') {
            icon = '⏭️'; iconClass = 'skip';
        } else if (event.method === 'dry_run') {
            icon = '🔍'; iconClass = 'dry';
        } else {
            icon = '✅'; iconClass = 'success';
        }

        const time = event.timestamp ? new Date(event.timestamp).toLocaleTimeString() : '';
        const meta = event.error
            ? `Error: ${event.error}`
            : `${event.action || 'move'} → ${event.method} ${event.conflict ? `(${event.conflict})` : ''} ${event.duration || ''}`;

        return `
            <div class="event-item">
                <div class="event-icon ${iconClass}">${icon}</div>
                <div class="event-details">
                    <div class="event-file">${escapeHtml(event.file || event.file_name || 'unknown')}</div>
                    <div class="event-meta">${escapeHtml(meta)}</div>
                </div>
                <div class="event-time">${time}</div>
            </div>
        `;
    }

    // renderHistoryItem renders an event from the SQLite store (EventRow format).
    function renderHistoryItem(row) {
        let icon, iconClass;
        if (row.status === 'error') {
            icon = '❌'; iconClass = 'error';
        } else if (row.status === 'skipped') {
            icon = '⏭️'; iconClass = 'skip';
        } else if (row.status === 'dry_run') {
            icon = '🔍'; iconClass = 'dry';
        } else {
            icon = '✅'; iconClass = 'success';
        }

        const time = row.timestamp ? new Date(row.timestamp).toLocaleString() : '';
        const meta = row.error
            ? `Error: ${row.error}`
            : `${row.action || 'move'} → ${row.method} ${row.duration_ms ? `(${row.duration_ms}ms)` : ''}`;

        return `
            <div class="event-item">
                <div class="event-icon ${iconClass}">${icon}</div>
                <div class="event-details">
                    <div class="event-file">${escapeHtml(row.file_name || 'unknown')}</div>
                    <div class="event-meta">${escapeHtml(meta)}</div>
                </div>
                <div class="event-time">${time}</div>
            </div>
        `;
    }

    function renderRuleCard(rule) {
        const exts = rule.allowed_extensions || (rule.match && rule.match.extensions) || [];
        const badges = [];
        if (rule.recursive) badges.push('<span class="rule-badge recursive">Recursive</span>');
        if (rule.on_conflict) badges.push(`<span class="rule-badge conflict">${rule.on_conflict}</span>`);

        return `
            <div class="rule-card">
                <div class="rule-header">
                    <span class="rule-title">File Routing Rule</span>
                    <div>${badges.join(' ')}</div>
                </div>
                <div class="rule-paths">
                    <div class="rule-path" title="${escapeHtml(rule.source)}">${escapeHtml(rule.source)}</div>
                    <div class="rule-arrow">→</div>
                    <div class="rule-path" title="${escapeHtml(rule.destination)}">${escapeHtml(rule.destination)}</div>
                </div>
                ${exts.length > 0 ? `
                    <div class="rule-extensions">
                        ${exts.map(e => `<span class="ext-tag">${escapeHtml(e)}</span>`).join('')}
                    </div>
                ` : ''}
            </div>
        `;
    }

    // --- Utilities ---
    function formatBytes(bytes) {
        if (bytes === 0) return '0 B';
        const k = 1024;
        const sizes = ['B', 'KB', 'MB', 'GB', 'TB'];
        const i = Math.floor(Math.log(bytes) / Math.log(k));
        return parseFloat((bytes / Math.pow(k, i)).toFixed(1)) + ' ' + sizes[i];
    }

    function escapeHtml(str) {
        const div = document.createElement('div');
        div.textContent = str;
        return div.innerHTML;
    }

    // --- Init ---
    loadStatus();
    connectWebSocket();
    setInterval(loadStatus, 10000);

    // Expose for button onclick
    window.loadHistory = loadHistory;
})();
