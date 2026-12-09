// DeskRemote Dual WebGPU + WebGL 2.0 WebCodecs Render Worker
'use strict';

let canvas = null;
let activeBackend = 'webgpu'; // 'webgpu' | 'webgl2'
let decoder = null;
let decodedFramesCount = 0;
let lastWidth = 0;
let lastHeight = 0;
let workerHasKeyFrame = false;
let workerStreamGen = 0;

// --- WebGPU State ---
let gpuDevice = null;
let gpuContext = null;
let gpuPipeline = null;
let gpuSampler = null;
let gpuBindGroupLayout = null;

const shaderWGSL = `
    struct VertexOutput {
        @builtin(position) position : vec4<f32>,
        @location(0) uv : vec2<f32>,
    };

    @vertex
    fn vs_main(@builtin(vertex_index) vertexIndex : u32) -> VertexOutput {
        var pos = array<vec2<f32>, 4>(
            vec2<f32>(-1.0, -1.0),
            vec2<f32>( 1.0, -1.0),
            vec2<f32>(-1.0,  1.0),
            vec2<f32>( 1.0,  1.0)
        );
        var uvs = array<vec2<f32>, 4>(
            vec2<f32>(0.0, 1.0),
            vec2<f32>(1.0, 1.0),
            vec2<f32>(0.0, 0.0),
            vec2<f32>(1.0, 0.0)
        );
        var output : VertexOutput;
        output.position = vec4<f32>(pos[vertexIndex], 0.0, 1.0);
        output.uv = uvs[vertexIndex];
        return output;
    }

    @group(0) @binding(0) var mySampler : sampler;
    @group(0) @binding(1) var myTexture : texture_external;

    @fragment
    fn fs_main(@location(0) uv : vec2<f32>) -> @location(0) vec4<f32> {
        return textureSampleBaseClampToEdge(myTexture, mySampler, uv);
    }
`;

// --- WebGL 2.0 State ---
let gl = null;
let glProgram = null;
let glTexture = null;
let glVao = null;

const vsGLSL = `#version 300 es
    precision highp float;
    const vec2 pos[4] = vec2[4](
        vec2(-1.0, -1.0),
        vec2( 1.0, -1.0),
        vec2(-1.0,  1.0),
        vec2( 1.0,  1.0)
    );
    const vec2 uv[4] = vec2[4](
        vec2(0.0, 1.0),
        vec2(1.0, 1.0),
        vec2(0.0, 0.0),
        vec2(1.0, 0.0)
    );
    out vec2 v_uv;
    void main() {
        gl_Position = vec4(pos[gl_VertexID], 0.0, 1.0);
        v_uv = uv[gl_VertexID];
    }
`;

const fsGLSL = `#version 300 es
    precision highp float;
    uniform sampler2D u_texture;
    in vec2 v_uv;
    out vec4 fragColor;
    void main() {
        fragColor = texture(u_texture, v_uv);
    }
`;

let webgpuRenderErrors = 0;
let glRenderErrors = 0;
let glUseTexImageFallback = false;
let activeRendererName = '';

function isSoftwareAdapterName(name) {
    return /swiftshader|llvmpipe|softpipe|basic render driver|microsoft basic/i.test(name || '');
}

