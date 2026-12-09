// Telemetry ring buffers, percentile calculations, bitrate lookup matrix,
// byte/resolution formatting, and 30-second SVG sparkline rendering.

export const telemetryHistory = {
    rtt: [],
    jitterBuffer: [],
    decode: [],
    decodeOutput: [],
    packetLoss: [],
    captureEncode: [],
    networkTransit: [],
    clientRender: [],
    totalE2E: [],
};

export const sparklineHistory = []; // { rtt, bitrate } up to 30 samples

export function addTelemetrySample(key, value) {
    if (!Number.isFinite(value) || value < 0 || !telemetryHistory[key]) return;
    const samples = telemetryHistory[key];
    samples.push(value);
    if (samples.length > 120) samples.shift();
}

export function telemetryPercentiles(key) {
    const samples = telemetryHistory[key];
    if (!samples || samples.length === 0) return null;
    const sorted = [...samples].sort((a, b) => a - b);
    const at = (p) => sorted[Math.min(sorted.length - 1, Math.ceil(p * sorted.length) - 1)];
    return { p50: at(0.50), p95: at(0.95), count: sorted.length };
}

export function formatPercentiles(key, suffix = 'ms') {
    const result = telemetryPercentiles(key);
    return result ? `${result.p50.toFixed(1)} / ${result.p95.toFixed(1)} ${suffix}` : `-- / -- ${suffix}`;
}

export function formatBytes(bytes) {
    if (!bytes || bytes <= 0) return '0 MB';
    const mb = bytes / (1024 * 1024);
    if (mb < 1000) return mb.toFixed(2) + ' MB';
    return (mb / 1024).toFixed(2) + ' GB';
}

export function getResolutionLabel(width, height) {
    if (!width || !height) return '';
    const w = Math.max(width, height);
    const h = Math.min(width, height);

    if (w === 1280 && h === 720) return 'HD';
    if ((w === 1366 || w === 1360) && h === 768) return 'HD';
    if (w === 1600 && h === 900) return 'HD+';
    if (w === 1920 && h === 1080) return 'FHD';
    if (w === 1920 && h === 1200) return 'FHD+';
    if (w === 2560 && h === 1080) return 'UW-FHD';
    if (w === 2560 && h === 1440) return 'QHD';
    if (w === 2560 && h === 1600) return 'QHD+';
    if (w === 3440 && h === 1440) return 'UW-QHD';
    if (w === 3840 && h === 1600) return 'UW-QHD+';
    if ((w === 3840 || w === 4096) && h === 2160) return 'UHD';
    if (w === 5120 && h === 1440) return 'DU-QHD';
    if (w === 5120 && h === 2160) return 'UW-5K';
    if (w === 5120 && h === 2880) return '5K';
    if (w === 7680 && h === 4320) return '8K';

    if (h >= 2100) return 'UHD';
    if (h >= 1400) return 'QHD';
    if (h >= 1000) return 'FHD';
    if (h >= 850) return 'HD+';
    if (h >= 700) return 'HD';
    if (h >= 500) return 'qHD';
    if (h >= 400) return 'SD';
    return `${w}×${h}`;
}

