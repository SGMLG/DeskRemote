import { safeStorageSet, safeStorageGet, safeStorageRemove, escapeHtml, escapeAttr } from './web/storage.js';
import { bindCopyCommands } from './web/copy-command.js';
import {
    calcWsReconnectDelay,
    normalizeTurnUrlsForClient,
    validateTurnInputField,
    isPrivateOrLocalAddress,
    isIPv6AddressStr,
    formatActiveRouteLabel,
    classifyClientNATFromStats,
    formatNatTypeLabel,
} from './web/net-utils.js';
import {
    encodeMouseMove,
    encodeMouseButton,
    encodeMouseWheel,
    encodeMouseRelative,
} from './web/input-protocol.js';
import {
    telemetryHistory,
    sparklineHistory,
    addTelemetrySample,
    telemetryPercentiles,
    formatPercentiles,
    formatBytes,
    getResolutionLabel,
    calculateTargetBitrateKbps,
    pushTelemetrySparklineSample,
    updateTelemetrySparkline,
} from './web/telemetry.js';
import { bindDeclarativeActions } from './web/dom-actions.js';

        // WebCodecs remote canvas DOM element (anchor: const canvas = document.getElementById('remoteCanvas'))
        let canvas = document.getElementById('remoteCanvas');
        const remoteVideo = document.getElementById('remoteVideo');
        let remoteCanvasWidth = 0;
        let remoteCanvasHeight = 0;

        /* ─── WebCodecs + WebGPU/WebGL2 Worker & HTML5 Video Fallback State ─── */
        // Режим декодирования: 'webgpu' | 'webgl2' | 'video'
        let currentDecoderBackend = 'webgpu';
        try {
            const savedBackend = localStorage.getItem('deskremote_decoder_backend');
            if (savedBackend === 'webgl2' || savedBackend === 'webgpu' || savedBackend === 'video') {
                currentDecoderBackend = savedBackend;
            }
        } catch(e) {}

        let renderWorker = null;
        let workerOffscreenTransferred = false;
        let workerReady = false;
        let encodedStreamMode = 'worker'; // 'worker' | 'video'
        let encodedStreamActive = false;
        let lastSentDecoderMode = null;
        let seenFrameIds = new Set();
        let seenFrameOrder = [];
        let lastDepLossKeyframeAt = 0;
        let lastDecoderConfig = null;
        let workerConsecutiveErrors = 0;

        function syncDecoderModeToServer(force = false) {
            const mode = (currentDecoderBackend === 'video' || encodedStreamMode === 'video') ? 'video' : 'webcodecs';
            if (!force && lastSentDecoderMode === mode) return;
            if (controlChannel && controlChannel.readyState === 'open') {
                lastSentDecoderMode = mode;
                sendInput({ t: 'decoder_mode', mode });
            }
        }

        function recreateCanvasElement() {
            workerReady = false;
            seenFrameIds.clear();
            seenFrameOrder.length = 0;
            if (renderWorker) {
                try { renderWorker.terminate(); } catch(e) {}
                renderWorker = null;
            }
            workerOffscreenTransferred = false;
            if (typeof invalidateSurfaceRectCache === 'function') invalidateSurfaceRectCache();
            const oldCanvas = document.getElementById('remoteCanvas');
            if (oldCanvas && oldCanvas.parentNode) {
                const newCanvas = document.createElement('canvas');
                newCanvas.id = 'remoteCanvas';
                newCanvas.className = oldCanvas.className;
                newCanvas.style.cssText = oldCanvas.style.cssText;
                oldCanvas.parentNode.replaceChild(newCanvas, oldCanvas);
                canvas = newCanvas;
                if (typeof bindInputEvents === 'function') {
                    bindInputEvents();
                }
            }
        }
        let wcDecodedFrames = 0;
        let lastWCDecodedFrames = 0;
        let hasReceivedKeyFrame = false;
        let isWebGPUSupported = false;
        let isWebGL2Supported = false;
        let lastVideoTrackEvent = null;
        let lastFrameArrivedTime = performance.now();
        let workerLastError = null;

        function isWebCodecsSupported(receiver) {
            const isIOS = /iPad|iPhone|iPod/.test(navigator.userAgent) || 
                          (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);
            if (isIOS) return false;

            const rx = receiver || (window.pc && window.pc.getReceivers && window.pc.getReceivers().find(r => r.track && r.track.kind === 'video'));
            return typeof window.VideoDecoder === 'function' &&
                   typeof window.EncodedVideoChunk === 'function' &&
                   typeof HTMLCanvasElement.prototype.transferControlToOffscreen === 'function' &&
                   (!rx || typeof rx.createEncodedStreams === 'function');
        }

        function updateDecoderBadge() {
            let badgeText = '[WC-GL2]';
            let badgeClass = 'telemetry-tag tag-wc-gl2';
            let badgeTitle = 'WebCodecs + WebGL 2.0 (Worker Low-Latency). Клик для смены режима';
            let statText = 'WebCodecs (WebGL 2.0 Worker)';
            let settingText = '[WC-GL2] WebGL 2.0';

            if (currentDecoderBackend === 'webgpu') {
                badgeText = '[WC-GPU]';
                badgeClass = 'telemetry-tag tag-wc-gpu';
                badgeTitle = 'WebCodecs + WebGPU (Worker Zero-Copy). Клик для переключения на [WC-GL2]';
                statText = 'WebCodecs (WebGPU Zero-Copy Worker)';
                settingText = '[WC-GPU] WebGPU';
            } else if (currentDecoderBackend === 'video') {
                badgeText = '[V]';
                badgeClass = 'telemetry-tag tag-video';
                badgeTitle = 'HTML5 Video (Hardware / iOS Fallback). Клик для смены режима';
                statText = 'HTML5 Video (Native Hardware)';
                settingText = '[V] HTML5 Video';
            }

            const statDec = document.getElementById('statDecoder');
            if (statDec) {
                statDec.textContent = statText;
            }

            const settingsDecVal = document.getElementById('settingsDecoderVal');
            if (settingsDecVal) {
                settingsDecVal.textContent = settingText;
            }

            const btnGPU = document.getElementById('btnDecoderWebGPU');
            const btnGL2 = document.getElementById('btnDecoderWebGL2');
            const btnV = document.getElementById('btnDecoderVideo');
            const checkGPU = document.getElementById('checkDecoderWebGPU');
            const checkGL2 = document.getElementById('checkDecoderWebGL2');
            const checkV = document.getElementById('checkDecoderVideo');

            if (btnGPU && btnGL2 && checkGPU && checkGL2) {
                btnGPU.classList.toggle('active', currentDecoderBackend === 'webgpu');
                btnGL2.classList.toggle('active', currentDecoderBackend === 'webgl2');
                if (btnV) btnV.classList.toggle('active', currentDecoderBackend === 'video');
                checkGPU.style.display = currentDecoderBackend === 'webgpu' ? 'inline' : 'none';
                checkGL2.style.display = currentDecoderBackend === 'webgl2' ? 'inline' : 'none';
                if (checkV) checkV.style.display = currentDecoderBackend === 'video' ? 'inline' : 'none';
            }
        }

        function updateCodecBadge() {
            const statCodec = document.getElementById('statCodec');
            if (statCodec) {
                statCodec.textContent = currentNegotiatedCodec === 'hevc' ? 'H.265 (HEVC / RFC 7798)' : 'H.264 (AVC / RFC 6184)';
                statCodec.style.color = currentNegotiatedCodec === 'hevc' ? '#38bdf8' : '#c084fc';
            }

            const settingsCodecVal = document.getElementById('settingsCodecVal');
            if (settingsCodecVal) {
                if (currentCodecPreference === 'auto') {
                    settingsCodecVal.textContent = currentNegotiatedCodec === 'hevc' ? 'Авто (H.265)' : 'Авто (H.264)';
                } else if (currentCodecPreference === 'hevc') {
                    settingsCodecVal.textContent = 'H.265 / HEVC';
                } else {
                    settingsCodecVal.textContent = 'H.264 / AVC';
                }
            }

            const btnAuto = document.getElementById('btnCodecAuto');
            const btnHEVC = document.getElementById('btnCodecHEVC');
            const btnH264 = document.getElementById('btnCodecH264');
            const checkAuto = document.getElementById('checkCodecAuto');
            const checkHEVC = document.getElementById('checkCodecHEVC');
            const checkH264 = document.getElementById('checkCodecH264');

            if (btnAuto) btnAuto.classList.toggle('active', currentCodecPreference === 'auto');
            if (btnHEVC) btnHEVC.classList.toggle('active', currentCodecPreference === 'hevc');
            if (btnH264) btnH264.classList.toggle('active', currentCodecPreference === 'h264');

            if (checkAuto) checkAuto.style.display = currentCodecPreference === 'auto' ? 'inline' : 'none';
            if (checkHEVC) checkHEVC.style.display = currentCodecPreference === 'hevc' ? 'inline' : 'none';
            if (checkH264) checkH264.style.display = currentCodecPreference === 'h264' ? 'inline' : 'none';
        }

        function activateVideoFallback(event, isTransient = false) {
            encodedStreamMode = 'video';
            workerReady = false;
            currentDecoderBackend = 'video';
            syncDecoderModeToServer();
            if (!isTransient) {
                try {
                    localStorage.setItem('deskremote_decoder_backend', 'video');
                } catch(e) {}
            }

            resetWorkerDecoder();

            if (canvas) {
                canvas.classList.add('surface-hidden');
                canvas.classList.remove('surface-visible');
                canvas.style.display = 'none';
            }

            const videoEl = document.getElementById('remoteVideo');
            if (videoEl) {
                videoEl.classList.remove('surface-hidden');
                videoEl.classList.add('surface-visible');
                videoEl.style.display = 'block';

                const vStream = (event && event.streams && event.streams[0]) 
                    ? event.streams[0] 
                    : (event && event.track ? new MediaStream([event.track]) : (window.remoteStream || null));

                if (vStream && videoEl.srcObject !== vStream) {
                    videoEl.srcObject = vStream;
                }
                videoEl.muted = true;
                videoEl.defaultMuted = true;
                videoEl.playsInline = true;
                videoEl.onloadeddata = () => {
                    lastFrameArrivedTime = performance.now();
                    window._firstFrameRendered = true;
                    hideConnectingOverlay();
                };
                videoEl.ontimeupdate = () => {
                    lastFrameArrivedTime = performance.now();
                    if (!window._firstFrameRendered) {
                        window._firstFrameRendered = true;
                        hideConnectingOverlay();
                    }
                };

                const playPromise = videoEl.play();
                if (playPromise !== undefined) {
                    playPromise.then(() => {
                        window._firstFrameRendered = true;
                        hideConnectingOverlay();
                        hideResumeOverlay();
                        updateDecoderBadge();
                        setStatus("В сети [V]", 'connected');
                    }).catch((playErr) => {
                        console.warn("[Video Fallback] Autoplay blocked, awaiting user touch:", playErr);
                        setStatus("Коснитесь экрана для старта", 'normal');
                        showResumeOverlay({
                            name: "Воспроизведение видео",
                            message: "Коснитесь экрана для включения видео"
                        });
                    });
                }
            }

            updateDecoderBadge();
            setStatus("В сети [V]", 'connected');
            requestKeyframe(true);
        }

        function activateWebCodecsMode(backend) {
            const videoEl = document.getElementById('remoteVideo');
            if (videoEl) {
                try { videoEl.pause(); } catch(e) {}
                videoEl.srcObject = null;
                videoEl.classList.add('surface-hidden');
                videoEl.classList.remove('surface-visible');
                videoEl.style.display = 'none';
            }
            if (canvas) {
                canvas.classList.remove('surface-hidden');
                canvas.classList.add('surface-visible');
                canvas.style.display = 'block';
            }
            if (renderWorker) {
                renderWorker.postMessage({
                    type: 'set_backend',
                    backend: backend
                });
            }
        }

        function attachRenderWorkerHandlers(worker, onFirstFrame) {
            workerConsecutiveErrors = 0;
            let firstFrameDecoded = false;
            worker.onmessage = (e) => {
                const msg = e.data;
                if (msg.type === 'ready' || msg.type === 'backend_switched') {
                    workerReady = true;
                    currentDecoderBackend = msg.backend;
                    if (msg.backend === 'webgpu') isWebGPUSupported = true;
                    if (msg.backend === 'webgl2') isWebGL2Supported = true;
                    updateDecoderBadge();
                    console.log(`[Render Worker] Аппаратный пайплайн активен: ${msg.backend}${msg.renderer ? ' (' + msg.renderer + ')' : ''}`);
                    requestKeyframe(true);
                } else if (msg.type === 'frame') {
                    workerConsecutiveErrors = 0;
                    wcDecodedFrames = msg.count;
                    window.wcDecodedFrames = msg.count;
                    if (msg.decodeTime !== undefined && msg.decodeTime !== null && msg.decodeTime > 0) {
                        currentExactDecodeMs = msg.decodeTime;
                        telemetryDecodeOutputFresh = true;
                    }
                    lastFrameArrivedTime = performance.now();
                    workerLastError = null;
                    if (!firstFrameDecoded) {
                        firstFrameDecoded = true;
                        window._firstFrameRendered = true;
                        hideConnectingOverlay();
                        hideResumeOverlay();
                        updateDecoderBadge();
                        setStatus(currentDecoderBackend === 'webgpu' ? 'В сети [WC-GPU]' : 'В сети [WC-GL2]', 'connected');
                        console.log(`[Render Worker] Ультранизколатентный поток активен [${currentDecoderBackend === 'webgpu' ? 'WC-GPU' : 'WC-GL2'}]`);
                        if (typeof onFirstFrame === 'function') onFirstFrame();
                    }
                    if ((window.isAwaitingNewQualityFrame || isAwaitingNewQualityFrame) && typeof onQualityFrameRendered === 'function') {
                        onQualityFrameRendered();
                    }
                } else if (msg.type === 'resize') {
                    if (msg.width > 0 && msg.height > 0) {
                        remoteCanvasWidth = msg.width;
                        remoteCanvasHeight = msg.height;
                    }
                    updateResolutionBadge();
                } else if (msg.type === 'request_keyframe') {
                    requestKeyframe();
                } else if (msg.type === 'gpu_device_lost' || msg.type === 'backend_render_failed') {
                    const failedBackend = msg.backend || 'webgpu';
                    console.warn(`[Render Worker] Сбой рендера ${failedBackend}:`, msg.reason);
                    if (failedBackend === 'webgpu') {
                        isWebGPUSupported = false;
                        if (lastDecoderConfig && switchWorkerCanvasAndBackend('webgl2', false)) {
                            return;
                        }
                    }
                    if (lastVideoTrackEvent) {
                        activateVideoFallback(lastVideoTrackEvent, true);
                    }
                } else if (msg.type === 'error' || msg.type === 'init_failed') {
                    console.warn('[Render Worker] Ошибка воркера:', msg.error);
                    workerLastError = msg.error || 'Ошибка декодера WebCodecs';
                    if (msg.type === 'init_failed') {
                        workerReady = false;
                        if (currentDecoderBackend === 'webgpu') {
                            isWebGPUSupported = false;
                            if (lastDecoderConfig && switchWorkerCanvasAndBackend('webgl2', false)) {
                                return;
                            }
                        }
                        if (lastVideoTrackEvent) {
                            activateVideoFallback(lastVideoTrackEvent, true);
                        }
                        return;
                    }
                    resetWorkerDecoder();
                    workerConsecutiveErrors++;
                    if (msg.type === 'error' && workerConsecutiveErrors < 3) {
                        requestKeyframe(true);
                        return;
                    }
                    if (lastVideoTrackEvent) {
                        console.log('[WebRTC] Автоматический переход на HTML5 Video после сбоя WebCodecs воркера');
                        activateVideoFallback(lastVideoTrackEvent, true);
                    }
                }
            };
        }

        function switchWorkerCanvasAndBackend(targetBackend, persistPreference = false) {
            if (!lastDecoderConfig || !isWebCodecsSupported()) return false;
            const videoEl = document.getElementById('remoteVideo');
            if (videoEl) {
                try { videoEl.pause(); } catch(e) {}
                videoEl.classList.add('surface-hidden');
                videoEl.classList.remove('surface-visible');
                videoEl.style.display = 'none';
            }
            encodedStreamMode = 'worker';
            recreateCanvasElement();
            syncDecoderModeToServer();
            if (!canvas) return false;
            canvas.classList.remove('surface-hidden');
            canvas.classList.add('surface-visible');
            canvas.style.display = 'block';

            currentDecoderBackend = targetBackend;
            if (persistPreference) {
                try { localStorage.setItem('deskremote_decoder_backend', targetBackend); } catch(e) {}
            }
            updateDecoderBadge();

            renderWorker = createRenderWorker();
            attachRenderWorkerHandlers(renderWorker);
            const offscreen = canvas.transferControlToOffscreen();
            workerOffscreenTransferred = true;
            hasReceivedKeyFrame = false;
            renderWorker.postMessage({
                type: 'init',
                canvas: offscreen,
                preferredBackend: targetBackend,
                codec: currentNegotiatedCodec,
                config: lastDecoderConfig
            }, [offscreen]);
            requestKeyframe(true);
            return true;
        }

        function selectDecoderBackend(backend) {
            if (backend !== 'webgpu' && backend !== 'webgl2' && backend !== 'video') return;
            if (backend === currentDecoderBackend) return;

            currentDecoderBackend = backend;
            try {
                localStorage.setItem('deskremote_decoder_backend', backend);
            } catch(e) {}

            updateDecoderBadge();

            if (backend === 'video') {
                activateVideoFallback(lastVideoTrackEvent);
                showQualityToast("Видеоядро: HTML5 Video (Нативный плеер)", 'success', 2500);
                setStatus("Видеоядро: [V]", 'connected');
                if (!encodedStreamActive && ws && ws.readyState === WebSocket.OPEN) {
                    setupWebRTC();
                }
                return;
            }

            if (!isWebCodecsSupported()) {
                showQualityToast("WebCodecs недоступен в этом браузере", 'warning', 3000);
                return;
            }

            const label = backend === 'webgpu' ? 'WebGPU (Zero-Copy)' : 'WebGL 2.0 (Low-Latency)';
            showQualityToast(`Видеоядро: ${label}`, 'success', 2500);
            setStatus(`Видеоядро: ${backend === 'webgpu' ? '[WC-GPU]' : '[WC-GL2]'}`, 'connected');

            // Hot-swap OffscreenCanvas + Worker without tearing down WebRTC when persistent stream router is active
            const activeRx = pc && pc.getReceivers && pc.getReceivers().find(r => r.track && r.track.kind === 'video');
            if (activeRx && activeRx._encodedStreamsCreated && encodedStreamActive && lastDecoderConfig && switchWorkerCanvasAndBackend(backend, true)) {
                return;
            }

            // Otherwise renegotiate with encodedInsertableStreams: true
            recreateCanvasElement();
            if (ws && ws.readyState === WebSocket.OPEN) {
                setupWebRTC();
            }
        }

        if (remoteVideo) {
            remoteVideo.addEventListener('playing', () => {
                hideResumeOverlay();
                updateDecoderBadge();
                setStatus("В сети [V]", 'connected');
            });
            remoteVideo.addEventListener('loadedmetadata', () => {
                if (remoteVideo.videoWidth > 0 && remoteVideo.videoHeight > 0) {
                    remoteCanvasWidth = remoteVideo.videoWidth;
                    remoteCanvasHeight = remoteVideo.videoHeight;
                    updateResolutionBadge();
                }
            });
        }

        // Сброс Worker-декодера при ошибках
        function resetWorkerDecoder() {
            seenFrameIds.clear();
            seenFrameOrder.length = 0;
            if (renderWorker) {
                try { renderWorker.postMessage({ type: 'reset' }); } catch(e) {}
            }
            hasReceivedKeyFrame = false;
        }

        let currentCodecPreference = localStorage.getItem('deskremote_codec_preference') || 'auto';
        let currentNegotiatedCodec = 'h264';

        function getPreferredCodec() {
            return localStorage.getItem('deskremote_codec_preference') || 'auto';
        }

        function isKeyFrame(data) {
            if (!data) return false;
            const view = new Uint8Array(data);
            const limit = Math.min(view.length - 4, 1024);
            const isHEVC = (currentNegotiatedCodec === 'hevc');
            for (let i = 0; i <= limit; i++) {
                if (view[i] === 0 && view[i+1] === 0) {
                    let offset = -1;
                    if (view[i+2] === 1) {
                        offset = i + 3;
                    } else if (view[i+2] === 0 && i + 3 < view.length && view[i+3] === 1) {
                        offset = i + 4;
                    }
                    if (offset >= 0 && offset < view.length) {
                        if (isHEVC) {
                            const nalType = (view[offset] >> 1) & 0x3f;
                            // HEVC Keyframes: IDR (19, 20), CRA (21). Parameter sets (32..34) alone do NOT make a P-frame a keyframe.
                            if (nalType >= 19 && nalType <= 21) {
                                return true;
                            }
                            if (nalType <= 9) {
                                // Non-IRAP slice (TRAIL_N, TRAIL_R, etc.): definitively a delta frame
                                return false;
                            }
                        } else {
                            const nalType = view[offset] & 0x1f;
                            // H.264 Keyframes: IDR (5). SPS (7) alone precedes P-frames too when header_spacing=1.
                            if (nalType === 5) {
                                return true;
                            }
                            if (nalType === 1) {
                                // Non-IDR slice: access unit is definitively a delta frame
                                return false;
                            }
                        }
                    }
                }
            }
            return false;
        }
        const isH264KeyFrame = isKeyFrame;

        function getNegotiatedH264Profile() {
            try {
                const sdp = pc?.remoteDescription?.sdp || pc?.currentRemoteDescription?.sdp || pc?.localDescription?.sdp || '';
                const match = sdp.match(/profile-level-id=([0-9a-fA-F]{6})/i);
                if (match) {
                    return 'avc1.' + match[1].toLowerCase();
                }
            } catch(e) {}
            return 'avc1.42e02a';
        }

        /* ─── External Dual WebGPU + WebGL 2.0 Render Worker (CSP worker-src 'self') ─── */
        const APP_ASSET_VERSION = (() => {
            try {
                const srcUrl = import.meta.url || '';
                return srcUrl ? (new URL(srcUrl, location.href).searchParams.get('v') || '') : '';
            } catch (e) {
                return '';
            }
        })();
        function createRenderWorker() {
            const workerUrl = APP_ASSET_VERSION
                ? `./render-worker.js?v=${encodeURIComponent(APP_ASSET_VERSION)}`
                : './render-worker.js';
            return new Worker(workerUrl);
        }


        async function setupWebCodecsPipeline(receiver) {
            const supportsWebCodecs = typeof window.VideoDecoder === 'function' &&
                                      typeof window.EncodedVideoChunk === 'function' &&
                                      typeof HTMLCanvasElement.prototype.transferControlToOffscreen === 'function' &&
                                      receiver && typeof receiver.createEncodedStreams === 'function';

            if (!supportsWebCodecs || !canvas) {
                console.warn('[WebCodecs] WebCodecs или OffscreenCanvas не поддерживаются в этом браузере');
                return false;
            }

            if (receiver._encodedStreamsCreated) {
                console.warn('[WebCodecs] Encoded streams already created on this receiver');
                return true;
            }

            try {
                let decoderConfig;
                if (currentNegotiatedCodec === 'hevc') {
                    const hevcCandidates = [
                        'hev1.1.6.L123.B0', // Level 4.1 (1080p60)
                        'hvc1.1.6.L123.B0',
                        'hev1.1.6.L150.B0', // Level 5.0 (4K)
                        'hev1.1.6.L93.B0',  // Level 3.1 fallback
                        'hvc1.1.6.L93.B0'
                    ];
                    let supportedConfig = null;
                    if (typeof VideoDecoder.isConfigSupported === 'function') {
                        for (const cand of hevcCandidates) {
                            const cfg = {
                                codec: cand,
                                hevc: { format: 'annexb' },
                                optimizeForLatency: true,
                                hardwareAcceleration: 'prefer-hardware'
                            };
                            try {
                                const res = await VideoDecoder.isConfigSupported(cfg);
                                if (res && res.supported) {
                                    supportedConfig = cfg;
                                    break;
                                }
                            } catch (e) {}
                        }
                        if (!supportedConfig) {
                            for (const cand of hevcCandidates) {
                                const cfg = {
                                    codec: cand,
                                    hevc: { format: 'annexb' },
                                    optimizeForLatency: true
                                };
                                try {
                                    const res = await VideoDecoder.isConfigSupported(cfg);
                                    if (res && res.supported) {
                                        supportedConfig = cfg;
                                        break;
                                    }
                                } catch (e) {}
                            }
                        }
                    }
                    if (supportedConfig) {
                        decoderConfig = supportedConfig;
                    } else if (typeof VideoDecoder.isConfigSupported !== 'function') {
                        decoderConfig = {
                            codec: 'hev1.1.6.L123.B0',
                            hevc: { format: 'annexb' },
                            optimizeForLatency: true,
                            hardwareAcceleration: 'prefer-hardware'
                        };
                    } else {
                        console.warn('[WebCodecs] HEVC Decoder config unsupported in WebCodecs, fallback to HTML5 Video');
                        return false;
                    }
                } else {
                    const negotiatedCodec = getNegotiatedH264Profile();
                    const resParts = (currentSettingRes || '1920x1080').toLowerCase().replace('×', 'x').split('x');
                    const cfgW = parseInt(resParts[0], 10) || 1920;
                    const cfgH = parseInt(resParts[1], 10) || 1080;
                    const cfgFps = currentSettingFps || 60;
                    const isFhd60OrBelow = (cfgW * cfgH <= 1920 * 1080) && (cfgFps <= 60);
                    const rawCandidates = isFhd60OrBelow
                        ? ['avc1.4d002a', 'avc1.64002a', 'avc1.42e02a', negotiatedCodec]
                        : [negotiatedCodec, 'avc1.640033', 'avc1.4d0033', 'avc1.42e033', 'avc1.4d002a', 'avc1.42e02a'];
                    const h264Candidates = [...new Set(rawCandidates.filter(Boolean))];

                    let supportedH264 = null;
                    if (typeof VideoDecoder.isConfigSupported === 'function') {
                        for (const cand of h264Candidates) {
                            const cfg = {
                                codec: cand,
                                avc: { format: 'annexb' },
                                optimizeForLatency: true,
                                hardwareAcceleration: 'prefer-hardware'
                            };
                            try {
                                const res = await VideoDecoder.isConfigSupported(cfg);
                                if (res && res.supported) {
                                    supportedH264 = cfg;
                                    break;
                                }
                            } catch (e) {}
                        }
                        if (!supportedH264) {
                            for (const cand of h264Candidates) {
                                const cfg = {
                                    codec: cand,
                                    avc: { format: 'annexb' },
                                    optimizeForLatency: true
                                };
                                try {
                                    const res = await VideoDecoder.isConfigSupported(cfg);
                                    if (res && res.supported) {
                                        supportedH264 = cfg;
                                        break;
                                    }
                                } catch (e) {}
                            }
                        }
                        if (!supportedH264) {
                            console.warn('[WebCodecs] H264 Decoder config unsupported:', h264Candidates);
                            return false;
                        }
                        decoderConfig = supportedH264;
                    } else {
                        decoderConfig = {
                            codec: h264Candidates[0] || negotiatedCodec,
                            avc: { format: 'annexb' },
                            optimizeForLatency: true,
                            hardwareAcceleration: 'prefer-hardware'
                        };
                    }
                }

                lastDecoderConfig = decoderConfig;
                encodedStreamMode = 'worker';
                workerReady = false;
                syncDecoderModeToServer();

                const videoEl = document.getElementById('remoteVideo');
                if (videoEl) {
                    try { videoEl.pause(); } catch(e) {}
                    videoEl.classList.add('surface-hidden');
                    videoEl.classList.remove('surface-visible');
                    videoEl.style.display = 'none';
                }
                canvas.classList.remove('surface-hidden');
                canvas.classList.add('surface-visible');
                canvas.style.display = 'block';

                if (!renderWorker) {
                    renderWorker = createRenderWorker();
                }

                if (!workerOffscreenTransferred) {
                    const offscreen = canvas.transferControlToOffscreen();
                    workerOffscreenTransferred = true;
                    renderWorker.postMessage({
                        type: 'init',
                        canvas: offscreen,
                        preferredBackend: currentDecoderBackend,
                        codec: currentNegotiatedCodec,
                        config: decoderConfig
                    }, [offscreen]);
                } else {
                    // Реконнект: canvas уже transferred, только переинициализируем декодер
                    renderWorker.postMessage({
                        type: 'init_decoder',
                        codec: currentNegotiatedCodec,
                        config: decoderConfig
                    });
                }

                hasReceivedKeyFrame = false;
                attachRenderWorkerHandlers(renderWorker);

                const { readable, writable } = receiver.createEncodedStreams();
                receiver._encodedStreamsCreated = true;
                encodedStreamActive = true;
                const transformStream = new TransformStream({
                    transform(encodedFrame, controller) {
                        if (encodedStreamMode === 'video') {
                            controller.enqueue(encodedFrame);
                            return;
                        }
                        if (!renderWorker || !workerReady) {
                            return;
                        }
                        const isKey = encodedFrame.type ? (encodedFrame.type === 'key') : isKeyFrame(encodedFrame.data);
                        if (isKey) {
                            hasReceivedKeyFrame = true;
                            seenFrameIds.clear();
                            seenFrameOrder.length = 0;
                        }
                        try {
                            const meta = (typeof encodedFrame.getMetadata === 'function') ? encodedFrame.getMetadata() : null;
                            if (meta && typeof meta.frameId === 'number') {
                                if (!isKey && hasReceivedKeyFrame && Array.isArray(meta.dependencies) && meta.dependencies.length > 0) {
                                    for (let i = 0; i < meta.dependencies.length; i++) {
                                        if (!seenFrameIds.has(meta.dependencies[i])) {
                                            const nowMs = performance.now();
                                            if (nowMs - lastDepLossKeyframeAt >= 600) {
                                                lastDepLossKeyframeAt = nowMs;
                                                requestKeyframe();
                                            }
                                            break;
                                        }
                                    }
                                }
                                if (!seenFrameIds.has(meta.frameId)) {
                                    seenFrameIds.add(meta.frameId);
                                    seenFrameOrder.push(meta.frameId);
                                    if (seenFrameOrder.length > 64) {
                                        const evictedId = seenFrameOrder.shift();
                                        seenFrameIds.delete(evictedId);
                                    }
                                }
                            }
                        } catch (metaErr) {}
                        if (hasReceivedKeyFrame) {
                            try {
                                const buffer = encodedFrame.data;
                                renderWorker.postMessage({
                                    type: 'decode',
                                    chunkType: isKey ? 'key' : 'delta',
                                    timestamp: encodedFrame.timestamp || Math.round(performance.now() * 1000),
                                    data: buffer
                                }, [buffer]);
                            } catch(decodeErr) {
                                console.warn('[WebCodecs] Decode error, resetting Worker:', decodeErr);
                                resetWorkerDecoder();
                            }
                        }
                    }
                });

                readable.pipeThrough(transformStream).pipeTo(writable).catch(err => {
                    console.warn('[WebCodecs/WebGPU] Stream pipeline ended:', err);
                    encodedStreamActive = false;
                    resetWorkerDecoder();
                });

                return true;
            } catch(err) {
                console.warn('[WebCodecs/WebGPU] Инициализация не удалась:', err);
                return false;
            }
        }

        const statusDot = document.getElementById('statusDot');
        const statusText = document.getElementById('statusText');
        const latencyBadge = document.getElementById('latencyBadge');
        const sessionTimer = document.getElementById('sessionTimer');
        const bottomDock = document.getElementById('bottomDock');
        const topTelemetry = document.getElementById('topTelemetry');
        const authModal = document.getElementById('authModal');
        const authForm = document.getElementById('authForm');
        const pinInput = document.getElementById('pinInput');
        const loginBtn = document.getElementById('loginBtn');
        const authError = document.getElementById('authError');
        const fsBtn = document.getElementById('fsBtn');
        const fsIcon = document.getElementById('fsIcon');

        const cardBackdrop = document.getElementById('cardBackdrop');
        if (cardBackdrop) {
            cardBackdrop.addEventListener('click', (e) => {
                e.preventDefault();
                e.stopPropagation();
                closeActiveCard();
            });
            cardBackdrop.addEventListener('touchstart', (e) => {
                e.preventDefault();
                e.stopPropagation();
                closeActiveCard();
            }, { passive: false });
        }

        let pc, controlChannel, mouseChannel, ws;
        let pendingCandidates = [];
        let isRemoteSet = false;
        let wsHeartbeatInterval = null;
        let wsReconnectAttempt = 0;
        let lastWsActivityAt = 0;
        let iceDisconnectGraceTimer = null;
        let iceRestartTimeoutTimer = null;
        let iceRestartInFlight = false;

        function clearIceRecoveryTimers() {
            if (iceDisconnectGraceTimer) {
                clearTimeout(iceDisconnectGraceTimer);
                iceDisconnectGraceTimer = null;
            }
            if (iceRestartTimeoutTimer) {
                clearTimeout(iceRestartTimeoutTimer);
                iceRestartTimeoutTimer = null;
            }
            iceRestartInFlight = false;
        }

        function closePeerConnectionCleanly() {
            clearIceRecoveryTimers();
            encodedStreamActive = false;
            encodedStreamMode = 'worker';
            lastSentDecoderMode = null;
            if (renderWorker || workerOffscreenTransferred) {
                recreateCanvasElement();
            } else {
                workerReady = false;
            }
            if (controlChannel) {
                controlChannel.onopen = null;
                controlChannel.onmessage = null;
                controlChannel.onclose = null;
                controlChannel = null;
            }
            if (mouseChannel) {
                mouseChannel.onopen = null;
                mouseChannel.onmessage = null;
                mouseChannel.onclose = null;
                mouseChannel = null;
            }
            if (pc) {
                pc.onconnectionstatechange = null;
                pc.oniceconnectionstatechange = null;
                pc.onicecandidate = null;
                pc.ontrack = null;
                pc.ondatachannel = null;
                try { pc.close(); } catch(e) {}
                pc = null;
            }
        }

        function escalatePeerRecovery(reason) {
            if (isUserLoggedOut) return;
            clearIceRecoveryTimers();
            console.warn('[WebRTC] Эскалация восстановления:', reason);
            if (ws && ws.readyState === WebSocket.OPEN) {
                setStatus("Пересоздание WebRTC...", 'error');
                try { ws.send(JSON.stringify({ type: 'reset_pc' })); } catch(e) {}
                isRemoteSet = false;
                pendingCandidates = [];
                setupWebRTC();
            } else if (ws) {
                try { ws.close(); } catch(e) {}
            } else {
                const p = safeStorageGet('deskremote_pin');
                if (p) initConnection(p);
            }
        }

        async function triggerIceRestart() {
            if (isUserLoggedOut || !pc || iceRestartInFlight) return;
            if (!ws || ws.readyState !== WebSocket.OPEN) {
                escalatePeerRecovery('WebSocket not open during ICE restart');
                return;
            }
            const myPC = pc;
            clearIceRecoveryTimers();
            iceRestartInFlight = true;
            setStatus("Восстановление связи (ICE restart)...", 'error');
            try {
                if (typeof myPC.restartIce === 'function') {
                    myPC.restartIce();
                }
                isRemoteSet = false;
                pendingCandidates = [];
                const offer = await myPC.createOffer({ iceRestart: true });
                if (pc !== myPC || isUserLoggedOut) return;
                await myPC.setLocalDescription(offer);
                if (pc !== myPC || !ws || ws.readyState !== WebSocket.OPEN) return;
                ws.send(JSON.stringify({ type: 'offer', sdp: offer.sdp, ice_restart: true }));
                iceRestartTimeoutTimer = setTimeout(() => {
                    if (pc === myPC && myPC.connectionState !== 'connected' && !isUserLoggedOut) {
                        escalatePeerRecovery('ICE restart timeout (6000ms)');
                    }
                }, 6000);
            } catch (err) {
                if (pc === myPC && !isUserLoggedOut) {
                    escalatePeerRecovery('ICE restart failed: ' + (err && err.message ? err.message : err));
                }
            }
        }

        function handleNetworkChangeHint() {
            if (isUserLoggedOut || authModal.style.display !== 'none') return;
            const p = safeStorageGet('deskremote_pin');
            if (!p) return;
            if (!ws || ws.readyState === WebSocket.CLOSED) {
                wsReconnectAttempt = 0;
                clearTimeout(reconnectTimer);
                reconnectTimer = setTimeout(() => {
                    if (!isUserLoggedOut && authModal.style.display === 'none' && (!ws || ws.readyState === WebSocket.CLOSED)) {
                        initConnection(p);
                    }
                }, 300);
            } else if (pc && (pc.connectionState === 'disconnected' || pc.connectionState === 'failed')) {
                triggerIceRestart();
            }
        }
        window.addEventListener('online', handleNetworkChangeHint);
        if (navigator.connection && typeof navigator.connection.addEventListener === 'function') {
            navigator.connection.addEventListener('change', handleNetworkChangeHint);
        }
        let activeCardId = null;
        let activePillBtn = null;
        let sessionStartTime = null;
        let timerInterval = null;
        let idleTimer = null;
        window.isGameMode = false;

        // encodedInsertableStreams is required for WebCodecs pipeline but breaks HTML5 video playback if not piped.
        // Enable it only for WebCodecs mode when supported, and omit it for HTML5 Video fallback.
        const supportsInsertableStreams = typeof RTCRtpReceiver !== 'undefined' &&
            typeof RTCRtpReceiver.prototype.createEncodedStreams === 'function';
        const iceConfig = {
            iceServers: [
                { urls: 'stun:stun.cloudflare.com:3478' },
                { urls: 'stun:stun.l.google.com:19302' },
                { urls: 'stun:stun1.l.google.com:19302' },
                { urls: 'stun:stun2.l.google.com:19302' },
                { urls: 'stun:stun.sipnet.ru:3478' }
            ]
        };

        /* ─── ОВЕРЛЕЙ ПОДКЛЮЧЕНИЯ И ЗАПУСКА ПОТОКА ─── */
        window._firstFrameRendered = false;
        let connectingNoticeTimer = null;

        function showConnectingOverlay(status) {
            const overlay = document.getElementById('connectingOverlay');
            const title = document.getElementById('connectingTitle');
            const st = document.getElementById('connectingStatus');
            const notice = document.getElementById('connectingNotice');
            const errBox = document.getElementById('connectingErrorBox');
            if (!overlay) return;
            if (title) title.textContent = "Подключение к рабочему столу";
            if (st) st.textContent = status || "Инициализация WebRTC потока...";
            if (notice) notice.style.display = 'none';
            if (errBox) errBox.style.display = 'none';
            overlay.style.display = 'flex';
            overlay.style.opacity = '1';

            if (connectingNoticeTimer) clearTimeout(connectingNoticeTimer);
            connectingNoticeTimer = setTimeout(() => {
                const targetURL = serverLanHTTPSURL || serverLanURL;
                if (targetURL && notice && overlay.style.display !== 'none' && !window._firstFrameRendered) {
                    const httpsA = document.getElementById('overlayLanHttps');
                    const httpA = document.getElementById('overlayLanHttp');
                    if (httpsA && serverLanHTTPSURL) {
                        httpsA.href = serverLanHTTPSURL;
                        httpsA.textContent = "LAN HTTPS (" + serverLanHTTPSURL.replace('https://', '') + ")";
                        httpsA.style.display = 'inline-block';
                    }
                    if (httpA && serverLanURL) {
                        httpA.href = serverLanURL;
                        httpA.textContent = "LAN HTTP (" + serverLanURL.replace('http://', '') + ")";
                        httpA.style.display = 'inline-block';
                    }
                    notice.style.display = 'block';
                }
            }, 3500);
        }

        function updateConnectingStatus(status) {
            const st = document.getElementById('connectingStatus');
            if (st) st.textContent = status;
        }

        function hideConnectingOverlay() {
            document.documentElement.classList.add('stream-active');
            if (connectingNoticeTimer) {
                clearTimeout(connectingNoticeTimer);
                connectingNoticeTimer = null;
            }
            const overlay = document.getElementById('connectingOverlay');
            if (!overlay) return;
            overlay.style.opacity = '0';
            setTimeout(() => {
                if (overlay.style.opacity === '0') {
                    overlay.style.display = 'none';
                }
            }, 250);
        }

        function showConnectingError(errorMsg) {
            if (connectingNoticeTimer) {
                clearTimeout(connectingNoticeTimer);
                connectingNoticeTimer = null;
            }
            const overlay = document.getElementById('connectingOverlay');
            const title = document.getElementById('connectingTitle');
            const st = document.getElementById('connectingStatus');
            const notice = document.getElementById('connectingNotice');
            const errBox = document.getElementById('connectingErrorBox');
            const errMsg = document.getElementById('connectingErrorMsg');
            if (!overlay) return;
            if (title) title.textContent = "Соединение приостановлено";
            if (st) st.textContent = "Ожидание ответа от хоста...";
            if (notice) notice.style.display = 'block';
            if (errMsg) errMsg.textContent = errorMsg || "Прямое P2P-соединение заблокировано сетью или NAT.";
            if (errBox) errBox.style.display = 'block';
            overlay.style.display = 'flex';
            overlay.style.opacity = '1';
        }

        function retryConnection() {
            const pin = getCurrentPIN();
            if (pin) {
                showConnectingOverlay("Повторная попытка подключения...");
                initConnection(pin);
            } else {
                returnToPinAuth();
            }
        }
        window.retryConnection = retryConnection;

        function returnToPinAuth() {
            hideConnectingOverlay();
            safeStorageRemove('deskremote_pin');
            isAuthenticating = false;
            document.documentElement.classList.remove('stream-active');
            authModal.style.display = 'flex';
            authError.textContent = "";
            if (pinInput) {
                pinInput.value = "";
                pinInput.focus();
            }
        }
        window.returnToPinAuth = returnToPinAuth;

        function getPeerConnectionConfig() {
            const needInsertableStreams = supportsInsertableStreams && isWebCodecsSupported() && (currentDecoderBackend !== 'video');
            return {
                ...iceConfig,
                ...(needInsertableStreams ? { encodedInsertableStreams: true } : {})
            };
        }


        /* ─── GENIE EFFECT УПРАВЛЕНИЕ ─── */
        function toggleGenieCard(cardId, triggerBtn) {
            const card = document.getElementById(cardId);
            if (!card) return;

            // Если эта же карточка уже открыта — сворачиваем её
            if (activeCardId === cardId) {
                closeActiveCard();
                return;
            }

            // Если открыта другая — закрываем её без задержки
            if (activeCardId) {
                const prevCard = document.getElementById(activeCardId);
                if (prevCard) {
                    prevCard.classList.remove('open', 'closing');
                    prevCard.style.display = 'none';
                }
                if (activePillBtn) activePillBtn.classList.remove('active');
            }

            // Вычисляем экранный центр кнопки для эффекта втягивания Джинна
            const btnRect = triggerBtn ? triggerBtn.getBoundingClientRect() : { left: window.innerWidth / 2, width: 0, top: window.innerHeight - 50 };
            const btnCenterX = btnRect.left + btnRect.width / 2;

            // Устанавливаем карточке transform-origin в точку нажатой кнопки
            card.style.display = 'flex';
            if (cardBackdrop) cardBackdrop.style.display = 'block';
            const cardRect = card.getBoundingClientRect();
            if (cardId === 'windowsCard') {
                card.style.transformOrigin = 'center center';
            } else {
                const originX = Math.max(10, Math.min(cardRect.width - 10, btnCenterX - cardRect.left));
                const isTopTrigger = btnRect.top < 150;
                card.style.transformOrigin = isTopTrigger ? `${originX}px top` : `${originX}px bottom`;
            }

            // Запускаем открытие
            card.classList.remove('closing');
            card.classList.add('open');
            if (triggerBtn && triggerBtn.classList) triggerBtn.classList.add('active');

            activeCardId = cardId;
            activePillBtn = triggerBtn;

            if (cardId === 'filesCard' && !currentExplorerPath) {
                loadDirectory('');
            }
            if (cardId === 'windowsCard') {
                loadWindowsList(true);
            }
            if (cardId === 'statsCard') {
                updateTelemetrySparkline();
            }
            if (cardId === 'macrosCard') {
                loadCustomMacros();
            }
        }

        function closeActiveCard() {
            if (!activeCardId) return;
            if (cardBackdrop) cardBackdrop.style.display = 'none';
            const card = document.getElementById(activeCardId);
            if (card) {
                card.classList.remove('open');
                card.classList.add('closing');
                setTimeout(() => {
                    card.classList.remove('closing');
                    card.style.display = 'none';
                    if (card.id === 'settingsCard') {
                        showSettingsMainMenu();
                    }
                }, 210);
            }
            if (activePillBtn) {
                activePillBtn.classList.remove('active');
            }
            activeCardId = null;
            activePillBtn = null;
        }

        // Закрытие при клике по пустому пространству экрана
        document.addEventListener('click', (e) => {
            if (activeCardId) {
                const card = document.getElementById(activeCardId);
                if (card && !card.contains(e.target) && (!activePillBtn || !activePillBtn.contains(e.target))) {
                    closeActiveCard();
                }
            }
        });

        /* ═══════════════════════════════════════════════════════════════════
           АКТИВНЫЕ ОКНА И ДИСПЕТЧЕР ПЕРЕКЛЮЧЕНИЯ (TASK SWITCHER)
           ═══════════════════════════════════════════════════════════════════ */
        let isWindowsLoading = false;

        async function loadWindowsList(showSpinner = true) {
            const grid = document.getElementById('windowsGrid');
            const empty = document.getElementById('windowsEmptyState');
            const badge = document.getElementById('windowsCountBadge');
            if (!grid) return;

            if (showSpinner && (!grid.children.length || grid.innerHTML.includes('Поиск'))) {
                grid.innerHTML = `
                    <div style="grid-column: 1 / -1; padding: 32px; text-align: center; color: var(--text-muted); font-size: 12px; display: flex; flex-direction: column; align-items: center; gap: 8px;">
                        <span style="display:inline-block; font-size: 20px;">🔄</span>
                        <span>Поиск активных окон...</span>
                    </div>`;
            }

            isWindowsLoading = true;
            const pin = getCurrentPIN();
            const url = '/api/windows';

            try {
                const res = await fetch(url, { headers: { 'X-PIN': pin } });
                if (!res.ok) throw new Error(`HTTP ${res.status}`);
                const windows = await res.json();
                renderWindowsList(windows || []);
            } catch (err) {
                console.error('[Windows] Ошибка загрузки списка окон:', err);
                if (grid) {
                    grid.innerHTML = `
                        <div style="grid-column: 1 / -1; padding: 24px; text-align: center; color: var(--accent-red); font-size: 12px;">
                            Ошибка получения списка окон: ${escapeHtml(err.message)}
                        </div>`;
                }
            } finally {
                isWindowsLoading = false;
            }
        }

        function renderWindowsList(windows) {
            const grid = document.getElementById('windowsGrid');
            const empty = document.getElementById('windowsEmptyState');
            const badge = document.getElementById('windowsCountBadge');
            if (!grid) return;

            if (badge) badge.textContent = windows.length;

            if (!windows || windows.length === 0) {
                grid.innerHTML = '';
                if (empty) empty.style.display = 'flex';
                return;
            }

            if (empty) empty.style.display = 'none';
            const pin = getCurrentPIN();

            let html = '';
            for (const win of windows) {
                const title = escapeHtml(win.title || 'Окно');
                const proc = escapeHtml(win.process || '');
                const iconSrc = win.icon ? win.icon : '';
                const iconicBadge = win.is_iconic ? `<span class="window-minimized-badge">Свернуто</span>` : '';

                html += `
                    <div class="window-card" id="win-card-${win.hwnd}" data-hwnd="${escapeAttr(String(win.hwnd))}" data-title="${escapeAttr(win.title || 'Окно')}">
                        <div class="window-card-header">
                            <div class="window-card-app" title="${title}">
                                ${iconSrc ? `<img class="window-card-icon" src="${iconSrc}" alt="" />` : `<span style="font-size: 14px;">🪟</span>`}
                                <span class="window-card-title">${title}</span>
                            </div>
                            <button type="button" class="window-card-close" title="Закрыть окно">✕</button>
                        </div>
                        <div class="window-thumb-container">
                            <img class="window-thumb-img" data-hwnd="${escapeAttr(String(win.hwnd))}" alt="" loading="lazy" />
                            <div class="window-thumb-placeholder" style="display: none;">
                                ${iconSrc ? `<img class="window-thumb-placeholder-icon" src="${iconSrc}" alt="" />` : `<span style="font-size: 28px;">🪟</span>`}
                                <span>${proc || 'Окно'}</span>
                            </div>
                            ${iconicBadge}
                        </div>
                    </div>`;
            }

            grid.innerHTML = html;
            if (!grid.dataset.boundWindowActions) {
                grid.dataset.boundWindowActions = '1';
                grid.addEventListener('click', (event) => {
                    const card = event.target.closest('.window-card[data-hwnd]');
                    if (!card) return;
                    const hwnd = card.dataset.hwnd || '';
                    const winTitle = card.dataset.title || '';
                    if (event.target.closest('.window-card-close')) {
                        handleWindowCloseClick(event, hwnd, winTitle);
                        return;
                    }
                    handleWindowClick(hwnd, winTitle);
                });
            }
            grid.querySelectorAll('.window-thumb-img[data-hwnd]').forEach((img) => {
                img.addEventListener('error', () => {
                    img.style.display = 'none';
                    if (img.nextElementSibling) img.nextElementSibling.style.display = 'flex';
                });
                loadWindowThumbnail(img);
            });
        }

        async function loadWindowThumbnail(img) {
            const pin = getCurrentPIN();
            try {
                const res = await fetch(`/api/windows/thumbnail?hwnd=${encodeURIComponent(img.dataset.hwnd)}`, { headers: { 'X-PIN': pin } });
                if (!res.ok) throw new Error(`HTTP ${res.status}`);
                const blob = await res.blob();
                if (img._objectUrl) URL.revokeObjectURL(img._objectUrl);
                img._objectUrl = URL.createObjectURL(blob);
                img.src = img._objectUrl;
            } catch (err) {
                img.style.display = 'none';
                if (img.nextElementSibling) img.nextElementSibling.style.display = 'flex';
            }
        }

        async function handleWindowClick(hwnd, title) {
            const pin = getCurrentPIN();
            showWindowToast(`Переключение на: ${title}`);
            closeActiveCard();

            try {
                await fetch('/api/windows/action', {
                    method: 'POST',
                    headers: {
                        'Content-Type': 'application/json',
                        'X-PIN': pin
                    },
                    body: JSON.stringify({ action: 'activate', hwnd: Number(hwnd) })
                });
            } catch (e) {
                console.error('[Windows] Ошибка активации окна:', e);
            }
        }

        async function handleWindowCloseClick(event, hwnd, title) {
            event.stopPropagation();
            const pin = getCurrentPIN();

            // Плавное удаление карточки из интерфейса
            const cardEl = document.getElementById(`win-card-${hwnd}`);
            if (cardEl) {
                cardEl.style.transition = 'all 0.2s ease';
                cardEl.style.opacity = '0';
                cardEl.style.transform = 'scale(0.9)';
                setTimeout(() => {
                    cardEl.remove();
                    const grid = document.getElementById('windowsGrid');
                    const badge = document.getElementById('windowsCountBadge');
                    if (grid && badge) {
                        const remaining = grid.querySelectorAll('.window-card').length;
                        badge.textContent = remaining;
                        if (remaining === 0) {
                            const empty = document.getElementById('windowsEmptyState');
                            if (empty) empty.style.display = 'flex';
                        }
                    }
                }, 200);
            }

            showWindowToast(`Закрыто: ${title}`);

            try {
                await fetch('/api/windows/action', {
                    method: 'POST',
                    headers: {
                        'Content-Type': 'application/json',
                        'X-PIN': pin
                    },
                    body: JSON.stringify({ action: 'close', hwnd: Number(hwnd) })
                });
            } catch (e) {
                console.error('[Windows] Ошибка закрытия окна:', e);
            }
        }

        function minimizeAllWindows() {
            triggerMacro('desktop');
            showWindowToast('Все окна свернуты (Win+D)');
            closeActiveCard();
        }

        function refreshWindowsList(btnClicked = false) {
            const btn = document.getElementById('btnRefreshWindows');
            if (btn && btnClicked) {
                btn.style.transform = 'rotate(180deg)';
                setTimeout(() => { btn.style.transform = ''; }, 300);
            }
            loadWindowsList(false);
        }

        function showWindowToast(msg) {
            showQualityToast(msg, 'info', 2200);
        }

        /* ═══════════════════════════════════════════════════════════════════
           ФАЙЛОВЫЙ ПРОВОДНИК, ЗАГРУЗКА И ДВУСТОРОННИЙ БУФЕР ОБМЕНА
           ═══════════════════════════════════════════════════════════════════ */
        let currentExplorerPath = '';
        let currentExplorerParent = '';

        function getCurrentPIN() {
            return safeStorageGet('deskremote_pin') || (document.getElementById('pinInput') ? document.getElementById('pinInput').value.trim() : '');
        }

        function getFileIcon(ext, isDir) {
            if (isDir) return '📁';
            ext = (ext || '').toLowerCase();
            if (['.png', '.jpg', '.jpeg', '.gif', '.webp', '.bmp', '.ico', '.svg'].includes(ext)) return '🖼️';
            if (['.zip', '.rar', '.7z', '.tar', '.gz', '.bz2'].includes(ext)) return '📦';
            if (['.mp4', '.mkv', '.avi', '.mov', '.webm'].includes(ext)) return '🎬';
            if (['.mp3', '.wav', '.flac', '.aac', '.ogg', '.m4a'].includes(ext)) return '🎵';
            if (['.exe', '.msi', '.bat', '.cmd', '.ps1'].includes(ext)) return '⚙️';
            if (['.txt', '.log', '.md', '.json', '.xml', '.yaml', '.yml', '.go', '.js', '.ts', '.py', '.html', '.css'].includes(ext)) return '📄';
            if (['.pdf', '.doc', '.docx', '.xls', '.xlsx', '.ppt', '.pptx'].includes(ext)) return '📑';
            return '📄';
        }

        /* ─── ПОИСК И ФИЛЬТРАЦИЯ В ПРОВОДНИКЕ ─── */
        let lastLoadedExplorerItems = [];
        let explorerSearchQuery = '';

        function handleFilesSearch(query) {
            explorerSearchQuery = (query || '').trim().toLowerCase();
            const clearBtn = document.getElementById('filesSearchClearBtn');
            if (clearBtn) clearBtn.style.display = explorerSearchQuery ? 'flex' : 'none';
            renderExplorerItems(lastLoadedExplorerItems, explorerSearchQuery);
        }

        function clearFilesSearch() {
            const input = document.getElementById('filesSearchInput');
            if (input) input.value = '';
            handleFilesSearch('');
        }

        function renderExplorerItems(items, filterQuery) {
            const listContainer = document.getElementById('filesListContainer');
            if (!listContainer) return;
            listContainer.innerHTML = '';

            if (!items || items.length === 0) {
                listContainer.innerHTML = '<div style="padding: 24px; text-align: center; color: var(--text-muted); font-size: 12px;">Папка пуста</div>';
                return;
            }

            let filtered = items;
            if (filterQuery) {
                filtered = items.filter(it => it.name.toLowerCase().includes(filterQuery));
                if (filtered.length === 0) {
                    const emptyMsg = document.createElement('div');
                    emptyMsg.style.cssText = 'padding: 24px; text-align: center; color: var(--text-muted); font-size: 12px;';
                    emptyMsg.textContent = `Ничего не найдено по запросу «${filterQuery}»`;
                    listContainer.appendChild(emptyMsg);
                    return;
                }
            }

            filtered.sort((a, b) => {
                if (a.is_dir && !b.is_dir) return -1;
                if (!a.is_dir && b.is_dir) return 1;
                return a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: 'base' });
            });

            filtered.forEach(item => {
                const row = document.createElement('div');
                row.className = 'file-row';

                const info = document.createElement('div');
                info.className = 'file-info-main';

                const icon = document.createElement('span');
                icon.className = 'file-icon';
                icon.textContent = getFileIcon(item.extension, item.is_dir);

                const name = document.createElement('span');
                name.className = 'file-name-text';
                name.textContent = item.name;
                name.title = item.name;

                info.appendChild(icon);
                info.appendChild(name);

                if (!item.is_dir) {
                    const meta = document.createElement('span');
                    meta.className = 'file-meta-text';
                    meta.textContent = formatBytes(item.size);
                    info.appendChild(meta);
                }

                row.appendChild(info);

                const actions = document.createElement('div');
                actions.className = 'file-actions';

                if (item.is_dir) {
                    row.onclick = () => loadDirectory(item.path);
                } else {
                    const btnDl = document.createElement('button');
                    btnDl.type = 'button';
                    btnDl.className = 'file-action-btn';
                    btnDl.title = 'Скачать';
                    btnDl.textContent = '⬇️';
                    btnDl.onclick = (e) => {
                        e.stopPropagation();
                        downloadFile(item.path);
                    };
                    actions.appendChild(btnDl);

                    const btnDel = document.createElement('button');
                    btnDel.type = 'button';
                    btnDel.className = 'file-action-btn btn-del';
                    btnDel.title = 'Удалить';
                    btnDel.textContent = '🗑️';
                    btnDel.onclick = (e) => {
                        e.stopPropagation();
                        deleteFile(item.path, item.name);
                    };
                    actions.appendChild(btnDel);

                    // Long-press (600ms) → drag-out context menu "Сохранить на устройство"
                    let lpTimer = null;
                    const startLongPress = (e) => {
                        lpTimer = setTimeout(() => {
                            lpTimer = null;
                            if (navigator.vibrate) navigator.vibrate(60);
                            row.style.background = 'rgba(56,189,248,0.12)';
                            showFileContextMenu(item.path, item.name, row);
                        }, 600);
                    };
                    const cancelLongPress = () => {
                        if (lpTimer) { clearTimeout(lpTimer); lpTimer = null; }
                        row.style.background = '';
                    };
                    row.addEventListener('pointerdown', startLongPress);
                    row.addEventListener('pointerup', cancelLongPress);
                    row.addEventListener('pointermove', cancelLongPress);
                    row.addEventListener('pointercancel', cancelLongPress);

                    row.onclick = () => downloadFile(item.path);
                }

                row.appendChild(actions);
                listContainer.appendChild(row);
            });
        }

        async function loadDirectory(targetPath) {
            const listContainer = document.getElementById('filesListContainer');
            const pathLabel = document.getElementById('currentDirPath');
            const btnUp = document.getElementById('btnDirUp');
            const quickNav = document.getElementById('filesQuickNav');

            if (listContainer) {
                listContainer.innerHTML = '<div style="padding: 24px; text-align: center; color: var(--text-muted); font-size: 12px;">Загрузка списка...</div>';
            }

            const pin = getCurrentPIN();
            const url = `/api/files?path=${encodeURIComponent(targetPath || '')}`;

            try {
                const res = await fetch(url, {
                    headers: { 'X-PIN': pin }
                });
                if (!res.ok) {
                    const errJson = await res.json().catch(() => ({}));
                    throw new Error(errJson.error || `HTTP ${res.status}`);
                }
                const data = await res.json();

                currentExplorerPath = data.current_path || '';
                currentExplorerParent = data.parent_path || '';

                if (pathLabel) {
                    pathLabel.textContent = currentExplorerPath;
                    pathLabel.title = currentExplorerPath;
                }
                if (btnUp) {
                    btnUp.disabled = !currentExplorerParent;
                }

                // Render Quick Nav (Drives and Bookmarks)
                if (quickNav) {
                    quickNav.innerHTML = '';
                    if (Array.isArray(data.drives)) {
                        data.drives.forEach(drive => {
                            const chip = document.createElement('button');
                            chip.type = 'button';
                            chip.className = 'quick-chip drive-chip';
                            chip.textContent = '💾 ' + drive;
                            chip.onclick = () => loadDirectory(drive);
                            quickNav.appendChild(chip);
                        });
                    }
                    if (data.quick_access) {
                        Object.entries(data.quick_access).forEach(([name, p]) => {
                            const chip = document.createElement('button');
                            chip.type = 'button';
                            chip.className = 'quick-chip';
                            chip.textContent = (name.includes('Загрузки') ? '📥 ' : name.includes('Стол') ? '🖥️ ' : '📂 ') + name;
                            chip.onclick = () => loadDirectory(p);
                            quickNav.appendChild(chip);
                        });
                    }
                }

                // Render Items
                lastLoadedExplorerItems = data.items || [];
                const searchInput = document.getElementById('filesSearchInput');
                if (searchInput && searchInput.value) {
                    searchInput.value = '';
                    const clearBtn = document.getElementById('filesSearchClearBtn');
                    if (clearBtn) clearBtn.style.display = 'none';
                    explorerSearchQuery = '';
                }
                renderExplorerItems(lastLoadedExplorerItems, explorerSearchQuery);
            } catch (err) {
                console.error('[Files] Error loading directory:', err);
                if (listContainer) {
                    listContainer.innerHTML = `<div style="padding: 24px; text-align: center; color: var(--accent-red); font-size: 12px;">Ошибка: ${err.message}</div>`;
                }
            }
        }

        function navigateDirectoryUp() {
            if (currentExplorerParent) {
                loadDirectory(currentExplorerParent);
            }
        }

        function refreshCurrentDirectory() {
            loadDirectory(currentExplorerPath);
        }

        async function downloadFile(filePath) {
            const pin = getCurrentPIN();
            try {
                const response = await fetch(`/api/download?path=${encodeURIComponent(filePath)}`, { headers: { 'X-PIN': pin } });
                if (!response.ok) throw new Error(`HTTP ${response.status}`);
                const url = URL.createObjectURL(await response.blob());
                const link = document.createElement('a');
                link.href = url;
                link.download = filePath.split(/[\\/]/).pop() || 'download';
                document.body.appendChild(link);
                link.click();
                link.remove();
                setTimeout(() => URL.revokeObjectURL(url), 30000);
                showQualityToast('Скачивание файла начато...', 'info', 2000);
            } catch (err) { showQualityToast(`Ошибка скачивания: ${err.message}`, 'warning', 3500); }
        }

        async function deleteFile(filePath, fileName) {
            if (!confirm(`Удалить файл "${fileName}" на удаленном ПК?`)) return;
            const pin = getCurrentPIN();
            try {
                const res = await fetch(`/api/delete?path=${encodeURIComponent(filePath)}`, {
                    method: 'DELETE',
                    headers: { 'X-PIN': pin }
                });
                if (!res.ok) {
                    const err = await res.json().catch(() => ({}));
                    throw new Error(err.error || `HTTP ${res.status}`);
                }
                showQualityToast(`Файл "${fileName}" удален`, 'success', 2500);
                refreshCurrentDirectory();
            } catch (err) {
                showQualityToast(`Ошибка удаления: ${err.message}`, 'warning', 3500);
            }
        }

        // ─── Drag-out: контекстное меню после долгого нажатия на файл ───
        function showFileContextMenu(filePath, fileName, anchorEl) {
            // Remove any existing context menu
            const existing = document.getElementById('fileCtxMenu');
            if (existing) existing.remove();

            const menu = document.createElement('div');
            menu.id = 'fileCtxMenu';
            menu.className = 'file-context-menu';

            const rect = anchorEl ? anchorEl.getBoundingClientRect() : { left: window.innerWidth/2 - 100, bottom: window.innerHeight/2 };
            let top = rect.bottom + 4;
            let left = rect.left;
            if (top + 120 > window.innerHeight) top = rect.top - 120;
            if (left + 210 > window.innerWidth) left = window.innerWidth - 215;
            menu.style.top = top + 'px';
            menu.style.left = Math.max(4, left) + 'px';

            const btnSave = document.createElement('button');
            btnSave.type = 'button';
            btnSave.className = 'file-context-menu-btn';
            btnSave.innerHTML = '<span style="font-size:16px;">💾</span><span>Сохранить на устройство</span>';
            btnSave.onclick = () => { menu.remove(); downloadFile(filePath); };

            const btnCancel = document.createElement('button');
            btnCancel.type = 'button';
            btnCancel.className = 'file-context-menu-btn cancel';
            btnCancel.innerHTML = '<span style="font-size:16px;">✕</span><span>Отмена</span>';
            btnCancel.onclick = () => { if (anchorEl) anchorEl.style.background = ''; menu.remove(); };

            menu.appendChild(btnSave);
            menu.appendChild(btnCancel);
            document.body.appendChild(menu);

            // Auto-dismiss on outside click
            const dismiss = (e) => {
                if (!menu.contains(e.target)) {
                    menu.remove();
                    if (anchorEl) anchorEl.style.background = '';
                    document.removeEventListener('pointerdown', dismiss, true);
                }
            };
            setTimeout(() => document.addEventListener('pointerdown', dismiss, true), 50);
        }

        // ─── Tunnel/TURN & IPv6 Settings ───
        async function loadTunnelSettings() {
            const pin = getCurrentPIN();
            const statusEl = document.getElementById('cfTunnelStatus');
            const tunnelValEl = document.getElementById('settingsTunnelVal');
            try {
                const res = await fetch('/api/config', { headers: { 'X-PIN': pin } });
                if (!res.ok) throw new Error(`HTTP ${res.status}`);
                const data = await res.json();

                const tokenInput = document.getElementById('cfTunnelTokenInput');
                const turnServerInput = document.getElementById('turnServerInput');
                const turnTLSServerInput = document.getElementById('turnTLSServerInput');
                const turnUsernameInput = document.getElementById('turnUsernameInput');
                const turnPasswordInput = document.getElementById('turnPasswordInput');
                const enableIPv6Checkbox = document.getElementById('enableIPv6Checkbox');

                if (tokenInput) tokenInput.value = data.tunnel_token_set ? '••••••••' : '';
                if (turnServerInput) {
                    turnServerInput.value = data.turn_server || '';
                    turnServerInput.removeAttribute('aria-invalid');
                    turnServerInput.style.borderColor = 'rgba(255,255,255,0.12)';
                }
                if (turnTLSServerInput) {
                    turnTLSServerInput.value = data.turn_tls_server || '';
                    turnTLSServerInput.removeAttribute('aria-invalid');
                    turnTLSServerInput.style.borderColor = 'rgba(255,255,255,0.12)';
                }
                if (turnUsernameInput) turnUsernameInput.value = data.turn_username || '';
                if (turnPasswordInput) turnPasswordInput.value = data.turn_password || '';
                if (enableIPv6Checkbox) enableIPv6Checkbox.checked = data.enable_ipv6 !== false;
                const staticVfrCb = document.getElementById('staticVfrCheckbox');
                if (staticVfrCb) staticVfrCb.checked = data.static_vfr !== false;

                if (statusEl) {
                    statusEl.style.color = data.tunnel_token_set ? '#34d399' : 'var(--text-muted)';
                    statusEl.textContent = data.tunnel_token_set ? '✓ Именованный токен установлен' : 'Используется Quick Tunnel (trycloudflare.com)';
                }
                if (tunnelValEl) {
                    tunnelValEl.textContent = data.tunnel_token_set ? 'Именованный' : 'Quick Tunnel';
                    tunnelValEl.style.color = data.tunnel_token_set ? '#34d399' : 'var(--text-muted)';
                }
                if ((data.turn_server || data.turn_tls_server) && tunnelValEl) {
                    tunnelValEl.textContent += ' + TURN';
                }
            } catch (err) {
                if (statusEl) { statusEl.textContent = 'Ошибка загрузки настроек'; statusEl.style.color = 'var(--accent-red)'; }
            }
        }

        async function saveTunnelSettings() {
            const pin = getCurrentPIN();
            const tokenInput = document.getElementById('cfTunnelTokenInput');
            const turnServerInput = document.getElementById('turnServerInput');
            const turnTLSServerInput = document.getElementById('turnTLSServerInput');
            const turnUsernameInput = document.getElementById('turnUsernameInput');
            const turnPasswordInput = document.getElementById('turnPasswordInput');
            const enableIPv6Checkbox = document.getElementById('enableIPv6Checkbox');
            const statusEl = document.getElementById('cfTunnelStatus');
            const turnStatusEl = document.getElementById('turnTestStatus');

            if (!validateTurnInputField(turnServerInput, turnStatusEl)) {
                turnServerInput.focus();
                return;
            }
            if (!validateTurnInputField(turnTLSServerInput, turnStatusEl)) {
                turnTLSServerInput.focus();
                return;
            }

            const payload = {};
            if (tokenInput) payload.tunnel_token = tokenInput.value.trim();
            if (turnServerInput) payload.turn_server = turnServerInput.value.trim();
            if (turnTLSServerInput) payload.turn_tls_server = turnTLSServerInput.value.trim();
            if (turnUsernameInput) payload.turn_username = turnUsernameInput.value.trim();
            if (turnPasswordInput) payload.turn_password = turnPasswordInput.value;
            if (enableIPv6Checkbox) payload.enable_ipv6 = enableIPv6Checkbox.checked;

            showQualityToast('Сохранение настроек...', 'loading', 0);
            try {
                const res = await fetch('/api/config', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json', 'X-PIN': pin },
                    body: JSON.stringify(payload)
                });
                if (!res.ok) throw new Error(`HTTP ${res.status}`);
                const data = await res.json();

                if (data.tunnel_changed) {
                    showQualityToast('✓ Сохранено. Туннель перезапускается...', 'success', 4000);
                    if (statusEl) { statusEl.textContent = '⟳ Туннель перезапускается...'; statusEl.style.color = '#fbbf24'; }
                    // Reload tunnel status after 5s
                    setTimeout(() => loadTunnelSettings(), 5000);
                } else {
                    showQualityToast('✓ Настройки сохранены (TURN/IPv6 применятся при следующем подключении)', 'success', 3000);
                    await loadTunnelSettings();
                }
            } catch (err) {
                showQualityToast('Ошибка сохранения: ' + err.message, 'warning', 4000);
            }
        }

        async function runTurnRelayTest() {
            const btn = document.getElementById('btnTestTurn');
            const statusEl = document.getElementById('turnTestStatus');
            const turnServerInput = document.getElementById('turnServerInput');
            const turnTLSServerInput = document.getElementById('turnTLSServerInput');
            const turnUsernameInput = document.getElementById('turnUsernameInput');
            const turnPasswordInput = document.getElementById('turnPasswordInput');
            if (!statusEl) return;

            if (!validateTurnInputField(turnServerInput, statusEl)) {
                turnServerInput.focus();
                return;
            }
            if (!validateTurnInputField(turnTLSServerInput, statusEl)) {
                turnTLSServerInput.focus();
                return;
            }

            const p1 = normalizeTurnUrlsForClient(turnServerInput ? turnServerInput.value : '');
            const p2 = normalizeTurnUrlsForClient(turnTLSServerInput ? turnTLSServerInput.value : '');
            const urls = [...new Set([...p1.urls, ...p2.urls])];
            if (urls.length === 0) {
                statusEl.style.color = '#fcd34d';
                statusEl.textContent = '⚠️ Укажите хотя бы один адрес TURN или TURN over TLS.';
                if (turnTLSServerInput) turnTLSServerInput.focus();
                return;
            }

            let username = turnUsernameInput ? turnUsernameInput.value.trim() : '';
            let credential = turnPasswordInput ? turnPasswordInput.value : '';
            if (credential === '••••••••' && typeof iceConfig !== 'undefined' && Array.isArray(iceConfig.iceServers)) {
                const activeTurn = iceConfig.iceServers.find(s => Array.isArray(s.urls) && s.urls.some(u => /^turns?:/i.test(u)));
                if (activeTurn && activeTurn.credential) {
                    credential = activeTurn.credential;
                    if (!username && activeTurn.username) username = activeTurn.username;
                }
            }

            if (btn) {
                btn.disabled = true;
                btn.textContent = '⏳ Проверка TURN (до 5 с)...';
            }
            statusEl.style.color = 'var(--text-muted)';
            statusEl.textContent = `⏳ Выделение relay-кандидата (${urls.length})...`;

            const serverEntry = { urls };
            if (username) serverEntry.username = username;
            if (credential && credential !== '••••••••') serverEntry.credential = credential;

            let testPc = null;
            let timerId = null;
            let finished = false;
            const startedAt = performance.now();

            const finish = (ok, text, color) => {
                if (finished) return;
                finished = true;
                if (timerId) { clearTimeout(timerId); timerId = null; }
                if (testPc) {
                    testPc.onicecandidate = null;
                    testPc.onicecandidateerror = null;
                    testPc.onicegatheringstatechange = null;
                    try { testPc.close(); } catch (e) {}
                    testPc = null;
                }
                statusEl.style.color = color;
                statusEl.textContent = text;
                if (btn) {
                    btn.disabled = false;
                    btn.textContent = '🧪 Проверить TURN';
                }
            };

            let lastErrorDetail = '';
            try {
                testPc = new RTCPeerConnection({ iceServers: [serverEntry], iceTransportPolicy: 'relay' });
                testPc.createDataChannel('turn-probe');
                testPc.onicecandidateerror = (ev) => {
                    if (ev && (ev.errorCode || ev.errorText)) {
                        lastErrorDetail = `${ev.errorCode || ''} ${ev.errorText || ''}`.trim();
                    }
                };
                testPc.onicecandidate = (ev) => {
                    if (!ev.candidate) {
                        if (!finished) {
                            const hint = lastErrorDetail ? ` (${lastErrorDetail})` : '';
                            finish(false, `❌ Relay-кандидат не получен${hint}. Проверьте логин, пароль, порт и TLS-сертификат.`, '#fca5a5');
                        }
                        return;
                    }
                    const cand = ev.candidate;
                    const sdp = cand.candidate || '';
                    if (cand.type === 'relay' || /\btyp relay\b/i.test(sdp)) {
                        const rttMs = Math.max(1, Math.round(performance.now() - startedAt));
                        const proto = (cand.relayProtocol || cand.protocol || (urls.some(u => /^turns:/i.test(u)) ? 'tls' : 'udp')).toUpperCase();
                        finish(true, `✅ TURN Relay доступен (${proto}, ~${rttMs} мс)`, '#34d399');
                    }
                };
                timerId = setTimeout(() => {
                    const hint = lastErrorDetail ? ` (${lastErrorDetail})` : '';
                    finish(false, `❌ Таймаут 5 с: relay-кандидат не получен${hint}.`, '#fca5a5');
                }, 5000);
                const offer = await testPc.createOffer();
                await testPc.setLocalDescription(offer);
            } catch (err) {
                finish(false, `❌ Ошибка проверки TURN: ${err.message || err}`, '#fca5a5');
            }
        }

        (function wireTurnSettingsControls() {
            const btn = document.getElementById('btnTestTurn');
            const statusEl = document.getElementById('turnTestStatus');
            const turnInput = document.getElementById('turnServerInput');
            const turnTLSInput = document.getElementById('turnTLSServerInput');
            if (btn) btn.addEventListener('click', runTurnRelayTest);
            for (const inp of [turnInput, turnTLSInput]) {
                if (!inp) continue;
                inp.addEventListener('blur', () => validateTurnInputField(inp, statusEl));
                inp.addEventListener('input', () => {
                    if (inp.getAttribute('aria-invalid') === 'true') {
                        inp.removeAttribute('aria-invalid');
                        inp.style.borderColor = 'rgba(255,255,255,0.12)';
                        if (statusEl && statusEl.textContent.startsWith('⚠️')) statusEl.textContent = '';
                    }
                });
            }
            const vfrCheckbox = document.getElementById('staticVfrCheckbox');
            if (vfrCheckbox) {
                vfrCheckbox.addEventListener('change', async () => {
                    const enabled = vfrCheckbox.checked;
                    if (controlChannel && controlChannel.readyState === 'open') {
                        try {
                            controlChannel.send(JSON.stringify({ t: 'static_vfr', static_vfr: enabled }));
                        } catch (e) {}
                    } else {
                        try {
                            await fetch('/api/config', {
                                method: 'POST',
                                headers: { 'Content-Type': 'application/json', 'X-PIN': getCurrentPIN() },
                                body: JSON.stringify({ static_vfr: enabled })
                            });
                        } catch (e) {}
                    }
                    showQualityToast(
                        enabled ? '✓ Static VFR включён (экономия трафика на статике)' : 'Static VFR выключен (постоянный CFR)',
                        'success',
                        2500
                    );
                });
            }
        })();

        function toggleCfTokenVisibility() {
            const inp = document.getElementById('cfTunnelTokenInput');
            if (!inp) return;
            inp.type = inp.type === 'password' ? 'text' : 'password';
        }

        async function uploadFiles(fileList, targetPath) {
            if (!fileList || fileList.length === 0) return;
            const pin = getCurrentPIN();

            const progressWrap = document.getElementById('uploadProgressWrap');
            const progressBar = document.getElementById('uploadProgressBar');
            const progressPct = document.getElementById('uploadProgressPct');
            const progressLabel = document.getElementById('uploadProgressLabel');

            const showProgress = (pct, label) => {
                if (progressWrap) progressWrap.style.display = 'block';
                if (progressBar) progressBar.style.width = pct + '%';
                if (progressPct) progressPct.textContent = Math.round(pct) + '%';
                if (progressLabel) progressLabel.textContent = label || '';
            };
            const hideProgress = () => {
                setTimeout(() => {
                    if (progressWrap) progressWrap.style.display = 'none';
                    if (progressBar) progressBar.style.width = '0%';
                    if (progressPct) progressPct.textContent = '0%';
                }, 1500);
            };

            const formData = new FormData();
            formData.append('target_path', targetPath || currentExplorerPath || '');
            const names = [];
            for (let i = 0; i < fileList.length; i++) {
                formData.append('files', fileList[i]);
                names.push(fileList[i].name);
            }

            const label = names.length === 1 ? names[0] : `${names.length} файл(ов)`;
            showProgress(0, label);

            return new Promise((resolve) => {
                const xhr = new XMLHttpRequest();
                xhr.open('POST', '/api/upload');
                xhr.setRequestHeader('X-PIN', pin);

                xhr.upload.onprogress = (e) => {
                    if (e.lengthComputable) {
                        showProgress((e.loaded / e.total) * 100, label);
                    }
                };

                xhr.onload = () => {
                    hideProgress();
                    if (xhr.status >= 200 && xhr.status < 300) {
                        showQualityToast(`✓ Загружено: ${label}`, 'success', 3000);
                        refreshCurrentDirectory();
                    } else {
                        let errMsg = `HTTP ${xhr.status}`;
                        try { errMsg = JSON.parse(xhr.responseText).error || errMsg; } catch (_) {}
                        showQualityToast(`Ошибка загрузки: ${errMsg}`, 'warning', 4000);
                    }
                    resolve();
                };

                xhr.onerror = () => {
                    hideProgress();
                    showQualityToast('Ошибка сети при загрузке', 'warning', 4000);
                    resolve();
                };

                xhr.send(formData);
            });
        }

        function handleFileInputChange(e) {
            if (e.target.files && e.target.files.length > 0) {
                uploadFiles(e.target.files, currentExplorerPath);
            }
            e.target.value = '';
        }

        /* ─── Буфер обмена: изображения и скриншоты ─── */
        async function downloadClipboardScreenshot() {
            const pin = getCurrentPIN();
            showQualityToast('Запрос изображения из буфера Windows...', 'loading', 0);
            try {
                const res = await fetch('/api/clipboard/image', {
                    headers: { 'X-PIN': pin }
                });
                if (res.status === 404) {
                    showQualityToast('В буфере обмена Windows нет изображения', 'warning', 3000);
                    return;
                }
                if (!res.ok) {
                    throw new Error(`HTTP ${res.status}`);
                }
                const blob = await res.blob();
                const url = URL.createObjectURL(blob);
                const a = document.createElement('a');
                a.href = url;
                a.download = `screenshot_${Date.now()}.png`;
                document.body.appendChild(a);
                a.click();
                document.body.removeChild(a);
                setTimeout(() => URL.revokeObjectURL(url), 1000);
                showQualityToast('✓ Скриншот успешно скачан из буфера ПК', 'success', 2500);
            } catch (err) {
                console.error('[Clipboard] Download error:', err);
                showQualityToast('Ошибка получения скриншота: ' + err.message, 'warning', 3500);
            }
        }

        function triggerUploadClipboardImage() {
            const input = document.getElementById('clipboardImageInput');
            if (input) input.click();
        }

        async function handleClipboardImageFileSelect(e) {
            if (e.target.files && e.target.files.length > 0) {
                const file = e.target.files[0];
                await sendImageToClipboard(file);
            }
            e.target.value = '';
        }

        async function sendImageToClipboard(blobOrFile) {
            if (!blobOrFile) return;
            const pin = getCurrentPIN();
            showQualityToast('Копирование в буфер обмена Windows...', 'loading', 0);
            try {
                const res = await fetch('/api/clipboard/image', {
                    method: 'POST',
                    headers: {
                        'X-PIN': pin,
                        'Content-Type': blobOrFile.type || 'image/png'
                    },
                    body: blobOrFile
                });
                if (!res.ok) {
                    const err = await res.json().catch(() => ({}));
                    throw new Error(err.error || `HTTP ${res.status}`);
                }
                showQualityToast('✓ Изображение в буфере Windows (Ctrl+V)', 'success', 3000);
                setStatus('Буфер обмена: фото скопировано', 'connected');
                setTimeout(() => setStatus('В сети', 'connected'), 2000);
            } catch (err) {
                console.error('[Clipboard] Send image error:', err);
                showQualityToast('Ошибка буфера обмена: ' + err.message, 'warning', 3500);
            }
        }

        /* ─── Drag-and-Drop обработчики для всего окна ─── */
        let dragCounter = 0;
        const dropOverlay = document.getElementById('dropOverlay');

        window.addEventListener('dragenter', (e) => {
            e.preventDefault();
            dragCounter++;
            if (dropOverlay && e.dataTransfer && e.dataTransfer.types && e.dataTransfer.types.includes('Files')) {
                dropOverlay.classList.add('active');
            }
        });

        window.addEventListener('dragover', (e) => {
            e.preventDefault();
            if (e.dataTransfer) {
                e.dataTransfer.dropEffect = 'copy';
            }
        });

        window.addEventListener('dragleave', (e) => {
            e.preventDefault();
            dragCounter--;
            if (dragCounter <= 0) {
                dragCounter = 0;
                if (dropOverlay) dropOverlay.classList.remove('active');
            }
        });

        window.addEventListener('drop', (e) => {
            e.preventDefault();
            dragCounter = 0;
            if (dropOverlay) dropOverlay.classList.remove('active');
            if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files.length > 0) {
                uploadFiles(e.dataTransfer.files, currentExplorerPath);
            }
        });

        /* ─── Global Paste Event: перехват изображений (Ctrl+V) ─── */
        window.addEventListener('paste', (e) => {
            const activeElem = document.activeElement;
            const isTextControl = activeElem && (activeElem.tagName === 'INPUT' || activeElem.tagName === 'TEXTAREA');

            if (e.clipboardData && e.clipboardData.items) {
                for (let i = 0; i < e.clipboardData.items.length; i++) {
                    const item = e.clipboardData.items[i];
                    if (item.type && item.type.startsWith('image/')) {
                        const blob = item.getAsFile();
                        if (blob) {
                            e.preventDefault();
                            sendImageToClipboard(blob);
                            return;
                        }
                    }
                }
            }

            if (!isTextControl && e.clipboardData) {
                const text = e.clipboardData.getData('text');
                if (text && typeof sendInput === 'function') {
                    sendInput({ t: "paste", text: text });
                }
            }
        });

        /* ─── АВТОЗАТУХАНИЕ (Auto-Dimming) ─── */
        function resetIdleTimer() {
            bottomDock.classList.remove('hud-dimmed');
            topTelemetry.classList.remove('hud-dimmed');
            clearTimeout(idleTimer);
            idleTimer = setTimeout(() => {
                if (!activeCardId) {
                    bottomDock.classList.add('hud-dimmed');
                    topTelemetry.classList.add('hud-dimmed');
                }
            }, 3500);
        }

        ['mousemove', 'touchstart', 'click'].forEach(evt => {
            window.addEventListener(evt, resetIdleTimer, { passive: true });
        });

        /* ─── ТАЙМЕР СЕССИИ ─── */
        function startSessionTimer() {
            sessionStartTime = Date.now();
            clearInterval(timerInterval);
            timerInterval = setInterval(() => {
                const elapsed = Math.floor((Date.now() - sessionStartTime) / 1000);
                const hrs = String(Math.floor(elapsed / 3600)).padStart(2, '0');
                const mins = String(Math.floor((elapsed % 3600) / 60)).padStart(2, '0');
                const secs = String(elapsed % 60).padStart(2, '0');
                sessionTimer.textContent = `${hrs}:${mins}:${secs}`;
            }, 1000);
        }

        /* ─── МАКРОСЫ И ШОРТКАТЫ ─── */
        function triggerMacro(action) {
            switch (action) {
                case 'desktop': sendCombo(["MetaLeft", "KeyD"]); break;
                case 'alttab': sendCombo(["AltLeft", "Tab"]); break;
                case 'taskmgr': sendCombo(["ControlLeft", "ShiftLeft", "Escape"]); break;
                case 'explorer': sendCombo(["MetaLeft", "KeyE"]); break;
                case 'copy': sendCombo(["ControlLeft", "KeyC"]); break;
                case 'paste': sendCombo(["ControlLeft", "KeyV"]); break;
                case 'layout': toggleLanguage(); break;
                case 'lock': sendInput({ t: "lock" }); break;
                case 'esc': sendCombo(["Escape"]); break;
            }
            closeActiveCard();
        }

        function sendCombo(codes) {
            codes.forEach(c => sendInput({ t: "kd", code: c }));
            setTimeout(() => {
                codes.slice().reverse().forEach(c => sendInput({ t: "ku", code: c }));
            }, 40);
        }

        /* ─── ПОЛЬЗОВАТЕЛЬСКИЕ МАКРОСЫ (LOCALSTORAGE) ─── */
        const MACRO_PRESET_MAP = {
            'Ctrl+S': { name: 'Сохранить', combo: ['ControlLeft', 'KeyS'], shortcut: 'Ctrl + S' },
            'Ctrl+Z': { name: 'Отменить', combo: ['ControlLeft', 'KeyZ'], shortcut: 'Ctrl + Z' },
            'Ctrl+Y': { name: 'Повторить', combo: ['ControlLeft', 'KeyY'], shortcut: 'Ctrl + Y' },
            'Ctrl+A': { name: 'Выделить всё', combo: ['ControlLeft', 'KeyA'], shortcut: 'Ctrl + A' },
            'Ctrl+W': { name: 'Закрыть вкладку', combo: ['ControlLeft', 'KeyW'], shortcut: 'Ctrl + W' },
            'Ctrl+Shift+T': { name: 'Восстановить', combo: ['ControlLeft', 'ShiftLeft', 'KeyT'], shortcut: 'Ctrl+Shift+T' },
            'Alt+F4': { name: 'Закрыть окно', combo: ['AltLeft', 'F4'], shortcut: 'Alt + F4' },
            'Win+R': { name: 'Выполнить', combo: ['MetaLeft', 'KeyR'], shortcut: 'Win + R' },
            'Win+Tab': { name: 'Задачи', combo: ['MetaLeft', 'Tab'], shortcut: 'Win + Tab' },
            'Win+Shift+S': { name: 'Ножницы', combo: ['MetaLeft', 'ShiftLeft', 'KeyS'], shortcut: 'Win+Shift+S' },
            'Ctrl+F': { name: 'Поиск', combo: ['ControlLeft', 'KeyF'], shortcut: 'Ctrl + F' },
            'F5': { name: 'Обновить', combo: ['F5'], shortcut: 'F5' },
            'F11': { name: 'Полный экран', combo: ['F11'], shortcut: 'F11' }
        };

        let userCustomMacros = [];

        function loadCustomMacros() {
            try {
                const raw = localStorage.getItem('deskremote_custom_macros');
                if (raw) {
                    userCustomMacros = JSON.parse(raw);
                } else {
                    userCustomMacros = [
                        { id: 'm_1', name: 'Сохранить', combo: ['ControlLeft', 'KeyS'], shortcut: 'Ctrl + S' },
                        { id: 'm_2', name: 'Отменить', combo: ['ControlLeft', 'KeyZ'], shortcut: 'Ctrl + Z' }
                    ];
                    localStorage.setItem('deskremote_custom_macros', JSON.stringify(userCustomMacros));
                }
            } catch (e) {
                userCustomMacros = [];
            }
            renderCustomMacros();
        }

        function renderCustomMacros() {
            const grid = document.getElementById('customMacrosGrid');
            if (!grid) return;
            grid.innerHTML = '';

            if (userCustomMacros.length === 0) {
                grid.innerHTML = '<div style="grid-column: 1 / -1; text-align: center; color: var(--text-muted); font-size: 11px; padding: 12px 0;">Нет пользовательских макросов. Нажмите «+ Добавить».</div>';
                return;
            }

            userCustomMacros.forEach(m => {
                const btn = document.createElement('div');
                btn.className = 'macro-btn custom-macro-card';
                btn.onclick = () => triggerCustomMacro(m.id);

                const label = document.createElement('div');
                label.className = 'macro-label';
                label.textContent = m.name;

                const key = document.createElement('div');
                key.className = 'macro-key';
                key.textContent = m.shortcut || m.name;

                const delBtn = document.createElement('button');
                delBtn.type = 'button';
                delBtn.className = 'macro-delete-btn';
                delBtn.title = 'Удалить макрос';
                delBtn.textContent = '✕';
                delBtn.onclick = (e) => {
                    e.stopPropagation();
                    deleteCustomMacro(m.id);
                };

                btn.appendChild(label);
                btn.appendChild(key);
                btn.appendChild(delBtn);
                grid.appendChild(btn);
            });
        }

        function toggleAddMacroForm(show) {
            const form = document.getElementById('addMacroForm');
            if (form) form.style.display = show ? 'flex' : 'none';
            if (show) {
                const nameInput = document.getElementById('newMacroName');
                if (nameInput) {
                    nameInput.value = '';
                    nameInput.focus();
                }
                const presetSelect = document.getElementById('newMacroPreset');
                if (presetSelect) presetSelect.value = '';
                const customRow = document.getElementById('customCodesRow');
                if (customRow) customRow.style.display = 'none';
            }
        }

        function handleMacroPresetChange(val) {
            const customRow = document.getElementById('customCodesRow');
            const nameInput = document.getElementById('newMacroName');
            if (val === 'custom') {
                if (customRow) customRow.style.display = 'block';
            } else {
                if (customRow) customRow.style.display = 'none';
                if (val && MACRO_PRESET_MAP[val] && nameInput && !nameInput.value) {
                    nameInput.value = MACRO_PRESET_MAP[val].name;
                }
            }
        }

        function saveCustomMacro() {
            const nameInput = document.getElementById('newMacroName');
            const presetSelect = document.getElementById('newMacroPreset');
            const customCodesInput = document.getElementById('newMacroCustomCodes');

            const name = (nameInput && nameInput.value.trim()) || 'Макрос';
            const preset = presetSelect ? presetSelect.value : '';

            let combo = [];
            let shortcut = '';

            if (preset && preset !== 'custom' && MACRO_PRESET_MAP[preset]) {
                combo = MACRO_PRESET_MAP[preset].combo;
                shortcut = MACRO_PRESET_MAP[preset].shortcut;
            } else if (preset === 'custom' && customCodesInput) {
                const rawCodes = customCodesInput.value.trim();
                if (!rawCodes) {
                    showQualityToast('Введите коды клавиш через запятую, например: ControlLeft,KeyS', 'warning', 3000);
                    return;
                }
                combo = rawCodes.split(',').map(s => s.trim()).filter(Boolean);
                shortcut = combo.join(' + ');
            } else {
                showQualityToast('Пожалуйста, выберите комбинацию клавиш', 'warning', 3000);
                return;
            }

            const newId = 'macro_' + Date.now();
            userCustomMacros.push({ id: newId, name, combo, shortcut });
            try {
                localStorage.setItem('deskremote_custom_macros', JSON.stringify(userCustomMacros));
            } catch (e) {}

            renderCustomMacros();
            toggleAddMacroForm(false);
        }

        function deleteCustomMacro(id) {
            userCustomMacros = userCustomMacros.filter(m => m.id !== id);
            try {
                localStorage.setItem('deskremote_custom_macros', JSON.stringify(userCustomMacros));
            } catch (e) {}
            renderCustomMacros();
        }

        function triggerCustomMacro(id) {
            const m = userCustomMacros.find(item => item.id === id);
            if (m && Array.isArray(m.combo)) {
                sendCombo(m.combo);
            }
            closeActiveCard();
        }

        /* ─── НАСТРОЙКИ (YOUTUBE STYLE MENU & SUBPAGES) ─── */
        let currentSettingRes = '1920×1080';
        let currentSettingFps = 60;
        let isAwaitingNewQualityFrame = false;
        let qualityToastTimer = null;

        function showQualityToast(text, type = 'info', duration = 0) {
            const toast = document.getElementById('qualityToast');
            const toastText = document.getElementById('qualityToastText');
            const toastIcon = toast ? toast.querySelector('.quality-toast-icon') : null;
            if (!toast || !toastText) return;

            if (qualityToastTimer) {
                clearTimeout(qualityToastTimer);
                qualityToastTimer = null;
            }

            toastText.textContent = text;
            toast.className = 'quality-toast toast-' + type;

            if (toastIcon) {
                if (type === 'loading') {
                    toastIcon.innerHTML = '<span class="toast-spinner"></span>';
                } else if (type === 'success') {
                    toastIcon.textContent = '✓';
                } else if (type === 'warning') {
                    toastIcon.textContent = '⚠';
                } else {
                    toastIcon.textContent = '⚡';
                }
            }

            toast.style.display = 'flex';
            toast.style.opacity = '1';

            if (duration > 0) {
                qualityToastTimer = setTimeout(() => {
                    hideQualityToast();
                }, duration);
            }
        }

        function hideQualityToast() {
            const toast = document.getElementById('qualityToast');
            if (!toast) return;
            toast.style.opacity = '0';
            setTimeout(() => {
                if (toast.style.opacity === '0') {
                    toast.style.display = 'none';
                }
            }, 250);
        }

        function parseResolutionString(str) {
            if (!str || typeof str !== 'string') return null;
            const parts = str.split(/[×xX?]/);
            if (parts.length === 2) {
                const w = parseInt(parts[0], 10);
                const h = parseInt(parts[1], 10);
                if (!isNaN(w) && !isNaN(h) && w > 0 && h > 0) {
                    return { width: w, height: h };
                }
            }
            return null;
        }

        function updateResolutionBadge(resStr) {
            const badge = document.getElementById('resBadge') || document.querySelector('.hd-tag');
            if (!badge) return;
            let actualW = (remoteCanvasWidth > 0) ? remoteCanvasWidth : (remoteVideo && remoteVideo.videoWidth > 0 ? remoteVideo.videoWidth : 0);
            let actualH = (remoteCanvasHeight > 0) ? remoteCanvasHeight : (remoteVideo && remoteVideo.videoHeight > 0 ? remoteVideo.videoHeight : 0);

            if ((actualW === 0 || actualH === 0) && resStr) {
                const parsed = parseResolutionString(resStr);
                if (parsed) {
                    actualW = parsed.width;
                    actualH = parsed.height;
                }
            }

            if (actualW > 0 && actualH > 0 && pc && pc.connectionState === 'connected') {
                const label = getResolutionLabel(actualW, actualH);
                badge.textContent = label;
                badge.title = `Фактическое разрешение потока: ${actualW}×${actualH} (${label})`;
                badge.style.display = 'inline-block';
            } else if (remoteCanvasWidth > 0) {
                const label = getResolutionLabel(remoteCanvasWidth, remoteCanvasHeight);
                badge.textContent = label;
                badge.title = `Фактическое разрешение потока: ${remoteCanvasWidth}×${remoteCanvasHeight} (${label})`;
                badge.style.display = 'inline-block';
            } else if (actualW > 0 && actualH > 0) {
                const label = getResolutionLabel(actualW, actualH);
                badge.textContent = label;
                badge.title = `Фактическое разрешение потока: ${actualW}×${actualH} (${label})`;
                badge.style.display = 'inline-block';
            } else {
                badge.textContent = '--';
                badge.style.display = 'none';
            }
        }

        function syncQualityButtons(res, fps) {
            const normRes = (res || '').replace('x', '×');
            const resGrid = document.querySelector('.settings-grid-res');
            if (resGrid) {
                resGrid.querySelectorAll('.settings-opt-btn').forEach(btn => {
                    const btnNorm = btn.textContent.trim().replace('x', '×');
                    if (btnNorm === normRes) {
                        btn.classList.add('active');
                    } else {
                        btn.classList.remove('active');
                    }
                });
            }
            const fpsGrid = document.querySelector('.settings-grid-fps');
            if (fpsGrid) {
                let matched = false;
                fpsGrid.querySelectorAll('.settings-opt-btn').forEach(btn => {
                    const btnFps = parseInt(btn.textContent.trim(), 10);
                    if (btnFps === fps) {
                        btn.classList.add('active');
                        matched = true;
                    } else {
                        btn.classList.remove('active');
                    }
                });
                const customInput = document.getElementById('customFpsInput');
                if (customInput) {
                    if (!matched) {
                        customInput.value = fps;
                        customInput.style.borderColor = 'var(--primary-glow)';
                        customInput.style.background = 'rgba(2, 132, 199, 0.25)';
                    } else {
                        customInput.value = '';
                        customInput.style.borderColor = 'rgba(255, 255, 255, 0.1)';
                        customInput.style.background = 'rgba(30, 41, 59, 0.7)';
                    }
                }
            }
            updateSettingsQualityLabel();
        }

        let isServerCursor = false;

        function setCursorMode(serverCursor, sendToServer = true) {
            isServerCursor = !!serverCursor;
            try {
                localStorage.setItem('deskremote_cursor_mode', isServerCursor ? 'server' : 'local');
            } catch (e) {}

            const btnLocal = document.getElementById('btnCursorLocal');
            const btnServer = document.getElementById('btnCursorServer');
            const checkLocal = document.getElementById('checkCursorLocal');
            const checkServer = document.getElementById('checkCursorServer');
            const labelVal = document.getElementById('settingsCursorVal');

            if (isServerCursor) {
                document.body.classList.add('cursor-server');
                if (btnLocal) btnLocal.classList.remove('active');
                if (btnServer) btnServer.classList.add('active');
                if (checkLocal) checkLocal.style.display = 'none';
                if (checkServer) checkServer.style.display = 'inline';
                if (labelVal) labelVal.textContent = 'Серверный (DXGI)';
            } else {
                document.body.classList.remove('cursor-server');
                if (btnLocal) btnLocal.classList.add('active');
                if (btnServer) btnServer.classList.remove('active');
                if (checkLocal) checkLocal.style.display = 'inline';
                if (checkServer) checkServer.style.display = 'none';
                if (labelVal) labelVal.textContent = 'Локальный (0 ms)';
            }

            if (sendToServer) {
                sendInput({ t: "cursor", draw_mouse: isServerCursor });
                if (ws && ws.readyState === WebSocket.OPEN) {
                    ws.send(JSON.stringify({ type: "cursor", draw_mouse: isServerCursor }));
                }
                setStatus(isServerCursor ? 'Курсор: Серверный (DXGI)' : 'Курсор: Локальный (0 ms)');
            }
        }

        function selectCursorMode(serverCursor) {
            setCursorMode(serverCursor, true);
        }

        try {
            const savedCursorMode = localStorage.getItem('deskremote_cursor_mode');
            if (savedCursorMode === 'server') {
                setCursorMode(true, false);
            }
        } catch (e) {}

        function openSettingsSubpage(page) {
            const main = document.getElementById('settingsMainView');
            const quality = document.getElementById('settingsQualityView');
            const monitor = document.getElementById('settingsMonitorView');
            const cursor = document.getElementById('settingsCursorView');
            const decoder = document.getElementById('settingsDecoderView');
            const curtain = document.getElementById('settingsCurtainView');
            const codec = document.getElementById('settingsCodecView');
            const tunnel = document.getElementById('settingsTunnelView');
            const security = document.getElementById('settingsSecurityView');
            const theme = document.getElementById('settingsThemeView');
            if (main) main.style.display = 'none';
            if (quality) quality.style.display = page === 'quality' ? 'block' : 'none';
            if (monitor) monitor.style.display = page === 'monitor' ? 'block' : 'none';
            if (cursor) cursor.style.display = page === 'cursor' ? 'block' : 'none';
            if (decoder) decoder.style.display = page === 'decoder' ? 'block' : 'none';
            if (curtain) curtain.style.display = page === 'curtain' ? 'block' : 'none';
            if (codec) codec.style.display = page === 'codec' ? 'block' : 'none';
            if (tunnel) tunnel.style.display = page === 'tunnel' ? 'block' : 'none';
            if (security) security.style.display = page === 'security' ? 'block' : 'none';
            if (theme) theme.style.display = page === 'theme' ? 'block' : 'none';
            if (page === 'tunnel') loadTunnelSettings();
            if (page === 'monitor') renderMonitorsList();
            if (page === 'security') loadSecuritySettings();
        }

        function showSettingsMainMenu() {
            const main = document.getElementById('settingsMainView');
            const quality = document.getElementById('settingsQualityView');
            const monitor = document.getElementById('settingsMonitorView');
            const cursor = document.getElementById('settingsCursorView');
            const decoder = document.getElementById('settingsDecoderView');
            const curtain = document.getElementById('settingsCurtainView');
            const codec = document.getElementById('settingsCodecView');
            const tunnel = document.getElementById('settingsTunnelView');
            const security = document.getElementById('settingsSecurityView');
            const theme = document.getElementById('settingsThemeView');
            if (quality) quality.style.display = 'none';
            if (monitor) monitor.style.display = 'none';
            if (cursor) cursor.style.display = 'none';
            if (decoder) decoder.style.display = 'none';
            if (curtain) curtain.style.display = 'none';
            if (codec) codec.style.display = 'none';
            if (tunnel) tunnel.style.display = 'none';
            if (security) security.style.display = 'none';
            if (theme) theme.style.display = 'none';
            if (main) main.style.display = 'block';
        }

        /* ─── ВЫБОР МОНИТОРА (TASK-130) ─── */
        let availableMonitors = [];
        let activeMonitorIndex = 0;

        function updateMonitorsState(monitors, activeIdx) {
            if (Array.isArray(monitors)) {
                availableMonitors = monitors;
            }
            if (typeof activeIdx === 'number' && Number.isInteger(activeIdx) && activeIdx >= 0) {
                activeMonitorIndex = activeIdx;
            }
            const summaryEl = document.getElementById('settingsMonitorVal');
            const activeMon = availableMonitors.find((m) => m.index === activeMonitorIndex) || availableMonitors[0];
            if (summaryEl) {
                summaryEl.textContent = activeMon
                    ? `Монитор ${activeMon.index + 1} · ${activeMon.width}×${activeMon.height}`
                    : `Монитор ${activeMonitorIndex + 1}`;
            }
            const pill = document.getElementById('pillMonitor');
            if (pill) {
                if (availableMonitors.length > 1) {
                    pill.style.display = '';
                    pill.title = activeMon ? `Монитор: ${activeMon.label}` : 'Выбрать монитор';
                } else {
                    pill.style.display = 'none';
                }
            }
            renderMonitorsList();
        }

        function renderMonitorsList() {
            const listEl = document.getElementById('monitorListContainer');
            if (!listEl) return;
            listEl.replaceChildren();
            if (!availableMonitors.length) {
                const empty = document.createElement('div');
                empty.className = 'monitor-empty-hint';
                empty.textContent = 'Список мониторов появится после подключения.';
                listEl.appendChild(empty);
                return;
            }
            for (const mon of availableMonitors) {
                const isSelected = mon.index === activeMonitorIndex;
                const btn = document.createElement('button');
                btn.type = 'button';
                btn.className = isSelected ? 'monitor-option-btn active' : 'monitor-option-btn';
                btn.setAttribute('role', 'radio');
                btn.setAttribute('aria-checked', isSelected ? 'true' : 'false');
                btn.dataset.action = 'selectMonitor';
                btn.dataset.arg = String(mon.index);

                const info = document.createElement('div');
                info.className = 'monitor-option-info';

                const titleRow = document.createElement('div');
                titleRow.className = 'monitor-option-title';
                const titleSpan = document.createElement('span');
                titleSpan.textContent = `Монитор ${mon.index + 1}`;
                titleRow.appendChild(titleSpan);

                if (mon.primary) {
                    const badge = document.createElement('span');
                    badge.className = 'monitor-badge primary';
                    badge.textContent = 'Основной';
                    titleRow.appendChild(badge);
                }
                if (mon.capture_backend === 'gdi') {
                    const gdiBadge = document.createElement('span');
                    gdiBadge.className = 'monitor-badge fallback';
                    gdiBadge.textContent = 'GDI';
                    titleRow.appendChild(gdiBadge);
                }

                const meta = document.createElement('div');
                meta.className = 'monitor-option-meta';
                const coords = `${mon.width}×${mon.height} · (${mon.left}, ${mon.top})`;
                meta.textContent = mon.device_name ? `${coords} · ${mon.device_name}` : coords;

                info.appendChild(titleRow);
                info.appendChild(meta);
                btn.appendChild(info);

                const check = document.createElement('span');
                check.className = 'monitor-option-check';
                check.setAttribute('aria-hidden', 'true');
                check.textContent = isSelected ? '✓' : '';
                btn.appendChild(check);

                listEl.appendChild(btn);
            }
        }

        function refreshMonitorsList() {
            const statusEl = document.getElementById('monitorStatusHint');
            if (statusEl) statusEl.textContent = 'Обновление списка дисплеев...';
            const ctrl = getControlSendChannel();
            if (ctrl) {
                sendInput({ t: 'get_monitors' });
            } else if (ws && ws.readyState === WebSocket.OPEN) {
                ws.send(JSON.stringify({ type: 'get_monitors' }));
            }
            setTimeout(() => {
                if (statusEl && statusEl.textContent === 'Обновление списка дисплеев...') {
                    statusEl.textContent = '';
                }
            }, 2500);
        }

        function selectMonitor(index) {
            const idx = Number(index);
            if (!Number.isInteger(idx) || idx < 0) return;
            if (idx === activeMonitorIndex) return;
            const targetMon = availableMonitors.find((m) => m.index === idx);
            if (typeof resetWorkerDecoder === 'function') {
                try { resetWorkerDecoder(); } catch (e) {}
            }
            const ctrl = getControlSendChannel();
            if (ctrl) {
                sendInput({ t: 'select_monitor', monitor: idx });
            } else if (ws && ws.readyState === WebSocket.OPEN) {
                ws.send(JSON.stringify({ type: 'select_monitor', monitor: idx }));
            }
            if (typeof showQualityToast === 'function') {
                showQualityToast(`Переключение: ${targetMon ? targetMon.label : 'Монитор ' + (idx + 1)}`, 'info', 2600);
            }
        }

        function openMonitorPicker(triggerEl) {
            const card = document.getElementById('settingsCard');
            const isAlreadyOpen = card && card.classList.contains('open');
            const monView = document.getElementById('settingsMonitorView');
            if (isAlreadyOpen && monView && monView.style.display === 'block') {
                closeActiveCard();
                return;
            }
            if (!isAlreadyOpen) {
                toggleGenieCard('settingsCard', triggerEl);
            }
            openSettingsSubpage('monitor');
            refreshMonitorsList();
        }

        /* ─── БЕЗОПАСНОСТЬ: 2FA (TOTP) И ДОВЕРЕННЫЕ УСТРОЙСТВА ─── */
        let pendingTotpSetupId = null;
        let isSecurityLocalOrigin = false;

        function setSecurityStatusMsg(text, kind = '') {
            const el = document.getElementById('securityStatusMsg');
            if (!el) return;
            el.textContent = text || '';
            el.className = kind ? `security-status-msg ${kind}` : 'security-status-msg';
        }

        function resetTotpChallengeUI() {
            const group = document.getElementById('totpFieldGroup');
            const input = document.getElementById('totpInput');
            const trustCb = document.getElementById('trustDeviceCheckbox');
            if (group) group.hidden = true;
            if (input) {
                input.required = false;
                input.value = '';
            }
            if (trustCb) trustCb.checked = false;
        }

        function showTotpChallengeUI(message, isError = false) {
            const group = document.getElementById('totpFieldGroup');
            const input = document.getElementById('totpInput');
            hideConnectingOverlay();
            document.documentElement.classList.remove('stream-active');
            authModal.style.display = 'flex';
            if (group) group.hidden = false;
            if (input) {
                input.required = true;
                input.value = '';
                requestAnimationFrame(() => input.focus());
            }
            loginBtn.textContent = 'Подтвердить вход';
            loginBtn.disabled = false;
            authError.textContent = message || 'Введите 6-значный код из приложения-аутентификатора';
            if (isError) {
                authForm.classList.add('shake');
                setTimeout(() => authForm.classList.remove('shake'), 500);
                setStatus('Ошибка 2FA', 'error');
            } else {
                setStatus('Ожидание кода 2FA...', 'normal');
            }
        }

        async function claimTrustedDevice(claim, sessionTok) {
            if (!claim || !sessionTok) return;
            try {
                await fetch('/api/auth/trusted-device/claim', {
                    method: 'POST',
                    credentials: 'same-origin',
                    headers: { 'Content-Type': 'application/json', 'X-PIN': sessionTok },
                    body: JSON.stringify({ claim }),
                });
            } catch (e) {
                console.warn('[Security] Failed to register trusted device:', e);
            }
        }

        function formatShortDate(iso) {
            if (!iso) return '—';
            const d = new Date(iso);
            if (Number.isNaN(d.getTime())) return '—';
            return d.toLocaleDateString('ru-RU', { day: '2-digit', month: '2-digit', year: 'numeric' });
        }

        function renderTrustedDevices(devices) {
            const listEl = document.getElementById('trustedDevicesList');
            const revokeAllBtn = document.getElementById('btnRevokeAllDevices');
            if (!listEl) return;
            listEl.replaceChildren();
            const items = Array.isArray(devices) ? devices : [];
            if (revokeAllBtn) {
                revokeAllBtn.style.display = items.length > 0 ? '' : 'none';
            }
            if (items.length === 0) {
                const empty = document.createElement('div');
                empty.className = 'monitor-empty-hint';
                empty.style.marginTop = '0';
                empty.textContent = 'Нет доверенных устройств.';
                listEl.appendChild(empty);
                return;
            }
            for (const dev of items) {
                const row = document.createElement('div');
                row.className = 'trusted-device-item';

                const info = document.createElement('div');
                info.className = 'trusted-device-info';

                const title = document.createElement('div');
                title.className = 'trusted-device-title';
                const nameSpan = document.createElement('span');
                nameSpan.textContent = dev.label || 'Браузер';
                title.appendChild(nameSpan);
                if (dev.current) {
                    const badge = document.createElement('span');
                    badge.className = 'monitor-badge primary';
                    badge.textContent = 'Это устройство';
                    title.appendChild(badge);
                }

                const meta = document.createElement('div');
                meta.className = 'trusted-device-meta';
                meta.textContent = `Вход: ${formatShortDate(dev.last_used_at)} · до ${formatShortDate(dev.expires_at)}`;

                info.appendChild(title);
                info.appendChild(meta);
                row.appendChild(info);

                const btn = document.createElement('button');
                btn.type = 'button';
                btn.className = 'trusted-revoke-btn';
                btn.dataset.action = 'revokeTrustedDevice';
                btn.dataset.arg = dev.id;
                btn.textContent = 'Отозвать';
                row.appendChild(btn);

                listEl.appendChild(row);
            }
        }

        function updateSecuritySummaryUI(data) {
            const enabled = Boolean(data && data.totp_enabled);
            isSecurityLocalOrigin = Boolean(data && data.is_local);
            const menuVal = document.getElementById('settingsSecurityVal');
            if (menuVal) {
                menuVal.textContent = enabled ? '2FA вкл.' : '2FA выкл.';
                menuVal.style.color = enabled ? 'var(--accent-green, #34d399)' : 'var(--text-muted)';
            }
            const badge = document.getElementById('totpStatusBadge');
            if (badge) {
                badge.textContent = enabled ? 'Включена' : 'Выкл.';
                badge.className = enabled ? 'security-badge on' : 'security-badge off';
            }
            const startBtn = document.getElementById('btnStartTotpSetup');
            const openDisableBtn = document.getElementById('btnOpenTotpDisable');
            if (startBtn) startBtn.style.display = enabled ? 'none' : '';
            if (openDisableBtn) openDisableBtn.style.display = enabled ? '' : 'none';
            if (enabled) cancelTotpSetup(false);
            else toggleTotpDisablePanel(false);
            const localPinWrap = document.getElementById('totpDisableLocalPinWrap');
            if (localPinWrap) localPinWrap.hidden = !isSecurityLocalOrigin;
            renderTrustedDevices(data && data.trusted_devices);
        }

        async function loadSecuritySettings(silent = false) {
            const tok = getCurrentPIN();
            if (!tok) return;
            if (!silent) setSecurityStatusMsg('');
            try {
                const resp = await fetch('/api/auth/security', {
                    method: 'GET',
                    credentials: 'same-origin',
                    headers: { 'X-PIN': tok },
                });
                if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
                const data = await resp.json();
                updateSecuritySummaryUI(data);
            } catch (err) {
                if (!silent) setSecurityStatusMsg(`Не удалось загрузить статус безопасности: ${err.message}`, 'error');
            }
        }

        async function startTotpSetup() {
            const tok = getCurrentPIN();
            if (!tok) return;
            setSecurityStatusMsg('Генерация секретного ключа...');
            try {
                const resp = await fetch('/api/auth/totp/setup', {
                    method: 'POST',
                    credentials: 'same-origin',
                    headers: { 'X-PIN': tok },
                });
                const data = await resp.json().catch(() => ({}));
                if (!resp.ok) throw new Error(data.error || `HTTP ${resp.status}`);
                pendingTotpSetupId = data.setup_id;
                const secretEl = document.getElementById('totpSecretCode');
                if (secretEl) {
                    secretEl.textContent = data.secret_formatted || data.secret || '';
                    secretEl.dataset.copyValue = data.secret || '';
                }
                const qrWrap = document.getElementById('totpQrWrap');
                const qrImg = document.getElementById('totpQrImg');
                if (qrWrap && qrImg && data.qr_data_uri) {
                    qrImg.src = data.qr_data_uri;
                    qrWrap.hidden = false;
                } else if (qrWrap) {
                    qrWrap.hidden = true;
                }
                const panel = document.getElementById('totpSetupPanel');
                const codeInput = document.getElementById('totpSetupCodeInput');
                if (panel) panel.hidden = false;
                if (codeInput) {
                    codeInput.value = '';
                    requestAnimationFrame(() => codeInput.focus());
                }
                setSecurityStatusMsg('');
            } catch (err) {
                setSecurityStatusMsg(`Ошибка генерации 2FA: ${err.message}`, 'error');
            }
        }

        function cancelTotpSetup(clearStatus = true) {
            pendingTotpSetupId = null;
            const panel = document.getElementById('totpSetupPanel');
            const secretEl = document.getElementById('totpSecretCode');
            const qrImg = document.getElementById('totpQrImg');
            const codeInput = document.getElementById('totpSetupCodeInput');
            if (panel) panel.hidden = true;
            if (secretEl) {
                secretEl.textContent = '';
                delete secretEl.dataset.copyValue;
            }
            if (qrImg) qrImg.removeAttribute('src');
            if (codeInput) codeInput.value = '';
            if (clearStatus) setSecurityStatusMsg('');
        }

        async function submitTotpEnable() {
            const tok = getCurrentPIN();
            const codeInput = document.getElementById('totpSetupCodeInput');
            const code = codeInput ? codeInput.value.replace(/\D/g, '') : '';
            if (!tok || !pendingTotpSetupId) return;
            if (!/^\d{6}$/.test(code)) {
                setSecurityStatusMsg('Введите ровно 6 цифр из приложения-аутентификатора.', 'error');
                if (codeInput) codeInput.focus();
                return;
            }
            setSecurityStatusMsg('Проверка кода...');
            try {
                const resp = await fetch('/api/auth/totp/enable', {
                    method: 'POST',
                    credentials: 'same-origin',
                    headers: { 'Content-Type': 'application/json', 'X-PIN': tok },
                    body: JSON.stringify({ setup_id: pendingTotpSetupId, code }),
                });
                const data = await resp.json().catch(() => ({}));
                if (!resp.ok) throw new Error(data.error || `HTTP ${resp.status}`);
                cancelTotpSetup(false);
                await loadSecuritySettings(true);
                setSecurityStatusMsg('Двухфакторная аутентификация (2FA) включена.', 'ok');
            } catch (err) {
                setSecurityStatusMsg(err.message || 'Неверный код 2FA.', 'error');
            }
        }

        function toggleTotpDisablePanel(show) {
            const panel = document.getElementById('totpDisablePanel');
            const codeInput = document.getElementById('totpDisableCodeInput');
            const pinEl = document.getElementById('totpDisablePinInput');
            if (panel) panel.hidden = !show;
            if (codeInput) codeInput.value = '';
            if (pinEl) pinEl.value = '';
            if (show) {
                setSecurityStatusMsg('');
                if (codeInput) requestAnimationFrame(() => codeInput.focus());
            }
        }

        async function submitTotpDisable() {
            const tok = getCurrentPIN();
            if (!tok) return;
            const codeEl = document.getElementById('totpDisableCodeInput');
            const pinEl = document.getElementById('totpDisablePinInput');
            const code = codeEl ? codeEl.value.replace(/\D/g, '') : '';
            const pin = pinEl ? pinEl.value.trim() : '';
            if (!code && !(isSecurityLocalOrigin && pin)) {
                setSecurityStatusMsg(isSecurityLocalOrigin ? 'Укажите 6-значный код 2FA или текущий PIN.' : 'Введите текущий 6-значный код 2FA.', 'error');
                return;
            }
            setSecurityStatusMsg('Отключение 2FA...');
            try {
                const resp = await fetch('/api/auth/totp/disable', {
                    method: 'POST',
                    credentials: 'same-origin',
                    headers: { 'Content-Type': 'application/json', 'X-PIN': tok },
                    body: JSON.stringify({ code, pin }),
                });
                const data = await resp.json().catch(() => ({}));
                if (!resp.ok) throw new Error(data.error || `HTTP ${resp.status}`);
                toggleTotpDisablePanel(false);
                await loadSecuritySettings(true);
                setSecurityStatusMsg('Двухфакторная аутентификация отключена.', 'ok');
            } catch (err) {
                setSecurityStatusMsg(err.message || 'Не удалось отключить 2FA.', 'error');
            }
        }

        async function revokeTrustedDevice(id, all = false) {
            const tok = getCurrentPIN();
            if (!tok) return;
            try {
                const resp = await fetch('/api/auth/trusted-devices/revoke', {
                    method: 'POST',
                    credentials: 'same-origin',
                    headers: { 'Content-Type': 'application/json', 'X-PIN': tok },
                    body: JSON.stringify(all ? { all: true } : { id }),
                });
                if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
                await loadSecuritySettings(true);
                setSecurityStatusMsg(all ? 'Все доверенные устройства отозваны.' : 'Устройство отозвано.', 'ok');
            } catch (err) {
                setSecurityStatusMsg(`Не удалось отозвать устройство: ${err.message}`, 'error');
            }
        }

        /* ─── УПРАВЛЕНИЕ ДИЗАЙН-ТЕМАТИКОЙ ─── */
        const THEME_NAMES = {
            'classic': 'Классический',
            'liquid-glass': 'Liquid Glass 2.0',
            'glass-surface': 'GlassSurface (Vue Bits)',
            'amoled': 'AMOLED Pure Black'
        };

        function applyTheme(themeKey) {
            if (themeKey === 'apple-glass' || themeKey === 'fluent-mica') themeKey = 'classic';
            if (!THEME_NAMES[themeKey]) themeKey = 'classic';
            document.documentElement.setAttribute('data-theme', themeKey);
            try {
                localStorage.setItem('deskremote_theme', themeKey);
            } catch (e) {}

            const labelEl = document.getElementById('settingsThemeVal');
            if (labelEl) labelEl.textContent = THEME_NAMES[themeKey];

            const themeMeta = document.querySelector('meta[name="theme-color"]');
            if (themeMeta) {
                if (themeKey === 'amoled') themeMeta.setAttribute('content', '#000000');
                else if (themeKey === 'liquid-glass') themeMeta.setAttribute('content', '#06080d');
                else if (themeKey === 'glass-surface') themeMeta.setAttribute('content', '#05070c');
                else themeMeta.setAttribute('content', '#070b14');
            }

            const checks = {
                'classic': document.getElementById('checkThemeClassic'),
                'liquid-glass': document.getElementById('checkThemeLiquid'),
                'glass-surface': document.getElementById('checkThemeGlassSurface'),
                'amoled': document.getElementById('checkThemeAmoled')
            };
            const btns = {
                'classic': document.getElementById('btnThemeClassic'),
                'liquid-glass': document.getElementById('btnThemeLiquid'),
                'glass-surface': document.getElementById('btnThemeGlassSurface'),
                'amoled': document.getElementById('btnThemeAmoled')
            };

            for (const [key, checkEl] of Object.entries(checks)) {
                if (checkEl) checkEl.style.display = (key === themeKey) ? 'inline-flex' : 'none';
            }
            for (const [key, btnEl] of Object.entries(btns)) {
                if (btnEl) {
                    if (key === themeKey) {
                        btnEl.classList.add('active');
                    } else {
                        btnEl.classList.remove('active');
                    }
                }
            }

            if (themeKey === 'glass-surface') {
                updateVueBitsDisplacementMap();
            }
        }

        function initTheme() {
            let savedTheme = 'classic';
            try {
                savedTheme = localStorage.getItem('deskremote_theme') || 'classic';
                if (savedTheme === 'apple-glass' || savedTheme === 'fluent-mica') savedTheme = 'classic';
            } catch (e) {}
            applyTheme(savedTheme);
        }

        // Генерация и обновление карты смещения GlassSurface (Vue Bits)
        function generateVueBitsDisplacementMap(width, height) {
            const actualWidth = Math.round(width || 400);
            const actualHeight = Math.round(height || 200);
            const borderRadius = 20;
            const borderWidth = 0.07;
            const brightness = 70;
            const opacity = 0.93;
            const blur = 11;
            const mixBlendMode = 'difference';
            const edgeSize = Math.min(actualWidth, actualHeight) * (borderWidth * 0.5);

            const svgContent = `
                <svg viewBox="0 0 ${actualWidth} ${actualHeight}" xmlns="http://www.w3.org/2000/svg">
                    <defs>
                        <linearGradient id="redGradVueBits" x1="100%" y1="0%" x2="0%" y2="0%">
                            <stop offset="0%" stop-color="#0000"/>
                            <stop offset="100%" stop-color="red"/>
                        </linearGradient>
                        <linearGradient id="blueGradVueBits" x1="0%" y1="0%" x2="0%" y2="100%">
                            <stop offset="0%" stop-color="#0000"/>
                            <stop offset="100%" stop-color="blue"/>
                        </linearGradient>
                    </defs>
                    <rect x="0" y="0" width="${actualWidth}" height="${actualHeight}" fill="black"></rect>
                    <rect x="0" y="0" width="${actualWidth}" height="${actualHeight}" rx="${borderRadius}" fill="url(#redGradVueBits)" />
                    <rect x="0" y="0" width="${actualWidth}" height="${actualHeight}" rx="${borderRadius}" fill="url(#blueGradVueBits)" style="mix-blend-mode: ${mixBlendMode}" />
                    <rect x="${edgeSize}" y="${edgeSize}" width="${Math.max(0, actualWidth - edgeSize * 2)}" height="${Math.max(0, actualHeight - edgeSize * 2)}" rx="${borderRadius}" fill="hsl(0 0% ${brightness}% / ${opacity})" style="filter:blur(${blur}px)" />
                </svg>
            `;
            return `data:image/svg+xml,${encodeURIComponent(svgContent)}`;
        }

        function updateVueBitsFilterElements() {
            const redChannel = document.getElementById('glassRedChannel');
            const greenChannel = document.getElementById('glassGreenChannel');
            const blueChannel = document.getElementById('glassBlueChannel');
            const gaussianBlur = document.getElementById('glassGaussianBlur');

            const distortionScale = -90;
            const redOffset = 0;
            const greenOffset = 10;
            const blueOffset = 20;

            if (redChannel) {
                redChannel.setAttribute('scale', (distortionScale + redOffset).toString());
                redChannel.setAttribute('xChannelSelector', 'R');
                redChannel.setAttribute('yChannelSelector', 'G');
            }
            if (greenChannel) {
                greenChannel.setAttribute('scale', (distortionScale + greenOffset).toString());
                greenChannel.setAttribute('xChannelSelector', 'R');
                greenChannel.setAttribute('yChannelSelector', 'G');
            }
            if (blueChannel) {
                blueChannel.setAttribute('scale', (distortionScale + blueOffset).toString());
                blueChannel.setAttribute('xChannelSelector', 'R');
                blueChannel.setAttribute('yChannelSelector', 'G');
            }
            if (gaussianBlur) {
                gaussianBlur.setAttribute('stdDeviation', '0.4');
            }
        }

        function updateVueBitsDisplacementMap() {
            const feImage = document.getElementById('glassFeImage');
            if (!feImage) return;

            const activeCard = document.querySelector('.flyout-card:not([style*="display: none"]), .auth-card, #bottomDock');
            const rect = activeCard ? activeCard.getBoundingClientRect() : null;
            const w = (rect && rect.width > 50) ? rect.width : (window.innerWidth || 400);
            const h = (rect && rect.height > 50) ? rect.height : (window.innerHeight || 200);

            feImage.setAttribute('href', generateVueBitsDisplacementMap(w, h));
            updateVueBitsFilterElements();
        }

        let vueBitsResizeTimer = null;
        window.addEventListener('resize', () => {
            const theme = document.documentElement.getAttribute('data-theme');
            if (theme === 'glass-surface') {
                clearTimeout(vueBitsResizeTimer);
                vueBitsResizeTimer = setTimeout(updateVueBitsDisplacementMap, 150);
            }
        }, { passive: true });

        initTheme();

        // Динамический спекулярный блик Liquid Glass 2.0 & GlassSurface (батчинг через rAF без layout thrashing)
        let pendingGlareX = 0, pendingGlareY = 0, glareRafPending = false;
        let cachedGlareTargets = null;
        function flushLightSpecular() {
            glareRafPending = false;
            const theme = document.documentElement.getAttribute('data-theme');
            if (theme !== 'liquid-glass' && theme !== 'glass-surface') {
                return;
            }
            if (!cachedGlareTargets) {
                cachedGlareTargets = Array.from(document.querySelectorAll('.auth-card, .flyout-card, #bottomDock, #topTelemetry'));
            }
            // Read all rects before writing styles to avoid layout thrashing
            const coords = [];
            for (let i = 0; i < cachedGlareTargets.length; i++) {
                const el = cachedGlareTargets[i];
                const rect = el.getBoundingClientRect();
                if (rect.width > 0 && rect.height > 0) {
                    coords.push([el, pendingGlareX - rect.left, pendingGlareY - rect.top]);
                }
            }
            for (let i = 0; i < coords.length; i++) {
                const [el, x, y] = coords[i];
                el.style.setProperty('--mouse-x', `${x}px`);
                el.style.setProperty('--mouse-y', `${y}px`);
            }
        }
        function updateLightSpecular(clientX, clientY) {
            const theme = document.documentElement.getAttribute('data-theme');
            if (theme !== 'liquid-glass' && theme !== 'glass-surface') return;
            pendingGlareX = clientX;
            pendingGlareY = clientY;
            if (!glareRafPending) {
                glareRafPending = true;
                requestAnimationFrame(flushLightSpecular);
            }
        }
        window.addEventListener('mousemove', (e) => {
            updateLightSpecular(e.clientX, e.clientY);
        }, { passive: true });
        window.addEventListener('touchmove', (e) => {
            if (e.touches && e.touches[0]) {
                updateLightSpecular(e.touches[0].clientX, e.touches[0].clientY);
            }
        }, { passive: true });

        let currentQualityPreset = 'auto';
        try {
            localStorage.setItem('deskremote_quality_preset', 'auto');
        } catch (e) {}

        function getPresetDisplayName(preset) {
            switch (preset) {
                case 'auto': return '🤖 Авто';
                case 'quality': return '💎 Макс. качество';
                case 'high': return '🎬 Высокое';
                case 'balanced': return '⚖️ Баланс';
                case 'fast': return '⚡ Быстрый';
                case 'eco': return '🌱 Эко';
                default: return '🤖 Авто';
            }
        }

        function updatePresetUI() {
            const autoCard = document.getElementById('autoAdaptDiagCard');
            if (autoCard) {
                autoCard.style.display = 'block';
            }
        }

        function selectQualityPreset(preset) {
            currentQualityPreset = 'auto';
            updatePresetUI();
        }

        function selectCodecPreference(pref) {
            currentCodecPreference = pref;
            try {
                localStorage.setItem('deskremote_codec_preference', pref);
            } catch(e) {}
            updateCodecBadge();
            const names = {
                'auto': 'Автоматически (H.265 при поддержке)',
                'hevc': 'H.265 / HEVC (-40% трафика)',
                'h264': 'H.264 / AVC (Совместимость)'
            };
            showQualityToast(`Кодек: ${names[pref] || pref}`, 'success', 2500);
        }

        function selectSettingResolution(res, btn) {
            if (!btn || currentSettingRes === res) return;
            btn.parentElement.querySelectorAll('.settings-opt-btn').forEach(b => b.classList.remove('active'));
            btn.classList.add('active');
            currentSettingRes = res;
            updateSettingsQualityLabel();
            updateResolutionBadge(res);
            setStatus('Разрешение: ' + res);
            sendQualityChange();
        }

        function selectSettingFPS(fps, btn) {
            if (!btn || currentSettingFps === fps) return;
            btn.parentElement.querySelectorAll('.settings-opt-btn').forEach(b => b.classList.remove('active'));
            btn.classList.add('active');
            const customInput = document.getElementById('customFpsInput');
            if (customInput) {
                customInput.value = '';
                customInput.style.borderColor = 'rgba(255, 255, 255, 0.1)';
                customInput.style.background = 'rgba(30, 41, 59, 0.7)';
            }
            currentSettingFps = fps;
            updateSettingsQualityLabel();
            setStatus('Макс. FPS: ' + fps);
            sendQualityChange();
        }

        function applyCustomFPS(inputEl) {
            if (!inputEl) return;
            let val = parseInt(inputEl.value, 10);
            if (isNaN(val) || val < 15) val = 15;
            if (val > 240) val = 240;
            inputEl.value = val;
            const fpsGrid = document.querySelector('.settings-grid-fps');
            if (fpsGrid) {
                fpsGrid.querySelectorAll('.settings-opt-btn').forEach(b => b.classList.remove('active'));
            }
            inputEl.style.borderColor = 'var(--primary-glow)';
            inputEl.style.background = 'rgba(2, 132, 199, 0.25)';
            currentSettingFps = val;
            updateSettingsQualityLabel();
            setStatus('Макс. FPS: ' + val);
            sendQualityChange();
        }

        function applyEcoPreset(btn) {
            const resButtons = document.querySelectorAll('.settings-grid-res .settings-opt-btn');
            resButtons.forEach(b => {
                const text = b.textContent.trim();
                if (text.includes('1280×720') || text.includes('1280x720')) {
                    b.classList.add('active');
                } else {
                    b.classList.remove('active');
                }
            });

            const fpsButtons = document.querySelectorAll('.settings-grid-fps .settings-opt-btn');
            fpsButtons.forEach(b => {
                if (b.textContent.trim() === '30') {
                    b.classList.add('active');
                } else {
                    b.classList.remove('active');
                }
            });

            const customInput = document.getElementById('customFpsInput');
            if (customInput) {
                customInput.value = '';
                customInput.style.borderColor = 'rgba(255, 255, 255, 0.1)';
                customInput.style.background = 'rgba(30, 41, 59, 0.7)';
            }

            currentSettingRes = '1280×720';
            currentSettingFps = 30;
            updateSettingsQualityLabel();
            updateResolutionBadge('1280×720');
            setStatus('⚡ Эко-режим: 1280×720 @ 30 FPS');
            sendQualityChange();

            const badge = document.getElementById('ecoPresetBadge');
            if (badge) {
                const orig = badge.textContent;
                badge.textContent = '✓ Активен';
                badge.style.color = '#fff';
                badge.style.background = '#10b981';
                setTimeout(() => {
                    if (badge) {
                        badge.textContent = orig;
                        badge.style.color = '#34d399';
                        badge.style.background = 'rgba(16, 185, 129, 0.2)';
                    }
                }, 2500);
            }
        }

        let lastSentQualityPayload = null;
        let qualityChangeRequestTime = 0;

        // Auto-adaptation state & ladder
        const autoAdaptState = {
            activeTier: 'balanced', // 'quality' | 'high' | 'balanced' | 'fast' | 'eco'
            activeFps: 60,
            goodIntervals: 0,
            badIntervals: 0,
            smoothedRtt: null,
            smoothedLossPct: null,
            lastTransitionAt: 0,
            stabilityScore: 100
        };

        const AUTO_LADDER = [
            { tier: 'quality', fps: 60, maxRtt: 35, maxLossPct: 0.4, maxJitter: 10 },
            { tier: 'high', fps: 60, maxRtt: 60, maxLossPct: 0.9, maxJitter: 18 },
            { tier: 'balanced', fps: 60, maxRtt: 95, maxLossPct: 1.8, maxJitter: 28 },
            { tier: 'fast', fps: 60, maxRtt: 140, maxLossPct: 3.5, maxJitter: 45 },
            { tier: 'fast', fps: 50, maxRtt: 180, maxLossPct: 5.5, maxJitter: 65 },
            { tier: 'fast', fps: 40, maxRtt: 220, maxLossPct: 8.0, maxJitter: 85 },
            { tier: 'eco', fps: 30, maxRtt: 9999, maxLossPct: 100, maxJitter: 999 }
        ];

        function evaluateAutoAdaptation(rtt, jitter, packetLossPct, isLan) {
            const autoCard = document.getElementById('autoAdaptDiagCard');
            if (currentQualityPreset !== 'auto') {
                if (autoCard) autoCard.style.display = 'none';
                return;
            }
            if (autoCard) autoCard.style.display = 'block';

            const hasRealRtt = (rtt !== null && rtt !== undefined && rtt > 0);
            if (hasRealRtt) {
                if (autoAdaptState.smoothedRtt === null) {
                    autoAdaptState.smoothedRtt = rtt;
                } else {
                    autoAdaptState.smoothedRtt = autoAdaptState.smoothedRtt * 0.7 + rtt * 0.3;
                }
            }
            const sRtt = autoAdaptState.smoothedRtt !== null ? autoAdaptState.smoothedRtt : (isLan ? 2.0 : 35.0);

            const lossSample = Number.isFinite(packetLossPct) ? Math.max(0, packetLossPct) : 0;
            if (autoAdaptState.smoothedLossPct === null) {
                autoAdaptState.smoothedLossPct = lossSample;
            } else {
                autoAdaptState.smoothedLossPct = autoAdaptState.smoothedLossPct * 0.65 + lossSample * 0.35;
            }
            const sLoss = autoAdaptState.smoothedLossPct;

            let stability = 100;
            if (sRtt > 40) stability -= Math.min(40, (sRtt - 40) * 0.4);
            if (jitter > 10) stability -= Math.min(25, (jitter - 10) * 1.0);
            if (sLoss > 0) stability -= Math.min(35, sLoss * 8);
            autoAdaptState.stabilityScore = Math.max(10, Math.min(100, stability));

            const maxFps = currentSettingFps || 60;
            let stageChanged = false;
            if (autoAdaptState.activeFps > maxFps) {
                autoAdaptState.activeFps = maxFps;
                stageChanged = true;
            }

            let curIdx = AUTO_LADDER.findIndex(step => step.tier === autoAdaptState.activeTier && step.fps === autoAdaptState.activeFps);
            if (curIdx === -1) {
                curIdx = AUTO_LADDER.findIndex(step => step.fps <= maxFps);
                if (curIdx === -1) curIdx = AUTO_LADDER.length - 1;
            }

            const curStep = AUTO_LADDER[curIdx];
            const isDegraded = (sRtt > curStep.maxRtt) || (sLoss > curStep.maxLossPct) || (jitter > curStep.maxJitter);

            let canUpgrade = false;
            if (curIdx > 0) {
                const higherStep = AUTO_LADDER[curIdx - 1];
                if (higherStep.fps <= maxFps && sRtt <= higherStep.maxRtt && sLoss <= higherStep.maxLossPct && jitter <= higherStep.maxJitter) {
                    canUpgrade = true;
                }
            }

            if (isDegraded) {
                autoAdaptState.badIntervals++;
                autoAdaptState.goodIntervals = 0;
                const severe = (sRtt > curStep.maxRtt * 1.5) || (sLoss >= Math.max(5, curStep.maxLossPct * 2));
                const canStepDown = severe || Date.now() - autoAdaptState.lastTransitionAt >= 10_000;
                if ((autoAdaptState.badIntervals >= 3 || severe) && canStepDown && curIdx < AUTO_LADDER.length - 1) {
                    curIdx++;
                    autoAdaptState.activeTier = AUTO_LADDER[curIdx].tier;
                    autoAdaptState.activeFps = Math.min(maxFps, AUTO_LADDER[curIdx].fps);
                    autoAdaptState.badIntervals = 0;
                    autoAdaptState.lastTransitionAt = Date.now();
                    stageChanged = true;
                }
            } else if (canUpgrade) {
                autoAdaptState.goodIntervals++;
                autoAdaptState.badIntervals = 0;
                if (autoAdaptState.goodIntervals >= 15 && Date.now() - autoAdaptState.lastTransitionAt >= 20_000 && curIdx > 0) {
                    curIdx--;
                    autoAdaptState.activeTier = AUTO_LADDER[curIdx].tier;
                    autoAdaptState.activeFps = Math.min(maxFps, AUTO_LADDER[curIdx].fps);
                    autoAdaptState.goodIntervals = 0;
                    autoAdaptState.lastTransitionAt = Date.now();
                    stageChanged = true;
                }
            } else {
                autoAdaptState.badIntervals = 0;
                if (autoAdaptState.goodIntervals > 0) autoAdaptState.goodIntervals--;
            }

            if (stageChanged) {
                sendQualityChange(autoAdaptState.activeTier, autoAdaptState.activeFps, true);
            }

            const rttEl = document.getElementById('autoAdaptRtt');
            if (rttEl) rttEl.textContent = (autoAdaptState.smoothedRtt !== null) ? `${autoAdaptState.smoothedRtt.toFixed(0)} ms` : '-- ms';
            const lossEl = document.getElementById('autoAdaptLoss');
            if (lossEl) lossEl.textContent = `${sLoss.toFixed(2)}%`;
            const stabEl = document.getElementById('autoAdaptStability');
            if (stabEl) {
                stabEl.textContent = `${Math.round(autoAdaptState.stabilityScore)}%`;
                stabEl.style.color = autoAdaptState.stabilityScore > 80 ? '#34d399' : (autoAdaptState.stabilityScore > 50 ? '#fcd34d' : '#f87171');
            }
            const stageBadge = document.getElementById('autoAdaptStageBadge');
            if (stageBadge) {
                const tierName = getPresetDisplayName(autoAdaptState.activeTier);
                stageBadge.textContent = `${tierName} (${autoAdaptState.activeFps} FPS)`;
            }
            const titleEl = document.getElementById('autoAdaptTitle');
            if (titleEl) {
                titleEl.textContent = stageChanged ? 'Умный Авто: Переключение...' : (isDegraded ? 'Умный Авто: Адаптация канала' : 'Умный Авто: Стабильно');
            }
        }

        function sendQualityChange(overrideTier, overrideFps, silent) {
            let res = currentSettingRes || '1920x1080';
            let fps = overrideFps || currentSettingFps || 60;
            let preset = currentQualityPreset || "fast";
            let tier = overrideTier || "";

            if (preset === 'auto') {
                tier = overrideTier || autoAdaptState.activeTier || 'balanced';
                fps = overrideFps || autoAdaptState.activeFps || 60;
                if (tier === 'eco') {
                    res = '1280×720';
                }
            } else if (preset === 'eco' && !overrideFps) {
                res = '1280×720';
                fps = 30;
                currentSettingRes = '1280×720';
                currentSettingFps = 30;
                updateSettingsQualityLabel();
                updateResolutionBadge('1280×720');
            }

            const parts = res.toLowerCase().replace('×', 'x').split('x');
            const w = parseInt(parts[0], 10) || 1920;
            const h = parseInt(parts[1], 10) || 1080;

            const payloadKey = `${w}x${h}@${fps}:${preset}:${tier}`;
            if (lastSentQualityPayload === payloadKey) {
                return;
            }
            lastSentQualityPayload = payloadKey;
            qualityChangeRequestTime = Date.now();

            const payload = {
                t: "quality",
                type: "quality",
                res: `${w}x${h}`,
                fps: fps,
                w_px: w,
                h_px: h,
                preset: preset,
                tier: tier
            };

            if (!silent) {
                showQualityToast(`Применение ${res} @ ${fps} FPS (${getPresetDisplayName(preset)})...`, 'loading');
            }
            isAwaitingNewQualityFrame = true;
            window.isAwaitingNewQualityFrame = true;

            applyLowLatencyToReceiver();
            sendInput(payload);
            if (ws && ws.readyState === WebSocket.OPEN) {
                ws.send(JSON.stringify(payload));
            }
        }

        function onQualityFrameRendered() {
            if (!isAwaitingNewQualityFrame && !window.isAwaitingNewQualityFrame) return;
            if (qualityChangeRequestTime > 0 && Date.now() - qualityChangeRequestTime < 250) {
                return;
            }
            isAwaitingNewQualityFrame = false;
            window.isAwaitingNewQualityFrame = false;
            applyLowLatencyToReceiver();
            showQualityToast(`Режим ${currentSettingRes} @ ${currentSettingFps} FPS применен`, 'success', 2500);
            setStatus(`Качество применено (${currentSettingRes} @ ${currentSettingFps} FPS)`, 'connected');
            updateResolutionBadge(currentSettingRes);
        }

        function handleQualityFallback(res, fps, errText) {
            isAwaitingNewQualityFrame = false;
            window.isAwaitingNewQualityFrame = false;
            currentSettingRes = (res || '1920×1080').replace('x', '×');
            currentSettingFps = parseInt(fps, 10) || 60;
            applyLowLatencyToReceiver();
            syncQualityButtons(currentSettingRes, currentSettingFps);
            showQualityToast(`Сбой режима: возврат к ${currentSettingRes} @ ${currentSettingFps} FPS`, 'warning', 4000);
            setStatus(`Откат качества: ${currentSettingRes} @ ${currentSettingFps} FPS`, 'error');
        }
        window.onQualityFrameRendered = onQualityFrameRendered;
        window.handleQualityFallback = handleQualityFallback;

        function updateSettingsQualityLabel() {
            const lbl = document.getElementById('settingsQualityVal');
            if (lbl) lbl.textContent = currentSettingRes + ', ' + currentSettingFps + ' FPS';
        }

        /* ─── ВИРТУАЛЬНЫЙ ТРЕКПАД ─── */
        const trackpadZone = document.getElementById('trackpadZone');
        let tpLastX = 0, tpLastY = 0, isTpDragging = false;
        let tpPointerStartTime = 0, tpPointerStartX = 0, tpPointerStartY = 0, tpPointerMoved = false;

        trackpadZone.addEventListener('pointerdown', (e) => {
            if (tpTwoFingerActive) return;
            isTpDragging = true;
            tpLastX = e.clientX;
            tpLastY = e.clientY;
            tpPointerStartX = e.clientX;
            tpPointerStartY = e.clientY;
            tpPointerStartTime = performance.now();
            tpPointerMoved = false;
            trackpadZone.setPointerCapture(e.pointerId);
        });

        let tpAccumDX = 0, tpAccumDY = 0;
        let lastTpDispatchTime = 0;
        let tpDispatchTimer = null;
        const MOUSE_DISPATCH_INTERVAL_MS = 4; // До 250 Гц частоты отправки без задержки на VSync/rAF

        function flushTrackpadDelta() {
            if (tpAccumDX !== 0 || tpAccumDY !== 0) {
                sendInput({ t: "mrel", dx: tpAccumDX, dy: tpAccumDY });
                tpAccumDX = 0;
                tpAccumDY = 0;
                lastTpDispatchTime = performance.now();
            }
        }

        trackpadZone.addEventListener('pointermove', (e) => {
            if (!isTpDragging || tpTwoFingerActive) return;
            if (Math.hypot(e.clientX - tpPointerStartX, e.clientY - tpPointerStartY) > 5) {
                tpPointerMoved = true;
            }
            const dX = (e.clientX - tpLastX) * 1.5;
            const dY = (e.clientY - tpLastY) * 1.5;
            tpAccumDX += dX;
            tpAccumDY += dY;
            tpLastX = e.clientX;
            tpLastY = e.clientY;

            const now = performance.now();
            const elapsed = now - lastTpDispatchTime;
            if (elapsed >= MOUSE_DISPATCH_INTERVAL_MS) {
                if (tpDispatchTimer) {
                    clearTimeout(tpDispatchTimer);
                    tpDispatchTimer = null;
                }
                flushTrackpadDelta();
            } else if (!tpDispatchTimer) {
                tpDispatchTimer = setTimeout(() => {
                    tpDispatchTimer = null;
                    flushTrackpadDelta();
                }, Math.max(1, MOUSE_DISPATCH_INTERVAL_MS - elapsed));
            }
        });

        ['pointerup', 'pointercancel'].forEach(evt => {
            trackpadZone.addEventListener(evt, (e) => {
                const wasDragging = isTpDragging;
                isTpDragging = false;
                if (tpDispatchTimer) {
                    clearTimeout(tpDispatchTimer);
                    tpDispatchTimer = null;
                }
                flushTrackpadDelta();
                try { trackpadZone.releasePointerCapture(e.pointerId); } catch(err){}

                // Single finger tap -> Left Click (LMB / button 0) if duration < 250ms and moved < 6px
                if (evt === 'pointerup' && wasDragging && !tpTwoFingerActive && !tpPointerMoved) {
                    const elapsed = performance.now() - tpPointerStartTime;
                    if (elapsed < 250) {
                        if (navigator.vibrate) navigator.vibrate(20);
                        sendMouseButton(0, true);
                        setTimeout(() => sendMouseButton(0, false), 40);
                    }
                }
            });
        });

        /* ─── ВИРТУАЛЬНЫЙ ТРЕКПАД: МУЛЬТИТАЧ СКРОЛЛ И ПРАВЫЙ КЛИК ─── */
        let tpTwoFingerActive = false;
        let tpTwoFingerStartTime = 0;
        let tpTwoFingerMoved = false;
        let tpTwoFingerStartY = 0;
        let tpTwoFingerLastY = 0;
        let tpTwoFingerAccumScroll = 0;

        trackpadZone.addEventListener('touchstart', (e) => {
            if (e.touches.length === 2) {
                isTpDragging = false;
                tpTwoFingerActive = true;
                tpTwoFingerStartTime = performance.now();
                tpTwoFingerMoved = false;
                tpTwoFingerStartY = (e.touches[0].clientY + e.touches[1].clientY) / 2;
                tpTwoFingerLastY = tpTwoFingerStartY;
                tpTwoFingerAccumScroll = 0;
            } else if (e.touches.length === 1) {
                tpTwoFingerActive = false;
            }
        }, { passive: true });

        trackpadZone.addEventListener('touchmove', (e) => {
            if (tpTwoFingerActive && e.touches.length === 2) {
                e.preventDefault();
                const midY = (e.touches[0].clientY + e.touches[1].clientY) / 2;
                const dY = midY - tpTwoFingerLastY;
                if (Math.abs(midY - tpTwoFingerStartY) > 6) {
                    tpTwoFingerMoved = true;
                }
                tpTwoFingerAccumScroll += dY;
                tpTwoFingerLastY = midY;

                // Threshold: 12px per wheel tick
                if (Math.abs(tpTwoFingerAccumScroll) >= 12) {
                    const steps = Math.trunc(tpTwoFingerAccumScroll / 12);
                    tpTwoFingerAccumScroll -= steps * 12;
                    // Natural swipe: swipe down (steps > 0) -> scroll up (+1); swipe up (steps < 0) -> scroll down (-1)
                    sendInput({ t: "mw", wheel: steps });
                }
            }
        }, { passive: false });

        trackpadZone.addEventListener('touchend', (e) => {
            if (tpTwoFingerActive) {
                const elapsed = performance.now() - tpTwoFingerStartTime;
                if (!tpTwoFingerMoved && elapsed < 350) {
                    // Two-finger tap -> Right Click (RMB / button 2)
                    if (navigator.vibrate) navigator.vibrate(40);
                    sendMouseButton(2, true);
                    setTimeout(() => sendMouseButton(2, false), 40);
                }
                if (e.touches.length < 2) {
                    tpTwoFingerActive = false;
                    tpTwoFingerMoved = false;
                }
            }
        }, { passive: true });

        trackpadZone.addEventListener('touchcancel', () => {
            tpTwoFingerActive = false;
            tpTwoFingerMoved = false;
        }, { passive: true });

        function sendMouseButton(btn, isDown) {
            if (typeof flushTrackpadDelta === 'function') {
                flushTrackpadDelta();
            }
            sendInput({ t: isDown ? "md" : "mu", b: btn });
        }

        // Привязка физических кнопок трекпада с поддержкой Pointer/Touch
        function initTrackpadButtons() {
            const bindBtn = (id, btnCode) => {
                const el = document.getElementById(id);
                if (!el) return;
                el.addEventListener('pointerdown', (e) => {
                    e.preventDefault();
                    if (navigator.vibrate) navigator.vibrate(20);
                    sendMouseButton(btnCode, true);
                });
                const release = (e) => {
                    e.preventDefault();
                    sendMouseButton(btnCode, false);
                };
                el.addEventListener('pointerup', release);
                el.addEventListener('pointercancel', release);
                el.addEventListener('pointerleave', release);
            };
            bindBtn('tpBtnLeft', 0);
            bindBtn('tpBtnRight', 2);
        }
        initTrackpadButtons();

        /* ─── МОДЕЛЬ КЛАВИАТУРЫ ─── */
        let currentLang = 'ru';
        let isShiftActive = false;
        let isCapsLockActive = false;
        let activeModifiers = { Control: false, Alt: false, Meta: false };

        const kbLayout = {
            en: {
                row1: [
                    { label: "Esc", code: "Escape", cls: "fn-key" },
                    { label: "1", code: "Digit1", shift: "!" }, { label: "2", code: "Digit2", shift: "@" }, { label: "3", code: "Digit3", shift: "#" },
                    { label: "4", code: "Digit4", shift: "$" }, { label: "5", code: "Digit5", shift: "%" }, { label: "6", code: "Digit6", shift: "^" },
                    { label: "7", code: "Digit7", shift: "&" }, { label: "8", code: "Digit8", shift: "*" }, { label: "9", code: "Digit9", shift: "(" },
                    { label: "0", code: "Digit0", shift: ")" }, { label: "-", code: "Minus", shift: "_" }, { label: "=", code: "Equal", shift: "+" },
                    { label: "⌫", code: "Backspace", cls: "wide-15 fn-key" }
                ],
                row2: [
                    { label: "Tab", code: "Tab", cls: "fn-key" },
                    { label: "q", code: "KeyQ" }, { label: "w", code: "KeyW" }, { label: "e", code: "KeyE" },
                    { label: "r", code: "KeyR" }, { label: "t", code: "KeyT" }, { label: "y", code: "KeyY" },
                    { label: "u", code: "KeyU" }, { label: "i", code: "KeyI" }, { label: "o", code: "KeyO" },
                    { label: "p", code: "KeyP" }, { label: "[", code: "BracketLeft", shift: "{" }, { label: "]", code: "BracketRight", shift: "}" }
                ],
                row3: [
                    { label: "Caps", code: "CapsLock", cls: "fn-key" },
                    { label: "a", code: "KeyA" }, { label: "s", code: "KeyS" }, { label: "d", code: "KeyD" },
                    { label: "f", code: "KeyF" }, { label: "g", code: "KeyG" }, { label: "h", code: "KeyH" },
                    { label: "j", code: "KeyJ" }, { label: "k", code: "KeyK" }, { label: "l", code: "KeyL" },
                    { label: ";", code: "Semicolon", shift: ":" }, { label: "'", code: "Quote", shift: "\"" },
                    { label: "⏎", code: "Enter", cls: "wide-15 fn-key" }
                ],
                row4: [
                    { label: "⇧", code: "ShiftLeft", cls: "wide-15 fn-key" },
                    { label: "z", code: "KeyZ" }, { label: "x", code: "KeyX" }, { label: "c", code: "KeyC" },
                    { label: "v", code: "KeyV" }, { label: "b", code: "KeyB" }, { label: "n", code: "KeyN" },
                    { label: "m", code: "KeyM" }, { label: ",", code: "Comma", shift: "<" }, { label: ".", code: "Period", shift: ">" },
                    { label: "/", code: "Slash", shift: "?" }, { label: "▲", code: "ArrowUp", cls: "fn-key" }
                ],
                row5: [
                    { label: "Ctrl", code: "ControlLeft", cls: "fn-key" },
                    { label: "Win", code: "MetaLeft", cls: "fn-key" },
                    { label: "Alt", code: "AltLeft", cls: "fn-key" },
                    { label: "Пробел", code: "Space", cls: "wide-space" },
                    { label: "EN", code: "LangSwitch", cls: "fn-key kb-lang-key" },
                    { label: "◄", code: "ArrowLeft", cls: "fn-key" },
                    { label: "▼", code: "ArrowDown", cls: "fn-key" },
                    { label: "►", code: "ArrowRight", cls: "fn-key" }
                ]
            },
            ru: {
                row1: [
                    { label: "Esc", code: "Escape", cls: "fn-key" },
                    { label: "1", code: "Digit1", shift: "!" }, { label: "2", code: "Digit2", shift: "\"" }, { label: "3", code: "Digit3", shift: "№" },
                    { label: "4", code: "Digit4", shift: ";" }, { label: "5", code: "Digit5", shift: "%" }, { label: "6", code: "Digit6", shift: ":" },
                    { label: "7", code: "Digit7", shift: "?" }, { label: "8", code: "Digit8", shift: "*" }, { label: "9", code: "Digit9", shift: "(" },
                    { label: "0", code: "Digit0", shift: ")" }, { label: "-", code: "Minus", shift: "_" }, { label: "=", code: "Equal", shift: "+" },
                    { label: "⌫", code: "Backspace", cls: "wide-15 fn-key" }
                ],
                row2: [
                    { label: "Tab", code: "Tab", cls: "fn-key" },
                    { label: "й", code: "KeyQ" }, { label: "ц", code: "KeyW" }, { label: "у", code: "KeyE" },
                    { label: "к", code: "KeyR" }, { label: "е", code: "KeyT" }, { label: "н", code: "KeyY" },
                    { label: "г", code: "KeyU" }, { label: "ш", code: "KeyI" }, { label: "щ", code: "KeyO" },
                    { label: "з", code: "KeyP" }, { label: "х", code: "BracketLeft" }, { label: "ъ", code: "BracketRight" }
                ],
                row3: [
                    { label: "Caps", code: "CapsLock", cls: "fn-key" },
                    { label: "ф", code: "KeyA" }, { label: "ы", code: "KeyS" }, { label: "в", code: "KeyD" },
                    { label: "а", code: "KeyF" }, { label: "п", code: "KeyG" }, { label: "р", code: "KeyH" },
                    { label: "о", code: "KeyJ" }, { label: "л", code: "KeyK" }, { label: "д", code: "KeyL" },
                    { label: "ж", code: "Semicolon" }, { label: "э", code: "Quote" },
                    { label: "⏎", code: "Enter", cls: "wide-15 fn-key" }
                ],
                row4: [
                    { label: "⇧", code: "ShiftLeft", cls: "wide-15 fn-key" },
                    { label: "я", code: "KeyZ" }, { label: "ч", code: "KeyX" }, { label: "с", code: "KeyC" },
                    { label: "м", code: "KeyV" }, { label: "и", code: "KeyB" }, { label: "т", code: "KeyN" },
                    { label: "ь", code: "KeyM" }, { label: "б", code: "Comma" }, { label: "ю", code: "Period" },
                    { label: ".", code: "Slash", shift: "," }, { label: "▲", code: "ArrowUp", cls: "fn-key" }
                ],
                row5: [
                    { label: "Ctrl", code: "ControlLeft", cls: "fn-key" },
                    { label: "Win", code: "MetaLeft", cls: "fn-key" },
                    { label: "Alt", code: "AltLeft", cls: "fn-key" },
                    { label: "Пробел", code: "Space", cls: "wide-space" },
                    { label: "RU", code: "LangSwitch", cls: "fn-key kb-lang-key" },
                    { label: "◄", code: "ArrowLeft", cls: "fn-key" },
                    { label: "▼", code: "ArrowDown", cls: "fn-key" },
                    { label: "►", code: "ArrowRight", cls: "fn-key" }
                ]
            }
        };

        function toggleLanguage(lang) {
            if (lang === 'en' || lang === 'ru') {
                currentLang = lang;
            } else {
                currentLang = currentLang === 'ru' ? 'en' : 'ru';
            }
            renderVirtualKeyboard();
            sendInput({ t: "layout", lang: currentLang });
            updateLangUI();
            setStatus(currentLang === 'ru' ? 'Раскладка: РУС' : 'Layout: ENG');
        }

        function updateLangUI() {
            const langBtn = document.getElementById('kbLangBtn');
            if (langBtn) langBtn.textContent = currentLang.toUpperCase();
        }

        function renderVirtualKeyboard() {
            const layout = kbLayout[currentLang];
            const isUpper = (isShiftActive && !isCapsLockActive) || (!isShiftActive && isCapsLockActive);

            for (let i = 1; i <= 5; i++) {
                const rowElem = document.getElementById('kbRow' + i);
                if (!rowElem) continue;
                rowElem.innerHTML = '';
                layout['row' + i].forEach(k => {
                    const btn = document.createElement('button');
                    btn.type = 'button';
                    btn.className = 'kb-key ' + (k.cls || '');

                    let displayLabel = k.label;
                    if (k.code === 'LangSwitch') {
                        displayLabel = currentLang.toUpperCase();
                        btn.id = 'kbLangBtn';
                        btn.setAttribute('data-id', 'kbLangBtn');
                        btn.setAttribute('name', 'langSwitchBtn');
                    } else if (displayLabel.length === 1 && /[a-zа-я]/i.test(displayLabel)) {
                        displayLabel = isUpper ? displayLabel.toUpperCase() : displayLabel.toLowerCase();
                    } else if (isShiftActive && k.shift) {
                        displayLabel = k.shift;
                    }
                    btn.textContent = displayLabel;

                    if (k.code === 'ShiftLeft' && isShiftActive) btn.classList.add('active-mod');
                    if (k.code === 'CapsLock' && isCapsLockActive) btn.classList.add('active-mod');
                    if (k.code === 'ControlLeft' && activeModifiers.Control) btn.classList.add('active-mod');
                    if (k.code === 'AltLeft' && activeModifiers.Alt) btn.classList.add('active-mod');
                    if (k.code === 'MetaLeft' && activeModifiers.Meta) btn.classList.add('active-mod');

                    btn.addEventListener('click', (e) => {
                        e.stopPropagation();
                        handleVirtualKeyPress(k);
                    });

                    rowElem.appendChild(btn);
                });
            }
            updateLangUI();
        }

        function handleVirtualKeyPress(k) {
            if (k.code === 'LangSwitch') {
                toggleLanguage();
                return;
            }
            if (k.code === 'ShiftLeft') {
                isShiftActive = !isShiftActive;
                sendInput({ t: isShiftActive ? "kd" : "ku", code: "ShiftLeft", key: "Shift" });
                renderVirtualKeyboard();
                return;
            }
            if (k.code === 'CapsLock') {
                isCapsLockActive = !isCapsLockActive;
                sendInput({ t: "kd", code: "CapsLock", key: "CapsLock" });
                sendInput({ t: "ku", code: "CapsLock", key: "CapsLock" });
                renderVirtualKeyboard();
                return;
            }
            if (k.code === 'ControlLeft') {
                activeModifiers.Control = !activeModifiers.Control;
                sendInput({ t: activeModifiers.Control ? "kd" : "ku", code: "ControlLeft", key: "Control" });
                renderVirtualKeyboard();
                return;
            }
            if (k.code === 'AltLeft') {
                activeModifiers.Alt = !activeModifiers.Alt;
                sendInput({ t: activeModifiers.Alt ? "kd" : "ku", code: "AltLeft", key: "Alt" });
                renderVirtualKeyboard();
                return;
            }
            if (k.code === 'MetaLeft') {
                activeModifiers.Meta = !activeModifiers.Meta;
                sendInput({ t: activeModifiers.Meta ? "kd" : "ku", code: "MetaLeft", key: "Meta" });
                renderVirtualKeyboard();
                return;
            }

            const isModActive = activeModifiers.Control || activeModifiers.Alt || activeModifiers.Meta;
            const isFnKey = k.cls && (k.cls.includes('fn-key') || k.cls.includes('wide-15'));

            if (isModActive || isFnKey) {
                sendInput({ t: "kd", code: k.code, key: k.label });
                setTimeout(() => {
                    sendInput({ t: "ku", code: k.code, key: k.label });
                }, 30);
            } else if (k.code === 'Space') {
                sendInput({ t: "char", str: " " });
            } else {
                const isUpper = (isShiftActive && !isCapsLockActive) || (!isShiftActive && isCapsLockActive);
                let charToSend = k.label;
                if (charToSend.length === 1 && /[a-zа-я]/i.test(charToSend)) {
                    charToSend = isUpper ? charToSend.toUpperCase() : charToSend.toLowerCase();
                } else if (isShiftActive && k.shift) {
                    charToSend = k.shift;
                }
                sendInput({ t: "char", str: charToSend });
            }

            if (isShiftActive) {
                isShiftActive = false;
                sendInput({ t: "ku", code: "ShiftLeft", key: "Shift" });
                renderVirtualKeyboard();
            }
            if (activeModifiers.Control || activeModifiers.Alt || activeModifiers.Meta) {
                if (activeModifiers.Control) sendInput({ t: "ku", code: "ControlLeft", key: "Control" });
                if (activeModifiers.Alt) sendInput({ t: "ku", code: "AltLeft", key: "Alt" });
                if (activeModifiers.Meta) sendInput({ t: "ku", code: "MetaLeft", key: "Meta" });
                activeModifiers.Control = false;
                activeModifiers.Alt = false;
                activeModifiers.Meta = false;
                renderVirtualKeyboard();
            }
        }
        renderVirtualKeyboard();

        /* ─── ФИЗИЧЕСКАЯ КЛАВИАТУРА ─── */
        let isAltShiftChord = false;
        let chordInterrupted = false;

        window.addEventListener('keydown', (e) => {
            if (authModal.style.display !== 'none') return;
            if (e.target.tagName === 'INPUT' || e.target.tagName === 'TEXTAREA') return;

            // Win+Space / Meta+Space triggers host layout toggle (when not in PC game mode)
            if (!window.isGameMode && e.metaKey && e.code === 'Space') {
                e.preventDefault();
                toggleLanguage();
                return;
            }

            // Track Alt+Shift chord safely without swallowing shortcuts like Ctrl+Shift+P, Ctrl+Space
            if (!window.isGameMode && (e.code === 'AltLeft' || e.code === 'AltRight')) {
                if (e.shiftKey) {
                    isAltShiftChord = true;
                }
            } else if (!window.isGameMode && (e.code === 'ShiftLeft' || e.code === 'ShiftRight')) {
                if (e.altKey) {
                    isAltShiftChord = true;
                }
            } else {
                chordInterrupted = true;
            }

            e.preventDefault();
            sendInput({ t: "kd", key: e.key, code: e.code });
        });

        window.addEventListener('keyup', (e) => {
            if (authModal.style.display !== 'none') return;
            if (e.target.tagName === 'INPUT' || e.target.tagName === 'TEXTAREA') return;

            // If Alt+Shift was pressed and released cleanly without other keys, trigger toggle
            if (!window.isGameMode && isAltShiftChord && !chordInterrupted &&
                (e.code === 'AltLeft' || e.code === 'AltRight' || e.code === 'ShiftLeft' || e.code === 'ShiftRight')) {
                toggleLanguage();
                isAltShiftChord = false;
                chordInterrupted = false;
            } else if (!window.isGameMode && (e.code === 'AltLeft' || e.code === 'AltRight' || e.code === 'ShiftLeft' || e.code === 'ShiftRight')) {
                isAltShiftChord = false;
                chordInterrupted = false;
            }

            e.preventDefault();
            sendInput({ t: "ku", key: e.key, code: e.code });
        });

        /* ─── СТАТУС И СЕНСОРНЫЙ ОТКЛИК ─── */
        let statusFadeTimer = null;

        function setStatus(text, state = 'normal') {

            if (statusFadeTimer) {
                clearTimeout(statusFadeTimer);
                statusFadeTimer = null;
            }

            if (statusText) {
                statusText.classList.remove('status-faded');
                statusText.textContent = text;
            }
            if (statusDot) {
                statusDot.className = 'status-dot';
                if (state === 'connected') {
                    statusDot.classList.add('connected');
                } else if (state === 'error') {
                    statusDot.classList.add('error');
                }
            }

            // Автоматическое затухание текста через 3 секунды для всех информационных уведомлений
            if (state !== 'error') {
                statusFadeTimer = setTimeout(() => {
                    if (statusText) {
                        statusText.classList.add('status-faded');
                    }
                }, 3000);
            }
        }

        function showTouchRipple(x, y, isRightClick = false) {
            const ripple = document.createElement('div');
            ripple.className = 'touch-ripple';
            if (isRightClick) {
                ripple.style.borderColor = 'var(--accent-amber)';
                ripple.style.background = 'rgba(245, 158, 11, 0.25)';
            }
            ripple.style.left = x + 'px';
            ripple.style.top = y + 'px';
            document.body.appendChild(ripple);
            setTimeout(() => ripple.remove(), 380);
        }

        /* ─── ПОЛНЫЙ ЭКРАН И ВЫХОД ─── */
        function toggleFullScreen() {
            try {
                if (!document.fullscreenElement && !document.webkitFullscreenElement) {
                    if (document.documentElement.requestFullscreen) {
                        document.documentElement.requestFullscreen().catch(() => {});
                    } else if (document.documentElement.webkitRequestFullscreen) {
                        document.documentElement.webkitRequestFullscreen();
                    }
                } else {
                    if (document.exitFullscreen) {
                        document.exitFullscreen().catch(() => {});
                    } else if (document.webkitExitFullscreen) {
                        document.webkitExitFullscreen();
                    }
                }
            } catch (e) {}
        }

        function updateFsIcon() {
            const isFs = !!(document.fullscreenElement || document.webkitFullscreenElement);
            if (isFs) {
                fsIcon.innerHTML = '<path d="M8 3v3a2 2 0 0 1-2 2H3m18 0h-3a2 2 0 0 1-2-2V3m0 18v-3a2 2 0 0 1 2-2h3M3 16h3a2 2 0 0 1 2 2v3"></path>';
            } else {
                fsIcon.innerHTML = '<path d="M8 3H5a2 2 0 0 0-2 2v3m18 0V5a2 2 0 0 0-2-2h-3m0 18h3a2 2 0 0 0 2-2v-3M3 16v3a2 2 0 0 0 2 2h3"></path>';
            }
        }
        document.addEventListener('fullscreenchange', updateFsIcon);
        document.addEventListener('webkitfullscreenchange', updateFsIcon);

        /* ─── УПРАВЛЕНИЕ АУДИОПОТОКОМ ─── */
        let isAudioEnabled = false;
        let currentAudioVolume = 100;
        let audioHoldTimer = null;

        function initAudioVolumeControl() {
            try {
                const saved = localStorage.getItem('deskremote_audio_volume');
                if (saved !== null) {
                    const parsed = parseInt(saved, 10);
                    if (!isNaN(parsed) && parsed >= 0 && parsed <= 100) {
                        currentAudioVolume = parsed;
                    }
                }
            } catch (e) {}

            const slider = document.getElementById('audioVolumeSlider');
            if (slider) slider.value = currentAudioVolume;
            const valLabel = document.getElementById('audioVolVal');
            if (valLabel) valLabel.textContent = currentAudioVolume + '%';

            const audioPill = document.getElementById('pillAudio');
            const wrapper = document.getElementById('audioPillWrapper');

            if (audioPill && wrapper) {
                let audioHoldFired = false;
                // Touch hold on mobile opens volume slider
                audioPill.addEventListener('touchstart', () => {
                    audioHoldFired = false;
                    audioHoldTimer = setTimeout(() => {
                        audioHoldFired = true;
                        wrapper.classList.toggle('show-volume');
                        if (navigator.vibrate) navigator.vibrate(25);
                    }, 350);
                }, { passive: true });

                const cancelHold = (e) => {
                    if (audioHoldTimer) {
                        clearTimeout(audioHoldTimer);
                        audioHoldTimer = null;
                    }
                    if (audioHoldFired && e && e.cancelable) {
                        e.preventDefault();
                    }
                };
                audioPill.addEventListener('touchend', cancelHold);
                audioPill.addEventListener('touchcancel', cancelHold);
                audioPill.addEventListener('touchmove', cancelHold);

                // Prevent triggering toggleAudio if touch hold opened the slider
                audioPill.addEventListener('click', (e) => {
                    if (audioHoldFired) {
                        e.stopPropagation();
                        e.preventDefault();
                        audioHoldFired = false;
                    }
                }, true);

                // Outside click dismisses slider
                document.addEventListener('click', (e) => {
                    if (wrapper && !wrapper.contains(e.target)) {
                        wrapper.classList.remove('show-volume');
                    }
                });
            }
        }

        function setAudioVolume(val) {
            const num = Math.max(0, Math.min(100, parseInt(val, 10) || 0));
            currentAudioVolume = num;
            try {
                localStorage.setItem('deskremote_audio_volume', num);
            } catch (e) {}

            const valLabel = document.getElementById('audioVolVal');
            if (valLabel) valLabel.textContent = num + '%';

            const audioEl = document.getElementById('remoteAudio');
            if (audioEl) {
                audioEl.volume = num / 100;
            }

            const icon = document.getElementById('audioIcon');
            const eq = document.getElementById('audioEqualizer');

            if (!isAudioEnabled || num === 0) {
                if (icon) icon.textContent = '🔇';
                if (eq) eq.style.display = 'none';
            } else if (num <= 50) {
                if (icon) icon.textContent = '🔉';
                if (eq) eq.style.display = 'inline-flex';
            } else {
                if (icon) icon.textContent = '🔊';
                if (eq) eq.style.display = 'inline-flex';
            }
        }

        function toggleAudio() {
            isAudioEnabled = !isAudioEnabled;
            const audioEl = document.getElementById('remoteAudio');
            if (audioEl) {
                audioEl.muted = !isAudioEnabled;
                if (isAudioEnabled) {
                    audioEl.volume = currentAudioVolume / 100;
                    audioEl.play().catch(e => console.log('Audio play error:', e));
                }
            }
            const pill = document.getElementById('pillAudio');
            const icon = document.getElementById('audioIcon');
            const eq = document.getElementById('audioEqualizer');

            if (isAudioEnabled) {
                if (pill) pill.classList.add('active');
                if (currentAudioVolume === 0) {
                    if (icon) icon.textContent = '🔇';
                    if (eq) eq.style.display = 'none';
                } else if (currentAudioVolume <= 50) {
                    if (icon) icon.textContent = '🔉';
                    if (eq) eq.style.display = 'inline-flex';
                } else {
                    if (icon) icon.textContent = '🔊';
                    if (eq) eq.style.display = 'inline-flex';
                }
                setStatus("Звук ПК включен", 'connected');
                setTimeout(() => setStatus("В сети", 'connected'), 2000);
            } else {
                if (icon) icon.textContent = '🔇';
                if (pill) pill.classList.remove('active');
                if (eq) eq.style.display = 'none';
                setStatus("Звук выключен", 'connected');
                setTimeout(() => setStatus("В сети", 'connected'), 2000);
            }
        }

        /* ─── РЕЖИМ СКРЫТНОСТИ (CURTAIN MODE / PRIVACY SCREEN) ─── */
        let isCurtainScreenActive = false;
        let isCurtainInputActive = false;
        let isCurtainModeActive = false;
        let curtainInitialized = false;

        function getCurtainStatusText(screen, input) {
            if (screen && input) return 'Экран + Ввод';
            if (screen) return 'Экран';
            if (input) return 'Ввод';
            return 'Откл.';
        }

        function renderCurtainState() {
            const toggleScreen = document.getElementById('toggleCurtainScreen');
            const toggleInput = document.getElementById('toggleCurtainInput');
            if (toggleScreen) toggleScreen.checked = isCurtainScreenActive;
            if (toggleInput) toggleInput.checked = isCurtainInputActive;

            const badgeScreen = document.getElementById('curtainBadge');
            const badgeInput = document.getElementById('curtainInputBadge');
            if (badgeScreen) {
                badgeScreen.textContent = '[ШТОРКА]';
                badgeScreen.style.display = isCurtainScreenActive ? 'inline-block' : 'none';
            }
            if (badgeInput) {
                badgeInput.textContent = '[ВВОД ЗАБЛОКИРОВАН]';
                badgeInput.style.display = isCurtainInputActive ? 'inline-block' : 'none';
            }

            const settingsVal = document.getElementById('settingsCurtainVal');
            if (settingsVal) {
                settingsVal.textContent = getCurtainStatusText(isCurtainScreenActive, isCurtainInputActive);
                if (isCurtainModeActive) {
                    settingsVal.style.color = '#38bdf8';
                } else {
                    settingsVal.style.color = 'var(--text-muted)';
                }
            }
        }

        function toggleCurtainComponent(component, enabled) {
            if (component === 'screen') {
                isCurtainScreenActive = Boolean(enabled);
            } else if (component === 'input') {
                isCurtainInputActive = Boolean(enabled);
            }
            isCurtainModeActive = isCurtainScreenActive || isCurtainInputActive;
            renderCurtainState();
            if (typeof sendInput === 'function') {
                sendInput({
                    t: 'curtain',
                    screen: isCurtainScreenActive,
                    input: isCurtainInputActive,
                    enabled: isCurtainModeActive
                });
            }
        }

        function toggleCurtainMode(nextState) {
            const target = typeof nextState === 'boolean' ? nextState : !(isCurtainScreenActive || isCurtainInputActive);
            isCurtainScreenActive = target;
            isCurtainInputActive = target;
            isCurtainModeActive = target;
            renderCurtainState();
            if (typeof sendInput === 'function') {
                sendInput({ t: 'curtain', enabled: target, screen: target, input: target });
            }
        }

        function updateCurtainUI(screenActive, inputActive) {
            const prevScreen = isCurtainScreenActive;
            const prevInput = isCurtainInputActive;

            if (inputActive === undefined) {
                isCurtainScreenActive = Boolean(screenActive);
                isCurtainInputActive = Boolean(screenActive);
            } else {
                isCurtainScreenActive = Boolean(screenActive);
                isCurtainInputActive = Boolean(inputActive);
            }
            isCurtainModeActive = isCurtainScreenActive || isCurtainInputActive;

            renderCurtainState();

            const stateChanged = (!curtainInitialized && isCurtainModeActive) ||
                (curtainInitialized && (prevScreen !== isCurtainScreenActive || prevInput !== isCurtainInputActive));
            curtainInitialized = true;

            if (stateChanged && !isUserLoggedOut) {
                if (isCurtainScreenActive && isCurtainInputActive) {
                    setStatus("Приватный режим: экран скрыт, физический ввод заблокирован", 'connected');
                    setTimeout(() => { if (!isUserLoggedOut) setStatus("В сети", 'connected'); }, 3000);
                } else if (isCurtainScreenActive) {
                    setStatus("Шторка экрана активна: физический монитор скрыт", 'connected');
                    setTimeout(() => { if (!isUserLoggedOut) setStatus("В сети", 'connected'); }, 3000);
                } else if (isCurtainInputActive) {
                    setStatus("Блокировка ввода активна: физический ввод заблокирован", 'connected');
                    setTimeout(() => { if (!isUserLoggedOut) setStatus("В сети", 'connected'); }, 3000);
                } else {
                    setStatus("Режим скрытности выключен", 'connected');
                    setTimeout(() => { if (!isUserLoggedOut) setStatus("В сети", 'connected'); }, 2000);
                }
            }
        }

        /* ─── SCREEN WAKELOCK (ПРЕДОТВРАЩЕНИЕ БЛОКИРОВКИ ЭКРАНА) ─── */
        let wakeLock = null;
        async function acquireWakeLock() {
            try {
                if ('wakeLock' in navigator && !wakeLock) {
                    wakeLock = await navigator.wakeLock.request('screen');
                    wakeLock.addEventListener('release', () => {
                        wakeLock = null;
                    });
                }
            } catch (e) {}
        }

        function releaseWakeLock() {
            if (wakeLock) {
                wakeLock.release().catch(() => {});
                wakeLock = null;
            }
        }

        document.addEventListener('visibilitychange', async () => {
            if (document.visibilityState === 'visible' && pc && pc.connectionState === 'connected') {
                await acquireWakeLock();
                if (currentDecoderBackend !== 'video' && !workerReady && lastDecoderConfig) {
                    switchWorkerCanvasAndBackend(currentDecoderBackend, false);
                } else {
                    requestKeyframe(true);
                }
            }
        });

        let playWatchdog = null;
        let isResuming = false;
        function clearPlayWatchdog() {
            if (playWatchdog) {
                clearTimeout(playWatchdog);
                playWatchdog = null;
            }
        }

        function showResumeOverlay(err) {
            clearPlayWatchdog();
            let overlay = document.getElementById('resume-overlay');
            if (!overlay) {
                overlay = document.createElement('div');
                overlay.id = 'resume-overlay';
                overlay.style.cssText = 'position:fixed;top:0;left:0;width:100%;height:100%;background:rgba(11,19,41,0.92);display:flex;flex-direction:column;align-items:center;justify-content:center;z-index:9998;cursor:pointer;backdrop-filter:blur(6px);-webkit-tap-highlight-color:transparent;touch-action:manipulation;padding:20px;box-sizing:border-box;';
                
                const resumeHandler = (e) => {
                    if (e && e.cancelable && e.type !== 'pointerdown') {
                        try { e.preventDefault(); } catch(err) {}
                    }
                    if (isResuming) return;
                    isResuming = true;
                    setTimeout(() => { isResuming = false; }, 500);

                    clearPlayWatchdog();
                    const videoEl = document.getElementById('remoteVideo');
                    if (videoEl && currentDecoderBackend === 'video') {
                        videoEl.muted = true;
                        videoEl.defaultMuted = true;
                        videoEl.playsInline = true;
                        videoEl.play().then(() => hideResumeOverlay()).catch(() => {});
                    }
                    const audioEl = document.getElementById('remoteAudio');
                    if (audioEl && isAudioEnabled) {
                        audioEl.play().catch(() => {});
                    }
                    hideResumeOverlay();
                };

                overlay.addEventListener('pointerdown', resumeHandler);
                overlay.addEventListener('touchstart', resumeHandler, { passive: true });
                overlay.addEventListener('touchend', resumeHandler);
                overlay.addEventListener('click', resumeHandler);
                document.body.appendChild(overlay);
            }

            let subText = 'Коснитесь экрана для запуска трансляции';
            if (err && err.message) {
                subText = err.message;
            }
            overlay.innerHTML = `<div style="text-align:center;color:#fff;pointer-events:none;user-select:none;">
                <div style="width:72px;height:72px;border-radius:50%;background:rgba(59,130,246,0.25);border:2px solid var(--accent-blue,#3b82f6);display:flex;align-items:center;justify-content:center;margin:0 auto 16px;box-shadow:0 0 20px rgba(59,130,246,0.4);">
                    <svg width="32" height="32" viewBox="0 0 24 24" fill="currentColor" style="margin-left:4px;"><polygon points="5 3 19 12 5 21 5 3"></polygon></svg>
                </div>
                <div style="font-size:19px;font-weight:600;letter-spacing:-0.01em;">Коснитесь экрана для продолжения</div>
                <div id="resume-overlay-sub" style="font-size:14px;margin-top:8px;opacity:0.8;color:#94a3b8;"></div>
            </div>`;
            const subElem = overlay.querySelector('#resume-overlay-sub');
            if (subElem) subElem.textContent = subText;
        }

        function hideResumeOverlay() {
            clearPlayWatchdog();
            isResuming = false;
            const el = document.getElementById('resume-overlay');
            if (el) el.remove();
        }

        let isUserLoggedOut = false;
        let reconnectTimer = null;
        let statsInterval = null;
        let lastDecodedFrames = 0;
        let lastStatsCheck = 0;

        function handleLogout() {
            isUserLoggedOut = true;
            resetWorkerDecoder();
            const videoEl = document.getElementById('remoteVideo');
            if (videoEl) {
                try { videoEl.pause(); } catch(e) {}
                videoEl.srcObject = null;
            }
            releaseWakeLock();
            hideResumeOverlay();
            clearTimeout(reconnectTimer);
            clearIceRecoveryTimers();
            wsReconnectAttempt = 0;
            clearInterval(statsInterval);
            safeStorageRemove('deskremote_pin');
            if (typeof sendInput === 'function') {
                try { sendInput({ t: 'curtain', enabled: false, screen: false, input: false }); } catch(e) {}
                try { sendInput({ t: 'logout' }); } catch(e) {}
            }
            if (ws && ws.readyState === WebSocket.OPEN) {
                try { ws.send(JSON.stringify({ t: 'logout', type: 'logout' })); } catch(e) {}
            }
            if (wsHeartbeatInterval) { clearInterval(wsHeartbeatInterval); wsHeartbeatInterval = null; }
            if (ws) {
                ws.onclose = null;
                ws.onerror = null;
                ws.onmessage = null;
                try { ws.close(); } catch(e) {}
                ws = null;
            }
            closePeerConnectionCleanly();
            resetTelemetryHUD();
            updateCurtainUI(false, false);
            document.documentElement.classList.remove('stream-active');
            authModal.style.display = 'flex';
            resetTotpChallengeUI();
            cancelTotpSetup(true);
            toggleTotpDisablePanel(false);
            pinInput.value = '';
            pinInput.focus();
            setStatus("Отключено", 'normal');
            clearInterval(timerInterval);
        }

        /* ─── СЕТЬ И АВТОРИЗАЦИЯ ─── */
        let isAuthenticating = false;

        function initConnection(pin, oneTimeLoginToken = null, totpCode = '', trustDevice = false) {
            isUserLoggedOut = false;
            let pendingLoginTok = (typeof oneTimeLoginToken === 'string' && oneTimeLoginToken.length === 64)
                ? oneTimeLoginToken.toLowerCase()
                : null;
            const pendingTotp = typeof totpCode === 'string' ? totpCode.trim() : '';
            const wantsTrustDevice = Boolean(trustDevice);
            clearTimeout(reconnectTimer);
            authError.textContent = "";
            authForm.classList.remove('shake');
            loginBtn.textContent = "Проверка...";
            loginBtn.disabled = true;
            setStatus("Авторизация...", 'normal');

            try {
                if (wsHeartbeatInterval) {
                    clearInterval(wsHeartbeatInterval);
                    wsHeartbeatInterval = null;
                }
                if (ws) {
                    ws.onclose = null;
                    ws.onerror = null;
                    ws.onmessage = null;
                    try { ws.close(); } catch(e) {}
                    ws = null;
                }
                const protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';
                ws = new WebSocket(`${protocol}//${location.host}/ws`);

                ws.onopen = () => {
                    // WebSocket Heartbeat / Keep-Alive (15s ping) + 35s pong watchdog for half-open mobile/NAT sockets
                    lastWsActivityAt = Date.now();
                    if (wsHeartbeatInterval) clearInterval(wsHeartbeatInterval);
                    wsHeartbeatInterval = setInterval(() => {
                        if (ws && ws.readyState === WebSocket.OPEN) {
                            if (Date.now() - lastWsActivityAt > 35000) {
                                console.warn('[WS] Pong watchdog timeout (>35s), closing stale socket');
                                try { ws.close(); } catch(e) {}
                                return;
                            }
                            try { ws.send(JSON.stringify({ type: "ping" })); } catch(e){}
                        }
                    }, 15000);

                    const savedSession = safeStorageGet('deskremote_pin');
                    const authPayload = {
                        type: "auth",
                        codec: getPreferredCodec(),
                        decoder_mode: (currentDecoderBackend !== 'video' && isWebCodecsSupported()) ? 'webcodecs' : 'video'
                    };
                    if (pendingLoginTok) {
                        authPayload.login_token = pendingLoginTok;
                        pendingLoginTok = null;
                    } else if (savedSession && pin === savedSession) {
                        authPayload.session_token = savedSession;
                    } else {
                        authPayload.pin = pin;
                        if (pendingTotp) authPayload.totp_code = pendingTotp;
                        if (wantsTrustDevice) authPayload.trust_device = true;
                    }
                    ws.send(JSON.stringify(authPayload));
                };

                ws.onmessage = async (e) => {
                    lastWsActivityAt = Date.now();
                    try {
                        const msg = JSON.parse(e.data);
                        if (msg.type === "pong" || msg.t === "pong") {
                            return;
                        }
                        if (msg.type === "auth_ok" || msg.t === "auth_ok") {
                            wsReconnectAttempt = 0;
                            isAuthenticating = false;
                            authError.textContent = "";
                            resetTotpChallengeUI();
                            if (msg.session_token) safeStorageSet('deskremote_pin', msg.session_token);
                            if (msg.device_claim && msg.session_token) {
                                claimTrustedDevice(msg.device_claim, msg.session_token);
                            }
                            if (msg.session_token) {
                                loadSecuritySettings(true);
                            }
                            if (msg.pin_change_required) {
                                const newPin = window.prompt('Это первый запуск. Задайте новый PIN из 6–16 цифр, чтобы открыть удалённый доступ:');
                                if (!newPin || /^\d{6,16}$/.test(newPin) === false) {
                                    safeStorageRemove('deskremote_pin');
                                    authError.textContent = 'Введите новый PIN из 6–16 цифр при подключении с этого компьютера.';
                                    if (ws) ws.close();
                                    return;
                                }
                                try {
                                    const changeResponse = await fetch('/api/auth/pin', {
                                        method: 'POST',
                                        headers: { 'Content-Type': 'application/json', 'X-PIN': msg.session_token },
                                        body: JSON.stringify({ new_pin: newPin })
                                    });
                                    if (!changeResponse.ok) throw new Error(await changeResponse.text());
                                } catch (changeError) {
                                    safeStorageRemove('deskremote_pin');
                                    authError.textContent = `Не удалось сменить PIN: ${changeError.message}`;
                                    if (ws) ws.close();
                                    return;
                                }
                            }
                            authModal.style.display = 'none';
                            window._firstFrameRendered = false;
                            showConnectingOverlay("Согласование WebRTC соединения...");
                            loginBtn.textContent = "Подключиться";
                            loginBtn.disabled = false;
                            setStatus("Согласование...", 'normal');
                            if (msg.codec) {
                                currentNegotiatedCodec = msg.codec;
                                updateCodecBadge();
                            }
                            if (msg.lan_https_url) {
                                serverLanHTTPSURL = msg.lan_https_url;
                            }
                            if (msg.lan_url) {
                                serverLanURL = msg.lan_url;
                            }
                            updateLanRecommendation();
                            if (msg.qos) {
                                const qosEl = document.getElementById('statQoS');
                                if (qosEl) qosEl.textContent = msg.qos;
                            }
                            if (Array.isArray(msg.ice_servers) && msg.ice_servers.length > 0) {
                                iceConfig.iceServers = msg.ice_servers;
                                if (pc && pc.setConfiguration) {
                                    try { pc.setConfiguration(getPeerConnectionConfig()); } catch(err){}
                                }
                            }
                            if (typeof msg.static_vfr === 'boolean') {
                                const vfrCb = document.getElementById('staticVfrCheckbox');
                                if (vfrCb) vfrCb.checked = msg.static_vfr;
                            }
                            if (msg.nat_info) {
                                hostNatInfo = msg.nat_info;
                                updateNatDiagnosticsUI();
                            }
                            if (Array.isArray(msg.monitors)) {
                                updateMonitorsState(msg.monitors, typeof msg.active_monitor === 'number' ? msg.active_monitor : 0);
                            }
                            setupWebRTC();
                            startSessionTimer();
                            return;
                        }
                        if (msg.type === "nat_info" || msg.t === "nat_info") {
                            if (msg.nat_info) {
                                hostNatInfo = msg.nat_info;
                                updateNatDiagnosticsUI();
                            }
                            return;
                        }
                        if (msg.type === "monitors" || msg.t === "monitors") {
                            updateMonitorsState(msg.monitors, msg.active_monitor);
                            const st = document.getElementById('monitorStatusHint');
                            if (st) st.textContent = '';
                            return;
                        }
                        if (msg.type === "monitor_error" || msg.t === "monitor_error") {
                            const errText = msg.error || 'Не удалось переключить монитор';
                            const st = document.getElementById('monitorStatusHint');
                            if (st) st.textContent = errText;
                            if (typeof showQualityToast === 'function') {
                                showQualityToast(errText, 'warning', 3500);
                            }
                            return;
                        }
                        if (msg.type === "totp_required" || msg.t === "totp_required") {
                            isAuthenticating = false;
                            if (wsHeartbeatInterval) {
                                clearInterval(wsHeartbeatInterval);
                                wsHeartbeatInterval = null;
                            }
                            if (ws) {
                                ws.onclose = null;
                                ws.onerror = null;
                                try { ws.close(); } catch(e) {}
                                ws = null;
                            }
                            showTotpChallengeUI(msg.message, Boolean(msg.error));
                            return;
                        }
                        if (msg.type === "session_expired" || msg.t === "session_expired") {
                            isAuthenticating = false;
                            resetTotpChallengeUI();
                            safeStorageRemove('deskremote_pin');
                            loginBtn.textContent = "Подключиться";
                            loginBtn.disabled = false;
                            authError.textContent = "";
                            if (ws) {
                                ws.onclose = null;
                                ws.onerror = null;
                                try { ws.close(); } catch(e) {}
                                ws = null;
                            }
                            if (pinInput) {
                                pinInput.value = "";
                                pinInput.focus();
                            }
                            setStatus("Введите PIN", 'normal');
                            return;
                        }
                        if (msg.type === "error" || msg.t === "error") {
                            isAuthenticating = false;
                            safeStorageRemove('deskremote_pin');
                            hideConnectingOverlay();
                            document.documentElement.classList.remove('stream-active');
            authModal.style.display = 'flex';
                            loginBtn.textContent = "Подключиться";
                            loginBtn.disabled = false;
                            authError.textContent = msg.message || "Неверный PIN-код";
                            authForm.classList.add('shake');
                            setTimeout(() => authForm.classList.remove('shake'), 500);
                            setStatus("Ошибка доступа", 'error');
                            return;
                        }
                        if (msg.type === "answer") {
                            if (pc) {
                                await pc.setRemoteDescription(new RTCSessionDescription({ type: 'answer', sdp: msg.sdp }));
                                isRemoteSet = true;
                                for (const cand of pendingCandidates) {
                                    try { await pc.addIceCandidate(new RTCIceCandidate(cand)); } catch(err){}
                                }
                                pendingCandidates = [];
                            }
                        } else if (msg.type === "candidate" && msg.candidate) {
                            if (!isRemoteSet || !pc || !pc.remoteDescription) {
                                pendingCandidates.push(msg.candidate);
                            } else {
                                try { await pc.addIceCandidate(new RTCIceCandidate(msg.candidate)); } catch(err){}
                            }
                        } else if (msg.type === "quality_applied" || msg.t === "quality_applied") {
                            setStatus(`Качество применено (${msg.res || ''} ${msg.fps ? msg.fps + ' FPS' : ''})`.trim());
                            applyLowLatencyToReceiver();
                            setTimeout(onQualityFrameRendered, 80);
                        } else if (msg.type === "quality_fallback" || msg.t === "quality_fallback") {
                            handleQualityFallback(msg.res, msg.fps, msg.error);
                        }
                    } catch (err) {
                        console.error('[WS] Error processing message:', err);
                    }
                };

                ws.onerror = () => {
                    isAuthenticating = false;
                    if (wsHeartbeatInterval) {
                        clearInterval(wsHeartbeatInterval);
                        wsHeartbeatInterval = null;
                    }
                    loginBtn.textContent = "Подключиться";
                    loginBtn.disabled = false;
                    if (authModal.style.display !== 'none') {
                        authError.textContent = "Не удалось подключиться к серверу";
                        authForm.classList.add('shake');
                        setTimeout(() => authForm.classList.remove('shake'), 500);
                    }
                    setStatus("Ошибка доступа", 'error');
                };

                ws.onclose = () => {
                    isAuthenticating = false;
                    if (wsHeartbeatInterval) {
                        clearInterval(wsHeartbeatInterval);
                        wsHeartbeatInterval = null;
                    }
                    loginBtn.textContent = "Подключиться";
                    loginBtn.disabled = false;
                    clearInterval(statsInterval);
                    resetTelemetryHUD();
                    if (authModal.style.display !== 'none') {
                        if (!authError.textContent) {
                            authError.textContent = "Сервер недоступен или соединение разорвано";
                        }
                        authForm.classList.add('shake');
                        setTimeout(() => authForm.classList.remove('shake'), 500);
                        setStatus("Ошибка доступа", 'error');
                    } else if (!isUserLoggedOut) {
                        clearIceRecoveryTimers();
                        const delay = calcWsReconnectDelay(wsReconnectAttempt++);
                        const delaySec = (delay / 1000).toFixed(1);
                        setStatus(`Связь потеряна. Повтор через ${delaySec} с...`, 'error');
                        clearTimeout(reconnectTimer);
                        reconnectTimer = setTimeout(() => {
                            if (!isUserLoggedOut && authModal.style.display === 'none') {
                                const p = safeStorageGet('deskremote_pin');
                                if (p) initConnection(p);
                            }
                        }, delay);
                    } else {
                        setStatus("Соединение закрыто", 'normal');
                    }
                };
            } catch (err) {
                isAuthenticating = false;
                loginBtn.textContent = "Подключиться";
                loginBtn.disabled = false;
                authError.textContent = "Ошибка: " + err.message;
                authForm.classList.add('shake');
                setTimeout(() => authForm.classList.remove('shake'), 500);
            }
        }

        function handleLogin() {
            if (isAuthenticating) return;
            const pin = pinInput.value.trim();
            if (pin) {
                isAuthenticating = true;
                // Разблокировка медиа-элементов в контексте жеста пользователя (iOS WebKit Autoplay Policy)
                const v = document.getElementById('remoteVideo');
                if (v) {
                    v.muted = true;
                    v.defaultMuted = true;
                    v.playsInline = true;
                    v.play().catch(() => {});
                }
                const a = document.getElementById('remoteAudio');
                if (a) {
                    a.play().catch(() => {});
                }
                try {
                    toggleFullScreen();
                } catch (e) {}
                const totpGroup = document.getElementById('totpFieldGroup');
                const totpInputEl = document.getElementById('totpInput');
                const trustCb = document.getElementById('trustDeviceCheckbox');
                const totpActive = Boolean(totpGroup && !totpGroup.hidden);
                const totpCode = totpActive && totpInputEl ? totpInputEl.value.replace(/\D/g, '') : '';
                if (totpActive && !/^\d{6}$/.test(totpCode)) {
                    isAuthenticating = false;
                    authError.textContent = "Введите 6-значный код из приложения-аутентификатора";
                    authForm.classList.add('shake');
                    setTimeout(() => authForm.classList.remove('shake'), 500);
                    if (totpInputEl) totpInputEl.focus();
                    return;
                }
                const trustDevice = Boolean(totpActive && trustCb && trustCb.checked);
                showConnectingOverlay(totpActive ? "Проверка кода 2FA..." : "Проверка PIN-кода...");
                initConnection(pin, null, totpCode, trustDevice);
            } else {
                authError.textContent = "Введите PIN-код";
                authForm.classList.add('shake');
                setTimeout(() => authForm.classList.remove('shake'), 500);
            }
        }
        window.handleLogin = handleLogin;

        authForm.addEventListener('submit', (e) => {
            e.preventDefault();
            handleLogin();
        });

        const loginHashMatch = location.hash.match(/^#login=([0-9a-fA-F]{64})$/);
        const savedPin = safeStorageGet('deskremote_pin');
        if (loginHashMatch) {
            const oneTimeToken = loginHashMatch[1].toLowerCase();
            try {
                history.replaceState(null, '', location.pathname + location.search);
            } catch (e) {
                location.hash = '';
            }
            showConnectingOverlay("Авторизация по одноразовой ссылке...");
            initConnection(null, oneTimeToken);
        } else if (savedPin) {
            initConnection(savedPin);
        }

        /* ─── АДАПТИВНЫЙ ДЖИТТЕР-БУФЕР (LAN 0 MS / WAN NACK-SAFE) ─── */
        let currentRouteMode = 'unknown'; // 'unknown' | 'lan' | 'wan'
        let lastAppliedJitterTargetMs = null;
        let lastSentJitterMode = null;
        let jitterBufferPref = 'adaptive'; // 'adaptive' | 'auto'
        try {
            const savedJb = localStorage.getItem('deskremote_jitter_mode');
            if (savedJb === 'auto' || savedJb === 'adaptive') {
                jitterBufferPref = savedJb;
            }
        } catch(e) {}

        function applyLowLatencyToReceiver(target) {
            if (!target) {
                if (pc && typeof pc.getReceivers === 'function') {
                    try {
                        pc.getReceivers().forEach(r => applyLowLatencyToReceiver(r));
                    } catch(e) {}
                }
                return;
            }
            const receiver = (target && target.receiver) ? target.receiver : target;
            if (!receiver) return;
            const kind = receiver.track ? receiver.track.kind : '';
            if (currentRouteMode === 'lan') {
                try {
                    if ('playoutDelayHint' in receiver) {
                        receiver.playoutDelayHint = 0;
                    }
                } catch(e) {}
                try {
                    if ('jitterBufferTarget' in receiver) {
                        receiver.jitterBufferTarget = 0;
                    }
                } catch(e) {}
                return;
            }
            if (currentRouteMode === 'wan' && kind === 'video' && jitterBufferPref !== 'auto') {
                const targetMs = (typeof lastAppliedJitterTargetMs === 'number') ? lastAppliedJitterTargetMs : 35;
                if ('jitterBufferTarget' in receiver) {
                    try { receiver.jitterBufferTarget = targetMs; } catch(e) {}
                    try { if ('playoutDelayHint' in receiver) receiver.playoutDelayHint = null; } catch(e) {}
                } else if ('playoutDelayHint' in receiver) {
                    try { receiver.playoutDelayHint = targetMs / 1000; } catch(e) {}
                }
                return;
            }
            // Route unknown (startup before stats), audio on WAN, or explicit 'auto' mode: keep browser adaptive buffering
            try { if ('playoutDelayHint' in receiver) receiver.playoutDelayHint = null; } catch(e) {}
            try { if ('jitterBufferTarget' in receiver) receiver.jitterBufferTarget = null; } catch(e) {}
        }

        function updateAdaptiveJitterBuffer(isTrueLan, rttMs, jitterMs) {
            const nextMode = isTrueLan ? 'lan' : 'wan';
            const modeChanged = (currentRouteMode !== nextMode);
            currentRouteMode = nextMode;

            if (nextMode === 'lan') {
                if (modeChanged || lastAppliedJitterTargetMs !== 0) {
                    lastAppliedJitterTargetMs = 0;
                    applyLowLatencyToReceiver();
                }
            } else {
                const nextTargetMs = (jitterBufferPref === 'auto')
                    ? null
                    : Math.max(25, Math.min(80, Math.round((jitterMs || 0) * 2 + (rttMs !== null && rttMs !== undefined ? rttMs : 30))));
                const deltaChanged = (nextTargetMs === null) !== (lastAppliedJitterTargetMs === null) ||
                    (nextTargetMs !== null && lastAppliedJitterTargetMs !== null && Math.abs(nextTargetMs - lastAppliedJitterTargetMs) >= 5);
                if (modeChanged || deltaChanged) {
                    lastAppliedJitterTargetMs = nextTargetMs;
                    applyLowLatencyToReceiver();
                }
            }

            if (lastSentJitterMode !== nextMode && controlChannel && controlChannel.readyState === 'open') {
                lastSentJitterMode = nextMode;
                sendInput({ t: 'jitter_mode', mode: nextMode });
            }
        }

        /* ─── WEBRTC ПОТОК ─── */
        async function setupWebRTC() {
            try {
                closePeerConnectionCleanly();
                currentRouteMode = 'unknown';
                lastAppliedJitterTargetMs = null;
                lastSentJitterMode = null;
                lastSentDecoderMode = null;
                const myPC = new RTCPeerConnection(getPeerConnectionConfig());
                pc = myPC;
                window.pc = myPC;

                pendingCandidates = [];
                isRemoteSet = false;

                myPC.ontrack = (event) => {
                    if (pc !== myPC) return;
                    console.log('[WebRTC] ontrack:', event.track.kind);
                    if (event.receiver) {
                        applyLowLatencyToReceiver(event.receiver);
                    }
                    if (event.transceiver) {
                        applyLowLatencyToReceiver(event.transceiver);
                    }
                    applyLowLatencyToReceiver();
                    if (event.track.kind === 'video') {
                        lastVideoTrackEvent = event;
                        window.remoteStream = (event.streams && event.streams[0]) ? event.streams[0] : new MediaStream([event.track]);

                        event.track.onunmute = () => {
                            console.log('[WebRTC] Video track unmuted, active');
                            if (currentDecoderBackend === 'video') {
                                const v = document.getElementById('remoteVideo');
                                if (v && v.paused) {
                                    v.play().then(() => hideResumeOverlay()).catch(() => {});
                                }
                            }
                        };

                        const canUseWebCodecs = isWebCodecsSupported(event.receiver);
                        const wantVideoFallback = (currentDecoderBackend === 'video');

                        if (!canUseWebCodecs || wantVideoFallback) {
                            console.log('[WebRTC] Активация HTML5 Video плеера (fallback / iOS)');
                            activateVideoFallback(event);
                            startTelemetryMonitoring();
                        } else {
                            // Launch WebCodecs low-latency pipeline directly from receiver
                            setupWebCodecsPipeline(event.receiver).then((supported) => {
                                if (!supported) {
                                    console.warn('[WebRTC] WebCodecs pipeline unsupported, falling back to HTML5 Video');
                                    activateVideoFallback(event, true);
                                }
                                startTelemetryMonitoring();
                            }).catch((err) => {
                                console.error('[WebRTC] WebCodecs pipeline error, falling back to HTML5 Video:', err);
                                activateVideoFallback(event, true);
                                startTelemetryMonitoring();
                            });
                        }
                    } else if (event.track.kind === 'audio') {
                        let audioEl = document.getElementById('remoteAudio');
                        if (!audioEl) {
                            audioEl = document.createElement('audio');
                            audioEl.id = 'remoteAudio';
                            audioEl.autoplay = true;
                            audioEl.playsInline = true;
                            audioEl.style.display = 'none';
                            document.body.appendChild(audioEl);
                        }
                        if (!audioEl._timeUpdateAttached) {
                            audioEl._timeUpdateAttached = true;
                            audioEl.addEventListener('timeupdate', () => {
                                if (audioEl.buffered && audioEl.buffered.length > 0) {
                                    const end = audioEl.buffered.end(audioEl.buffered.length - 1);
                                    const audioCatchupThreshold = (currentRouteMode === 'lan') ? 0.04 : 0.15;
                                    if (end - audioEl.currentTime > audioCatchupThreshold) {
                                        audioEl.currentTime = end;
                                    }
                                }
                            });
                        }
                        const aStream = (event.streams && event.streams[0]) ? event.streams[0] : new MediaStream([event.track]);
                        audioEl.srcObject = aStream;
                        audioEl.muted = !isAudioEnabled;
                        audioEl.volume = currentAudioVolume / 100;
                        if (isAudioEnabled) {
                            audioEl.play().catch(() => {});
                            const eq = document.getElementById('audioEqualizer');
                            if (eq && currentAudioVolume > 0) eq.style.display = 'inline-flex';
                        }
                        // Разблокировка аудио при первом жесте пользователя (Autoplay policy)
                        const unlockAudio = () => {
                            if (isAudioEnabled && audioEl.paused) {
                                audioEl.play().catch(() => {});
                            }
                        };
                        window.addEventListener('click', unlockAudio, { once: true });
                        window.addEventListener('touchstart', unlockAudio, { once: true });
                    }
                };

                myPC.onconnectionstatechange = () => {
                    if (pc !== myPC) return;
                    if (myPC.connectionState === 'connected') {
                        clearIceRecoveryTimers();
                        setStatus("В сети", 'connected');
                        updateConnectingStatus("Запуск видеопотока...");
                        requestKeyframe(true);
                        startTelemetryMonitoring();
                        acquireWakeLock();
                    } else if (myPC.connectionState === 'disconnected') {
                        setStatus("Переподключение сети...", 'error');
                        if (!iceDisconnectGraceTimer && !iceRestartInFlight) {
                            iceDisconnectGraceTimer = setTimeout(() => {
                                iceDisconnectGraceTimer = null;
                                if (pc === myPC && myPC.connectionState === 'disconnected' && !isUserLoggedOut) {
                                    triggerIceRestart();
                                }
                            }, 2000);
                        }
                    } else if (myPC.connectionState === 'failed') {
                        setStatus("Потеря связи...", 'error');
                        clearInterval(statsInterval);
                        resetTelemetryHUD();
                        releaseWakeLock();
                        if (!window._firstFrameRendered) {
                            showConnectingError("Не удалось установить прямое P2P-соединение. Если вы не в одной сети Wi-Fi, настройте TURN-сервер в config.json.");
                        }
                        if (!isUserLoggedOut) {
                            if (iceRestartInFlight) {
                                escalatePeerRecovery('ICE connection failed during restart');
                            } else {
                                triggerIceRestart();
                            }
                        }
                    }
                };

                mouseChannel = pc.createDataChannel("input-mouse", { ordered: false, maxRetransmits: 0 });
                mouseChannel.binaryType = "arraybuffer";
                controlChannel = pc.createDataChannel("control", { ordered: true });
                controlChannel.binaryType = "arraybuffer";
                controlChannel.onopen = () => {
                    if (pc !== myPC) return;
                    lastSentJitterMode = null;
                    lastSentDecoderMode = null;
                    bindInputEvents();
                    syncDecoderModeToServer(true);
                    sendInput({ t: "request_keyframe" });
                    sendInput({ t: "get_layout" });
                    sendInput({ t: "cursor", draw_mouse: isServerCursor });
                    sendInput({ t: "get_curtain" });
                    if (currentRouteMode === 'lan' || currentRouteMode === 'wan') {
                        lastSentJitterMode = currentRouteMode;
                        sendInput({ t: "jitter_mode", mode: currentRouteMode });
                    }
                };
                controlChannel.onmessage = (event) => {
                    if (pc !== myPC) return;
                    try {
                        const msg = JSON.parse(event.data);
                        if (msg.t === 'stream_metrics') {
                            currentStreamMetrics = msg;
                            lastStreamMetricsAt = Date.now();
                        } else if (msg.t === 'layout' && (msg.lang === 'en' || msg.lang === 'ru')) {
                            if (currentLang !== msg.lang) {
                                currentLang = msg.lang;
                                updateLangUI();
                                renderVirtualKeyboard();
                                setStatus(currentLang === 'ru' ? 'Раскладка: РУС' : 'Layout: ENG');
                            }
                        } else if (msg.t === 'curtain' || msg.type === 'curtain') {
                            const screenActive = msg.screen !== undefined ? Boolean(msg.screen) : Boolean(msg.enabled);
                            const inputActive = msg.input !== undefined ? Boolean(msg.input) : Boolean(msg.enabled);
                            updateCurtainUI(screenActive, inputActive);
                            if (msg.error) {
                                showQualityToast(`Режим скрытности: ${msg.error}`, 'warning', 4000);
                            }
                        } else if (msg.t === 'quality_applied' || msg.type === 'quality_applied') {
                            setStatus(`Качество применено (${msg.res || ''} ${msg.fps ? msg.fps + ' FPS' : ''})`.trim());
                            applyLowLatencyToReceiver();
                            setTimeout(onQualityFrameRendered, 80);
                        } else if (msg.t === 'quality_fallback' || msg.type === 'quality_fallback') {
                            handleQualityFallback(msg.res, msg.fps, msg.error);
                        } else if (msg.t === 'monitors' || msg.type === 'monitors') {
                            updateMonitorsState(msg.monitors, msg.active_monitor);
                            const st = document.getElementById('monitorStatusHint');
                            if (st) st.textContent = '';
                        } else if (msg.t === 'monitor_error' || msg.type === 'monitor_error') {
                            const errText = msg.error || 'Не удалось переключить монитор';
                            const st = document.getElementById('monitorStatusHint');
                            if (st) st.textContent = errText;
                            if (typeof showQualityToast === 'function') {
                                showQualityToast(errText, 'warning', 3500);
                            }
                        }
                    } catch(e) {}
                };

                myPC.onicecandidate = (e) => {
                    if (pc !== myPC) return;
                    if (e.candidate && ws && ws.readyState === WebSocket.OPEN) {
                        ws.send(JSON.stringify({ type: "candidate", candidate: e.candidate.toJSON() }));
                    }
                };

                const videoTransceiver = pc.addTransceiver('video', { direction: 'recvonly' });
                const audioTransceiver = pc.addTransceiver('audio', { direction: 'recvonly' });
                applyLowLatencyToReceiver(videoTransceiver);
                applyLowLatencyToReceiver(audioTransceiver);
                applyLowLatencyToReceiver();

                const offer = await myPC.createOffer();
                if (pc !== myPC) return;
                await myPC.setLocalDescription(offer);
                if (pc === myPC && ws && ws.readyState === WebSocket.OPEN) {
                    ws.send(JSON.stringify({ type: "offer", sdp: offer.sdp }));
                }
            } catch (err) {
                setStatus("Ошибка WebRTC: " + err.message, 'error');
            }
        }

        let fpsHistory = [];
        let lastBytesReceived = 0;
        let totalSessionBytes = 0;
        let currentBitrateBps = 0;
        let currentBitrateMbps = 0;
        let currentJitterMs = null;
        let currentPacketsLost = 0;
        let currentFramesDropped = 0;
        let lastTotalDecodeTime = 0;
        let lastFramesDecoded = 0;
        let lastTotalVideoFrames = 0;
        let currentExactDecodeMs = null;
        let currentExactRtt = null;
        let currentJitterBufferMs = null;
        let currentPacketLossPct = null;
        let telemetryDecodeFresh = false;
        let telemetryDecodeOutputFresh = false;
        let telemetryJitterBufferFresh = false;
        let currentStreamMetrics = null;
        let lastStreamMetricsAt = 0;
        let lastInboundPacketsReceived = null;
        let lastInboundPacketsLost = null;
        let lastJitterBufferDelay = null;
        let lastJitterBufferEmitted = null;
        function resetTelemetryHUD() {
            const latencyBadge = document.getElementById('latencyBadge');
            if (latencyBadge) { latencyBadge.style.display = 'none'; latencyBadge.textContent = '-- ms'; }
            const bitrateBadge = document.getElementById('bitrateBadge');
            if (bitrateBadge) { bitrateBadge.style.display = 'none'; bitrateBadge.textContent = '-- Mbps'; }
            const fpsBadge = document.getElementById('fpsBadge');
            if (fpsBadge) { fpsBadge.style.display = 'none'; fpsBadge.textContent = '-- FPS'; }
            const resBadge = document.getElementById('resBadge');
            if (resBadge) { resBadge.style.display = 'none'; resBadge.textContent = '--'; }

            remoteCanvasWidth = 0;
            remoteCanvasHeight = 0;
            currentExactRtt = null;
            currentExactDecodeMs = null;
            currentJitterBufferMs = null;
            currentPacketLossPct = null;
            telemetryDecodeFresh = false;
            telemetryDecodeOutputFresh = false;
            telemetryJitterBufferFresh = false;
            currentStreamMetrics = null;
            lastStreamMetricsAt = 0;
            lastInboundPacketsReceived = null;
            lastInboundPacketsLost = null;
            lastJitterBufferDelay = null;
            lastJitterBufferEmitted = null;
            lastStatsCheck = 0;
            lastWCDecodedFrames = 0;
            lastFramesDecoded = 0;
            lastTotalDecodeTime = 0;
            lastTotalVideoFrames = 0;
            lastFrameArrivedTime = performance.now();
            Object.values(telemetryHistory).forEach(samples => samples.length = 0);
            autoAdaptState.goodIntervals = 0;
            autoAdaptState.badIntervals = 0;
            autoAdaptState.smoothedRtt = null;
            autoAdaptState.smoothedLossPct = null;
            autoAdaptState.lastTransitionAt = 0;
            autoAdaptState.stabilityScore = 100;
            currentBitrateBps = 0;
            currentBitrateMbps = 0;
            lastBytesReceived = 0;
            totalSessionBytes = 0;
            fpsHistory = [];

            // Reset Sparkline history and SVG paths
            sparklineHistory.length = 0;
            const rttValEl = document.getElementById('sparklineValRtt');
            if (rttValEl) rttValEl.textContent = '-- ms';
            const brValEl = document.getElementById('sparklineValBitrate');
            if (brValEl) brValEl.textContent = '-- Mbps';
            const rttLine = document.getElementById('sparklineRttLine');
            if (rttLine) rttLine.setAttribute('d', '');
            const rttArea = document.getElementById('sparklineRttArea');
            if (rttArea) rttArea.setAttribute('d', '');
            const brLine = document.getElementById('sparklineBitrateLine');
            if (brLine) brLine.setAttribute('d', '');
            const brArea = document.getElementById('sparklineBitrateArea');
            if (brArea) brArea.setAttribute('d', '');

            const statPing = document.getElementById('statPing');
            if (statPing) statPing.textContent = '-- ms';
            const statFps = document.getElementById('statFps');
            if (statFps) statFps.textContent = '-- FPS';
            const statBitrate = document.getElementById('statBitrate');
            if (statBitrate) statBitrate.textContent = '-- Mbps';
            const statRxDetail = document.getElementById('statReceivedBitrateDetail');
            if (statRxDetail) statRxDetail.textContent = '-- Mbps';
            const statRes = document.getElementById('statResolution');
            if (statRes) statRes.textContent = '--';
            const statDecode = document.getElementById('statDecodeTime');
            if (statDecode) statDecode.textContent = '-- ms';
            const networkPercentiles = document.getElementById('statNetworkPercentiles');
            if (networkPercentiles) networkPercentiles.textContent = 'RTT -- / -- ms · буфер -- / -- ms';
            const decodePercentiles = document.getElementById('statDecodePercentiles');
            if (decodePercentiles) decodePercentiles.textContent = '-- / -- ms';
            const renderPipelinePercentiles = document.getElementById('statRenderPipelinePercentiles');
            if (renderPipelinePercentiles) renderPipelinePercentiles.textContent = '-- / -- ms';
            const packetLossRate = document.getElementById('statPacketLossRate');
            if (packetLossRate) packetLossRate.textContent = '--%';
            const encoderProfile = document.getElementById('statEncoderProfile');
            if (encoderProfile) encoderProfile.textContent = 'Ожидание данных';
            const serverPipeline = document.getElementById('statServerPipeline');
            if (serverPipeline) serverPipeline.textContent = '-- / -- ms · -- ms';
            const pipeTotal = document.getElementById('pipelineTotalBadge');
            if (pipeTotal) pipeTotal.textContent = 'p50: -- ms · p95: -- ms';
            const segSrv = document.getElementById('pipeSegServer');
            if (segSrv) segSrv.style.width = '25%';
            const segNet = document.getElementById('pipeSegNetwork');
            if (segNet) segNet.style.width = '25%';
            const segDec = document.getElementById('pipeSegDecode');
            if (segDec) segDec.style.width = '25%';
            const segRend = document.getElementById('pipeSegRender');
            if (segRend) segRend.style.width = '25%';
            const pipeValSrv = document.getElementById('pipeValServer');
            if (pipeValSrv) pipeValSrv.textContent = '-- ms';
            const pipeValNet = document.getElementById('pipeValNetwork');
            if (pipeValNet) pipeValNet.textContent = '-- ms';
            const pipeValDec = document.getElementById('pipeValDecode');
            if (pipeValDec) pipeValDec.textContent = '-- ms';
            const pipeValRend = document.getElementById('pipeValRender');
            if (pipeValRend) pipeValRend.textContent = '-- ms';
            const bottleneckVal = document.getElementById('pipelineBottleneckVal');
            if (bottleneckVal) {
                bottleneckVal.textContent = 'Определение...';
                bottleneckVal.style.color = 'var(--text-muted)';
            }
            const statEncHealth = document.getElementById('statEncoderHealth');
            if (statEncHealth) statEncHealth.textContent = 'Определение...';
            const statEncQueue = document.getElementById('statEncoderQueue');
            if (statEncQueue) statEncQueue.textContent = '--';
        }

        let hostNatInfo = null;
        let clientNatInfo = { type: 'unknown', hasIPv6: false };
        let lastActiveRouteLabel = '';

        function updateNatDiagnosticsUI() {
            const natEl = document.getElementById('statNatType');
            const warnEl = document.getElementById('natWarningRow');
            if (natEl) {
                natEl.textContent = `Хост: ${formatNatTypeLabel(hostNatInfo)} · Клиент: ${formatNatTypeLabel(clientNatInfo)}`;
            }
            if (warnEl) {
                const h = hostNatInfo ? hostNatInfo.type : 'unknown';
                const c = clientNatInfo ? clientNatInfo.type : 'unknown';
                let hint = '';
                if (h === 'udp_blocked' || c === 'udp_blocked') {
                    hint = '⚠️ UDP заблокирован файрволом. Настройте TURN over TLS (порт 443) в разделе «Туннель и TURN».';
                } else if (h === 'symmetric' && c === 'symmetric') {
                    hint = '⚠️ Symmetric + Symmetric NAT: прямой IPv4 P2P невозможен. Включите IPv6 или настройте TURN over TLS (443).';
                } else if (h === 'symmetric' && c === 'restricted_mdns') {
                    hint = 'ℹ️ Хост за Symmetric NAT (браузер скрыл локальные кандидаты mDNS). При сбоях подключения укажите TURN over TLS (443).';
                }
                if (hint) {
                    warnEl.textContent = hint;
                    warnEl.style.display = 'flex';
                } else {
                    warnEl.textContent = '';
                    warnEl.style.display = 'none';
                }
            }
        }

        function updateDiagnostics({ isLan, now }) {
            const diagIcon = document.getElementById('diagStatusIcon');
            const diagTitle = document.getElementById('diagStatusTitle');
            const diagDesc = document.getElementById('diagStatusDesc');
            const nodeWS = document.getElementById('nodeWS');
            const nodeICE = document.getElementById('nodeICE');
            const nodeStream = document.getElementById('nodeStream');
            const nodeDecoder = document.getElementById('nodeDecoder');
            const nodeInput = document.getElementById('nodeInput');

            let wsOk = false, iceOk = false, streamOk = false, decoderOk = false, inputOk = false;
            let wsMsg = '', iceMsg = '', streamMsg = '', decoderMsg = '', inputMsg = '';
            let isFatal = false;
            let isWarning = false;

            // 1. Сигнальный WebSocket
            if (!ws || ws.readyState === WebSocket.CLOSED) {
                if (nodeWS) nodeWS.className = 'diag-node node-err';
                wsMsg = 'Сигнальный сокет разорван (Cloudflare Tunnel или сеть упали). Идет переподключение...';
                isFatal = true;
            } else if (ws.readyState === WebSocket.CONNECTING) {
                if (nodeWS) nodeWS.className = 'diag-node node-warn';
                wsMsg = 'Согласование сигнального сокета...';
                isWarning = true;
            } else {
                if (nodeWS) nodeWS.className = 'diag-node node-ok';
                wsOk = true;
                wsMsg = 'Сигнальный сокет активен (Keep-Alive 15с)';
            }

            // 2. Транспорт WebRTC ICE
            const iceState = pc ? pc.iceConnectionState : 'none';
            const connState = pc ? pc.connectionState : 'none';
            if (!pc || iceState === 'failed' || connState === 'failed') {
                if (nodeICE) nodeICE.className = 'diag-node node-err';
                iceMsg = 'Сбой ICE: невозможно пробить NAT (UDP заблокирован роутером/брандмауэром)';
                isFatal = true;
            } else if (iceState === 'disconnected' || connState === 'disconnected') {
                if (nodeICE) nodeICE.className = 'diag-node node-warn';
                iceMsg = 'Потеря WebRTC пакетов: сетевой маршрут разорван, поиск путей...';
                isWarning = true;
            } else if (iceState === 'checking' || connState === 'connecting') {
                if (nodeICE) nodeICE.className = 'diag-node node-warn';
                iceMsg = 'Проверка кандидатов STUN/P2P...';
                isWarning = true;
            } else {
                if (nodeICE) nodeICE.className = 'diag-node node-ok';
                iceOk = true;
                if (currentExactRtt !== null && currentExactRtt > 250) {
                    iceMsg = `WebRTC активен, но пинг высокий (${currentExactRtt.toFixed(0)} мс). Рекомендуется Эко-режим (720p 30 FPS)`;
                    if (nodeICE) nodeICE.className = 'diag-node node-warn';
                    isWarning = true;
                } else {
                    iceMsg = isLan
                        ? `${lastActiveRouteLabel || 'Direct LAN P2P'} (пинг ~1 мс)`
                        : `WebRTC маршрут активен (${lastActiveRouteLabel || 'Direct WAN P2P'})`;
                }
            }

            // 3. Захват экрана и энкодер FFmpeg (Watchdog зависаний; static-aware для VFR)
            const timeSinceLastFrame = now - lastFrameArrivedTime;
            const isStaticVfrActive = Boolean(
                currentStreamMetrics &&
                currentStreamMetrics.active &&
                currentStreamMetrics.dup_frames === false &&
                lastStreamMetricsAt > 0 &&
                (now - lastStreamMetricsAt) < 3500
            );
            if (pc && (pc.connectionState === 'connected' || pc.iceConnectionState === 'connected')) {
                if (isStaticVfrActive && timeSinceLastFrame > 1500) {
                    if (nodeStream) nodeStream.className = 'diag-node node-ok';
                    streamOk = true;
                    streamMsg = 'Статичный экран (VFR): передача приостановлена для экономии трафика';
                } else {
                    if (timeSinceLastFrame > 1500) {
                        requestKeyframe();
                    }
                    if (timeSinceLastFrame > 5500) {
                        if (nodeStream) nodeStream.className = 'diag-node node-err';
                        streamMsg = `Кадры не поступают ${(timeSinceLastFrame / 1000).toFixed(1)}с: завис энкодер FFmpeg или заблокирован экран (UAC/D3D11)`;
                        isFatal = true;
                        requestKeyframe();
                    } else if (timeSinceLastFrame > 2500) {
                        if (nodeStream) nodeStream.className = 'diag-node node-warn';
                        streamMsg = `Задержка кадров ${(timeSinceLastFrame / 1000).toFixed(1)}с: отправлен повторный запрос IDR ключевого кадра`;
                        isWarning = true;
                        requestKeyframe();
                    } else {
                        if (nodeStream) nodeStream.className = 'diag-node node-ok';
                        streamOk = true;
                        streamMsg = 'Кадры захватываются и кодируются штатно';
                    }
                }
            } else {
                if (nodeStream) nodeStream.className = 'diag-node node-warn';
                streamMsg = 'Ожидание установки WebRTC соединения';
            }

            // 4. Клиентский декодер
            if (currentDecoderBackend === 'video') {
                const v = document.getElementById('remoteVideo');
                if (v && v.paused && !v.ended) {
                    if (nodeDecoder) nodeDecoder.className = 'diag-node node-warn';
                    decoderMsg = 'HTML5 Video ожидает жеста пользователя для воспроизведения';
                    isWarning = true;
                } else {
                    if (nodeDecoder) nodeDecoder.className = 'diag-node node-ok';
                    decoderOk = true;
                    decoderMsg = 'HTML5 Video аппаратный плеер активен';
                }
            } else {
                if (workerLastError) {
                    if (nodeDecoder) nodeDecoder.className = 'diag-node node-err';
                    decoderMsg = 'Сбой декодера: ' + workerLastError;
                    isFatal = true;
                } else if (renderWorker) {
                    if (nodeDecoder) nodeDecoder.className = 'diag-node node-ok';
                    decoderOk = true;
                    decoderMsg = currentDecoderBackend === 'webgpu' ? 'WebCodecs + WebGPU Zero-Copy' : 'WebCodecs + WebGL 2.0 Worker';
                } else {
                    if (nodeDecoder) nodeDecoder.className = 'diag-node node-warn';
                    decoderMsg = 'Инициализация WebCodecs пайплайна...';
                }
            }

            // 5. Каналы ввода DataChannel (control: reliable, input-mouse: unreliable)
            const ctrlOpen = controlChannel && controlChannel.readyState === 'open';
            const mouseOpen = mouseChannel && mouseChannel.readyState === 'open';
            if (ctrlOpen) {
                if (nodeInput) nodeInput.className = 'diag-node node-ok';
                inputOk = true;
                inputMsg = mouseOpen
                    ? 'DataChannel открыты (control: надёжный, input-mouse: без задержек)'
                    : 'Канал control открыт (мышь временно идёт через надёжный канал)';
            } else {
                if (nodeInput) nodeInput.className = 'diag-node node-err';
                inputMsg = 'Канал ввода закрыт: управление мышью и клавиатурой заблокировано';
                if (pc && pc.connectionState === 'connected') isFatal = true;
            }

            // Итоговая диагностика в заголовке
            if (diagIcon && diagTitle && diagDesc) {
                if (isFatal) {
                    diagIcon.textContent = '🔴';
                    diagTitle.textContent = 'Обнаружен сбой соединения';
                    diagDesc.textContent = !wsOk ? wsMsg : (!iceOk ? iceMsg : (!streamOk ? streamMsg : (!inputOk ? inputMsg : decoderMsg)));
                } else if (isWarning) {
                    diagIcon.textContent = '🟡';
                    diagTitle.textContent = 'Предупреждение: нестабильность потока';
                    diagDesc.textContent = !streamOk ? streamMsg : (!wsOk ? wsMsg : (!iceOk ? iceMsg : decoderMsg));
                } else {
                    diagIcon.textContent = '🟢';
                    diagTitle.textContent = 'Все системы работают в штатном режиме';
                    diagDesc.textContent = `${lastActiveRouteLabel || (isLan ? 'Direct LAN P2P' : 'Direct WAN P2P')}: видеопоток и ввод стабильны. ${decoderMsg}.`;
                }
            }

            return { isFatal, isWarning };
        }

        function startTelemetryMonitoring() {
            clearInterval(statsInterval);
            fpsHistory = [];
            statsInterval = setInterval(async () => {
                if (!pc || pc.connectionState !== 'connected') return;
                try {
                    if (controlChannel && controlChannel.readyState === 'open') {
                        sendInput({ t: 'get_stream_metrics' });
                    }

                    const stats = await pc.getStats();
                    let exactFps = 0;
                    let isLan = false;
                    let isRelay = false;
                    let isWanP2p = false;
                    let transportSelectedPairId = null;
                    let fallbackCandidatePair = null;
                    const now = performance.now();

                    // 1. Calculate WebCodecs FPS from Worker frame counter
                    if (lastStatsCheck > 0) {
                        const timeDiff = (now - lastStatsCheck) / 1000;
                        const frameDiff = wcDecodedFrames - lastWCDecodedFrames;
                        if (timeDiff > 0 && frameDiff >= 0) {
                            exactFps = frameDiff / timeDiff;
                            if (frameDiff > 0) {
                                lastFrameArrivedTime = now;
                            }
                        }
                    }
                    lastWCDecodedFrames = wcDecodedFrames;

                    stats.forEach(report => {
                        if (report.type === 'inbound-rtp' && report.kind === 'video') {
                            if (report.frameWidth !== undefined && report.frameHeight !== undefined && report.frameWidth > 0 && report.frameHeight > 0) {
                                if (remoteCanvasWidth !== report.frameWidth || remoteCanvasHeight !== report.frameHeight) {
                                    remoteCanvasWidth = report.frameWidth;
                                    remoteCanvasHeight = report.frameHeight;
                                    updateResolutionBadge();
                                }
                            }
                            if (report.bytesReceived !== undefined) {
                                if (lastStatsCheck > 0 && lastBytesReceived > 0) {
                                    const timeDiff = (now - lastStatsCheck) / 1000;
                                    const byteDiff = report.bytesReceived - lastBytesReceived;
                                    if (timeDiff > 0 && byteDiff >= 0) {
                                        currentBitrateBps = (byteDiff * 8) / timeDiff;
                                        currentBitrateMbps = currentBitrateBps / 1000000;
                                    }
                                }
                                totalSessionBytes = report.bytesReceived;
                                lastBytesReceived = report.bytesReceived;
                            }
                            if (report.jitter !== undefined) {
                                currentJitterMs = report.jitter * 1000;
                            }
                            if (report.packetsLost !== undefined) {
                                currentPacketsLost = report.packetsLost;
                            }
                            if (report.packetsReceived !== undefined && report.packetsLost !== undefined) {
                                const received = report.packetsReceived;
                                const lost = report.packetsLost;
                                if (lastInboundPacketsReceived !== null && lastInboundPacketsLost !== null) {
                                    const receivedDelta = Math.max(0, received - lastInboundPacketsReceived);
                                    const lostDelta = Math.max(0, lost - lastInboundPacketsLost);
                                    const packetDelta = receivedDelta + lostDelta;
                                    if (packetDelta > 0) {
                                        currentPacketLossPct = (lostDelta / packetDelta) * 100;
                                        addTelemetrySample('packetLoss', currentPacketLossPct);
                                    }
                                }
                                lastInboundPacketsReceived = received;
                                lastInboundPacketsLost = lost;
                            }
                            if (report.jitterBufferDelay !== undefined && report.jitterBufferEmittedCount !== undefined) {
                                const delay = report.jitterBufferDelay;
                                const emitted = report.jitterBufferEmittedCount;
                                if (lastJitterBufferDelay !== null && lastJitterBufferEmitted !== null) {
                                    const delayDelta = delay - lastJitterBufferDelay;
                                    const emittedDelta = emitted - lastJitterBufferEmitted;
                                    if (delayDelta >= 0 && emittedDelta > 0) {
                                        currentJitterBufferMs = (delayDelta / emittedDelta) * 1000;
                                        telemetryJitterBufferFresh = true;
                                    }
                                }
                                lastJitterBufferDelay = delay;
                                lastJitterBufferEmitted = emitted;
                            }
                            if (report.framesDropped !== undefined) {
                                currentFramesDropped = report.framesDropped;
                            }
                            if (report.framesPerSecond !== undefined && report.framesPerSecond > 0) {
                                if (exactFps === 0) exactFps = report.framesPerSecond;
                            }
                            if (report.totalDecodeTime !== undefined && report.framesDecoded !== undefined) {
                                if (lastTotalDecodeTime > 0 && lastFramesDecoded > 0) {
                                    const dt = report.totalDecodeTime - lastTotalDecodeTime;
                                    const df = report.framesDecoded - lastFramesDecoded;
                                    if (df > 0 && dt >= 0) {
                                        currentExactDecodeMs = (dt / df) * 1000;
                                        telemetryDecodeFresh = true;
                                        lastFrameArrivedTime = now;
                                    }
                                }
                                lastTotalDecodeTime = report.totalDecodeTime;
                                lastFramesDecoded = report.framesDecoded;
                            }
                        }
                        if (report.type === 'transport' && report.selectedCandidatePairId) {
                            transportSelectedPairId = report.selectedCandidatePairId;
                        }
                        if (report.type === 'candidate-pair' && (report.state === 'succeeded' || report.nominated || report.selected)) {
                            if (!fallbackCandidatePair || (report.nominated && report.state === 'succeeded')) {
                                fallbackCandidatePair = report;
                            }
                        }
                    });

                    const report = (transportSelectedPairId && stats.get && stats.get(transportSelectedPairId)) || fallbackCandidatePair;
                    if (report) {
                        if (report.currentRoundTripTime !== undefined) {
                            currentExactRtt = report.currentRoundTripTime * 1000;
                        }
                        const localCand = (report.localCandidateId && stats.get) ? stats.get(report.localCandidateId) : null;
                        const remoteCand = (report.remoteCandidateId && stats.get) ? stats.get(report.remoteCandidateId) : null;
                        let bothHostPrivate = false;
                        if (localCand && remoteCand) {
                            if (localCand.candidateType === 'relay' || remoteCand.candidateType === 'relay') {
                                isRelay = true;
                                isLan = false;
                            } else if (localCand.candidateType === 'host' && remoteCand.candidateType === 'host') {
                                const localAddr = localCand.address || localCand.ip || '';
                                const remoteAddr = remoteCand.address || remoteCand.ip || '';
                                bothHostPrivate = isPrivateOrLocalAddress(localAddr) && isPrivateOrLocalAddress(remoteAddr);
                                isLan = bothHostPrivate;
                                if (!bothHostPrivate) {
                                    isWanP2p = true;
                                }
                            } else if (localCand.candidateType === 'srflx' || remoteCand.candidateType === 'srflx' ||
                                       localCand.candidateType === 'prflx' || remoteCand.candidateType === 'prflx') {
                                isWanP2p = true;
                                isLan = false;
                            }
                        }
                        // Strict LAN gate: protect global IPv6 WAN P2P and high-latency VPN/Tailscale from 0 ms buffering
                        if (!isRelay && currentExactRtt !== null) {
                            if (currentExactRtt <= 5) {
                                isLan = true;
                            } else {
                                isLan = false;
                                if (!isWanP2p) isWanP2p = true;
                            }
                        }
                        updateAdaptiveJitterBuffer(isLan, currentExactRtt, currentJitterMs);
                        lastActiveRouteLabel = formatActiveRouteLabel({ isLan, isRelay, isWanP2p, localCand, remoteCand });
                    } else {
                        lastActiveRouteLabel = 'Подключение (ICE)...';
                    }
                    clientNatInfo = classifyClientNATFromStats(stats);

                    if (currentExactRtt !== null) addTelemetrySample('rtt', currentExactRtt);
                    if (currentJitterBufferMs !== null && telemetryJitterBufferFresh) addTelemetrySample('jitterBuffer', currentJitterBufferMs);
                    if (currentExactDecodeMs !== null && telemetryDecodeFresh) addTelemetrySample('decode', currentExactDecodeMs);
                    if (currentExactDecodeMs !== null && telemetryDecodeOutputFresh) addTelemetrySample('decodeOutput', currentExactDecodeMs);
                    telemetryJitterBufferFresh = false;
                    telemetryDecodeFresh = false;
                    telemetryDecodeOutputFresh = false;

                    // Stage 1 Pipeline samples:
                    const captureEncodeVal = currentStreamMetrics && Number.isFinite(currentStreamMetrics.capture_encode_p50_ms) && currentStreamMetrics.capture_encode_p50_ms > 0
                        ? currentStreamMetrics.capture_encode_p50_ms
                        : (1000 / (currentStreamMetrics && currentStreamMetrics.fps ? currentStreamMetrics.fps : (currentSettingFps || 60)));
                    addTelemetrySample('captureEncode', captureEncodeVal);

                    const netTransitVal = (currentExactRtt !== null ? (currentExactRtt / 2) : 0) + (currentJitterBufferMs !== null ? currentJitterBufferMs : 0);
                    if (currentExactRtt !== null) {
                        addTelemetrySample('networkTransit', netTransitVal);
                    }

                    const renderVal = telemetryPercentiles('decodeOutput') ? telemetryPercentiles('decodeOutput').p50 : 1.0;
                    addTelemetrySample('clientRender', renderVal);

                    const decodeVal = currentExactDecodeMs !== null ? currentExactDecodeMs : (telemetryPercentiles('decode') ? telemetryPercentiles('decode').p50 : 0);
                    const totalVal = captureEncodeVal + netTransitVal + decodeVal + renderVal;
                    if (totalVal > 0) {
                        addTelemetrySample('totalE2E', totalVal);
                    }

                    // HTML5 Video fallback frame and dimension measurement
                    if (exactFps === 0 && remoteVideo && typeof remoteVideo.getVideoPlaybackQuality === 'function') {
                        const quality = remoteVideo.getVideoPlaybackQuality();
                        if (quality && quality.totalVideoFrames !== undefined) {
                            if (lastTotalVideoFrames > 0 && lastStatsCheck > 0) {
                                const timeDiff = (now - lastStatsCheck) / 1000;
                                const frameDiff = quality.totalVideoFrames - lastTotalVideoFrames;
                                if (timeDiff > 0 && frameDiff >= 0) {
                                    exactFps = frameDiff / timeDiff;
                                }
                            }
                            lastTotalVideoFrames = quality.totalVideoFrames;
                        }
                    }
                    if (remoteVideo && remoteVideo.videoWidth > 0 && remoteVideo.videoHeight > 0) {
                        if (remoteCanvasWidth === 0) {
                            remoteCanvasWidth = remoteVideo.videoWidth;
                            remoteCanvasHeight = remoteVideo.videoHeight;
                            updateResolutionBadge();
                        }
                    }

                    lastStatsCheck = now;

                    // 1. The server profile is authoritative once it arrives. The
                    // local matrix remains a startup fallback before the first reply.
                    const configuredTargetKbps = calculateTargetBitrateKbps(currentSettingRes, currentSettingFps);
                    const targetKbps = currentStreamMetrics && Number.isFinite(currentStreamMetrics.target_bitrate_kbps) && currentStreamMetrics.target_bitrate_kbps > 0
                        ? currentStreamMetrics.target_bitrate_kbps
                        : configuredTargetKbps;
                    const targetBitrateStr = (targetKbps >= 1000) 
                        ? (targetKbps / 1000).toFixed(2) + ' Mbps' 
                        : targetKbps + ' kbps';

                    let receivedBitrateStr = '-- Mbps';
                    if (currentBitrateBps > 0) {
                        if (currentBitrateBps >= 1000000) {
                            receivedBitrateStr = (currentBitrateBps / 1000000).toFixed(2) + ' Mbps';
                        } else {
                            receivedBitrateStr = (currentBitrateBps / 1000).toFixed(0) + ' kbps';
                        }
                    } else if (pc && pc.connectionState === 'connected' && (lastBytesReceived > 0 || totalSessionBytes > 0)) {
                        receivedBitrateStr = '0 kbps';
                    }

                    // 2. Precise Latency, Jitter & Decode Time formatting
                    const rttStr = currentExactRtt !== null ? (currentExactRtt.toFixed(1) + ' ms') : '-- ms';
                    const jitterStr = currentJitterMs !== null ? (currentJitterMs.toFixed(1) + ' ms') : '-- ms';
                    const decodeStr = currentExactDecodeMs !== null 
                        ? (currentExactDecodeMs.toFixed(1) + ' ms') 
                        : '-- ms';

                    // 3. Precise FPS calculation (smoothing over last 4 frames)
                    let smoothedFps = exactFps;
                    fpsHistory.push(exactFps);
                    if (fpsHistory.length > 4) fpsHistory.shift();
                    smoothedFps = fpsHistory.reduce((a, b) => a + b, 0) / fpsHistory.length;
                    const fpsStr = (pc && pc.connectionState === 'connected') 
                        ? (smoothedFps.toFixed(1) + ' FPS') 
                        : '-- FPS';

                    // 4. Update HUD badges
                    if (latencyBadge) {
                        if (pc && pc.connectionState === 'connected' && currentExactRtt !== null) {
                            latencyBadge.style.display = 'inline-block';
                            latencyBadge.textContent = rttStr;
                            latencyBadge.classList.remove('latency-good', 'latency-warn', 'latency-bad');
                            if (currentExactRtt <= 30) {
                                latencyBadge.classList.add('latency-good');
                                latencyBadge.title = `Задержка: ${rttStr} (Отлично)`;
                            } else if (currentExactRtt <= 80) {
                                latencyBadge.classList.add('latency-warn');
                                latencyBadge.title = `Задержка: ${rttStr} (Удовлетворительно)`;
                            } else {
                                latencyBadge.classList.add('latency-bad');
                                latencyBadge.title = `Высокая задержка (${rttStr})! Рекомендуется включить Эко-режим (720p 30 FPS) в Настройках`;
                            }
                        } else if (pc && pc.connectionState === 'connected') {
                            latencyBadge.style.display = 'inline-block';
                            latencyBadge.textContent = '-- ms';
                        } else {
                            latencyBadge.style.display = 'none';
                        }
                    }

                    const bitrateBadge = document.getElementById('bitrateBadge');
                    if (bitrateBadge) {
                        if (pc && pc.connectionState === 'connected' && (lastBytesReceived > 0 || totalSessionBytes > 0)) {
                            bitrateBadge.textContent = receivedBitrateStr;
                            bitrateBadge.style.display = 'inline-block';
                        } else {
                            bitrateBadge.style.display = 'none';
                        }
                    }

                    const fpsBadge = document.getElementById('fpsBadge');
                    if (fpsBadge) {
                        if (pc && pc.connectionState === 'connected') {
                            fpsBadge.textContent = fpsStr;
                            fpsBadge.style.display = 'inline-block';
                            fpsBadge.title = smoothedFps <= 15 ? 'Адаптивный FPS: Статика (экономия трафика до 90%)' : `Частота кадров: ${fpsStr}`;
                        } else {
                            fpsBadge.style.display = 'none';
                        }
                    }

                    updateResolutionBadge();

                    // 5. Run Deep Diagnostics state machine
                    const { isFatal, isWarning } = updateDiagnostics({ isLan, now });

                    // 6. Network health indicator on bottom LIVE badge
                    const liveBadge = document.querySelector('.live-badge');
                    if (liveBadge) {
                        liveBadge.classList.remove('health-good', 'health-warning', 'health-bad');
                        if (isFatal || (currentExactRtt !== null && (currentExactRtt > 80 || currentPacketsLost > 25))) {
                            liveBadge.classList.add('health-bad');
                        } else if (isWarning || (currentExactRtt !== null && currentExactRtt > 35)) {
                            liveBadge.classList.add('health-warning');
                        } else {
                            liveBadge.classList.add('health-good');
                        }
                    }

                    // Push rolling 30s Sparkline sample
                    const curBitrateMbps = (currentBitrateBps > 0) ? (currentBitrateBps / 1000000) : 0;
                    pushTelemetrySparklineSample(currentExactRtt !== null ? currentExactRtt : 0, curBitrateMbps);

                    // 7. Update full Telemetry Card (#statsCard) only while visible to prevent idle DOM churn
                    if (activeCardId === 'statsCard') {
                    updateTelemetrySparkline();
                    const statBitrate = document.getElementById('statBitrate');
                    if (statBitrate) statBitrate.textContent = receivedBitrateStr;
                    const statTarget = document.getElementById('statTargetBitrate');
                    if (statTarget) statTarget.textContent = 'Цель: ' + targetBitrateStr;
                    const statTargetDetail = document.getElementById('statTargetBitrateDetail');
                    if (statTargetDetail) {
                        const targetFps = currentStreamMetrics && currentStreamMetrics.fps ? currentStreamMetrics.fps : currentSettingFps;
                        statTargetDetail.textContent = targetBitrateStr + ` (${targetFps || 60} FPS)`;
                    }
                    const statRxDetail = document.getElementById('statReceivedBitrateDetail');
                    if (statRxDetail) statRxDetail.textContent = receivedBitrateStr;

                    const statPing = document.getElementById('statPing');
                    if (statPing) statPing.textContent = rttStr;
                    const statJitter = document.getElementById('statJitter');
                    if (statJitter) statJitter.textContent = `Джиттер: ${jitterStr} | Декод: ${decodeStr}`;
                    const statDecodeTime = document.getElementById('statDecodeTime');
                    if (statDecodeTime) {
                        const decName = currentDecoderBackend === 'webgpu' ? 'WebGPU Zero-Copy' : (currentDecoderBackend === 'webgl2' ? 'WebGL 2.0' : 'HTML5 Video');
                        statDecodeTime.textContent = `${decodeStr} (${decName})`;
                    }
                    const networkPercentiles = document.getElementById('statNetworkPercentiles');
                    if (networkPercentiles) {
                        networkPercentiles.textContent = `RTT ${formatPercentiles('rtt')} · буфер ${formatPercentiles('jitterBuffer')}`;
                    }
                    const decodePercentiles = document.getElementById('statDecodePercentiles');
                    if (decodePercentiles) decodePercentiles.textContent = formatPercentiles('decode');
                    const renderPipelinePercentiles = document.getElementById('statRenderPipelinePercentiles');
                    if (renderPipelinePercentiles) {
                        renderPipelinePercentiles.textContent = formatPercentiles('decodeOutput');
                        renderPipelinePercentiles.title = 'Интервал от передачи кадра в WebCodecs до callback готового кадра и команды render-submit; не измеряет физическое отображение пикселей экраном.';
                    }
                    const packetLossRate = document.getElementById('statPacketLossRate');
                    if (packetLossRate) {
                        packetLossRate.textContent = currentPacketLossPct !== null ? `${currentPacketLossPct.toFixed(2)}%` : '--%';
                        packetLossRate.title = telemetryPercentiles('packetLoss')
                            ? `p50 / p95: ${formatPercentiles('packetLoss', '%')}`
                            : 'Скорость потерь рассчитывается по приращению счетчиков WebRTC';
                    }
                    const encoderProfile = document.getElementById('statEncoderProfile');
                    const serverPipeline = document.getElementById('statServerPipeline');
                    if (encoderProfile && currentStreamMetrics) {
                        const profile = currentStreamMetrics;
                        const active = profile.active ? '' : ' (неактивен)';
                        const encoderName = profile.encoder_name || profile.encoder || 'энкодер не определён';
                        const target = Number.isFinite(profile.target_bitrate_kbps) ? `${profile.target_bitrate_kbps} kbps` : '--';
                        const networkEstimate = Number.isFinite(profile.dynamic_estimate_kbps) && profile.dynamic_estimate_kbps > 0
                            ? ` · GCC ${profile.dynamic_estimate_kbps} kbps` : '';
                        encoderProfile.textContent = `${encoderName}${active} · ${profile.width || '--'}×${profile.height || '--'} @ ${profile.fps || '--'} FPS · цель ${target}${networkEstimate}`;
                        encoderProfile.title = `${profile.capture_method || 'источник не указан'} · ${profile.codec || '--'} · preset ${profile.preset || '--'} · max ${profile.maxrate_kbps || '--'} kbps · VBV ${profile.vbv_buffer_kbps || '--'} kbps · zero-copy ${profile.zero_copy ? 'on' : 'off'}. Цель — параметры запущенного FFmpeg; GCC — текущая оценка сети, это разные значения.`;
                    }
                    if (serverPipeline && currentStreamMetrics) {
                        const profile = currentStreamMetrics;
                        const cadence = profile.output_samples > 0
                            ? Number(profile.ffmpeg_output_interval_p50_ms || 0).toFixed(1) + ' / ' + Number(profile.ffmpeg_output_interval_p95_ms || 0).toFixed(1) + ' ms'
                            : '-- / -- ms';
                        const writeP95 = profile.output_samples > 0 ? Number(profile.track_write_p95_ms || 0).toFixed(2) + ' ms' : '-- ms';
                        serverPipeline.textContent = `${cadence} · ${writeP95}`;
                        serverPipeline.title = 'Интервал между готовыми кадрами на выходе FFmpeg включает захват и кодирование; это cadence, а не задержка одного кадра. Время записи охватывает обработку кадра и fan-out по активным трекам, но не является сетевой задержкой.';
                    }

                    // Stage 1 Pipeline Breakdown (Glass-to-Glass)
                    const pCapEnc = telemetryPercentiles('captureEncode');
                    const pNet = telemetryPercentiles('networkTransit');
                    const pDec = telemetryPercentiles('decode');
                    const pRend = telemetryPercentiles('clientRender');
                    const pTotal = telemetryPercentiles('totalE2E');

                    const vCapEnc = pCapEnc ? pCapEnc.p50 : captureEncodeVal;
                    const vNet = pNet ? pNet.p50 : netTransitVal;
                    const vDec = pDec ? pDec.p50 : (currentExactDecodeMs || 0);
                    const vRend = pRend ? pRend.p50 : renderVal;
                    const sumV = Math.max(1, vCapEnc + vNet + vDec + vRend);

                    const pipeTotalBadge = document.getElementById('pipelineTotalBadge');
                    if (pipeTotalBadge) {
                        pipeTotalBadge.textContent = pTotal
                            ? `p50: ${pTotal.p50.toFixed(1)} ms · p95: ${pTotal.p95.toFixed(1)} ms`
                            : `p50: ${sumV.toFixed(1)} ms · p95: -- ms`;
                    }

                    const segServer = document.getElementById('pipeSegServer');
                    if (segServer) {
                        const pct = Math.max(5, (vCapEnc / sumV) * 100);
                        segServer.style.width = pct.toFixed(1) + '%';
                        segServer.title = `Сервер (захват и энкодер): ${vCapEnc.toFixed(1)} ms (${pct.toFixed(0)}%)`;
                    }
                    const segNet = document.getElementById('pipeSegNetwork');
                    if (segNet) {
                        const pct = Math.max(5, (vNet / sumV) * 100);
                        segNet.style.width = pct.toFixed(1) + '%';
                        segNet.title = `Сеть (RTT/2 + джиттер-буфер): ${vNet.toFixed(1)} ms (${pct.toFixed(0)}%)`;
                    }
                    const segDec = document.getElementById('pipeSegDecode');
                    if (segDec) {
                        const pct = Math.max(5, (vDec / sumV) * 100);
                        segDec.style.width = pct.toFixed(1) + '%';
                        segDec.title = `Декодер клиента: ${vDec.toFixed(1)} ms (${pct.toFixed(0)}%)`;
                    }
                    const segRend = document.getElementById('pipeSegRender');
                    if (segRend) {
                        const pct = Math.max(5, (vRend / sumV) * 100);
                        segRend.style.width = pct.toFixed(1) + '%';
                        segRend.title = `Отображение на экране: ${vRend.toFixed(1)} ms (${pct.toFixed(0)}%)`;
                    }

                    const pipeValServer = document.getElementById('pipeValServer');
                    if (pipeValServer) pipeValServer.textContent = vCapEnc.toFixed(1) + ' ms';
                    const pipeValNet = document.getElementById('pipeValNetwork');
                    if (pipeValNet) pipeValNet.textContent = vNet.toFixed(1) + ' ms';
                    const pipeValDecode = document.getElementById('pipeValDecode');
                    if (pipeValDecode) pipeValDecode.textContent = vDec.toFixed(1) + ' ms';
                    const pipeValRender = document.getElementById('pipeValRender');
                    if (pipeValRender) pipeValRender.textContent = vRend.toFixed(1) + ' ms';

                    // Bottleneck detection
                    const bottleneckVal = document.getElementById('pipelineBottleneckVal');
                    if (bottleneckVal) {
                        if (vNet / sumV >= 0.55 && vNet > 40) {
                            bottleneckVal.textContent = `Сеть (${(vNet / sumV * 100).toFixed(0)}% задержки: RTT/буфер)`;
                            bottleneckVal.style.color = '#fb7185';
                        } else if (vCapEnc / sumV >= 0.55 && vCapEnc > 40) {
                            bottleneckVal.textContent = `Серверный энкодер (${(vCapEnc / sumV * 100).toFixed(0)}% задержки)`;
                            bottleneckVal.style.color = '#fb7185';
                        } else if (vDec / sumV >= 0.50 && vDec > 25) {
                            bottleneckVal.textContent = `Клиентский декодер (${(vDec / sumV * 100).toFixed(0)}% задержки)`;
                            bottleneckVal.style.color = '#f59e0b';
                        } else {
                            bottleneckVal.textContent = 'Конвейер сбалансирован (минимальная задержка)';
                            bottleneckVal.style.color = '#34d399';
                        }
                    }

                    // Encoder runtime health & queue
                    const statEncHealth = document.getElementById('statEncoderHealth');
                    const statEncQueue = document.getElementById('statEncoderQueue');
                    if (currentStreamMetrics) {
                        const m = currentStreamMetrics;
                        if (statEncHealth) {
                            const isHw = Boolean(m.is_hardware);
                            const encName = m.encoder_name || m.encoder || 'FFmpeg';
                            const drops = m.encoder_drop_frames || 0;
                            const dropStr = drops > 0 ? `, ${drops} дропов` : ', 0 дропов';
                            if (isHw) {
                                statEncHealth.innerHTML = `<span style="color:#34d399; font-weight:600;">[Hardware] ${encName}</span>${dropStr}`;
                            } else {
                                statEncHealth.innerHTML = `<span style="color:#f59e0b; font-weight:600;">[Software CPU] ${encName}</span>${dropStr}`;
                            }
                        }
                        if (statEncQueue) {
                            const speed = Number.isFinite(m.encoder_speed) && m.encoder_speed > 0 ? m.encoder_speed : 1.0;
                            const actualFps = Number.isFinite(m.encoder_actual_fps) && m.encoder_actual_fps > 0 ? m.encoder_actual_fps.toFixed(1) : (m.dup_frames === false ? '0.0' : (m.fps || 60));
                            const lag = Number.isFinite(m.encoder_queue_lag_ms) ? m.encoder_queue_lag_ms : 0;
                            const isVfrIdle = Boolean(m.active && m.dup_frames === false && (m.static_idle || (now - lastFrameArrivedTime) > 1000));
                            if (isVfrIdle) {
                                statEncQueue.innerHTML = `<span style="color:#34d399; font-weight:600;">VFR статика (${actualFps} FPS) · экономия трафика</span>`;
                            } else if (speed < 0.95 || lag > 50) {
                                statEncQueue.innerHTML = `<span style="color:#fb7185; font-weight:600;">${speed.toFixed(2)}x (${actualFps} FPS) · Отставание: ${lag.toFixed(0)} ms!</span>`;
                            } else {
                                statEncQueue.innerHTML = `<span style="color:#34d399;">${speed.toFixed(2)}x (${actualFps} FPS) · Без отставания (&lt;1 кадра)</span>`;
                            }
                        }
                    }

                    const statFps = document.getElementById('statFps');
                    if (statFps) statFps.textContent = fpsStr;
                    const statFpsTarget = document.getElementById('statFpsTarget');
                    if (statFpsTarget) statFpsTarget.textContent = 'Цель: ' + (currentSettingFps ? Number(currentSettingFps).toFixed(1) : '60.0') + ' FPS';

                    const statLoss = document.getElementById('statPacketLoss');
                    if (statLoss) statLoss.textContent = currentPacketsLost;
                    const statDrops = document.getElementById('statFramesDropped');
                    if (statDrops) statDrops.textContent = 'Дроп кадров: ' + currentFramesDropped;
                    const statRes = document.getElementById('statResolution');
                    if (statRes) {
                        const actualW = (remoteCanvasWidth > 0) ? remoteCanvasWidth : (remoteVideo && remoteVideo.videoWidth > 0 ? remoteVideo.videoWidth : 0);
                        const actualH = (remoteCanvasHeight > 0) ? remoteCanvasHeight : (remoteVideo && remoteVideo.videoHeight > 0 ? remoteVideo.videoHeight : 0);
                        if (actualW > 0 && actualH > 0) {
                            const realResStr = `${actualW}×${actualH}`;
                            const label = getResolutionLabel(actualW, actualH);
                            const labelSuffix = label ? ` (${label})` : '';
                            const reqStr = (currentSettingRes || '').replace('x', '×');
                            if (reqStr && reqStr !== realResStr) {
                                statRes.textContent = `${realResStr}${labelSuffix} (запрос: ${reqStr})`;
                            } else {
                                statRes.textContent = `${realResStr}${labelSuffix}`;
                            }
                        } else {
                            statRes.textContent = '--';
                        }
                    }
                    const statNet = document.getElementById('statNetworkType');
                    if (statNet) {
                        statNet.textContent = lastActiveRouteLabel || 'Подключение (ICE)...';
                    }
                    updateNatDiagnosticsUI();
                    updateLanRecommendation();

                    const statTotal = document.getElementById('statTotalBytes');
                    if (statTotal) statTotal.textContent = formatBytes(totalSessionBytes);
                    const statSess = document.getElementById('statSessionTime');
                    if (statSess && sessionTimer) statSess.textContent = sessionTimer.textContent;

                    const statsHealth = document.getElementById('statsHealthBadge');
                    if (statsHealth) {
                        if (isFatal) {
                            statsHealth.textContent = 'Сбой';
                            statsHealth.style.background = 'rgba(239, 68, 68, 0.2)';
                            statsHealth.style.color = '#fca5a5';
                            statsHealth.style.borderColor = 'rgba(239, 68, 68, 0.35)';
                        } else if (isWarning || (currentExactRtt !== null && (currentExactRtt > 80 || currentPacketsLost > 25))) {
                            statsHealth.textContent = 'Нестабильное';
                            statsHealth.style.background = 'rgba(239, 68, 68, 0.2)';
                            statsHealth.style.color = '#fca5a5';
                            statsHealth.style.borderColor = 'rgba(239, 68, 68, 0.35)';
                        } else if (currentExactRtt !== null && currentExactRtt > 35) {
                            statsHealth.textContent = 'Нормальное';
                            statsHealth.style.background = 'rgba(245, 158, 11, 0.2)';
                            statsHealth.style.color = '#fcd34d';
                            statsHealth.style.borderColor = 'rgba(245, 158, 11, 0.35)';
                        } else {
                            statsHealth.textContent = 'Отличное';
                            statsHealth.style.background = 'rgba(16, 185, 129, 0.2)';
                            statsHealth.style.color = '#34d399';
                            statsHealth.style.borderColor = 'rgba(16, 185, 129, 0.35)';
                        }
                    }
                    } // end if (activeCardId === 'statsCard')

                    updateDecoderBadge();

                    // 8. Auto-Adaptation evaluator (if preset === 'auto')
                    evaluateAutoAdaptation(currentExactRtt, currentJitterMs, currentPacketLossPct, isLan);
                } catch(e) {}
            }, 1000);
        }


        function getMouseSendChannel() {
            if (mouseChannel && mouseChannel.readyState === "open") return mouseChannel;
            if (controlChannel && controlChannel.readyState === "open") return controlChannel;
            return null;
        }

        function getControlSendChannel() {
            if (controlChannel && controlChannel.readyState === "open") return controlChannel;
            return null;
        }

        function sendInput(data) {
            if (window.__inputListener) {
                try { window.__inputListener(data); } catch(e) {}
            }

            if (data && typeof data === 'object') {
                switch (data.t) {
                    case 'mm': {
                        const ch = getMouseSendChannel();
                        if (!ch) return;
                        if (typeof data.x === 'number' && typeof data.y === 'number') {
                            ch.send(encodeMouseMove(data.x, data.y, remoteCanvasWidth, remoteCanvasHeight));
                            return;
                        }
                        break;
                    }
                    case 'md': {
                        const ch = getControlSendChannel();
                        if (!ch) return;
                        ch.send(encodeMouseButton(true, data.b, data.x, data.y, remoteCanvasWidth, remoteCanvasHeight));
                        return;
                    }
                    case 'mu': {
                        const ch = getControlSendChannel();
                        if (!ch) return;
                        ch.send(encodeMouseButton(false, data.b, data.x, data.y, remoteCanvasWidth, remoteCanvasHeight));
                        return;
                    }
                    case 'mw': {
                        const ch = getControlSendChannel();
                        if (!ch) return;
                        ch.send(encodeMouseWheel(data.wheel));
                        return;
                    }
                    case 'mrel': {
                        const ch = getMouseSendChannel();
                        if (!ch) return;
                        ch.send(encodeMouseRelative(data.dx, data.dy));
                        return;
                    }
                }
            }
            const ctrl = getControlSendChannel();
            if (!ctrl) return;
            ctrl.send(JSON.stringify(data));
        }
        window.sendInput = sendInput;

        let lastKeyframeRequestTime = 0;
        function requestKeyframe() {
            const force = arguments[0] === true;
            const now = performance.now();
            if (!force && (now - lastKeyframeRequestTime < 1500)) {
                return;
            }
            lastKeyframeRequestTime = now;
            sendInput({ t: "request_keyframe" });
            if (ws && ws.readyState === WebSocket.OPEN) {
                ws.send(JSON.stringify({ type: "request_keyframe" }));
            }
        }
        window.requestKeyframe = requestKeyframe;

        let serverLanURL = null;
        let serverLanHTTPSURL = null;

        function updateLanRecommendation() {
            const row = document.getElementById('lanRecommendationRow');
            const link = document.getElementById('lanDirectLink');
            if (!row || !link) return;
            const targetURL = serverLanHTTPSURL || serverLanURL;
            if (!targetURL) return;

            const isTunnel = location.hostname.endsWith('trycloudflare.com');
            const isLocalOrigin = location.hostname === 'localhost' || location.hostname === '127.0.0.1' || location.origin === targetURL || location.origin === serverLanURL;

            if (isTunnel || (!isLocalOrigin && (currentRtt === null || currentRtt > 15))) {
                link.href = targetURL;
                link.textContent = targetURL;
                row.style.display = 'flex';
            } else {
                row.style.display = 'none';
            }
        }

        function copyLanLink(e) {
            if (e) e.stopPropagation();
            const targetURL = serverLanHTTPSURL || serverLanURL;
            if (!targetURL) return;
            if (navigator.clipboard && navigator.clipboard.writeText) {
                navigator.clipboard.writeText(targetURL).then(() => {
                    setStatus('LAN адрес скопирован в буфер!');
                }).catch(() => {});
            }
        }

        let cachedSurfaceEl = null;
        let cachedSurfaceRect = null;
        let surfaceRectObserver = null;

        function invalidateSurfaceRectCache() {
            cachedSurfaceRect = null;
        }
        window.addEventListener('resize', invalidateSurfaceRectCache, { passive: true });
        document.addEventListener('fullscreenchange', invalidateSurfaceRectCache);
        if (typeof ResizeObserver === 'function') {
            surfaceRectObserver = new ResizeObserver(invalidateSurfaceRectCache);
        }

        function getActiveSurface() {
            if (currentDecoderBackend === 'video' && remoteVideo && !remoteVideo.classList.contains('surface-hidden') && remoteVideo.style.display !== 'none') {
                return remoteVideo;
            }
            return canvas || remoteVideo;
        }

        function getNormalizedCoords(e) {
            const surface = getActiveSurface();
            if (surface !== cachedSurfaceEl) {
                if (surfaceRectObserver && cachedSurfaceEl) {
                    try { surfaceRectObserver.unobserve(cachedSurfaceEl); } catch(err) {}
                }
                cachedSurfaceEl = surface;
                cachedSurfaceRect = null;
                if (surfaceRectObserver && surface) {
                    try { surfaceRectObserver.observe(surface); } catch(err) {}
                }
            }
            if (!cachedSurfaceRect && surface) {
                cachedSurfaceRect = surface.getBoundingClientRect();
            }
            const rect = cachedSurfaceRect || { width: window.innerWidth, height: window.innerHeight, left: 0, top: 0 };
            const surfW = (surface === remoteVideo && remoteVideo.videoWidth > 0) ? remoteVideo.videoWidth : (remoteCanvasWidth || 1920);
            const surfH = (surface === remoteVideo && remoteVideo.videoHeight > 0) ? remoteVideo.videoHeight : (remoteCanvasHeight || 1080);
            const videoRatio = surfW / surfH;
            const elementRatio = rect.width / rect.height;
            let renderW = rect.width, renderH = rect.height, offsetX = 0, offsetY = 0;

            if (elementRatio > videoRatio) {
                renderW = rect.height * videoRatio;
                offsetX = (rect.width - renderW) / 2;
            } else {
                renderH = rect.width / videoRatio;
                offsetY = (rect.height - renderH) / 2;
            }

            const clientX = e.clientX !== undefined ? e.clientX : (e.touches && e.touches[0] ? e.touches[0].clientX : 0);
            const clientY = e.clientY !== undefined ? e.clientY : (e.touches && e.touches[0] ? e.touches[0].clientY : 0);

            if (renderW <= 0 || renderH <= 0) {
                return { x: 0.5, y: 0.5, rawX: clientX, rawY: clientY, oob: true };
            }

            const clickX = clientX - rect.left - offsetX;
            const clickY = clientY - rect.top - offsetY;

            const oob = clickX < 0 || clickX > renderW || clickY < 0 || clickY > renderH;

            const normX = Math.max(0, Math.min(1, clickX / renderW));
            const normY = Math.max(0, Math.min(1, clickY / renderH));

            return {
                x: isNaN(normX) ? 0.5 : normX,
                y: isNaN(normY) ? 0.5 : normY,
                rawX: clientX,
                rawY: clientY,
                oob: oob
            };
        }

        /* ─── ВЫСОКОЧАСТОТНЫЙ ДИСПЕТЧЕР МЫШИ (HIGH-FREQUENCY INPUT DISPATCH) ─── */
        let lastMouseDispatchTime = 0;
        let mouseDispatchTimer = null;
        let pendingMouseCoords = null;

        function dispatchMouseMove(coords) {
            if (!coords || coords.oob) return;
            const now = performance.now();
            const elapsed = now - lastMouseDispatchTime;

            if (elapsed >= MOUSE_DISPATCH_INTERVAL_MS) {
                if (mouseDispatchTimer) {
                    clearTimeout(mouseDispatchTimer);
                    mouseDispatchTimer = null;
                }
                lastMouseDispatchTime = now;
                pendingMouseCoords = null;
                sendInput({ t: "mm", x: coords.x, y: coords.y });
            } else {
                pendingMouseCoords = coords;
                if (!mouseDispatchTimer) {
                    mouseDispatchTimer = setTimeout(() => {
                        mouseDispatchTimer = null;
                        if (pendingMouseCoords) {
                            lastMouseDispatchTime = performance.now();
                            sendInput({ t: "mm", x: pendingMouseCoords.x, y: pendingMouseCoords.y });
                            pendingMouseCoords = null;
                        }
                    }, Math.max(1, MOUSE_DISPATCH_INTERVAL_MS - elapsed));
                }
            }
        }

        /* ═══════════════════════════════════════════════════════════════════
           МУЛЬТИТАЧ-ЖЕСТЫ (NATIVE MULTI-TOUCH GESTURES ENGINE)
           - 1 палец: Клик / Драг / Долгий тап (ПКМ) / Двойной тап (Сброс зума)
           - 2 пальца: Pinch-to-Zoom (1.0x – 4.0x) + Pan
           - 2 пальца: Кинетический скролл с инерцией (Mac/iOS Momentum Scroll)
           - 2 пальца: Быстрый тап (ПКМ / Контекстное меню)
           - 3 пальца: Свайп Вверх (Win+Tab), Вниз (Win+D), Влево/Вправо (Вирт. столы)
           ═══════════════════════════════════════════════════════════════════ */
        let currentZoom = 1.0;
        let currentPanX = 0;
        let currentPanY = 0;
        const videoWrapperEl = document.getElementById('videoWrapper');
        const zoomBadgeEl = document.getElementById('zoomBadge');
        const zoomBadgeTextEl = document.getElementById('zoomBadgeText');

        function applyZoomTransform(animate = false) {
            if (!videoWrapperEl) return;
            if (animate) {
                videoWrapperEl.style.transition = 'transform 0.22s cubic-bezier(0.16, 1, 0.3, 1)';
            } else {
                videoWrapperEl.style.transition = 'none';
            }
            videoWrapperEl.style.transform = `translate(${currentPanX}px, ${currentPanY}px) scale(${currentZoom})`;
            invalidateSurfaceRectCache();

            if (zoomBadgeEl && zoomBadgeTextEl) {
                if (currentZoom > 1.05) {
                    zoomBadgeTextEl.textContent = `🔍 ${currentZoom.toFixed(1)}x`;
                    zoomBadgeEl.style.display = 'flex';
                } else {
                    zoomBadgeEl.style.display = 'none';
                }
            }
        }

        function clampPan() {
            if (currentZoom <= 1.0) {
                currentPanX = 0;
                currentPanY = 0;
                return;
            }
            const W = window.innerWidth;
            const H = window.innerHeight;
            const minPanX = W * (1 - currentZoom);
            const maxPanX = 0;
            const minPanY = H * (1 - currentZoom);
            const maxPanY = 0;
            currentPanX = Math.min(maxPanX, Math.max(minPanX, currentPanX));
            currentPanY = Math.min(maxPanY, Math.max(minPanY, currentPanY));
        }

        function resetZoom() {
            currentZoom = 1.0;
            currentPanX = 0;
            currentPanY = 0;
            applyZoomTransform(true);
            if (navigator.vibrate) navigator.vibrate(20);
        }
        window.resetZoom = resetZoom;
        window.applyZoomTransform = applyZoomTransform;

        // Кинетическая инерция скролла (Momentum Scroll)
        let kineticInertiaRaf = null;
        function stopKineticScroll() {
            if (kineticInertiaRaf) {
                cancelAnimationFrame(kineticInertiaRaf);
                kineticInertiaRaf = null;
            }
        }

        function startKineticScroll(initialVel) {
            stopKineticScroll();
            let velocity = initialVel;
            let accum = 0;
            const SCROLL_STEP = 24;
            let lastTime = performance.now();

            function step(now) {
                const dt = Math.min(32, Math.max(1, now - lastTime));
                lastTime = now;

                // Экспоненциальное затухание скорости трением (~0.91 за 16 мс)
                const friction = Math.pow(0.91, dt / 16);
                velocity *= friction;

                accum += velocity * (dt / 16);
                if (Math.abs(accum) >= SCROLL_STEP) {
                    const ticks = Math.trunc(accum / SCROLL_STEP);
                    accum -= ticks * SCROLL_STEP;
                    sendInput({ t: "mw", wheel: ticks > 0 ? 1 : -1 });
                }

                if (Math.abs(velocity) > 0.4) {
                    kineticInertiaRaf = requestAnimationFrame(step);
                } else {
                    kineticInertiaRaf = null;
                }
            }
            kineticInertiaRaf = requestAnimationFrame(step);
        }

        function bindInputEvents() {
            const surfaces = [canvas, remoteVideo].filter(Boolean);
            if (surfaces.length === 0) return;

            let lastTouchEndTime = 0;

            surfaces.forEach(surface => {
                if (surface._inputBound) return;
                surface._inputBound = true;
                // Мышь (ПК): приоритет pointerrawupdate (суб-vsync), fallback на mousemove
                const handleSurfacePointerMove = (e) => {
                    if (e.pointerType && e.pointerType !== 'mouse') return;
                    const isLocked = document.pointerLockElement === surface || document.mozPointerLockElement === surface;
                    if (window.isGameMode && isLocked) {
                        return; // В режиме Pointer Lock перемещения мыши отправляются как mrel
                    }
                    const coords = getNormalizedCoords(e);
                    dispatchMouseMove(coords);
                };
                if (window.isSecureContext && 'onpointerrawupdate' in window) {
                    surface.addEventListener('pointerrawupdate', handleSurfacePointerMove, { passive: true });
                } else {
                    surface.addEventListener('mousemove', handleSurfacePointerMove, { passive: true });
                }

                surface.addEventListener('mousedown', (e) => {
                    if (performance.now() - lastTouchEndTime < 650) return;
                    if (activeCardId) {
                        closeActiveCard();
                        return;
                    }
                    const coords = getNormalizedCoords(e);
                    if (coords.oob) return; // Prevent clicking outside video bounds
                    showTouchRipple(coords.rawX, coords.rawY, e.button === 2);
                    sendInput({ t: "md", b: e.button, x: coords.x, y: coords.y });
                });

                surface.addEventListener('mouseup', (e) => {
                    if (performance.now() - lastTouchEndTime < 650) return;
                    if (activeCardId) return;
                    const coords = getNormalizedCoords(e);
                    sendInput({ t: "mu", b: e.button, x: coords.x, y: coords.y });
                });
                surface.addEventListener('contextmenu', (e) => e.preventDefault());
                surface.addEventListener('wheel', (e) => {
                    e.preventDefault();
                    sendInput({ t: "mw", wheel: e.deltaY < 0 ? 1 : -1 });
                }, { passive: false });

                // Сенсорное управление: Native Multi-Touch Engine
                // 1 палец (Клик / Драг / Долгий тап)
                let touchStartX = 0, touchStartY = 0;
                let isTouchDragging = false;
                let isLongPressTriggered = false;
                let longPressTimer = null;
                let isValidTouchStart = false;
                let lastSingleTapTime = 0;
                let lastSingleTapX = 0;
                let lastSingleTapY = 0;

                // 2 пальца (Pinch-to-Zoom, Pan, Kinetic Scroll, 2-Finger Tap RMB)
                let twoTouchStartTime = 0;
                let twoTouchStartDist = 0;
                let twoTouchLastDist = 0;
                let twoTouchStartMidX = 0;
                let twoTouchStartMidY = 0;
                let twoTouchLastMidX = 0;
                let twoTouchLastMidY = 0;
                let twoTouchMode = null; // null | 'pinch' | 'scroll'
                let twoTouchMoved = false;
                let lastScrollTime = 0;
                let scrollVelocityY = 0;
                let scrollDeltaAccumY = 0;

                // 3 пальца (Системные свайпы Windows)
                let threeTouchStartX = 0;
                let threeTouchStartY = 0;
                let threeGestureTriggered = false;

                surface.addEventListener('touchstart', (e) => {
                    stopKineticScroll();
                    if (activeCardId) {
                        closeActiveCard();
                        e.preventDefault();
                        return;
                    }

                    const count = e.touches.length;
                    if (count > 1) {
                        clearTimeout(longPressTimer);
                        isValidTouchStart = false;
                    }

                    if (count === 1) {
                        const coords = getNormalizedCoords(e);
                        if (coords.oob) {
                            isValidTouchStart = false;
                            return;
                        }
                        isValidTouchStart = true;
                        const t = e.touches[0];
                        touchStartX = t.clientX;
                        touchStartY = t.clientY;
                        isTouchDragging = false;
                        isLongPressTriggered = false;

                        // Двойной тап при активном зуме сбрасывает масштаб до 1.0x
                        const now = performance.now();
                        if (currentZoom > 1.05 && (now - lastSingleTapTime < 320) && Math.hypot(t.clientX - lastSingleTapX, t.clientY - lastSingleTapY) < 30) {
                            resetZoom();
                            lastSingleTapTime = 0;
                            return;
                        }

                        clearTimeout(longPressTimer);
                        longPressTimer = setTimeout(() => {
                            isLongPressTriggered = true;
                            showTouchRipple(coords.rawX, coords.rawY, true);
                            if (navigator.vibrate) navigator.vibrate(50);
                            // Правый клик долгим нажатием 1 пальцем
                            sendInput({ t: "mm", x: coords.x, y: coords.y });
                            sendInput({ t: "md", b: 2, x: coords.x, y: coords.y });
                            setTimeout(() => sendInput({ t: "mu", b: 2, x: coords.x, y: coords.y }), 40);
                        }, 500);
                    } else if (count === 2) {
                        const t0 = e.touches[0];
                        const t1 = e.touches[1];
                        twoTouchStartTime = performance.now();
                        twoTouchStartDist = Math.hypot(t0.clientX - t1.clientX, t0.clientY - t1.clientY);
                        twoTouchLastDist = twoTouchStartDist;
                        twoTouchStartMidX = (t0.clientX + t1.clientX) / 2;
                        twoTouchStartMidY = (t0.clientY + t1.clientY) / 2;
                        twoTouchLastMidX = twoTouchStartMidX;
                        twoTouchLastMidY = twoTouchStartMidY;
                        twoTouchMode = null;
                        twoTouchMoved = false;
                        lastScrollTime = performance.now();
                        scrollVelocityY = 0;
                        scrollDeltaAccumY = 0;
                    } else if (count === 3) {
                        const t0 = e.touches[0];
                        const t1 = e.touches[1];
                        const t2 = e.touches[2];
                        threeTouchStartX = (t0.clientX + t1.clientX + t2.clientX) / 3;
                        threeTouchStartY = (t0.clientY + t1.clientY + t2.clientY) / 3;
                        threeGestureTriggered = false;
                    }
                }, { passive: false });

                surface.addEventListener('touchmove', (e) => {
                    const count = e.touches.length;
                    if (count === 1) {
                        const t = e.touches[0];
                        const dist = Math.hypot(t.clientX - touchStartX, t.clientY - touchStartY);
                        if (dist > 8) {
                            clearTimeout(longPressTimer);
                            if (!isValidTouchStart) return;
                            e.preventDefault();
                            const coords = getNormalizedCoords(e);
                            if (!isTouchDragging) {
                                isTouchDragging = true;
                                sendInput({ t: "mm", x: coords.x, y: coords.y });
                                sendInput({ t: "md", b: 0, x: coords.x, y: coords.y });
                            } else {
                                dispatchMouseMove(coords);
                            }
                        }
                    } else if (count === 2) {
                        e.preventDefault();
                        const t0 = e.touches[0];
                        const t1 = e.touches[1];
                        const curDist = Math.hypot(t0.clientX - t1.clientX, t0.clientY - t1.clientY);
                        const curMidX = (t0.clientX + t1.clientX) / 2;
                        const curMidY = (t0.clientY + t1.clientY) / 2;
                        const totalDistDiff = Math.abs(curDist - twoTouchStartDist);
                        const totalMidDiff = Math.hypot(curMidX - twoTouchStartMidX, curMidY - twoTouchStartMidY);

                        if (totalDistDiff > 10 || totalMidDiff > 10) {
                            twoTouchMoved = true;
                        }

                        if (!twoTouchMode) {
                            if (currentZoom > 1.05) {
                                twoTouchMode = 'pinch';
                            } else if (totalDistDiff > 18) {
                                twoTouchMode = 'pinch';
                            } else if (totalMidDiff > 12) {
                                twoTouchMode = 'scroll';
                            }
                        }

                        if (twoTouchMode === 'pinch') {
                            const distRatio = curDist / (twoTouchLastDist || curDist);
                            let newZoom = Math.min(4.0, Math.max(1.0, currentZoom * distRatio));
                            if (newZoom < 1.03) newZoom = 1.0;

                            const deltaMidX = curMidX - twoTouchLastMidX;
                            const deltaMidY = curMidY - twoTouchLastMidY;

                            const px = (curMidX - currentPanX) / (currentZoom || 1);
                            const py = (curMidY - currentPanY) / (currentZoom || 1);
                            currentZoom = newZoom;
                            if (currentZoom <= 1.0) {
                                currentPanX = 0;
                                currentPanY = 0;
                            } else {
                                currentPanX = curMidX - px * currentZoom + deltaMidX;
                                currentPanY = curMidY - py * currentZoom + deltaMidY;
                                clampPan();
                            }
                            applyZoomTransform(false);

                            twoTouchLastDist = curDist;
                            twoTouchLastMidX = curMidX;
                            twoTouchLastMidY = curMidY;
                        } else if (twoTouchMode === 'scroll') {
                            const deltaY = curMidY - twoTouchLastMidY;
                            const now = performance.now();
                            const dt = Math.max(1, now - lastScrollTime);
                            scrollVelocityY = (deltaY / dt) * 16;
                            lastScrollTime = now;

                            scrollDeltaAccumY += deltaY;
                            const SCROLL_STEP = 24;
                            if (Math.abs(scrollDeltaAccumY) >= SCROLL_STEP) {
                                const ticks = Math.trunc(scrollDeltaAccumY / SCROLL_STEP);
                                scrollDeltaAccumY -= ticks * SCROLL_STEP;
                                // Натуральный свайп: палец вверх -> колесико вниз
                                sendInput({ t: "mw", wheel: ticks > 0 ? 1 : -1 });
                            }
                            twoTouchLastDist = curDist;
                            twoTouchLastMidX = curMidX;
                            twoTouchLastMidY = curMidY;
                        }
                    } else if (count === 3 && !threeGestureTriggered) {
                        e.preventDefault();
                        const t0 = e.touches[0];
                        const t1 = e.touches[1];
                        const t2 = e.touches[2];
                        const cur3X = (t0.clientX + t1.clientX + t2.clientX) / 3;
                        const cur3Y = (t0.clientY + t1.clientY + t2.clientY) / 3;
                        const dx = cur3X - threeTouchStartX;
                        const dy = cur3Y - threeTouchStartY;
                        const GESTURE_THRESHOLD = 40;

                        if (Math.hypot(dx, dy) >= GESTURE_THRESHOLD) {
                            threeGestureTriggered = true;
                            if (Math.abs(dy) > Math.abs(dx)) {
                                if (dy < 0) {
                                    // 3 пальца вверх: Task View (Win + Tab)
                                    sendCombo(["MetaLeft", "Tab"]);
                                    showQualityToast("📑 Представление задач (Win+Tab)", "info", 1500);
                                    if (navigator.vibrate) navigator.vibrate([30, 40, 30]);
                                } else {
                                    // 3 пальца вниз: Свернуть все окна (Win + D)
                                    sendCombo(["MetaLeft", "KeyD"]);
                                    showQualityToast("🖥️ Рабочий стол (Win+D)", "info", 1500);
                                    if (navigator.vibrate) navigator.vibrate(40);
                                }
                            } else {
                                if (dx < 0) {
                                    // 3 пальца влево: Следующий рабочий стол (Ctrl + Win + Right)
                                    sendCombo(["ControlLeft", "MetaLeft", "ArrowRight"]);
                                    showQualityToast("➡️ Следующий рабочий стол", "info", 1500);
                                    if (navigator.vibrate) navigator.vibrate(35);
                                } else {
                                    // 3 пальца вправо: Предыдущий рабочий стол (Ctrl + Win + Left)
                                    sendCombo(["ControlLeft", "MetaLeft", "ArrowLeft"]);
                                    showQualityToast("⬅️ Предыдущий рабочий стол", "info", 1500);
                                    if (navigator.vibrate) navigator.vibrate(35);
                                }
                            }
                        }
                    }
                }, { passive: false });

                surface.addEventListener('touchend', (e) => {
                    lastTouchEndTime = performance.now();
                    clearTimeout(longPressTimer);

                    // 1. Быстрый тап двумя пальцами -> Правый клик (RMB / Контекстное меню)
                    if (e.touches.length === 0 && twoTouchStartTime > 0) {
                        const elapsed = performance.now() - twoTouchStartTime;
                        if (!twoTouchMoved && elapsed < 300) {
                            const coords = getNormalizedCoords({ clientX: twoTouchStartMidX, clientY: twoTouchStartMidY });
                            if (!coords.oob) {
                                showTouchRipple(coords.rawX, coords.rawY, true);
                                if (navigator.vibrate) navigator.vibrate(40);
                                sendInput({ t: "mm", x: coords.x, y: coords.y });
                                sendInput({ t: "md", b: 2, x: coords.x, y: coords.y });
                                setTimeout(() => sendInput({ t: "mu", b: 2, x: coords.x, y: coords.y }), 40);
                            }
                        }
                        if (twoTouchMode === 'scroll' && Math.abs(scrollVelocityY) > 2.0) {
                            startKineticScroll(scrollVelocityY);
                        }
                        twoTouchStartTime = 0;
                        twoTouchMode = null;
                        twoTouchMoved = false;
                    }

                    // 2. Окончание трехпальцевого жеста
                    if (e.touches.length < 3) {
                        threeGestureTriggered = false;
                    }

                    // 3. Однопальцевые события
                    if (e.touches.length === 0) {
                        if (!isValidTouchStart) return;
                        if (isLongPressTriggered) {
                            isLongPressTriggered = false;
                            return;
                        }
                        if (isTouchDragging) {
                            isTouchDragging = false;
                            if (mouseDispatchTimer) {
                                clearTimeout(mouseDispatchTimer);
                                mouseDispatchTimer = null;
                                pendingMouseCoords = null;
                            }
                            const endCoords = getNormalizedCoords(e.changedTouches && e.changedTouches[0] ? e.changedTouches[0] : { clientX: touchStartX, clientY: touchStartY });
                            sendInput({ t: "mu", b: 0, x: endCoords.x, y: endCoords.y });
                            return;
                        }
                        // Одиночный быстрый тап -> ЛКМ
                        const coords = getNormalizedCoords({ clientX: touchStartX, clientY: touchStartY });
                        showTouchRipple(coords.rawX, coords.rawY, false);
                        sendInput({ t: "mm", x: coords.x, y: coords.y });
                        sendInput({ t: "md", b: 0, x: coords.x, y: coords.y });
                        setTimeout(() => {
                            sendInput({ t: "mu", b: 0, x: coords.x, y: coords.y });
                        }, 35);
                        lastSingleTapTime = performance.now();
                        lastSingleTapX = touchStartX;
                        lastSingleTapY = touchStartY;
                    }
                }, { passive: false });

                surface.addEventListener('touchcancel', () => {
                    lastTouchEndTime = performance.now();
                    clearTimeout(longPressTimer);
                    isValidTouchStart = false;
                    isTouchDragging = false;
                    isLongPressTriggered = false;
                    twoTouchStartTime = 0;
                    twoTouchMode = null;
                    twoTouchMoved = false;
                    threeGestureTriggered = false;
                    if (mouseDispatchTimer) {
                        clearTimeout(mouseDispatchTimer);
                        mouseDispatchTimer = null;
                        pendingMouseCoords = null;
                    }
                });
            });
        }

        /* ═══════════════════════════════════════════════════════════════════
           ИГРОВОЙ РЕЖИМ (GAME MODE): МОБИЛЬНЫЙ HUD & ПК POINTER LOCK
           ═══════════════════════════════════════════════════════════════════ */
        window.isGameMode = false;
        const gamingHUD = document.getElementById('gamingHUD');
        const gameHUDExitBtn = document.getElementById('gameHUDExitBtn');
        const pillGameHUD = document.getElementById('pillGameHUD');

        function isMobileClient() {
            return ('ontouchstart' in window) || (navigator.maxTouchPoints > 0) || window.matchMedia("(pointer: coarse)").matches;
        }

        function toggleGameMode() {
            if (window.isGameMode) {
                exitGameMode();
            } else {
                enterGameMode();
            }
        }

        function enterGameMode() {
            if (window.isGameMode) return;
            window.isGameMode = true;

            // Закрываем любые активные карточки
            closeActiveCard();

            if (pillGameHUD) pillGameHUD.classList.add('active');

            // Анимация уезда тулбара: фокус на стике/кнопке и плавный улет вправо
            bottomDock.classList.remove('dock-game-enter');
            bottomDock.classList.add('dock-game-exit');

            const isMobile = isMobileClient();

            if (isMobile) {
                // Мобильный режим: открываем игровой HUD
                document.body.classList.add('game-mode-mobile');
                gamingHUD.classList.add('active');
                gameHUDExitBtn.className = 'active pos-mobile';
                gameHUDExitBtn.style.display = 'flex';
                setStatus('Игровой режим (Touch HUD)');
                setTimeout(() => setStatus('В сети', 'connected'), 2000);
            } else {
                // ПК режим: чистый экран + Pointer Lock
                document.body.classList.add('game-mode-pc');
                gameHUDExitBtn.className = 'active pos-pc';
                gameHUDExitBtn.style.display = 'flex';
                setStatus('Игровой режим (ПК)');

                // Захватываем указатель мыши при клике по видео
                requestPointerLockSafe();
            }
        }

        function exitGameMode() {
            if (!window.isGameMode) return;
            window.isGameMode = false;

            if (pillGameHUD) pillGameHUD.classList.remove('active');

            // Освобождаем все зажатые виртуальные и физические клавиши
            releaseAllGameKeys();
            sendInput({ t: "reset_keys" });

            // Скрываем мобильный HUD
            gamingHUD.classList.remove('active');
            document.body.classList.remove('game-mode-mobile');
            gameHUDExitBtn.style.display = 'none';
            gameHUDExitBtn.className = '';

            // Выходим из режима ПК и Pointer Lock
            document.body.classList.remove('game-mode-pc');
            if (document.pointerLockElement) {
                try { document.exitPointerLock(); } catch(e) {}
            }

            // Плавный возврат тулбара справа налево
            bottomDock.classList.remove('dock-game-exit');
            bottomDock.classList.add('dock-game-enter');
            setTimeout(() => {
                bottomDock.classList.remove('dock-game-enter');
            }, 500);

            setStatus('Игровой режим выключен');
            setTimeout(() => setStatus('В сети', 'connected'), 2000);
        }

        // Pointer Lock API для ПК
        function requestPointerLockSafe() {
            try {
                const surface = getActiveSurface();
                if (!surface) return;
                if (surface.requestPointerLock) {
                    surface.requestPointerLock();
                } else if (surface.mozRequestPointerLock) {
                    surface.mozRequestPointerLock();
                }
            } catch (e) {
                console.warn('Pointer lock failed:', e);
            }
        }

        document.addEventListener('pointerlockchange', onPointerLockChange);
        document.addEventListener('mozpointerlockchange', onPointerLockChange);

        function onPointerLockChange() {
            const isLocked = !!document.pointerLockElement && (document.pointerLockElement === canvas || document.pointerLockElement === remoteVideo);
            if (isLocked) {
                setStatus('Мышь зафиксирована (Pointer Lock)');
            } else if (isGameMode && !isMobileClient()) {
                setStatus('Нажмите на экран для захвата мыши');
            }
        }

        // Обработка относительного перемещения мыши при Pointer Lock (с приоритетом pointerrawupdate)
        const handleLockedPointerMove = (e) => {
            if (!window.isGameMode) return;
            if (e.pointerType && e.pointerType !== 'mouse') return;
            const isLocked = !!document.pointerLockElement && (document.pointerLockElement === canvas || document.pointerLockElement === remoteVideo);
            if (isLocked) {
                const dx = e.movementX || e.mozMovementX || 0;
                const dy = e.movementY || e.mozMovementY || 0;
                if (dx !== 0 || dy !== 0) {
                    sendInput({ t: "mrel", dx: dx, dy: dy });
                }
            }
        };
        if (window.isSecureContext && 'onpointerrawupdate' in window) {
            window.addEventListener('pointerrawupdate', handleLockedPointerMove, { passive: true });
        } else {
            window.addEventListener('mousemove', handleLockedPointerMove, { passive: true });
        }

        // Если ПК пользователь кликает по поверхности в игровом режиме — повторный захват Pointer Lock
        [canvas, remoteVideo].filter(Boolean).forEach(s => {
            s.addEventListener('click', () => {
                if (window.isGameMode && !isMobileClient() && !document.pointerLockElement) {
                    requestPointerLockSafe();
                }
            });
        });

        // Защитный сброс клавиш при потере фокуса окна браузера или вкладки
        window.addEventListener('blur', () => {
            if (window.isGameMode) {
                releaseAllGameKeys();
            }
            sendInput({ t: "reset_keys" });
        });

        document.addEventListener('visibilitychange', () => {
            if (document.hidden) {
                if (window.isGameMode) {
                    releaseAllGameKeys();
                }
                sendInput({ t: "reset_keys" });
            }
        });

        /* ─── ВИРТУАЛЬНЫЙ СТИК / D-PAD (WASD) ─── */
        const dpadBase = document.getElementById('dpadBase');
        const dpadThumb = document.getElementById('dpadThumb');
        let dpadTouchId = null;
        let dpadCenter = { x: 0, y: 0 };
        /* ── 16 РУМБОВ × 3 КОЛЬЦА: таблица направлений (экранное пространство, Y↓) ── */
        const DPAD_RUMBS = [
            { base: ['D'],      pwm: null  }, // E     0°
            { base: ['D'],      pwm: 'S'   }, // ESE  22.5°
            { base: ['S', 'D'], pwm: null  }, // SE   45°
            { base: ['S'],      pwm: 'D'   }, // SSE  67.5°
            { base: ['S'],      pwm: null  }, // S    90°
            { base: ['S'],      pwm: 'A'   }, // SSW 112.5°
            { base: ['S', 'A'], pwm: null  }, // SW  135°
            { base: ['A'],      pwm: 'S'   }, // WSW 157.5°
            { base: ['A'],      pwm: null  }, // W   180°
            { base: ['A'],      pwm: 'W'   }, // WNW-157.5°
            { base: ['W', 'A'], pwm: null  }, // NW  -135°
            { base: ['W'],      pwm: 'A'   }, // NNW -112.5°
            { base: ['W'],      pwm: null  }, // N   -90°
            { base: ['W'],      pwm: 'D'   }, // NNE -67.5°
            { base: ['W', 'D'], pwm: null  }, // NE  -45°
            { base: ['D'],      pwm: 'W'   }, // ENE -22.5°
        ];

        const DPAD_KEY_MAP = {
            W:     { code: 'KeyW',        key: 'w'       },
            A:     { code: 'KeyA',        key: 'a'       },
            S:     { code: 'KeyS',        key: 's'       },
            D:     { code: 'KeyD',        key: 'd'       },
            Ctrl:  { code: 'ControlLeft', key: 'Control' },
            Shift: { code: 'ShiftLeft',   key: 'Shift'   },
        };

        // Множество клавиш, зажатых стиком (base + modifier)
        let dpadHeldKeys = new Set();
        // PWM-таймер для полукардинальных румбов (NNE, ENE, ESE …)
        let dpadPwmTimer  = null;
        let dpadPwmKey    = null;
        let dpadPwmState  = false;

        function dpadKeyDown(k) {
            const m = DPAD_KEY_MAP[k];
            if (m) sendInput({ t: 'kd', code: m.code, key: m.key });
        }
        function dpadKeyUp(k) {
            const m = DPAD_KEY_MAP[k];
            if (m) sendInput({ t: 'ku', code: m.code, key: m.key });
        }

        function dpadSetKeys(want) {
            for (const k of dpadHeldKeys) {
                if (!want.has(k)) dpadKeyUp(k);
            }
            for (const k of want) {
                if (!dpadHeldKeys.has(k)) dpadKeyDown(k);
            }
            dpadHeldKeys = new Set(want);
        }

        function dpadStopPwm() {
            if (dpadPwmTimer) { clearInterval(dpadPwmTimer); dpadPwmTimer = null; }
            if (dpadPwmState && dpadPwmKey) { dpadKeyUp(dpadPwmKey); dpadPwmState = false; }
            dpadPwmKey = null;
        }

        function dpadStartPwm(key) {
            if (dpadPwmKey === key) return;
            dpadStopPwm();
            dpadPwmKey   = key;
            dpadPwmState = false;
            // ~5 Гц, скважность 50% — персонаж слегка дрейфует в сторону
            dpadPwmTimer = setInterval(() => {
                dpadPwmState = !dpadPwmState;
                dpadPwmState ? dpadKeyDown(dpadPwmKey) : dpadKeyUp(dpadPwmKey);
            }, 100);
        }

        function releaseAllGameKeys() {
            dpadStopPwm();
            dpadSetKeys(new Set());
            if (dpadThumb) dpadThumb.style.transform = 'translate(0px, 0px)';
            dpadTouchId = null;
        }

        if (dpadBase) {
            dpadBase.addEventListener('touchstart', (e) => {
                e.preventDefault();
                e.stopPropagation();
                if (dpadTouchId !== null) return;
                const touch = e.changedTouches[0];
                dpadTouchId = touch.identifier;

                const rect = dpadBase.getBoundingClientRect();
                dpadCenter = {
                    x: rect.left + rect.width / 2,
                    y: rect.top + rect.height / 2
                };
                handleDpadMove(touch.clientX, touch.clientY);
            }, { passive: false });

            window.addEventListener('touchmove', (e) => {
                if (dpadTouchId === null) return;
                for (let i = 0; i < e.changedTouches.length; i++) {
                    if (e.changedTouches[i].identifier === dpadTouchId) {
                        e.preventDefault();
                        handleDpadMove(e.changedTouches[i].clientX, e.changedTouches[i].clientY);
                        break;
                    }
                }
            }, { passive: false });

            const endDpad = (e) => {
                if (dpadTouchId === null) return;
                for (let i = 0; i < e.changedTouches.length; i++) {
                    if (e.changedTouches[i].identifier === dpadTouchId) {
                        e.preventDefault();
                        releaseAllGameKeys();
                        break;
                    }
                }
            };

            window.addEventListener('touchend', endDpad, { passive: false });
            window.addEventListener('touchcancel', endDpad, { passive: false });
        }

        function handleDpadMove(clientX, clientY) {
            const maxRadius = 70;   // увеличен для 3 колец
            const deadZone  = 14;
            const r1End     = 35;   // ~50% — кольцо 1: Шаг (Ctrl)
            const r2End     = 56;   // ~80% — кольцо 2: Бег (WASD), выше → Спринт (Shift)

            let dx = clientX - dpadCenter.x;
            let dy = clientY - dpadCenter.y;
            const dist = Math.hypot(dx, dy);

            if (dist > maxRadius) {
                dx = (dx / dist) * maxRadius;
                dy = (dy / dist) * maxRadius;
            }

            dpadThumb.style.transform = `translate(${dx}px, ${dy}px)`;

            if (dist < deadZone) {
                dpadStopPwm();
                dpadSetKeys(new Set());
                return;
            }

            // ── Определяем кольцо (модификатор скорости) ──
            let modifier = null;
            if (dist < r1End)      modifier = 'Ctrl';   // R1: Шаг / Подкрадывание
            else if (dist >= r2End) modifier = 'Shift';  // R3: Турбо-спринт

            // ── Определяем румб из 16 (сектор по 22.5°) ──
            const angle = Math.atan2(dy, dx) * (180 / Math.PI); // -180..180
            // Смещаем на +11.25° чтобы сектор 0 был симметричен вокруг 0°
            const norm  = ((angle + 360 + 11.25) % 360);
            const rumbIdx = Math.floor(norm / 22.5) % 16;
            const rumb    = DPAD_RUMBS[rumbIdx];

            // ── Формируем множество нажатых клавиш ──
            const want = new Set(rumb.base);
            if (modifier) want.add(modifier);

            // ── PWM для полукардинальных румбов ──
            if (rumb.pwm) dpadStartPwm(rumb.pwm);
            else          dpadStopPwm();

            dpadSetKeys(want);
        }

        /* ─── КНОПКИ ДЕЙСТВИЙ ИГРОВОГО HUD ─── */
        const gameButtons = document.querySelectorAll('.game-btn');
        gameButtons.forEach(btn => {
            const code = btn.getAttribute('data-code');
            const key = btn.getAttribute('data-key');
            const mouseBtn = btn.getAttribute('data-mouse');

            const pressBtn = (e) => {
                e.preventDefault();
                e.stopPropagation();
                btn.classList.add('pressed');
                if (navigator.vibrate) {
                    try { navigator.vibrate(15); } catch(err) {}
                }

                if (mouseBtn !== null) {
                    const b = parseInt(mouseBtn, 10);
                    sendInput({ t: "md", b: b, x: 0.5, y: 0.5 });
                } else if (code) {
                    sendInput({ t: "kd", code: code, key: key });
                }
            };

            const releaseBtn = (e) => {
                e.preventDefault();
                e.stopPropagation();
                btn.classList.remove('pressed');

                if (mouseBtn !== null) {
                    const b = parseInt(mouseBtn, 10);
                    sendInput({ t: "mu", b: b, x: 0.5, y: 0.5 });
                } else if (code) {
                    sendInput({ t: "ku", code: code, key: key });
                }
            };

            btn.addEventListener('touchstart', pressBtn, { passive: false });
            btn.addEventListener('touchend', releaseBtn, { passive: false });
            btn.addEventListener('touchcancel', releaseBtn, { passive: false });
            btn.addEventListener('mousedown', pressBtn);
            btn.addEventListener('mouseup', releaseBtn);
            btn.addEventListener('mouseleave', releaseBtn);
        });

        resetTelemetryHUD();
        updateCodecBadge();
        updatePresetUI();
        initAudioVolumeControl();
        loadCustomMacros();
    

        /* ─── ДЕКЛАРАТИВНОЕ ДЕЛЕГИРОВАНИЕ СОБЫТИЙ (STRICT CSP, ZERO INLINE on*=) ─── */
        (function initDeclarativeUIActions() {
            const clickActions = {
                showSettingsMainMenu: () => showSettingsMainMenu(),
                closeActiveCard: () => closeActiveCard(),
                handleLogout: () => handleLogout(),
                retryConnection: () => retryConnection(),
                returnToPinAuth: () => returnToPinAuth(),
                resetZoom: () => resetZoom(),
                downloadClipboardScreenshot: () => downloadClipboardScreenshot(),
                triggerUploadClipboardImage: () => triggerUploadClipboardImage(),
                saveCustomMacro: () => saveCustomMacro(),
                navigateDirectoryUp: () => navigateDirectoryUp(),
                refreshCurrentDirectory: () => refreshCurrentDirectory(),
                clearFilesSearch: () => clearFilesSearch(),
                minimizeAllWindows: () => minimizeAllWindows(),
                toggleCfTokenVisibility: () => toggleCfTokenVisibility(),
                saveTunnelSettings: () => saveTunnelSettings(),
                toggleGameMode: () => toggleGameMode(),
                toggleAudio: () => toggleAudio(),
                toggleFullScreen: () => toggleFullScreen(),
                exitGameMode: () => exitGameMode(),
                applyEcoPreset: (el) => applyEcoPreset(el),
                copyLanLink: (_el, event) => copyLanLink(event),
                clickElement: (_el, _event, arg) => {
                    const target = arg ? document.getElementById(arg) : null;
                    if (target) target.click();
                },
                toggleAddMacroForm: (_el, _event, arg) => toggleAddMacroForm(arg === 'true'),
                refreshWindowsList: (_el, _event, arg) => refreshWindowsList(arg === 'true'),
                refreshMonitorsList: () => refreshMonitorsList(),
                selectMonitor: (_el, _event, arg) => selectMonitor(arg),
                openMonitorPicker: (el) => openMonitorPicker(el),
                startTotpSetup: () => startTotpSetup(),
                cancelTotpSetup: () => cancelTotpSetup(true),
                toggleTotpDisablePanel: (_el, _event, arg) => toggleTotpDisablePanel(arg === 'true'),
                revokeTrustedDevice: (_el, _event, arg) => revokeTrustedDevice(arg, false),
                revokeAllTrustedDevices: () => revokeTrustedDevice('', true),
                selectCursorMode: (_el, _event, arg) => selectCursorMode(arg === 'true'),
                toggleGenieCard: (el, _event, arg) => toggleGenieCard(arg, el),
                triggerMacro: (_el, _event, arg) => triggerMacro(arg),
                openSettingsSubpage: (_el, _event, arg) => openSettingsSubpage(arg),
                selectSettingResolution: (el, _event, arg) => selectSettingResolution(arg, el),
                selectSettingFPS: (el, _event, arg) => selectSettingFPS(Number(arg), el),
                selectDecoderBackend: (_el, _event, arg) => selectDecoderBackend(arg),
                selectCodecPreference: (_el, _event, arg) => selectCodecPreference(arg),
                applyTheme: (_el, _event, arg) => applyTheme(arg),
                toggleCurtainRow: (_el, event, arg) => {
                    if (event.target.closest('.curtain-switch')) return;
                    const cbId = arg === 'screen' ? 'toggleCurtainScreen' : 'toggleCurtainInput';
                    const cb = document.getElementById(cbId);
                    if (cb) {
                        cb.checked = !cb.checked;
                        toggleCurtainComponent(arg, cb.checked);
                    }
                },
            };

            const changeActions = {
                handleMacroPresetChange: (el) => handleMacroPresetChange(el.value),
                handleFileInputChange: (_el, event) => handleFileInputChange(event),
                handleClipboardImageFileSelect: (_el, event) => handleClipboardImageFileSelect(event),
                toggleCurtainComponent: (el, _event, arg) => toggleCurtainComponent(arg, el.checked),
            };

            const inputActions = {
                handleFilesSearch: (el) => handleFilesSearch(el.value),
                setAudioVolume: (el) => setAudioVolume(el.value),
            };

            const enterActions = {
                applyCustomFPS: (el) => applyCustomFPS(el),
            };

            bindDeclarativeActions(document, {
                click: clickActions,
                change: changeActions,
                input: inputActions,
                enter: enterActions,
            });
            bindCopyCommands(document);

            const totpEnableForm = document.getElementById('totpEnableForm');
            if (totpEnableForm) {
                totpEnableForm.addEventListener('submit', (e) => {
                    e.preventDefault();
                    submitTotpEnable();
                });
            }
            const totpDisableForm = document.getElementById('totpDisableForm');
            if (totpDisableForm) {
                totpDisableForm.addEventListener('submit', (e) => {
                    e.preventDefault();
                    submitTotpDisable();
                });
            }
            if (pinInput) {
                pinInput.addEventListener('input', () => {
                    const group = document.getElementById('totpFieldGroup');
                    if (group && !group.hidden) {
                        resetTotpChallengeUI();
                        loginBtn.textContent = 'Подключиться';
                        authError.textContent = '';
                    }
                });
            }

            const customFpsInput = document.getElementById('customFpsInput');
            if (customFpsInput) {
                customFpsInput.addEventListener('focus', () => {
                    customFpsInput.style.borderColor = 'var(--primary-glow)';
                });
                customFpsInput.addEventListener('blur', () => {
                    customFpsInput.style.borderColor = 'rgba(255,255,255,0.1)';
                });
            }
        })();