async function initWebGPUBackend() {
    if (!navigator.gpu) throw new Error('WebGPU unavailable in navigator.gpu');
    // Probe default adapter first (matches iGPU hardware VideoDecoder on laptops without PCIe copy),
    // then fall back to explicit high-performance request if needed.
    let adapter = await navigator.gpu.requestAdapter().catch(() => null);
    if (!adapter) {
        adapter = await navigator.gpu.requestAdapter({ powerPreference: 'high-performance' }).catch(() => null);
    }
    if (!adapter) throw new Error('No WebGPU GPUAdapter available');

    let adapterInfo = adapter.info || null;
    if (!adapterInfo && typeof adapter.requestAdapterInfo === 'function') {
        try { adapterInfo = await adapter.requestAdapterInfo(); } catch(e) {}
    }
    const adapterDesc = adapterInfo
        ? [adapterInfo.vendor, adapterInfo.architecture, adapterInfo.device, adapterInfo.description].filter(Boolean).join(' ')
        : '';
    if (adapter.isFallbackAdapter || isSoftwareAdapterName(adapterDesc)) {
        throw new Error('Software WebGPU fallback adapter rejected: ' + (adapterDesc || 'isFallbackAdapter'));
    }

    // Create device, shader and pipeline BEFORE binding canvas.getContext('webgpu')
    // so OffscreenCanvas remains unbound for clean WebGL2 fallback if WebGPU init fails.
    const device = await adapter.requestDevice();
    const format = navigator.gpu.getPreferredCanvasFormat();
    const sm = device.createShaderModule({ code: shaderWGSL });
    const sampler = device.createSampler({ magFilter: 'linear', minFilter: 'linear' });
    const bgl = device.createBindGroupLayout({
        entries: [
            { binding: 0, visibility: GPUShaderStage.FRAGMENT, sampler: { type: 'filtering' } },
            { binding: 1, visibility: GPUShaderStage.FRAGMENT, externalTexture: {} }
        ]
    });
    const pl = device.createPipelineLayout({ bindGroupLayouts: [bgl] });
    const pipeline = device.createRenderPipeline({
        layout: pl,
        vertex: { module: sm, entryPoint: 'vs_main' },
        fragment: { module: sm, entryPoint: 'fs_main', targets: [{ format: format }] },
        primitive: { topology: 'triangle-strip' }
    });

    const ctx = canvas.getContext('webgpu');
    if (!ctx) {
        try { device.destroy(); } catch(e) {}
        throw new Error('Failed to acquire WebGPU canvas context');
    }
    ctx.configure({
        device: device,
        format: format,
        alphaMode: 'opaque',
        usage: GPUTextureUsage.RENDER_ATTACHMENT
    });

    gpuDevice = device;
    gpuContext = ctx;
    gpuSampler = sampler;
    gpuBindGroupLayout = bgl;
    gpuPipeline = pipeline;
    webgpuRenderErrors = 0;
    activeRendererName = adapterDesc || 'WebGPU Hardware';

    device.lost.then((info) => {
        console.warn('[WebGPU] GPU device was lost:', info);
        if (gpuDevice === device) {
            gpuDevice = null;
            gpuContext = null;
            gpuPipeline = null;
        }
        if ((!info || info.reason !== 'destroyed') && activeBackend === 'webgpu') {
            self.postMessage({ type: 'gpu_device_lost', backend: 'webgpu', reason: info ? info.reason : 'unknown' });
        }
    });
}

function initWebGL2Backend() {
    const ctxOptionsList = [
        { alpha: false, desynchronized: true, antialias: false, depth: false, stencil: false, preserveDrawingBuffer: false },
        { alpha: false, antialias: false, depth: false, stencil: false, preserveDrawingBuffer: false },
        { alpha: false }
    ];
    gl = null;
    for (const opts of ctxOptionsList) {
        try {
            gl = canvas.getContext('webgl2', opts);
            if (gl) break;
        } catch(e) {}
    }
    if (!gl) throw new Error('WebGL 2.0 context not available');

    function createShader(type, src) {
        const s = gl.createShader(type);
        gl.shaderSource(s, src);
        gl.compileShader(s);
        if (!gl.getShaderParameter(s, gl.COMPILE_STATUS)) {
            const err = gl.getShaderInfoLog(s);
            gl.deleteShader(s);
            throw new Error('GLSL compilation error: ' + err);
        }
        return s;
    }

    const vs = createShader(gl.VERTEX_SHADER, vsGLSL);
    const fs = createShader(gl.FRAGMENT_SHADER, fsGLSL);
    glProgram = gl.createProgram();
    gl.attachShader(glProgram, vs);
    gl.attachShader(glProgram, fs);
    gl.linkProgram(glProgram);
    if (!gl.getProgramParameter(glProgram, gl.LINK_STATUS)) {
        throw new Error('GLSL link error: ' + gl.getProgramInfoLog(glProgram));
    }
    gl.deleteShader(vs);
    gl.deleteShader(fs);

    glTexture = gl.createTexture();
    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, glTexture);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);

    glVao = gl.createVertexArray();
    gl.bindVertexArray(glVao);
    gl.useProgram(glProgram);
    const texLoc = gl.getUniformLocation(glProgram, 'u_texture');
    if (texLoc !== null) gl.uniform1i(texLoc, 0);

    gl.disable(gl.BLEND);
    gl.disable(gl.DEPTH_TEST);
    gl.disable(gl.CULL_FACE);

    glTexAllocW = 0;
    glTexAllocH = 0;
    glUseTexImageFallback = false;
    glRenderErrors = 0;

    try {
        const dbg = gl.getExtension('WEBGL_debug_renderer_info');
        activeRendererName = dbg ? gl.getParameter(dbg.UNMASKED_RENDERER_WEBGL) : (gl.getParameter(gl.RENDERER) || 'WebGL2');
    } catch(e) {
        activeRendererName = 'WebGL2';
    }

    if (!canvas._glListenersBound) {
        canvas._glListenersBound = true;
        canvas.addEventListener('webglcontextlost', (ev) => {
            ev.preventDefault();
            self.postMessage({ type: 'backend_render_failed', backend: 'webgl2', reason: 'webglcontextlost' });
        });
    }
}

