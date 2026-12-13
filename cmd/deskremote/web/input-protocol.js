// Zero-allocation binary mouse input encoders matching DeskRemote DataChannel opcodes 0x01..0x05.

const _bufMM = new Uint8Array(5);
const _bufMRel = new Uint8Array(5);
const _bufMD6 = new Uint8Array(6);
const _bufMD2 = new Uint8Array(2);
const _bufMU6 = new Uint8Array(6);
const _bufMU2 = new Uint8Array(2);
const _bufMW = new Uint8Array(2);

function toUint16Coord(val, dim) {
    const norm = val > 1.0 ? val / (dim || 1) : val;
    return Math.max(0, Math.min(65535, Math.round(norm * 65535)));
}

export function encodeMouseMove(xVal, yVal, canvasWidth, canvasHeight) {
    const x = toUint16Coord(xVal, canvasWidth || 1920);
    const y = toUint16Coord(yVal, canvasHeight || 1080);
    _bufMM[0] = 0x01;
    _bufMM[1] = (x >> 8) & 0xff;
    _bufMM[2] = x & 0xff;
    _bufMM[3] = (y >> 8) & 0xff;
    _bufMM[4] = y & 0xff;
    return _bufMM;
}

export function encodeMouseButton(isDown, button, xVal, yVal, canvasWidth, canvasHeight) {
    const opcode = isDown ? 0x02 : 0x03;
    const b = (button || 0) & 0xff;
    if (typeof xVal === 'number' && typeof yVal === 'number') {
        const x = toUint16Coord(xVal, canvasWidth || 1920);
        const y = toUint16Coord(yVal, canvasHeight || 1080);
        const buf = isDown ? _bufMD6 : _bufMU6;
        buf[0] = opcode;
        buf[1] = b;
        buf[2] = (x >> 8) & 0xff;
        buf[3] = x & 0xff;
        buf[4] = (y >> 8) & 0xff;
        buf[5] = y & 0xff;
        return buf;
    }
    const buf = isDown ? _bufMD2 : _bufMU2;
    buf[0] = opcode;
    buf[1] = b;
    return buf;
}

export function encodeMouseWheel(wheel) {
    const w = Math.max(-128, Math.min(127, Math.round(wheel || 0)));
    _bufMW[0] = 0x04;
    _bufMW[1] = w & 0xff;
    return _bufMW;
}

export function encodeMouseRelative(dxVal, dyVal) {
    const dx = Math.max(-32768, Math.min(32767, Math.round(dxVal || 0)));
    const dy = Math.max(-32768, Math.min(32767, Math.round(dyVal || 0)));
    _bufMRel[0] = 0x05;
    _bufMRel[1] = (dx >> 8) & 0xff;
    _bufMRel[2] = dx & 0xff;
    _bufMRel[3] = (dy >> 8) & 0xff;
    _bufMRel[4] = dy & 0xff;
    return _bufMRel;
}
