// Pure networking helpers: WS reconnect backoff, TURN URI normalization/validation,
// private/IPv6 classification, active ICE route labeling, and client NAT diagnostics.

export function calcWsReconnectDelay(attempt) {
    const exp = Math.min(Math.max(0, attempt || 0), 5);
    const base = Math.min(30000, 1000 * Math.pow(2, exp));
    return Math.round(base * (0.75 + Math.random() * 0.5));
}

export function normalizeTurnUrlsForClient(raw) {
    if (!raw || typeof raw !== 'string') return { urls: [], invalid: [] };
    const parts = raw.split(/[,;\r\n]+/).map((s) => s.trim()).filter(Boolean);
    const urls = [];
    const invalid = [];
    const seen = new Set();
    for (let entry of parts) {
        if (/\s/.test(entry)) {
            invalid.push(entry);
            continue;
        }
        const lower = entry.toLowerCase();
        let isTLS = false;
        let rest = '';
        if (lower.startsWith('turns:')) {
            isTLS = true;
            rest = entry.slice(6);
        } else if (lower.startsWith('turn:')) {
            rest = entry.slice(5);
        } else {
            invalid.push(entry);
            continue;
        }
        const hostPart = rest.split('?')[0].trim();
        if (!hostPart || hostPart.startsWith('//') || hostPart.startsWith(':')) {
            invalid.push(entry);
            continue;
        }
        if (isTLS && !rest.toLowerCase().includes('transport=')) {
            entry += entry.includes('?') ? '&transport=tcp' : '?transport=tcp';
        }
        const key = entry.toLowerCase();
        if (!seen.has(key)) {
            seen.add(key);
            urls.push(entry);
        }
    }
    return { urls, invalid };
}

export function validateTurnInputField(inputEl, statusEl) {
    if (!inputEl) return true;
    const val = inputEl.value.trim();
    if (!val) {
        inputEl.removeAttribute('aria-invalid');
        inputEl.style.borderColor = 'rgba(255,255,255,0.12)';
        return true;
    }
    const parsed = normalizeTurnUrlsForClient(val);
    if (parsed.invalid.length > 0) {
        inputEl.setAttribute('aria-invalid', 'true');
        inputEl.style.borderColor = '#f87171';
        if (statusEl) {
            statusEl.style.color = '#fca5a5';
            statusEl.textContent = `⚠️ Неверный формат TURN URI: ${parsed.invalid[0]} (ожидается turn:host:3478 или turns:host:443?transport=tcp)`;
        }
        return false;
    }
    inputEl.removeAttribute('aria-invalid');
    inputEl.style.borderColor = 'rgba(255,255,255,0.12)';
    return true;
}

export function isPrivateOrLocalAddress(addr) {
    if (!addr || typeof addr !== 'string') return false;
    const s = addr.trim().replace(/^\[|\]$/g, '').split('%')[0].toLowerCase();
    if (!s) return false;
    if (s.endsWith('.local') || s === 'localhost' || s === '::1') return true;
    if (/^127\./.test(s) || /^10\./.test(s) || /^192\.168\./.test(s) || /^169\.254\./.test(s)) return true;
    const m172 = s.match(/^172\.(\d{1,3})\./);
    if (m172) {
        const second = parseInt(m172[1], 10);
        if (second >= 16 && second <= 31) return true;
    }
    // IPv6 link-local (fe80::/10) and ULA (fc00::/7); global IPv6 (2000::/3) returns false
    if (/^fe[89ab][0-9a-f]:/.test(s) || /^f[cd][0-9a-f]{2}:/.test(s)) return true;
    return false;
}

export function isIPv6AddressStr(addr) {
    if (!addr || typeof addr !== 'string') return false;
    const clean = addr.trim().replace(/^\[|\]$/g, '').split('%')[0];
    return clean.includes(':') && !clean.endsWith('.local');
}