function renderFrameWebGPU(frame) {
    if (!gpuDevice || !gpuContext || !gpuPipeline || canvas.width <= 0 || canvas.height <= 0) return;
    try {
        const externalTexture = gpuDevice.importExternalTexture({ source: frame });
        const bindGroup = gpuDevice.createBindGroup({
            layout: gpuBindGroupLayout,
            entries: [
                { binding: 0, resource: gpuSampler },
                { binding: 1, resource: externalTexture }
            ]
        });

        const ce = gpuDevice.createCommandEncoder();
        const pass = ce.beginRenderPass({
            colorAttachments: [{
                view: gpuContext.getCurrentTexture().createView(),
                loadOp: 'clear',
                storeOp: 'store',
                clearValue: { r: 0.0, g: 0.0, b: 0.0, a: 1.0 }
            }]
        });
        pass.setPipeline(gpuPipeline);
        pass.setBindGroup(0, bindGroup);
        pass.draw(4);
        pass.end();
        gpuDevice.queue.submit([ce.finish()]);
        webgpuRenderErrors = 0;
    } catch (err) {
        webgpuRenderErrors++;
        if (webgpuRenderErrors === 3) {
            self.postMessage({ type: 'backend_render_failed', backend: 'webgpu', reason: err ? err.message : 'WebGPU render failure' });
        }
    }
}

let glTexAllocW = 0, glTexAllocH = 0;

function renderFrameWebGL2(frame) {
    if (!gl || !glProgram || !glTexture || canvas.width <= 0 || canvas.height <= 0) return;
    try {
        gl.viewport(0, 0, canvas.width, canvas.height);
        if (glTexAllocW !== canvas.width || glTexAllocH !== canvas.height) {
            gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA, canvas.width, canvas.height, 0, gl.RGBA, gl.UNSIGNED_BYTE, null);
            glTexAllocW = canvas.width;
            glTexAllocH = canvas.height;
        }
        if (!glUseTexImageFallback) {
            try {
                gl.texSubImage2D(gl.TEXTURE_2D, 0, 0, 0, gl.RGBA, gl.UNSIGNED_BYTE, frame);
            } catch (e) {
                glUseTexImageFallback = true;
                gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA, gl.RGBA, gl.UNSIGNED_BYTE, frame);
            }
        } else {
            gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA, gl.RGBA, gl.UNSIGNED_BYTE, frame);
        }
        gl.drawArrays(gl.TRIANGLE_STRIP, 0, 4);
        glRenderErrors = 0;
    } catch (err) {
        glRenderErrors++;
        if (glRenderErrors === 3) {
            self.postMessage({ type: 'backend_render_failed', backend: 'webgl2', reason: err ? err.message : 'WebGL2 render failure' });
        }
    }
}