export function calculateTargetBitrateKbps(res, fps) {
    let height = 1080;
    if (res) {
        const parts = res.toLowerCase().replace('×', 'x').split('x');
        if (parts.length === 2) {
            height = parseInt(parts[1], 10) || 1080;
        }
    }
    const f = parseInt(fps, 10) || 60;
    let bucketH = 1080;
    if (height <= 720) bucketH = 720;
    else if (height <= 900) bucketH = 900;
    else if (height <= 1080) bucketH = 1080;
    else if (height <= 1440) bucketH = 1440;
    else bucketH = 2160;

    const matrix = {
        720:  { 30: 2000, 60: 4000, 90: 5500, 120: 7000, 144: 8000, 165: 9000 },
        900:  { 30: 3000, 60: 5500, 90: 7500, 120: 9500, 144: 11000, 165: 12500 },
        1080: { 30: 4500, 60: 8000, 90: 11000, 120: 14000, 144: 16500, 165: 18500 },
        1440: { 30: 8000, 60: 14000, 90: 20000, 120: 25000, 144: 29000, 165: 33000 },
        2160: { 30: 16000, 60: 26000, 90: 36000, 120: 44000, 144: 50000, 165: 56000 },
    };
    const row = matrix[bucketH] || matrix[1080];
    if (row[f]) return row[f];
    const stdFps = [30, 60, 90, 120, 144, 165];
    if (f <= 30) return row[30];
    if (f >= 165) return row[165];
    for (let i = 0; i < stdFps.length - 1; i++) {
        const low = stdFps[i];
        const high = stdFps[i + 1];
        if (f >= low && f <= high) {
            const ratio = (f - low) / (high - low);
            return Math.round(row[low] + ratio * (row[high] - row[low]));
        }
    }
    return 8000;
}

export function pushTelemetrySparklineSample(rtt, bitrate) {
    sparklineHistory.push({ rtt: Math.max(0, rtt), bitrate: Math.max(0, bitrate) });
    if (sparklineHistory.length > 30) {
        sparklineHistory.shift();
    }
}

export function updateTelemetrySparkline() {
    const svg = document.getElementById('telemetrySparklineSvg');
    if (!svg) return;

    const latest = sparklineHistory.length > 0 ? sparklineHistory[sparklineHistory.length - 1] : null;
    const rttValEl = document.getElementById('sparklineValRtt');
    const brValEl = document.getElementById('sparklineValBitrate');
    if (rttValEl && latest) rttValEl.textContent = latest.rtt > 0 ? (latest.rtt.toFixed(1) + ' ms') : '-- ms';
    if (brValEl && latest) brValEl.textContent = latest.bitrate > 0 ? (latest.bitrate.toFixed(2) + ' Mbps') : '0 Mbps';

    if (sparklineHistory.length < 2) return;

    const w = 320;
    const h = 60;
    const padTop = 6;
    const padBottom = 6;
    const innerH = h - padTop - padBottom;

    const maxRtt = Math.max(50, ...sparklineHistory.map((d) => d.rtt)) * 1.15;
    const maxBitrate = Math.max(6, ...sparklineHistory.map((d) => d.bitrate)) * 1.15;

    const rttPoints = [];
    const bitratePoints = [];
    const count = sparklineHistory.length;

    for (let i = 0; i < count; i++) {
        const x = (i / (count - 1)) * w;
        const d = sparklineHistory[i];

        const normRtt = Math.min(1, Math.max(0, d.rtt / maxRtt));
        const yRtt = (h - padBottom) - (normRtt * innerH);
        rttPoints.push(`${x.toFixed(1)},${yRtt.toFixed(1)}`);

        const normBitrate = Math.min(1, Math.max(0, d.bitrate / maxBitrate));
        const yBitrate = (h - padBottom) - (normBitrate * innerH);
        bitratePoints.push(`${x.toFixed(1)},${yBitrate.toFixed(1)}`);
    }

    const rttLine = document.getElementById('sparklineRttLine');
    const rttArea = document.getElementById('sparklineRttArea');
    const brLine = document.getElementById('sparklineBitrateLine');
    const brArea = document.getElementById('sparklineBitrateArea');

    if (rttLine) rttLine.setAttribute('d', 'M ' + rttPoints.join(' L '));
    if (rttArea) rttArea.setAttribute('d', `M 0,${h} L ` + rttPoints.join(' L ') + ` L ${w},${h} Z`);
    if (brLine) brLine.setAttribute('d', 'M ' + bitratePoints.join(' L '));
    if (brArea) brArea.setAttribute('d', `M 0,${h} L ` + bitratePoints.join(' L ') + ` L ${w},${h} Z`);
}