export function formatActiveRouteLabel({ isLan, isRelay, isWanP2p, localCand, remoteCand }) {
    const localAddr = (localCand && (localCand.address || localCand.ip)) || '';
    const remoteAddr = (remoteCand && (remoteCand.address || remoteCand.ip)) || '';
    const family = (isIPv6AddressStr(remoteAddr) || isIPv6AddressStr(localAddr))
        ? 'IPv6'
        : ((remoteAddr || localAddr) ? 'IPv4' : '');
    if (isRelay) {
        const relayCand = (localCand && localCand.candidateType === 'relay') ? localCand : remoteCand;
        const protoRaw = (relayCand && (relayCand.relayProtocol || relayCand.protocol)) || '';
        const proto = protoRaw ? protoRaw.toUpperCase() : '';
        const port = relayCand && relayCand.port;
        if (proto === 'TLS') {
            return `TURN Relay TLS ${port === 443 || !port ? '443' : port}`;
        }
        return proto ? `TURN Relay ${proto}` : 'TURN Relay';
    }
    if (isLan) {
        return family ? `Direct LAN ${family}` : 'Direct LAN P2P';
    }
    if (isWanP2p) {
        return family ? `Direct WAN P2P ${family}` : 'Direct WAN P2P';
    }
    return 'Подключение (ICE)...';
}

export function classifyClientNATFromStats(stats) {
    let hasHost = false;
    let hasPublicIPv4Host = false;
    let hasMDNSHost = false;
    let hasRelay = false;
    let hasIPv6 = false;
    let srflxCount = 0;
    const mappingsByBase = new Map();

    if (!stats || typeof stats.forEach !== 'function') {
        return { type: 'unknown', hasIPv6: false };
    }
    stats.forEach((entry) => {
        if (!entry || entry.type !== 'local-candidate') return;
        const addr = entry.address || entry.ip || '';
        const cType = entry.candidateType || '';
        if (isIPv6AddressStr(addr) && !isPrivateOrLocalAddress(addr)) {
            hasIPv6 = true;
        }
        if (cType === 'host') {
            hasHost = true;
            if (addr.toLowerCase().endsWith('.local')) {
                hasMDNSHost = true;
            } else if (addr && !isIPv6AddressStr(addr) && !isPrivateOrLocalAddress(addr)) {
                hasPublicIPv4Host = true;
            }
        } else if (cType === 'relay') {
            hasRelay = true;
        } else if (cType === 'srflx') {
            srflxCount++;
            const baseKey = (entry.relatedPort !== undefined && entry.relatedPort !== null)
                ? `${entry.relatedAddress || ''}:${entry.relatedPort}`
                : (entry.protocol || 'udp');
            const extKey = `${addr}:${entry.port || ''}`;
            if (addr && entry.port) {
                if (!mappingsByBase.has(baseKey)) mappingsByBase.set(baseKey, new Set());
                mappingsByBase.get(baseKey).add(extKey);
            }
        }
    });

    if (srflxCount > 0) {
        for (const extSet of mappingsByBase.values()) {
            if (extSet.size >= 2) {
                return { type: 'symmetric', hasIPv6 };
            }
        }
        return { type: 'cone', hasIPv6 };
    }
    if (hasPublicIPv4Host) return { type: 'open', hasIPv6 };
    if (hasRelay && !hasHost) return { type: 'udp_blocked', hasIPv6 };
    if (hasMDNSHost) return { type: 'restricted_mdns', hasIPv6 };
    if (hasRelay) return { type: 'udp_blocked', hasIPv6 };
    return { type: 'unknown', hasIPv6 };
}

export function formatNatTypeLabel(info) {
    if (!info || !info.type || info.type === 'unknown') return 'Определение…';
    const map = {
        open: 'Open',
        cone: info.probed_servers === 1 ? 'Cone (1 STUN)' : 'Cone',
        symmetric: 'Symmetric',
        udp_blocked: 'UDP Blocked',
        restricted_mdns: 'mDNS скрыт',
    };
    const base = map[info.type] || info.type;
    const ipv6 = (info.has_ipv6 || info.hasIPv6) ? ' + IPv6' : '';
    return base + ipv6;
}