let pendingDecodeTimes = new Map();
let smoothedDecodeMs = null;

function renderFrame(frame) {
    try {
        const frameW = frame.displayWidth || frame.codedWidth || 1920;
        const frameH = frame.displayHeight || frame.codedHeight || 1080;

        if (frameW > 0 && frameH > 0 && (canvas.width !== frameW || canvas.height !== frameH)) {
            canvas.width = frameW;
            canvas.height = frameH;
            lastWidth = frameW;
            lastHeight = frameH;
            self.postMessage({ type: 'resize', width: frameW, height: frameH });
        }

        const tStart = pendingDecodeTimes.get(frame.timestamp);
        if (tStart !== undefined) {
            const dt = performance.now() - tStart;
            if (dt >= 0 && dt < 500) {
                smoothedDecodeMs = (smoothedDecodeMs !== null) ? (smoothedDecodeMs * 0.85 + dt * 0.15) : dt;
            }
            pendingDecodeTimes.delete(frame.timestamp);
        }

        if (activeBackend === 'webgpu') {
            renderFrameWebGPU(frame);
        } else {
            renderFrameWebGL2(frame);
        }

        decodedFramesCount++;
        if (decodedFramesCount % 10 === 1) {
            self.postMessage({ 
                type: 'frame', 
                count: decodedFramesCount, 
                backend: activeBackend,
                decodeTime: smoothedDecodeMs
            });
        }
    } catch(err) {
        // ignore render exception
    } finally {
        try { frame.close(); } catch(e) {}
    }
}

let currentDecoderConfig = null;

function initDecoder(config) {
    if (decoder) {
        try { decoder.close(); } catch(e) {}
        decoder = null;
    }
    currentDecoderConfig = config;
    workerHasKeyFrame = false;
    decoder = new VideoDecoder({
        output: (frame) => renderFrame(frame),
        error: (err) => {
            workerHasKeyFrame = false;
            self.postMessage({ type: 'error', error: err ? err.message : 'Decoder error' });
        }
    });
    decoder.configure(config);
}

let workerCodec = 'h264';

function isWorkerKeyFrame(data) {
    if (!data) return false;
    const view = new Uint8Array(data);
    const limit = Math.min(view.length - 4, 1024);
    const isHEVC = (workerCodec === 'hevc');
    for (let i = 0; i <= limit; i++) {
        if (view[i] === 0 && view[i + 1] === 0) {
            let offset = -1;
            if (view[i + 2] === 1) {
                offset = i + 3;
            } else if (view[i + 2] === 0 && i + 3 < view.length && view[i + 3] === 1) {
                offset = i + 4;
            }
            if (offset >= 0 && offset < view.length) {
                if (isHEVC) {
                    const nalType = (view[offset] >> 1) & 0x3f;
                    if (nalType >= 19 && nalType <= 21) return true;
                    if (nalType <= 9) return false;
                } else {
                    const nalType = view[offset] & 0x1f;
                    if (nalType === 5) return true;
                    if (nalType === 1) return false;
                }
            }
        }
    }
    return false;
}

function enqueueEncodedChunk(chunkType, timestamp, data) {
    if (!decoder || decoder.state !== 'configured') return;
    // Ultra-low latency queue management: drop outdated frames on backlog without corrupting P-frame chains
    if (decoder.decodeQueueSize > 1) {
        if (chunkType === 'key' && decoder.decodeQueueSize > 3) {
            // Fresh keyframe arrived during backlog: reset decoder to discard stale frames
            try {
                decoder.reset();
                if (currentDecoderConfig) decoder.configure(currentDecoderConfig);
                workerHasKeyFrame = true;
            } catch(e) {}
        } else if (chunkType !== 'key' && decoder.decodeQueueSize > 3) {
            // Severe delta backlog: invalidate reference state so subsequent P-frames don't smear, and request IDR
            workerHasKeyFrame = false;
            self.postMessage({ type: 'request_keyframe' });
            return;
        }
    }

    if (!workerHasKeyFrame) {
        if (chunkType !== 'key') {
            return; // Discard delta chunks until first key frame arrives after configure
        }
        workerHasKeyFrame = true;
    }
    try {
        if (pendingDecodeTimes.size > 32) {
            for (const k of pendingDecodeTimes.keys()) {
                pendingDecodeTimes.delete(k);
                if (pendingDecodeTimes.size <= 16) break;
            }
        }
        pendingDecodeTimes.set(timestamp, performance.now());
        const chunk = new EncodedVideoChunk({
            type: chunkType,
            timestamp: timestamp,
            data: data
        });
        decoder.decode(chunk);
    } catch(err) {
        workerHasKeyFrame = false;
        self.postMessage({ type: 'error', error: err.message });
    }
}

self.onmessage = async (e) => {
    const msg = e.data;
    if (msg.type === 'init') {
        canvas = msg.canvas;
        activeBackend = msg.preferredBackend || 'webgpu';
        if (msg.codec) workerCodec = msg.codec;
        let initialized = false;

        if (activeBackend === 'webgpu') {
            try {
                await initWebGPUBackend();
                initialized = true;
            } catch(gpuErr) {
                console.warn('[Worker] WebGPU failed, trying WebGL 2.0 fallback:', gpuErr);
                try {
                    initWebGL2Backend();
                    activeBackend = 'webgl2';
                    initialized = true;
                } catch(glErr) {}
            }
        } else {
            try {
                initWebGL2Backend();
                initialized = true;
            } catch(glErr) {
                try {
                    await initWebGPUBackend();
                    activeBackend = 'webgpu';
                    initialized = true;
                } catch(gpuErr) {}
            }
        }

        if (!initialized) {
            self.postMessage({ type: 'init_failed', error: 'Neither WebGPU nor WebGL 2.0 available' });
            return;
        }

        initDecoder(msg.config);
        self.postMessage({ type: 'ready', backend: activeBackend, renderer: activeRendererName });
    } else if (msg.type === 'set_backend') {
        const target = msg.backend;
        if (target === activeBackend) return;
        try {
            if (target === 'webgpu') {
                if (!gpuDevice) await initWebGPUBackend();
                activeBackend = 'webgpu';
            } else if (target === 'webgl2') {
                if (!gl) initWebGL2Backend();
                activeBackend = 'webgl2';
            }
            self.postMessage({ type: 'backend_switched', backend: activeBackend });
        } catch(switchErr) {
            self.postMessage({ type: 'error', error: 'Backend switch failed: ' + switchErr.message });
        }
    } else if (msg.type === 'streams') {
        const myStreamGen = ++workerStreamGen;
        if (msg.codec) workerCodec = msg.codec;
        workerHasKeyFrame = false;
        const transformStream = new TransformStream({
            transform(encodedFrame) {
                if (myStreamGen !== workerStreamGen) return;
                const isKey = encodedFrame.type ? (encodedFrame.type === 'key') : isWorkerKeyFrame(encodedFrame.data);
                const ts = encodedFrame.timestamp || Math.round(performance.now() * 1000);
                enqueueEncodedChunk(isKey ? 'key' : 'delta', ts, encodedFrame.data);
            }
        });
        msg.readable.pipeThrough(transformStream).pipeTo(msg.writable).catch(() => {
            if (myStreamGen === workerStreamGen) {
                workerHasKeyFrame = false;
            }
        });
    } else if (msg.type === 'decode') {
        enqueueEncodedChunk(msg.chunkType, msg.timestamp, msg.data);
    } else if (msg.type === 'reset') {
        workerHasKeyFrame = false;
        pendingDecodeTimes.clear();
        if (decoder) {
            try {
                decoder.reset();
                if (currentDecoderConfig) decoder.configure(currentDecoderConfig);
            } catch(e) {}
        }
    } else if (msg.type === 'init_decoder') {
        // Переинициализация декодера при реконнекте (canvas уже transferred)
        if (msg.codec) workerCodec = msg.codec;
        initDecoder(msg.config);
        self.postMessage({ type: 'ready', backend: activeBackend, renderer: activeRendererName });
    }
};
