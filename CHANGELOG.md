# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [3.2.1] - 2026-12-13

### Changed (Repository Structure)
- **Стандартная раскладка Go-репозитория (`cmd/deskremote/`, `docs/`, `scripts/`)**:
  - Исходники Go (`*.go`, `*_test.go`), `DeskRemote.exe.manifest` и встроенные веб-ассеты (`index.html`, `webapp.css`, `webapp.js`, `render-worker.js`, `web/`) перенесены в `cmd/deskremote/`.
  - Внутренние отчёты, планы и документация (`BUILDING.md`, `PROJECT_STATUS.md`, `TASKS_150.md`, `MEMORY.md`, `implementation_plan.md`, отчёты бенчмарков) перенесены в `docs/`.
  - Вспомогательные скрипты (`deploy.ps1`, `launcher.ps1`, `open-graph-ui.*`) перенесены в `scripts/`.
  - Обновлены пути сборки, манифеста, тестов и документации в `build.ps1`, `.github/workflows/ci.yml`, `scripts/deploy.ps1`, `cmd/deskremote/ui_smoke_test.go`, `README.md`, `docs/BUILDING.md`, `GEMINI.md` и `.gitignore`.

## [3.2.0] - 2026-12-10

### Added & Optimized (Wave 2: Zero-PLI Storm, BoundedPacer, Frame Pacer & Long GOP)
- **Подавление шторма ложных `RTCP PLI/FIR` в режиме WebCodecs ([main.go](file:///c:/DeskRemote/main.go), [webrtc_datachannel.go](file:///c:/DeskRemote/webrtc_datachannel.go), [webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go), [webapp.js](file:///c:/DeskRemote/webapp.js))**:
  - Клиент сообщает активный режим декодера (`decoder_mode: "webcodecs" | "video"`) при аутентификации, при открытии DataChannel и при горячем переключении.
  - В режиме `webcodecs` сервер игнорирует ложные RTCP PLI от внутреннего приёмника Chromium (который при `encodedInsertableStreams` видит `framesDecoded=0` и слал по 2–3 PLI в секунду даже при 0% потерь), полагаясь на явный DataChannel `request_keyframe` от `render-worker.js` и новый детектор пропущенных `meta.dependencies` в `webapp.js`.
- **Ограниченный WebRTC-пэйсер `BoundedPacer` ([pacer.go](file:///c:/DeskRemote/pacer.go), [pacer_test.go](file:///c:/DeskRemote/pacer_test.go), [webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go))**:
  - Заменил безлимитный `gcc.NewLeakyBucketPacer` с дробным учётом байтов (без потери sub-ms бюджета на 5 мс тике) и жёстким вытеснением пакетов старше `150 мс` или сверх `512` пакетов + троттленный запрос `ForceIDR()` при сбросе затора.
- **Пейсер захвата и длинный GOP 5 с в `NativeVideoPipeline` ([native_pipeline_windows.go](file:///c:/DeskRemote/native_pipeline_windows.go), [native_pipeline_test.go](file:///c:/DeskRemote/native_pipeline_test.go))**:
  - Добавлен монотонный `nativeFramePacer` под целевой FPS (мониторы >60 Гц и игры с разблокированным FPS больше не перегружают CBR 60 FPS энкодер лишними кадрами).
  - Увеличен GOP нативного конвейера до 5 с (`fps * 5`, диапазон `[120, 600]`), убирая лишние регулярные IDR-всплески при наличии NACK и `ForceIDR`.

## [3.1.0] - 2026-12-10

### Added & Fixed (WAN FHD@60 Gaming Optimization & WebGPU/WebGL2 Reliability)
- **WebRTC-транспорт под WAN 1080p @ 60 FPS ([main.go](file:///c:/DeskRemote/main.go), [hevc.go](file:///c:/DeskRemote/hevc.go), [webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go), [qos_windows.go](file:///c:/DeskRemote/qos_windows.go))**:
  - Включена полноценная RFC 4585 NACK-ретрансмиссия (`{Type: "nack", Parameter: ""}`) для H.264, HEVC и AV1; буфер `nack.ResponderSize` увеличен до `2048` пакетов.
  - Стартовый битрейт GCC SendSideBWE повышен до `8 Mbps` (минимум `1.5 Mbps`, `LeakyBucketPacer` `9 Mbps`) для плавного старта FHD@60 по WAN без очереди.
  - UDP-буферы сокетов (`SO_SNDBUF` / `SO_RCVBUF`) увеличены до `2 MiB` в `QoSNet`, предотвращая дропы ядра при всплесках IDR-кадров.
- **Приоритет захвата и кодирования в играх ([native_dxgi_windows.go](file:///c:/DeskRemote/native_dxgi_windows.go), [native_pipeline_windows.go](file:///c:/DeskRemote/native_pipeline_windows.go), [native_mf_encoder_windows.go](file:///c:/DeskRemote/native_mf_encoder_windows.go), [capture.go](file:///c:/DeskRemote/capture.go))**:
  - Добавлены `IDXGIDevice::SetGPUThreadPriority(7 -> 5)` и MMCSS (`"Games"` / `"Capture"`) для выделенного потока захвата/кодирования.
  - В `NativeMFEncoder` настроены явный размер VBV-буфера (`CODECAPI_AVEncCommonBufferSize`), баланс `CODECAPI_AVEncCommonQualityVsSpeed` и увеличена глубина конвейера `mfMaxInFlightFrames = 4`.
  - В FFmpeg-фоллбэке профиль `baseline` ограничен только режимом `eco`, сохраняя `main`/`high` (CABAC) на `fast` и выше.
- **Стабилизация WebGPU, WebGL2 и WebCodecs ([render-worker.js](file:///c:/DeskRemote/render-worker.js), [webapp.js](file:///c:/DeskRemote/webapp.js))**:
  - Вынесен постоянный роутер `TransformStream` в `webapp.js`, позволяющий переключать `WebGPU` ↔ `WebGL 2.0` ↔ `HTML5 Video` на лету без потери `encodedInsertableStreams` и без чёрного экрана.
  - Устранена гонка асинхронной инициализации `render-worker.js` с первыми кадрами, добавлены `uncapturederror` + `pushErrorScope('validation')` в WebGPU, прямой `gl.texImage2D(..., frame)` (фикс 1080p `codedHeight=1088`) + `gl.getError()` + `webglcontextrestored` в WebGL2, авто-повтор `VideoDecoder` без `hardwareAcceleration` и адаптация порогов декодера/лестницы `AUTO_LADDER` под WAN FHD@60.

## [3.0.0] - 2026-12-09

### Added & Changed (Wave 3 / Stage 5.4 — Нативный Pure-Go конвейер `NativeVideoPipeline` и zero-restart управление, TASK-118, TASK-119, TASK-121)
- **Нативный оркестратор `NativeVideoPipeline` ([native_pipeline_windows.go](file:///c:/DeskRemote/native_pipeline_windows.go))**:
  - Реализован контракт `VideoPipeline` в Pure Go (`CGO_ENABLED=0`) на базе `NativeDXGICapturer` + `NativeMFEncoder` с выделенным `runtime.LockOSThread()` потоком захвата, `coInitMTA()`, `attachThreadToInputDesktop()`, строгим порядком освобождения `encoder.Close() -> capturer.Close()`, 2-секундным watchdog первого кадра и восстановлением при `DXGI_ERROR_ACCESS_LOST` / `DEVICE_REMOVED` (TDR).
  - Реализованы live-управление без перезапуска процесса (`SetBitrate`, `ForceIDR` с мгновенным пробуждением Static VFR, `SetDrawMouse`, `SetStaticVFR`) и реальная телеметрия (`CaptureMethod: "Native DXGI"`, `ZeroCopy: true`, `IsHardwareEncoder: true`, `EncoderQueueLagMs: 0`, P50/P95 интервалы, фактические FPS/битрейт).
- **Интеграция в сервер и Worker IPC ([capture.go](file:///c:/DeskRemote/capture.go), [config.go](file:///c:/DeskRemote/config.go), [config_api.go](file:///c:/DeskRemote/config_api.go), [main.go](file:///c:/DeskRemote/main.go), [service_windows.go](file:///c:/DeskRemote/service_windows.go), [tunnel.go](file:///c:/DeskRemote/tunnel.go))**:
  - Добавлена настройка `capture_engine` (`"auto"` по умолчанию, `"native"`, `"ffmpeg"`), CLI-флаг `-capture-engine` и проброс в Worker (`-capture-engine`) и HTTP API (`/api/config`).
  - Zero-restart управление в `ScreenBroadcaster`: мгновенный GCC ABR (`SetDynamicBitrate`, троттлинг `>=250 мс` & `>=5%` или немедленно при резком падении), смена `draw_mouse`, `Static VFR` (`dup_frames`), смена битрейта по пресету, `<10 мс` переподключение клиента через `ForceIDR()`, а также anti-crashloop авто-деградация в `"auto"` на `FFmpegPipeline` при `>=2` предстабильных сбоях за 10 с или для GDI-мониторов.
  - В `GetVideoStreamTelemetry()` исправлено вычисление `Active = b.running && (b.cmd != nil || b.activeNative != nil)`.
  - `checkDependencies()` учитывает доступность аппаратного MFT H.264 при отсутствии `ffmpeg.exe`.
- **WebRTC сигналинг и DataChannel ([webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go), [webrtc_datachannel.go](file:///c:/DeskRemote/webrtc_datachannel.go))**:
  - Авто-детект аппаратного HEVC MFT при выборе кодека; в `keyframe_status` добавлены честные режимы `native_idr`, `cached_idr`, `queued_worker`, `queued_next_gop`.
- **Тесты и документация ([native_pipeline_test.go](file:///c:/DeskRemote/native_pipeline_test.go))**:
  - Добавлены unit-тесты нормализации `capture_engine`, режимов `keyframe_status`, anti-crashloop деградации и живой тест полного цикла `TestNativePipelineLiveLifecycle`. Обновлены [README.md](file:///c:/DeskRemote/README.md), [PROJECT_STATUS.md](file:///c:/DeskRemote/PROJECT_STATUS.md), [TASKS_150.md](file:///c:/DeskRemote/TASKS_150.md) и [implementation_plan.md](file:///c:/DeskRemote/implementation_plan.md).

## [2.29.0] - 2026-12-09

### Added & Fixed (Wave 3 / Stage 5.3 — Pure-Go Media Foundation Async HW MFT Encoder, TASK-119, TASK-121)
- **Исправление парсера HEVC Annex-B ([hevc.go](file:///c:/DeskRemote/hevc.go))**:
  - `EmitHEVCNALUs()` переведена на `findStartCode()`, корректно обрабатывая смешанные 3-байтные (`00 00 01`) и 4-байтные (`00 00 00 01`) start-коды, характерные для аппаратных энкодеров NVIDIA/AMD/Intel.
- **Аппаратный энкодер Windows Media Foundation ([native_mf_encoder_windows.go](file:///c:/DeskRemote/native_mf_encoder_windows.go))**:
  - Реализован `NativeMFEncoder` и кеширующий зонд `hasNativeHardwareMFT(codec)` со строгим флагом `MFT_ENUM_FLAG_HARDWARE | MFT_ENUM_FLAG_SORTANDFILTER` (`0x44`), привязкой `IMFDXGIDeviceManager` к `D3D11Device` и совпадением `MFT_ENUM_ADAPTER_LUID`.
  - Асинхронный цикл событий `IMFMediaEventGenerator::GetEvent(0)` (`METransformNeedInput = 601`, `METransformHaveOutput = 602`, `METransformDrainComplete = 603`), Zero-Copy передача NV12 `ID3D11Texture2D` через `MFCreateDXGISurfaceBuffer` + `IMF2DBuffer::GetContiguousLength`, безопасное завершение без зависания при `Close()`.
  - Настройки `ICodecAPI`: `AVEncCommonLowLatency=true`, `CBR`, `MeanBitRate`, `MaxBitRate`, `B=0`, `GOP`; динамическая смена битрейта `SetBitrate()` и мгновенный `ForceIDR()` без перезапуска процесса; `packAccessUnitSample()` для упаковки multi-slice AU в один WebRTC `media.Sample`, вырезания `AUD` и кеширования `VPS/SPS/PPS/lastIDR`.
- **Тесты ([native_mf_encoder_test.go](file:///c:/DeskRemote/native_mf_encoder_test.go))**:
  - Добавлены unit-тесты ABI-структур, `splitAnnexBNALs`/`EmitHEVCNALUs`, `packAccessUnitSample`, перечисления `hasNativeHardwareMFT` и живые аппаратные тесты `TestNativeMFEncodeH264AndControls` / `TestNativeMFEncodeHEVC`.

## [2.28.0] - 2026-12-09

### Added (Wave 3 / Stages 5.1–5.2 — Общий COM-слой и Pure-Go DXGI захват в NV12, TASK-118)
- **Общий слой COM и переключение десктопа ([com_windows.go](file:///c:/DeskRemote/com_windows.go), [wasapi_windows.go](file:///c:/DeskRemote/wasapi_windows.go))**:
  - Объявления `comGUID`, `comVtbl`, `comCall` (буфер расширен с `[8]uintptr` до `[16]uintptr` для вызовов D3D11/MF) и обёртки `comAddRef`/`comRelease`/`comQueryInterface`/`coInitMTA`/`hrError` вынесены из `wasapi_windows.go` в общий `com_windows.go`.
  - Добавлена функция `attachThreadToInputDesktop()` (`OpenInputDesktop` → `SetThreadDesktop` → `CloseDesktop`) для устойчивой работы выделенного `LockOSThread()` потока захвата при UAC и `Win+L`.
- **Нативный DXGI Desktop Duplication + `ID3D11VideoProcessor` ([native_dxgi_windows.go](file:///c:/DeskRemote/native_dxgi_windows.go), [native_dxgi_test.go](file:///c:/DeskRemote/native_dxgi_test.go))**:
  - Реализован `NativeDXGICapturer`: `ID3D10Multithread::SetMultithreadProtected(TRUE)`, приоритетная инициализация `IDXGIOutput5::DuplicateOutput1` (HDR→SDR на GPU через `B8G8R8A8_UNORM`) с fallback на `IDXGIOutput1::DuplicateOutput`, учёт поворота `DXGI_OUTDUPL_DESC.Rotation` через `VideoProcessorSetStreamRotation`.
  - Выделена промежуточная VRAM-текстура `stagingBGRA` (мгновенный `CopyResource` + `ReleaseFrame` без удержания блокировки DWM), преобразование `BGRA (Full RGB) → NV12 (BT.709 Studio)` и аппаратное масштабирование через `ID3D11VideoProcessor` в кольцевой пул из 6 `ID3D11Texture2D` `NV12` текстур с `ID3D11DeviceContext::Flush()`.
  - Опциональный серверный курсор (`drawMouse == true`) рисуется через `IDXGISurface1::GetDC` + `DrawIconEx` без ручных масок, а при `drawMouse == false` накладные расходы нулевые.
  - Добавлены ABI-тесты размеров структур и живой аппаратный тест `TestNativeDXGICaptureNV12`.

## [2.27.2] - 2026-12-09

### Security & Dependencies (Go 1.26.12 + `golang.org/x/*` upgrade)
- **Обновление Go toolchain (`go.mod`)**: базовая версия переведена с `go 1.25.0` на `go 1.26.12` (CI в `.github/workflows/ci.yml` подхватывает версию автоматически через `go-version-file: go.mod`).
- **Обновление зависимостей `golang.org/x/*` (`go.mod`, `go.sum`)**:
  - `golang.org/x/net`: `v0.58.0` → `v0.64.0`
  - `golang.org/x/crypto`: `v0.55.0` → `v0.60.0`
  - `golang.org/x/sys`: `v0.47.0` → `v0.51.0`
  - `golang.org/x/time`: `v0.14.0` → `v0.16.0`
- **Аудит уязвимостей (`govulncheck@v1.10.0 ./...`)**: `No vulnerabilities found` (`exit 0`) — закрыты все 38 ранее выявлявшихся находок в stdlib `go1.25.0` и 5 уязвимостей в `golang.org/x/net@v0.58.0`.
- **Документация**: актуализированы `README.md`, `BUILDING.md`, `GEMINI.md` и `PROJECT_STATUS.md`.

## [2.27.1] - 2026-12-09

### Changed (Phase 4c — Честный статус `keyframe_status` и синхронизация документации)
- **Честное подтверждение запроса ключевого кадра ([capture.go](file:///c:/DeskRemote/capture.go), [webrtc_datachannel.go](file:///c:/DeskRemote/webrtc_datachannel.go), [service_windows.go](file:///c:/DeskRemote/service_windows.go))**:
  - `ScreenBroadcaster.RequestKeyframe()` теперь возвращает `bool`: `true` только если свежий кэшированный `VPS/SPS/PPS + IDR` действительно был отправлен немедленно (`framesSinceIDR == 0`), и `false`, если запрос поставлен в очередь (`keyframeRequested`) до ближайшего GOP IDR либо асинхронно переслан в Worker.
  - В обеих ветках `dispatchControlDataChannelMessage` (строковая и JSON-команда) безусловное фиктивное `{"t":"keyframe_ack"}` заменено на структурированный `formatKeyframeStatusPayload(delivered)`: `{"t":"keyframe_status","delivered":true,"mode":"cached_idr"}` или `{"t":"keyframe_status","delivered":false,"mode":"queued_next_gop"}`.
  - Уточнены docstrings `RequestKeyframe` / `ForceKeyframe` в `capture.go` и `service_windows.go`.
- **Тесты и документация ([capture_test.go](file:///c:/DeskRemote/capture_test.go), [implementation_plan.md](file:///c:/DeskRemote/implementation_plan.md), [TASKS_150.md](file:///c:/DeskRemote/TASKS_150.md), [PROJECT_STATUS.md](file:///c:/DeskRemote/PROJECT_STATUS.md), [README.md](file:///c:/DeskRemote/README.md))**:
  - В `TestArtifactPreventionKeyframeAndDecoderSafety` добавлены проверки возвращаемого `bool` из `RequestKeyframe()` и обоих ответов `formatKeyframeStatusPayload`.
  - В дорожной карте Phase 4 отмечена выполненной (`v2.26.0`–`v2.27.1`), `TASK-130` переведён в `✅`, актуализированы `PROJECT_STATUS.md` и `README.md`.

## [2.27.0] - 2026-12-09

### Added (Phase 4b — Опциональная 2FA TOTP и доверенные устройства на 30 дней)
- **RFC 6238 TOTP и офлайн QR SVG ([totp.go](file:///c:/DeskRemote/totp.go), [go.mod](file:///c:/DeskRemote/go.mod))**:
  - Реализована генерация 160-битных Base32-секретов, `otpauth://totp/...` URI и constant-time проверка 6-значных кодов HMAC-SHA1 (шаг 30 с, окно `±1` шаг) с защитой от повторного использования кода (`totpReplayState`).
  - Добавлена локальная офлайн-генерация QR SVG (`data:image/svg+xml;base64,...`, без внешних сетевых запросов и в рамках текущего CSP `img-src 'self' blob: data:`) на базе минимального пакета `rsc.io/qr@v0.2.0` (0 транзитивных зависимостей).
  - Незавершённые мастера настройки хранятся только в памяти (`pendingTOTPSetups`, TTL 10 мин) и не записываются в `config.json` до подтверждения валидного 6-значного кода.
  - Секрет `totp_secret` в [config.go](file:///c:/DeskRemote/config.go) автоматически шифруется через Windows DPAPI и не логируется; в [main.go](file:///c:/DeskRemote/main.go) добавлен флаг аварийного сброса `-reset-totp`.
- **Доверенные устройства на 30 дней ([trusted_devices.go](file:///c:/DeskRemote/trusted_devices.go))**:
  - Реализовано хранение только SHA-256 хэшей токенов доверенных браузеров (`trusted_devices`, TTL 30 дней, лимит 16 устройств с вытеснением самого старого по `last_used_at`, нормализованные подписи `Браузер · ОС`).
  - После успешной авторизации по WebSocket с `trust_device: true` выдаётся одноразовый `device_claim` (TTL 60 с), который обменивается через `POST /api/auth/trusted-device/claim` на cookie `deskremote_device` (`HttpOnly; SameSite=Strict`, `Secure` при TLS/Cloudflare). Доверенное устройство освобождает от повторного ввода TOTP при входе по PIN; при `logout` доверие сохраняется и отзывается явно.
- **Независимый rate-limiting и WebSocket/HTTP API ([auth.go](file:///c:/DeskRemote/auth.go), [auth_security_api.go](file:///c:/DeskRemote/auth_security_api.go), [http_routes.go](file:///c:/DeskRemote/http_routes.go), [webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go))**:
  - Выделен отдельный `totpRateLimiter` (через общий `CheckAndVerifyFunc`), чтобы повторная отправка верного PIN не могла сбрасывать счётчик неверных попыток 2FA.
  - Сервер не раскрывает факт включения TOTP до проверки корректного PIN; при нехватке второго фактора возвращает `type: "totp_required"`. Одноразовые ссылки входа Telegram `/link` (out-of-band) сохраняют вход в один шаг.
  - Добавлены защищённые `session_token` (`X-PIN`) маршруты `/api/auth/security`, `/api/auth/totp/setup`, `/api/auth/totp/enable`, `/api/auth/totp/disable` (удалённо требует TOTP-код; с `localhost` также принимает PIN), `/api/auth/trusted-device/claim` и `/api/auth/trusted-devices/revoke`.
- **Веб-интерфейс и тесты ([index.html](file:///c:/DeskRemote/index.html), [webapp.js](file:///c:/DeskRemote/webapp.js), [webapp.css](file:///c:/DeskRemote/webapp.css), [web/copy-command.js](file:///c:/DeskRemote/web/copy-command.js), [totp_test.go](file:///c:/DeskRemote/totp_test.go))**:
  - В `#authForm` добавлен условный блок `#totpFieldGroup` с единым `<input type="text" inputmode="numeric" autocomplete="one-time-code" pattern="\d{6}" maxlength="6">` и чекбоксом `#trustDeviceCheckbox` (с `color-scheme: dark`, `accent-color` и `@supports not` fallback).
  - В `#settingsCard` добавлен подраздел «Безопасность (2FA)» (`#settingsSecurityView`) с QR-кодом, кнопкой копирования через новый ES-модуль `web/copy-command.js` (Invoker Commands `command="--copy"` + click fallback + `legacyCopy` для LAN HTTP), формой отключения 2FA и безопасным списком доверенных устройств (`createElement`/`textContent`, отзыв одного или всех).
  - Добавлен набор тестов [totp_test.go](file:///c:/DeskRemote/totp_test.go) (RFC 6238 Appendix B векторы, окно `±1`, anti-replay, QR SVG, DPAPI round-trip, lifecycle доверенных устройств и сквозной HTTP/WS сценарий с cookie и lockout).

## [2.26.0] - 2026-12-09

### Added (Phase 4a — Выбор монитора на лету, TASK-130)
- **Гибридное перечисление дисплеев ([monitors_windows.go](file:///c:/DeskRemote/monitors_windows.go))**:
  - Реализовано сопоставление выходов первичного DXGI-адаптера (`CreateDXGIFactory1` → `EnumAdapters1(0)` → `EnumOutputs(i)` → `GetDesc`, переиспользуя `comCall` из `wasapi_windows.go`) с Win32 `EnumDisplayMonitors` / `GetMonitorInfoW` по `DeviceName`, чтобы `ddagrab=output_idx=N` точно совпадал с порядком FFmpeg.
  - Дисплеи на вторичном GPU (отсутствующие на адаптере 0) автоматически маркируются `ddagrab_index = -1` (`capture_backend = "gdi"`) и захватываются областью через `gdigrab -offset_x -offset_y -video_size -i desktop`. Добавлен 2-секундный TTL-кэш, форс-обновление `RefreshMonitors()` и безопасный откат на основной экран при hot-unplug.
- **Захват и маппинг указателя ([capture_presets.go](file:///c:/DeskRemote/capture_presets.go), [capture.go](file:///c:/DeskRemote/capture.go), [capture_pipeline.go](file:///c:/DeskRemote/capture_pipeline.go), [input_windows.go](file:///c:/DeskRemote/input_windows.go))**:
  - Добавлен `BuildCaptureFilterForMonitor` (для `outputIdx <= 0` строка `ddagrab` остаётся байт-в-байт идентичной); `FFmpegPipeline.SetMonitor` подключён к `ScreenBroadcaster.SetMonitorIndex`. При смене монитора с другим соотношением сторон явный масштаб сбрасывается к нативному (`0×0`), сбрасываются `vps`/`sps`/`pps`/`lastIDR` и `dynamicBitrateKbps`.
  - В `refreshScreenBounds()` исправлено знаковое расширение 32-битных возвратов `GetSystemMetrics` (`int(int32(vx))`, `int(int32(vy))`, `int(int32(vw))`, `int(int32(vh))`), устраняющее переполнение координат для мониторов слева/выше основного.
  - Добавлены `mapCoordsToMonitor` и `mapCoordsToActiveMonitor` с clamping строго в границы выбранного дисплея и виртуального рабочего стола (`mapCoordsToPrimaryScreen` сохранён для обратной совместимости).
- **Worker IPC и сигналинг ([worker_windows.go](file:///c:/DeskRemote/worker_windows.go), [service_windows.go](file:///c:/DeskRemote/service_windows.go), [main.go](file:///c:/DeskRemote/main.go), [webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go), [webrtc_datachannel.go](file:///c:/DeskRemote/webrtc_datachannel.go))**:
  - Введены IPC-опкоды `ipcMsgMonitors` (`0x13`), `ipcMsgSelectMonitor` (`0x2B`) и `ipcMsgGetMonitors` (`0x2C`) с отправкой списка дисплеев из сессии пользователя и ресинхронизацией активного индекса при переподключении Worker.
  - Актуальные `monitors` и `active_monitor` передаются в `auth_ok`, а команды `get_monitors` и `select_monitor` (плюс push при изменении/hot-unplug) работают по `control` DataChannel и WebSocket.
- **Веб-интерфейс и тесты ([index.html](file:///c:/DeskRemote/index.html), [webapp.js](file:///c:/DeskRemote/webapp.js), [webapp.css](file:///c:/DeskRemote/webapp.css), [monitors_test.go](file:///c:/DeskRemote/monitors_test.go), [capture_test.go](file:///c:/DeskRemote/capture_test.go))**:
  - Добавлен подраздел «Монитор» (`#settingsMonitorView`, `role="radiogroup"`) в карточке настроек с бейджами `Основной`/`GDI` и кнопкой обновления, а также контекстная кнопка `#pillMonitor` в нижнем доке (видна только при `monitors.length > 1`). При смене экрана вызывается `resetWorkerDecoder()`.
  - Добавлены unit-тесты в `monitors_test.go` и обновлён `TestFFmpegPipelineContract`.

## [2.25.2] - 2026-12-09

### Refactored (Phase 3c — Декомпозиция `capture.go` и `webrtc_session.go`, интерфейс `VideoPipeline`, TASK-116)
- **Абстракция `VideoPipeline` ([capture_pipeline.go](file:///c:/DeskRemote/capture_pipeline.go))**:
  - Введены `PipelineConfig`, интерфейс `VideoPipeline` (`Start`, `SetBitrate`, `ForceIDR`, `SetDrawMouse`, `SetStaticVFR`, `SetMonitor`, `Telemetry`, `Stop`) и тонкая обёртка `FFmpegPipeline` над `ScreenBroadcaster` — прямой фундамент для нативного DXGI/MFT конвейера (`Wave 3 / v3.0.0`).
- **Декомпозиция `capture.go` → [capture_readers.go](file:///c:/DeskRemote/capture_readers.go)**:
  - Вынесены `computeVFRSampleDuration`, `computeEncoderQueueLagMs`, `buildAnnexBSample`, `runH264ReaderLoop` и `runHEVCReaderLoop`; из `capture.go` убран прямой импорт `h264reader`.
- **Декомпозиция `webrtc_session.go` → [webrtc_datachannel.go](file:///c:/DeskRemote/webrtc_datachannel.go)**:
  - Вынесены `isSelectedICEPairPrivateLAN`, `sendCurtainAck`, `dispatchMouseDataChannelMessage`, `dispatchControlDataChannelMessage` и структура `peerSession` со всеми методами управления треками и disconnect-grace таймером.
- **Тесты и документация ([capture_test.go](file:///c:/DeskRemote/capture_test.go), [curtain_test.go](file:///c:/DeskRemote/curtain_test.go), [implementation_plan.md](file:///c:/DeskRemote/implementation_plan.md), [TASKS_150.md](file:///c:/DeskRemote/TASKS_150.md), [GEMINI.md](file:///c:/DeskRemote/GEMINI.md), [BUILDING.md](file:///c:/DeskRemote/BUILDING.md), [PROJECT_STATUS.md](file:///c:/DeskRemote/PROJECT_STATUS.md))**:
  - Добавлен `TestFFmpegPipelineContract`; обновлены `readCaptureBundle` и хелпер чтения `webrtc_datachannel.go` в `curtain_test.go`.
  - Phase 2 и Phase 3 отмечены выполненными, закрыты `TASK-116`, `TASK-136` и `TASK-142`, актуализирован перечень встроенных веб-ассетов и тестовых файлов.

## [2.25.1] - 2026-12-09

### Refactored (Phase 3b — Нативные ES-модули без сборщика, TASK-116)
- **Выделение 5 автономных ES-модулей в `web/`**:
  - [web/storage.js](file:///c:/DeskRemote/web/storage.js) — `safeStorageGet`/`Set`/`Remove`, `escapeHtml`, `escapeAttr`.
  - [web/net-utils.js](file:///c:/DeskRemote/web/net-utils.js) — `calcWsReconnectDelay`, `normalizeTurnUrlsForClient`, `validateTurnInputField`, `isPrivateOrLocalAddress`, `isIPv6AddressStr`, `formatActiveRouteLabel`, `classifyClientNATFromStats`, `formatNatTypeLabel`.
  - [web/input-protocol.js](file:///c:/DeskRemote/web/input-protocol.js) — zero-alloc бинарные кодировщики мыши `encodeMouseMove`, `encodeMouseButton`, `encodeMouseWheel`, `encodeMouseRelative` (`0x01`–`0x05`).
  - [web/telemetry.js](file:///c:/DeskRemote/web/telemetry.js) — `telemetryHistory`, `sparklineHistory`, перцентили `p50`/`p95`, единая `formatBytes` (устранён дубль в `webapp.js`), `getResolutionLabel`, `calculateTargetBitrateKbps`, SVG sparkline.
  - [web/dom-actions.js](file:///c:/DeskRemote/web/dom-actions.js) — декларативный делегатор `bindDeclarativeActions`.
- **Entry-point и встроенная раздача ([index.html](file:///c:/DeskRemote/index.html), [webapp.js](file:///c:/DeskRemote/webapp.js), [http_routes.go](file:///c:/DeskRemote/http_routes.go))**:
  - [index.html](file:///c:/DeskRemote/index.html) подключает [webapp.js](file:///c:/DeskRemote/webapp.js) как `<script type="module" src="./webapp.js?v=2.25.1"></script>`.
  - `APP_ASSET_VERSION` переведён с `document.currentScript` (всегда `null` в ES-модулях) на `import.meta.url`.
  - Явно экспортирована `window.applyZoomTransform` для совместимости с [tests/test_e2e.py](file:///c:/DeskRemote/tests/test_e2e.py).
  - В [http_routes.go](file:///c:/DeskRemote/http_routes.go) расширен `//go:embed` до `web/*.js`, каждый встроенный модуль регистрируется явно на `/web/<name>.js` через `cachedStaticAsset` (gzip + `ETag`, `application/javascript; charset=utf-8`, без риска path traversal).
- **Тесты ([ui_smoke_test.go](file:///c:/DeskRemote/ui_smoke_test.go))**:
  - Добавлена проверка маршрутов всех 5 `/web/*.js`, HTTP `404` для `/web/nonexistent.js` и наличия `<script type="module"`.

## [2.25.0] - 2026-12-09

### Security & Refactored (Phase 3a — Удаление inline `on*=`, вынос `render-worker.js` и строгий CSP, TASK-142)
- **Вынос WebCodecs Render Worker ([render-worker.js](file:///c:/DeskRemote/render-worker.js), [webapp.js](file:///c:/DeskRemote/webapp.js), [http_routes.go](file:///c:/DeskRemote/http_routes.go))**:
  - 548-строчный dual WebGPU + WebGL 2.0 Render Worker извлечён из Blob URL шаблонной строки в отдельный файл `render-worker.js`, встроенный через `//go:embed` и раздаваемый по `/render-worker.js` (gzip + `ETag` + `Cache-Control: immutable` при `?v=`).
- **Полный отказ от inline-обработчиков `on*=` ([index.html](file:///c:/DeskRemote/index.html), [webapp.js](file:///c:/DeskRemote/webapp.js))**:
  - Все 91 inline-атрибутов `on*=` в `index.html` переведены на декларативные `data-action` / `data-change-action` / `data-input-action` / `data-enter-action` и единый делегированный биндер `addEventListener` (с проверкой `!event.isComposing` для `Enter` на `#customFpsInput`).
  - Все 3 inline-обработчика в карточках Task Switcher (`webapp.js`) заменены на `data-hwnd`/`data-title` + делегированный `click` и `addEventListener('error', ...)` на `<img>`, исключив интерполяцию `win.title` в JS-код.
  - Удалены лишние закрывающие теги `</script>` в конце `index.html`.
- **Строгий Content Security Policy и сопутствующие заголовки ([http_routes.go](file:///c:/DeskRemote/http_routes.go))**:
  - Внедрена функция `computeInlineHeadScriptHash` (`sync.Once`), автоматически вычисляющая `'sha256-...'` для единственного анти-FOUC `<script>` темы в `<head>` с нормализацией переводов строк `\r\n`/`\r` → `\n` (по CSP3).
  - Политика ужесточена до `default-src 'self'; script-src 'self' 'sha256-...' 'report-sample'; style-src 'self' 'unsafe-inline'; worker-src 'self'; img-src 'self' blob: data:; media-src 'self' blob:; font-src 'self' data:; connect-src 'self' ws: wss: blob: https://*.trycloudflare.com; manifest-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'`.
  - Добавлены заголовки `Cross-Origin-Opener-Policy: same-origin-allow-popups`, `Cross-Origin-Resource-Policy: same-origin` и `Permissions-Policy: camera=(), geolocation=(), microphone=()`.
- **Тесты ([ui_smoke_test.go](file:///c:/DeskRemote/ui_smoke_test.go))**:
  - Добавлены проверка маршрута `/render-worker.js` и тест `TestStrictCSPAndNoInlineHandlers` (отсутствие `'unsafe-inline'`/`'unsafe-eval'` в `script-src`, `worker-src 'self'`, `0` inline `on*=` в `index.html` и JS-файлах, ровно `1` inline `<script>`, CRLF→LF инвариантность `computeInlineHeadScriptHash`).

## [2.24.2] - 2026-12-09

### Refactored (Phase 2b — Компактный UI smoke-тест и разбиение `backend_test.go`, TASK-136)
- **Компактный UI smoke-тест ([ui_smoke_test.go](file:///c:/DeskRemote/ui_smoke_test.go))**:
  - 20 хрупких строковых UI-тестов (плюс `TestIndexHTMLGzip` и `TestLiquidGlassComparisonRouteDecommissioned`) свёрнуты в поддерживаемые `TestUICriticalDOMAndVersionSync` и `TestUIAssetRoutesCachingAndGzip` (критичные DOM ID, синхронность `VERSION` / `AppVersion` / `index.html`, gzip, `ETag` / `304`, заголовки безопасности и HTTP `404` на удалённых маршрутах).
  - Поведенческие Go-проверки из смешанных тестов сохранены полностью (в том числе выделены `TestForceKeyframeAtomicReset` и `TestSignalMessageQoSField`).
  - Хелпер `readUIBundle` заранее поддерживает опциональные `render-worker.js` и `web/*.js`.
- **Декомпозиция монолитного `backend_test.go` (5 393 строки удалено)**:
  - [capture_test.go](file:///c:/DeskRemote/capture_test.go) — энкодеры, пресеты, битрейт-матрица, VBV, AMF CBR, Zero-Copy фильтры, SPS/PPS, `ScreenBroadcaster`, auto-rollback, `dup_frames`.
  - [hevc_test.go](file:///c:/DeskRemote/hevc_test.go) — HEVC start-code equivalence, NALU-парсер, RFC 7798 payloader, `H265TrackWriter`.
  - [webrtc_test.go](file:///c:/DeskRemote/webrtc_test.go) — SDP, RTP cadence, playout-delay, MTU/SettingEngine, GCC/BWE, Direct LAN P2P, QoS/DSCP AF41, `peerSession`, WebSocket ping/pong, TURN.
  - [input_test.go](file:///c:/DeskRemote/input_test.go) — `InputMessage`, раскладки, extended keys, координаты виртуального стола, бинарный парсер, multi-touch.
  - [system_test.go](file:///c:/DeskRemote/system_test.go) — Win32-структуры, async logger, Job Object, таймер/приоритет, служба, UIAccess manifest, WoL, Telegram, `cloudflared`, `PinRateLimiter`.
  - [bench_test.go](file:///c:/DeskRemote/bench_test.go) — все 8 бенчмарков `Benchmark*`.

## [2.24.1] - 2026-12-09

### Changed (Phase 2a — Отключение UPX по умолчанию)
- **Скрипт сборки ([build.ps1](file:///c:/DeskRemote/build.ps1))**:
  - Упаковка UPX отключена по умолчанию (меньше ложных срабатываний Windows Defender и быстрее локальная сборка).
  - Добавлен явный флаг `-UseUpx` для opt-in сжатия (`if ($UseUpx -and -not $NoUpx)`); старый флаг `-NoUpx` сохранён как обратно совместимый no-op.
- **Документация ([BUILDING.md](file:///c:/DeskRemote/BUILDING.md), [README.md](file:///c:/DeskRemote/README.md))**:
  - Актуализированы команды локальной и релизной сборки под новый режим без UPX по умолчанию.

## [2.24.0] - 2026-12-09

### Added & Improved (Wave 2b — Реальное снижение трафика на статике Static VFR, TASK-120)
- **Честный DXGI Static VFR (`dup_frames=false` + `-fps_mode vfr`) ([capture.go](file:///c:/DeskRemote/capture.go), [capture_presets.go](file:///c:/DeskRemote/capture_presets.go), [config.go](file:///c:/DeskRemote/config.go), [config_api.go](file:///c:/DeskRemote/config_api.go), [main.go](file:///c:/DeskRemote/main.go))**:
  - `adaptiveFPS` жёстко связан с `dupFrames` (`dupFrames = false` по умолчанию на DXGI при `static_vfr = true`; при GDI fallback `dupFrames` принудительно выставляется в `true`). Настройки `static_vfr` добавлены в `Config`, `GET/POST /api/config`, `auth_ok` и DataChannel `control` (`{ t: "static_vfr", static_vfr: bool }`).
  - При `!isGDI && !dupFrames` к аргументам FFmpeg добавляется `-fps_mode vfr` рядом с `ddagrab=...:dup_frames=false` (для AMF сохранён `-rc cbr`).
  - Добавлена функция `computeVFRSampleDuration`: в H.264 и HEVC циклах чтения при `!dupFrames && framesCount > 1` передаётся реальный wall-clock RTP `Duration`, ограниченный диапазоном `[frameDur/2, 2s]`.
  - Порог подтверждения стабильности новой конфигурации (`minStableFrames`) снижен с `30` до `1` при `!dupFrames` во всех 4 точках (H.264 и HEVC), чтобы статичный рабочий стол не вызывал ложный откат.
  - Добавлена защита `computeEncoderQueueLagMs`: при паузе `out_time_us` или выходе из простоя `> 250 мс` в VFR-режиме опорное время перепривязывается, исключая ложный рост `encoder_queue_lag_ms`; в `VideoStreamTelemetry` добавлены `dup_frames` и `static_idle`.
  - Подтверждён static-aware fallback в `RequestKeyframe()`: при `!dupFrames && framesSinceIDR == 0 && len(lastIDR) > 0` и простое `> 1.5 с` (как и при старте) повторно отправляются `SPS+PPS+lastIDR` (или `VPS+SPS+PPS+lastIDR` для HEVC) с `Duration: 0`, не сбрасывая `static_idle`.
- **Синхронизация Worker IPC в режиме службы ([worker_windows.go](file:///c:/DeskRemote/worker_windows.go), [service_windows.go](file:///c:/DeskRemote/service_windows.go), [input_windows.go](file:///c:/DeskRemote/input_windows.go), [webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go))**:
  - Добавлен опкод `ipcMsgDupFrames` (`0x29`) и `SessionManager.SendDupFrames(dup)` с отправкой при переключении `SetDupFrames` (в режиме `externalSource`) и автоматической ресинхронизацией при переподключении Worker.
- **UI и static-aware watchdog ([index.html](file:///c:/DeskRemote/index.html), [webapp.js](file:///c:/DeskRemote/webapp.js))**:
  - В `#settingsQualityView` добавлен переключатель `Экономия трафика на статике (VFR)` (`#staticVfrCheckbox`, `addEventListener('change', ...)`, без `onclick`).
  - В `updateDiagnostics` при активных свежих метриках (`< 3.5 с`) и `dup_frames === false` отсутствие новых кадров не считается фризом, не вызывает спам `requestKeyframe()` и отображает зелёный статус VFR-статики в `nodeStream` и `#statEncoderQueue` (пороги `> 2500` / `> 5500` для активного CFR-режима сохранены).
- **Документация и тесты ([network_adaptation_test.go](file:///c:/DeskRemote/network_adaptation_test.go), [implementation_plan.md](file:///c:/DeskRemote/implementation_plan.md), [TASKS_150.md](file:///c:/DeskRemote/TASKS_150.md), [PROJECT_STATUS.md](file:///c:/DeskRemote/PROJECT_STATUS.md))**:
  - Добавлены unit-тесты `TestStaticVFRHelpersAndIPC` (wall-clock `computeVFRSampleDuration`, защита `computeEncoderQueueLagMs`, связь `SetAdaptiveFPS`/`SetDupFrames`, GDI-ограничение, static-idle `RequestKeyframe` и round-trip `ipcMsgDupFrames 0x29`).

## [2.23.0] - 2026-12-09

### Added & Improved (Wave 2a — TURN over TLS 443, диагностика NAT через `pion/stun/v4` и IPv6)
- **RFC 5780 диагностика NAT хоста ([nat_probe.go](file:///c:/DeskRemote/nat_probe.go), [main.go](file:///c:/DeskRemote/main.go), [webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go))**:
  - Добавлена односокетная `udp4` STUN-проба на `github.com/pion/stun/v4` (опрос `stun.cloudflare.com:3478` и `stun.l.google.com:19302` с таймаутом `2.5 с`, повтором при потере пакета и 5-минутным кэшем с коалесированием запросов), классифицирующая хост как `open`, `cone`, `symmetric` или `udp_blocked` с флагом `has_ipv6`.
  - Результат передаётся клиенту мгновенно в `auth_ok` (при горячем кэше) либо асинхронно отдельным сообщением `type: "nat_info"` без задержки старта соединения.
- **TURN over TLS (порт 443), IPv6 и фильтрация виртуальных NIC ([config.go](file:///c:/DeskRemote/config.go), [config_api.go](file:///c:/DeskRemote/config_api.go), [network_lan.go](file:///c:/DeskRemote/network_lan.go), [webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go))**:
  - В `Config` и `GET/POST /api/config` добавлены `turn_tls_server` (`turns:host:443?transport=tcp`) и `enable_ipv6` (`*bool`, по умолчанию `true`).
  - Добавлен хелпер `parseTURNURLs(turnServer, turnTLSServer)`: поддержка списков через запятую/точку с запятой/перенос строки, валидация `turn:`/`turns:`, авто-добавление `?transport=tcp` (или `&transport=tcp`) к `turns:` без явного транспорта, дедупликация и сборка единого `webrtc.ICEServer`.
  - В [webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go) удалён проблемный `settingEngine.SetNAT1To1IPs(localIPs, webrtc.ICECandidateTypeHost)` (вызывал `ErrInvalidNAT1To1IPMapping` на ПК с `≥ 2` локальными адресами); вместо него при `hasPhysicalInterface()` применяется `settingEngine.SetInterfaceFilter(!isVirtualInterfaceName)` с безопасным fallback для VM/облака.
  - Явное управление IPv6-кандидатами через `settingEngine.SetNetworkTypes` (`UDP4` + `UDP6` при `enable_ipv6`, иначе `UDP4`; `pion/ice/v4@v4.4.9` обрабатывает TURN TCP/TLS независимо через `turnNetworkTypesForURL`).
  - Список STUN-серверов сокращён с 7 до 3 (`cloudflare`, `google`, `google1`) для ускорения ICE gathering.
  - В [network_lan.go](file:///c:/DeskRemote/network_lan.go) добавлены `hasPhysicalInterface()` и `GetGlobalIPv6Addresses()`.
- **Интерфейс настроек и диагностики ([index.html](file:///c:/DeskRemote/index.html), [webapp.js](file:///c:/DeskRemote/webapp.js))**:
  - В `#settingsTunnelView` добавлены поле `TURN over TLS (порт 443)` с подсказкой (`aria-describedby`) и валидацией URI на `blur`/сохранении (`aria-invalid`), чекбокс `IPv6-кандидаты (прямой P2P в обход CGNAT)` и кнопка `Проверить TURN` (временный `RTCPeerConnection` с `iceTransportPolicy: 'relay'`, вывод протокола и времени отклика в `role="status"` / `aria-live="polite"`, подключение через `addEventListener` без `onclick`).
  - В `#statsCard` неточная подпись `Cloudflare Tunnel (P2P)` заменена на реальный маршрут (`Direct LAN IPv4/IPv6`, `Direct WAN P2P IPv4/IPv6`, `TURN Relay TLS 443 / TCP / UDP`), добавлена строка `Тип NAT` (`Хост: … · Клиент: …`, клиентский классификатор `classifyClientNATFromStats` с fallback для mDNS/Safari) и предупреждение `#natWarningRow` при `Symmetric + Symmetric` или `UDP Blocked`.
- **Тесты ([nat_probe_test.go](file:///c:/DeskRemote/nat_probe_test.go), [backend_test.go](file:///c:/DeskRemote/backend_test.go))**:
  - Добавлены `TestParseTURNURLs`, `TestClassifyHostNAT`, `TestProbeHostNATSingleSocket` (на локальных mock UDP STUN-сокетах) и `TestConfigEnableIPv6DefaultAndOverride`; `TestDirectLANP2PFeature` обновлён на проверку `SetInterfaceFilter` / `SetNetworkTypes` и отсутствие `SetNAT1To1IPs`.

## [2.22.1] - 2026-12-09

### Security & Maintenance (Phase 1c — Обновление Pion WebRTC v4, `govulncheck` и синхронизация документации)
- **Обновление WebRTC-стека и зависимостей ([go.mod](file:///c:/DeskRemote/go.mod), [go.sum](file:///c:/DeskRemote/go.sum), [qos_windows.go](file:///c:/DeskRemote/qos_windows.go))**:
  - `github.com/pion/webrtc/v4`: `v4.0.0 → v4.2.29` (включая транзитивные `pion/ice/v4 v4.4.9`, `pion/dtls/v3 v3.1.16`, `pion/sctp v1.12.1`, `pion/srtp/v3 v3.1.3`, `pion/datachannel v1.6.4`, `pion/mdns/v2 v2.2.2`, `pion/rtcp v1.2.20`, `pion/sdp/v3 v3.0.20`, `pion/stun/v4 v4.0.1`, `pion/turn/v5 v5.1.3`, `pion/transport/v5 v5.1.5`). Дефолтный `receiveMTU` в `pion/webrtc/v4@v4.2.29` теперь `1500` байт (ранее `1460`), `outboundMTU` — `1200`.
  - `github.com/pion/interceptor`: `v0.1.37 → v0.1.53`, `github.com/pion/rtp`: `v1.8.9 → v1.10.6`.
  - Импорты [qos_windows.go](file:///c:/DeskRemote/qos_windows.go) переведены с `github.com/pion/transport/v3` на `github.com/pion/transport/v5` для совместимости с `SettingEngine.SetNet`.
  - `github.com/gorilla/websocket`: `v1.5.3 → v1.5.4-0.20240701034025-d67f41855da4` (устранена находка `GO-2026-6278` — слабый PRNG для WebSocket mask key).
- **Аудит `govulncheck` (`v1.1.4` с `GOTOOLCHAIN=go1.25.0`)**:
  - По `github.com/pion/*` и `github.com/gorilla/websocket` — **0 затрагивающих код уязвимостей**.
  - Оставшиеся 38 записей относятся к стандартной библиотеке `go1.25.0` (из них 5 также привязаны к `golang.org/x/net@v0.58.0`, исправлены в `v0.60.0`); `golang.org/x/net >= v0.59.0`, `x/crypto >= v0.60.0` и `x/sys >= v0.51.0` требуют Go `>= 1.26.0`. Рекомендуется отдельным шагом обновить Go toolchain в системе и `go.mod` до `go1.26.11+` (автозагрузка `go1.26.12` в текущей среде превысила 3 мин и была отменена).
- **Документация ([implementation_plan.md](file:///c:/DeskRemote/implementation_plan.md), [TASKS_150.md](file:///c:/DeskRemote/TASKS_150.md), [README.md](file:///c:/DeskRemote/README.md), [PROJECT_STATUS.md](file:///c:/DeskRemote/PROJECT_STATUS.md))**:
  - Phase 1 отмечена выполненной (`v2.21.2 – v2.22.1`), в `TASKS_150.md` закрыты `TASK-135` и `TASK-143`, в `Wave 2a` ссылка `pion/stun/v3` обновлена на `pion/stun/v4`, синхронизированы разделы безопасности и актуального состояния проекта.

## [2.22.0] - 2026-12-09

### Security (Phase 1b — Двухуровневый TLS Root CA / Leaf и одноразовые ссылки Telegram)
- **Двухуровневый локальный TLS ([tls_cert.go](file:///c:/DeskRemote/tls_cert.go), [http_routes.go](file:///c:/DeskRemote/http_routes.go), [.gitignore](file:///c:/DeskRemote/.gitignore))**:
  - Заменена одноуровневая самоподписанная схема на долгоживущий локальный Root CA ECDSA P-256 (`ca-cert.pem`, 10 лет, `IsCA=true`, `MaxPathLen=0`) с приватным ключом `ca-key.dpapi`, защищённым Windows DPAPI + NTFS ACL, и серверный leaf-сертификат (`cert.pem` + `key.pem`, 365 дней, `IsCA=false`, `ExtKeyUsageServerAuth`, `≤ 825` дн.).
  - `GetTLSConfig()` теперь подключает динамический `GetCertificate` для бесшовного перевыпуска leaf-сертификата без перезапуска сервера при смене LAN IP (DHCP) с сохранением исходного Root CA.
  - Эндпоинты `/cert.crt` и `/api/tls/cert` отдают Root CA PEM с заголовками `X-DeskRemote-TLS-Model: ca-v2` и `Cache-Control: no-cache`.
  - В `.gitignore` добавлен шаблон `*.dpapi`.
  - **Миграция**: при обнаружении устаревшего одноуровневого `cert.pem` (`IsCA=true`) он автоматически заменяется цепочкой `[leaf, RootCA]` с записью в лог; пользователям, ранее добавлявшим `/cert.crt` в доверенные корневые центры, необходимо **однократно переустановить `/cert.crt`**.
- **Одноразовые ссылки входа для Telegram с TTL 3 минуты ([auth.go](file:///c:/DeskRemote/auth.go), [main.go](file:///c:/DeskRemote/main.go), [webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go), [bot.go](file:///c:/DeskRemote/bot.go), [webapp.js](file:///c:/DeskRemote/webapp.js))**:
  - `NotifyTunnelReady`, `/start`, `/help`, `/link` и `/pin` больше не отправляют постоянный PIN в открытом виде в историю Telegram-чата; вместо него генерируется одноразовый 256-битный hex-токен (`issueOneTimeLoginToken` / атомарный `consumeOneTimeLoginToken`, TTL 3 мин, пул до 16 токенов), передаваемый во фрагменте URL `#login=<token>` (не попадает в HTTP/Cloudflare-логи и заголовок `Referer`).
  - Клиент [webapp.js](file:///c:/DeskRemote/webapp.js) при загрузке считывает `#login=<64-hex>`, сразу очищает фрагмент из адресной строки (`history.replaceState`) и однократно обменивает `login_token` по WebSocket `/ws` на стандартный 12-часовой `session_token` без повторной отправки при реконнекте.
  - В [bot.go](file:///c:/DeskRemote/bot.go) удалено/замаскировано (`[REDACTED]`) логирование открытого PIN при выполнении `/pin <newPIN>`.
- **Тесты ([tls_test.go](file:///c:/DeskRemote/tls_test.go), [auth_test.go](file:///c:/DeskRemote/auth_test.go))**:
  - Изолированы файловые TLS-тесты во временных директориях (`t.TempDir()`), добавлены `TestGenerateTwoTierTLS`, `TestTLSLeafRotationAndLegacyMigration`, `TestOneTimeLoginTokenSingleUseAndExpiry`, `TestTelegramAccessLinksNoPlaintextPIN` и `TestWebSocketOneTimeLoginAuth`.

## [2.21.2] - 2026-12-09

### Security (Phase 1a — DPAPI шифрование `config.json`, NTFS ACL и глобальный backoff PIN)
- **Шифрование секретов `config.json` через Windows DPAPI (TASK-135, [dpapi_windows.go](file:///c:/DeskRemote/dpapi_windows.go), [config.go](file:///c:/DeskRemote/config.go))**:
  - Токен Cloudflare (`tunnel_token`), токен Telegram-бота (`telegram_bot_token`) и пароль TURN (`turn_password`) при сохранении автоматически шифруются через `CryptProtectData` (`CRYPTPROTECT_LOCAL_MACHINE | CRYPTPROTECT_UI_FORBIDDEN` с энтропией `DeskRemote-DPAPI-v1`, префикс `dpapi:`), оставаясь доступными как в интерактивной сессии, так и в Windows Service (`LocalSystem`) на том же ПК.
  - Существующие открытые значения прозрачно мигрируют в DPAPI при загрузке `loadConfig()`; повреждённые/чужие DPAPI-блоки сбрасываются в пустую строку (fail-closed) без утечки шифротекста.
  - Добавлен хелпер `restrictFileACLToPrivileged(path)` (SDDL с отключением наследования: доступ только для `LocalSystem`, `BUILTIN\Administrators` и SID текущего пользователя), применяемый к `config.json`.
- **Глобальный прогрессивный backoff для внешних попыток PIN (TASK-143, [auth.go](file:///c:/DeskRemote/auth.go))**:
  - После 3 неверных попыток ввода PIN с любых внешних (не локальных / не LAN) IP включается нарастающая задержка (`1s → 2s → 4s → 8s → 16s → cap 30s`) без постоянной блокировки владельца и с затуханием через 15 минут.
  - `localhost` и приватные LAN-подсети полностью исключены из глобального backoff.
- **Тесты ([auth_test.go](file:///c:/DeskRemote/auth_test.go))**:
  - Добавлены `TestGlobalExternalPINBackoff` и `TestDPAPIConfigSecretEncryptionAndACL`.

## [2.21.1] - 2026-12-09

### Fixed & Enhanced (Wave 1d — Живучий реконнект ICE Restart, `reset_pc` и WS Backoff)
- **Изоляция `peerSession` по поколению `pcGen` и `reset_pc` ([webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go), [main.go](file:///c:/DeskRemote/main.go))**:
  - Состояние каждого `PeerConnection` вынесено в `peerSession` с монотонным счётчиком поколений `activeGen`, исключающим отписку треков, сброс клавиш или очистку `controlDC` нового соединения отложенным `Closed`-колбэком старого `pc`.
  - Добавлена поддержка `ice_restart` для `offer` и команды `reset_pc` для мгновенного пересоздания `PeerConnection` на живом WebSocket без повторной авторизации.
  - Введено 2-секундное grace-окно при `PeerConnectionStateDisconnected`, чтобы кратковременный обрыв Wi-Fi не провоцировал лишний перезапуск FFmpeg.
  - Таймер истечения сессии `sessionExpiryTimer` теперь закрывает текущий активный `peerSession` и WebSocket.
- **Авто-восстановление P2P и WebSocket на клиенте ([webapp.js](file:///c:/DeskRemote/webapp.js))**:
  - При `disconnected` (после grace 2 с) и `failed` запускается `triggerIceRestart()` с таймаутом 6 с и автоматической эскалацией в `reset_pc` + пересоздание `PeerConnection` (или закрытие WebSocket при потере сигналинга).
  - При закрытии старого `pc` сбрасываются все обработчики и проверяется `pc === myPC`.
  - В `ws.onclose` внедрён exponential backoff (`1s → 2s → 4s → 8s → 16s → cap 30s`) с джиттером `±25%` (сброс только после `auth_ok`).
  - Добавлен клиентский **WS pong-watchdog (35 с)** для принудительного переподключения зависших half-open сокетов в 4G/5G и подписка на события `online` / `navigator.connection.change`.
  - В WebCodecs Render Worker добавлен счётчик поколений `workerStreamGen` (закрытие старого `readable` больше не сбрасывает `workerHasKeyFrame` нового потока) и передача `codec` в `init_decoder`.
- **Документация и тесты ([backend_test.go](file:///c:/DeskRemote/backend_test.go), [implementation_plan.md](file:///c:/DeskRemote/implementation_plan.md))**:
  - Добавлен `TestPeerSessionGraceAndReconnectWiring`.
  - В проектном `implementation_plan.md` синхронизирована обновлённая дорожная карта с отметками о выполнении Волны 1 (`v2.20.2`–`v2.21.1`).

## [2.21.0] - 2026-12-09

### Added & Enhanced (Wave 1c — Адаптивный джиттер-буфер и два DataChannel)
- **Адаптивный джиттер-буфер и управляемый `PlayoutDelayController` ([main.go](file:///c:/DeskRemote/main.go), [network_lan.go](file:///c:/DeskRemote/network_lan.go), [webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go), [webapp.js](file:///c:/DeskRemote/webapp.js))**:
  - На сервере добавлен `PlayoutDelayController` с тремя состояниями: `PlayoutModeDisabled` (дефолт — не подавляет NACK до подтверждения LAN и в WAN), `PlayoutModeLANZero` (`min=0, max=0`) и `PlayoutModeWANReset` (30 пакетов с `min=0, max=100` для сброса sticky `max=0` в Chromium при переходе LAN → WAN).
  - Добавлена проверка приватности адресов `IsPrivateOrLocalIP` / `isPrivateOrLocalAddress` (исключает глобальный IPv6 `2000::/3`, публичный IPv4 и высоколатентные VPN с `RTT > 5 мс` из режима `0 ms`).
  - На клиенте выбор активной пары идёт через `transport.selectedCandidatePairId`; на WAN видео-буфер рассчитывается как `clamp(25..80 мс, jitter * 2 + RTT)` с гистерезисом `≥ 5 мс` (поддерживается `localStorage.deskremote_jitter_mode = "auto"`), а аудио catch-up порог ослаблен с `0.04 с` (LAN) до `0.15 с` (WAN).
- **Разделение DataChannel на два канала ([webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go), [webapp.js](file:///c:/DeskRemote/webapp.js))**:
  - `input-mouse` (`ordered: false, maxRetransmits: 0`) используется только для координат мыши `mm`/`mrel` (без Head-of-Line блокировки, с fallback на `control`).
  - `control` (`ordered: true`) используется для кликов `md`/`mu`/`mw`, клавиатуры, макросов, шторки, качества, `jitter_mode`, телеметрии и всех ответов сервер → клиент (сохранена обратная совместимость с legacy-каналом `"input"`).
  - Перед отправкой кнопок `md`/`mu` на виртуальном трекпаде принудительно сбрасывается накопленная дельта `flushTrackpadDelta()`.
  - Обработка DataChannel на сервере унифицирована в `dispatchMouseDataChannelMessage` и `dispatchControlDataChannelMessage` (удалено ~220 строк дублирования между Service и Standalone).
- **Тесты ([backend_test.go](file:///c:/DeskRemote/backend_test.go))**:
  - Обновлены `TestIndexHTMLLowLatencyJitterBufferZero` и `TestFrontendBinaryInputAndAudioThreshold`, добавлен `TestPlayoutDelayControllerAndPrivateAddressCheck`.

## [2.20.3] - 2026-12-09

### Fixed & Enhanced (Wave 1b — Починка GCC ABR, Worker IPC и `captureLoop`)
- **Исправлен критический выход `captureLoop` в режиме службы ([capture.go](file:///c:/DeskRemote/capture.go))**:
  - После завершения `runCaptureSession` добавлена проверка `&& !hasWorkerFrameHook.Load()`, чтобы рестарт FFmpeg в процессе Worker (где `len(tracks) == 0`) больше не завершал цикл захвата навсегда.
- **Устранена самоотмена адаптивного битрейта GCC ([capture.go](file:///c:/DeskRemote/capture.go))**:
  - В `queueBitrateReconfigureLocked` введён счётчик поколений `bitrateRestartGen` вместо строгого сравнения `b.dynamicBitrateKbps != targetKbps`, которое молча отменяло реконфигурацию при колебаниях оценки GCC `< 10%` во время ожидания таймера.
  - При возврате оценки внутрь deadband активный таймер отменяется; при `severeDrop` реконфигурация больше не блокируется текущим таймером в пределах `10%`.
  - В `UpdateQuality` сброс `dynamicBitrateKbps`, `bandwidthEstimateKbps` и таймера реконфигурации перенесён до раннего выхода `if b.externalSource`.
- **Проброс GCC-битрейта, телеметрии и кодека через Worker IPC ([worker_windows.go](file:///c:/DeskRemote/worker_windows.go), [service_windows.go](file:///c:/DeskRemote/service_windows.go))**:
  - Добавлены опкоды `ipcMsgTelemetry` (`0x12`, Worker → Service, раз в 1 с), `ipcMsgDynamicBitrate` (`0x28`, Service → Worker, троттлинг 500 мс / 5% / `severeDrop` без двойного EWMA) и `ipcMsgCodec` (`0x2A`, Service → Worker).
  - При переподключении Worker автоматически ресинхронизируются активный кодек и динамический битрейт; `GetVideoStreamTelemetry()` в Session 0 возвращает живые метрики энкодера Worker.
- **Тесты ([network_adaptation_test.go](file:///c:/DeskRemote/network_adaptation_test.go))**:
  - Запись `ADAPTIVE_BITRATE_REPORT.md` перенесена в `t.TempDir()` (запись в корень включается через `DESKREMOTE_WRITE_REPORTS=1`), чтобы `go test` не пачкал рабочий Git.
  - Добавлены `TestGCCBitrateReconfigureSurvivesSmallJitter` и `TestExternalTelemetryAndCaptureLoopWorkerHook`.

## [2.20.2] - 2026-12-09

### Fixed & Enhanced (Wave 1a — ReceiveMTU, QoS AF41 и стабилизация cloudflared)
- **Убран заниженный `SetReceiveMTU(1200)` ([webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go))**:
  - Удалено искусственное ограничение входящего UDP-буфера `settingEngine.SetReceiveMTU(RTPOutboundMTU)`, чтобы не обрезать входящие DTLS-сертификаты и крупные SCTP/STUN-пакеты; исходящая RTP-пакетизация по-прежнему фиксирована на 1200 байт.
  - Чтение RTCP аудио-отправителя переведено на `rtpAudioSender.ReadRTCP()` вместо ручного 1200-байтного буфера.
- **Корректный класс QoS / DSCP для видео ([qos_windows.go](file:///c:/DeskRemote/qos_windows.go), [webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go))**:
  - Приоритет видеопотока переведён с `DSCP_EF` (голосовая очередь `AC_VO`) на `DSCP_AF41` (видеоочередь `WMM AC_VI`, TOS `0x88`) по RFC 8837, устраняя деградацию агрегации A-MPDU на домашних Wi-Fi роутерах и расхождение с полем `QoS` в `auth_ok`.
- **Стабилизация `cloudflared` (TASK-134, [tunnel.go](file:///c:/DeskRemote/tunnel.go), [config.go](file:///c:/DeskRemote/config.go), [main.go](file:///c:/DeskRemote/main.go))**:
  - Добавлен экспоненциальный backoff (`2s → 4s → 8s → 16s → 32s → 60s`) с джиттером `±20%` и сбросом счётчика после 60 с стабильной работы после регистрации соединения.
  - Добавлена опция `tunnel_protocol` (`auto` / `quic` / `http2`) и двухконтурный авто-фоллбэк на `--protocol http2` (при 2 ранних падениях подряд или ≥ 4 ошибках QUIC за 60 с в активном процессе).
  - Исправлен жёсткий адрес `http://localhost:8080` для Quick Tunnel — теперь передаётся фактический `GetHTTPPort()`.
- **Тесты ([backend_test.go](file:///c:/DeskRemote/backend_test.go))**:
  - Обновлены `TestWebRTCFixedMTU1200AndSettingEngine` и `TestDSCP46QoSConfiguration`, добавлен `TestCloudflaredTunnelHelpers`.

## [2.20.1] - 2026-12-09

### Fixed & Changed (Phase 0 — Гигиена репозитория, CI и синхронизация документации)
- **Защита локальных TLS-ключей и фиксация базовой истории**:
  - В `.gitignore` добавлены правила `*.pem`, `*.crt`, `*.key`, исключающие случайный коммит локальных сертификатов и приватных ключей.
  - Накопленные изменения `v2.16.0–v2.20.0` зафиксированы отдельным базовым коммитом.
- **Устранение предупреждений `go vet ./...` (`curtain_windows.go`, `curtain_test.go`)**:
  - Сигнатуры `lowLevelKeyboardProc` и `lowLevelMouseProc` переведены на типизированные указатели `*kbdLLHookStruct` и `*msLLHookStruct` вместо ручного приведения `uintptr` через `unsafe.Pointer(lParam)`.
  - Удалён неиспользуемый импорт `"unsafe"` из `curtain_test.go` и добавлена проверка ненулевых callback-дескрипторов `syscall.NewCallback` в `TestCurtainLowLevelHookFilter`.
- **Windows CI и стабильность тестов (TASK-148)**:
  - Добавлен workflow `.github/workflows/ci.yml` для `windows-latest`: `go mod verify`, `go vet ./...`, `go test -short -v -count=1 ./...` и сборка GUI-бинарника.
  - В `TestDetectedEncoderPipeline` добавлен пропуск при отсутствии `ffmpeg.exe` в CI-раннере.
  - В `TestV220Features` жёсткая проверка `"2.20.0"` заменена на динамическую сверку с `AppVersion`.
- **Синхронизация документации и архивация отчётов**:
  - Исторические отчёты (`AUDIT_REPORT.md`, `AUDIT_REPORT_NEW.md`, `CODE_REVIEW_DEEP.md`, `audit_results.json`) перенесены в `docs/archive/`.
  - `implementation_plan.md` заменён актуальным 6-фазным roadmap (`Phase 0–5`), согласованным с `TASKS_150.md`.
  - В `TASKS_150.md` снята ошибочная отметка `✅` с `TASK-121` (поскольку `RequestKeyframe` без нативного энкодера не вызывает принудительный IDR в FFmpeg) и обновлена `TASK-148`.
  - Актуализированы `README.md` (LAN HTTPS на порту `8443`, поведение начального 8-значного PIN), `PROJECT_STATUS.md` и `GEMINI.md` (Go 1.25, `//go:embed`, `go vet ./...`, правило «Одна версия — один коммит»).

## [2.20.0] - 2026-11-24

### Added & Enhanced (Архитектурные оптимизации, производительность и AMOLED)
- **Динамическая генерация ключевых кадров IDR по запросу клиента (TASK-121)**:
  - В обработчик DataChannel (`webrtc_session.go`, `capture.go`, `worker_windows.go`) добавлена поддержка строковых и JSON-команд `{"type": "request_keyframe"}` и `force-keyframe` / `force_keyframe`.
  - Устранена необходимость перезапуска конвейера FFmpeg при запросе ключевого кадра: cached parameter sets (SPS/PPS для H.264, VPS/SPS/PPS для HEVC) внедряются непосредственно в поток данных без прерывания видеосеанса и без черного экрана.
  - Устранено дублирование SPS/PPS параметров на всех последующих P-кадрах: флаг `keyframeRequested` сбрасывается атомарно (`CompareAndSwap`) сразу после инжекции в первый же кадр.
  - Клиенту отправляется мгновенный ACK подтверждения через DataChannel (`keyframe_ack`).
  - Добавлены методы `ForceKeyframe()` на `*ScreenBroadcaster` и `*SessionManager`.
- **Кэширование GDI дескрипторов и оптимизация диспетчера окон (TASK-127, TASK-128)**:
  - В `windows_mgr.go` реализовано персистентное кэширование иконок приложений `globalIconCache` с блокировками чтения/записи `sync.RWMutex` и негативным кэшированием, исключающее повторные обращения к Win32 GDI и утечки дескрипторов `HICON`, `HDC` и `HBITMAP`.
  - Внедрен семафор пула воркеров `thumbnailSem` (до 4 параллельных захватов) и LRU/TTL кэш миниатюр окон `thumbnailCache` (TTL 1.5 с) для защиты пула GDI и мгновенного отображения попапа Task Switcher.
  - Добавлена функция параллельного захвата миниатюр нескольких окон `CaptureWindowThumbnailsParallel`.
  - Исправлен даунскейлинг в `CaptureWindowThumbnail`: исключено растяжение миниатюр при ширине окна менее 360 пикселей.
- **Тема оформления «AMOLED Pure Black» (TASK-012)**:
  - Добавлена новая тема `amoled` («AMOLED Pure Black») в `webapp.css`, `index.html` и `webapp.js`.
  - Чистый черный фон `#000000`, нулевое размытие карточек (`backdrop-filter: none !important`), контрастные тонкие границы `1px solid rgba(255, 255, 255, 0.15)` для максимальной энергоэффективности OLED-дисплеев.
  - Исправлены селекторы в `webapp.css`: чисто черный фон `#000000` и полное отключение блюра применены к `#container`, `#authModal`, `.connecting-overlay`, `#dropOverlay`, `#bottomDock`, `#windowsCard` и `.audio-volume-flyout`.
  - Динамическое обновление системного цвета статус-бара `<meta name="theme-color">` до чистого `#000000`.
- **Сегментированные горизонтальные селекторы и защита ландшафтного режима (TASK-031, TASK-035)**:
  - В карточке настроек `#settingsCard` селекторы разрешения экрана (`.settings-grid-res`) и FPS (`.settings-grid-fps`) переведены в компактные горизонтальные сегментированные контролы со скроллом без полос прокрутки.
  - Добавлена строгая защита от переполнения экрана по высоте в ландшафтном режиме мобильных устройств (`max-height: calc(100dvh - 56px) !important`) для всех всплывающих карточек (`#macrosCard`, `#filesCard`, `#settingsCard`, `#statsCard`, `.flyout-card`).
- **Оптимизация SVG-фильтра преломления для мобильных GPU (TASK-014)**:
  - В фильтре `#glassFilterVueBits` (`index.html`, `webapp.js`) радиус `feGaussianBlur` оптимизирован с 0.7 до 0.4.
  - Масштаб смещения `distortionScale` снижен со 180 до 90, что предотвращает просадку FPS и разгружает мобильные GPU при декодировании видео 60 FPS.

## [2.19.0] - 2026-11-24

### Added & Enhanced (Category D: Новая функциональность, мультимедиа и системное управление)
- **Управление громкостью звука и динамический визуализатор (TASK-071, TASK-072, TASK-022, TASK-073)**:
  - Добавлен вертикальный стеклянный микро-слайдер громкости (`#audioVolumePopup`, `#audioVolumeSlider`) при наведении курсора на десктопе или длительном удержании (Touch Hold 350 мс) на мобильных устройствах кнопки `#pillAudio`.
  - Реализован динамический 3-полосный визуализатор активности аудиопотока (`#audioEqualizer`) в кнопке дока при активном воспроизведении звука с ПК.
  - Сохранение и восстановление предпочтительного уровня громкости в `localStorage` (`deskremote_audio_volume`).
- **Пользовательские макросы в localStorage (TASK-074, TASK-075)**:
  - В карточку `#macrosCard` добавлен раздел пользовательских макросов с кнопкой «+ Добавить» (`#btnAddMacro`) и интерактивной формой создания (`#addMacroForm`).
  - Поддержка предустановленных сочетаний (Ctrl+S, Ctrl+Z, Ctrl+Y, Ctrl+A, Ctrl+W, Ctrl+Shift+T, Alt+F4, Win+R, Win+Tab, Win+Shift+S, Ctrl+F, F5, F11) и произвольных кодов клавиш.
  - Постоянное сохранение пользовательских макросов в браузере (`localStorage`), возможность мгновенного вызова и быстрого удаления по кнопке `✕`.
- **Живой график телеметрии Sparkline за 30 секунд (TASK-073, TASK-085)**:
  - В карточку расширенной диагностики `#statsCard` добавлен анимированный SVG-график динамики (`#statsSparklineCard`, `#telemetrySparklineSvg`) с кольцевым 30-секундным буфером.
  - Синхронное отображение трендов RTT-задержки (фиолетовый `#a855f7`) и принятого битрейта (голубой `#38bdf8`) с градиентной заливкой областей и адаптивной нормализацией осей.
- **Поиск и живая фильтрация файлов в проводнике (TASK-078, TASK-080)**:
  - В карточку `#filesCard` интегрирована строка мгновенного поиска файлов (`#filesSearchInput`) с иконкой и кнопкой быстрой очистки (`#filesSearchClearBtn`).
  - Мгновенная клиентская фильтрация списка файлов и папок в текущей директории без дополнительных сетевых запросов с информативным сообщением при отсутствии совпадений.
- **Жестовый скролл и клик на сенсорном трекпаде (TASK-075, TASK-042, TASK-047)**:
  - В зону виртуального трекпада (`#trackpadZone`) добавлена поддержка двухпальцевых жестов:
    - Вертикальный скролл двумя пальцами с эмуляцией колеса мыши (`mw`, WHEEL_DELTA).
    - Быстрый тап двумя пальцами для правого клика мыши (RMB) с тактильной отдачей (Haptic Vibration).
  - Добавлена визуальная подсказка жестов в интерфейс трекпада.

## [2.18.1] - 2026-11-24

### Fixed & Completed
- **Phase 1: Окончательная ликвидация тестового артефакта и маршрута (TASK-062, TASK-063)**:
  - Удален неавторизованный маршрут `/liquid-glass` из `http_routes.go` и исключен артефакт `liquid_glass_comparison.html` (80 КБ) из `//go:embed webAssets`, устраняя раздувание бинарника и неавторизованный доступ.
  - Удален артефакт разработки `liquid_glass_comparison.html` из репозитория.
  - Обновлен unit-тест `TestLiquidGlassComparisonRouteDecommissioned` в `backend_test.go` с проверкой возврата HTTP 404 и отсутствия файла в `webAssets`.
  - Добавлена проверка `if r.URL.Path != "/"` в `handleIndexHTML` в `http_routes.go`, предотвращающая перехват несуществующих путей корневым обработчиком.
  - Очищены оставшиеся неиспользуемые переменные (`windowToastTimer`, `langSwitchBtn` fallback) в `webapp.js`.

- **Phase 2: Завершение нормализации CSS-классов настроек и задержки (TASK-005 – TASK-011)**:
  - Создан универсальный селектор `.settings-check` для отметок графических декодеров и кодеков, удалены все разнородные инлайн-стили цветов и шрифтов.
  - Вынесены стили кнопки сохранения туннеля в `.btn-save-tunnel` с градиентом активной темы.
  - Реализованы структурированные CSS-классы `.pipeline-bar-wrapper`, `.pipe-seg`, `.pipe-dot`, `.pipeline-bottleneck-val` для конвейера Glass-to-Glass задержки вместо множественных инлайн-стилей.
  - Устранены зашитые HEX-цвета в строках автоадаптации и LAN-рекомендаций, подключены семантические переменные `--primary-glow`, `--primary`, `--accent-green`.

- **Phase 3: Доступность логаута на мобильных и комбинированная телеметрия (TASK-026 – TASK-030)**:
  - Добавлена строка завершения сеанса (Отключиться) в карточку настроек `#settingsCard` (`#settingsLogoutBtn`), позволяющая пользователям мобильных устройств выходить из сеанса при скрытом `#logoutBtn` в доке.
  - Внедрен стиль комбинированной капсулы телеметрии на экранах `< 480px`: теги пинга, битрейта и FPS визуально разделяются точками (`·`) в единую компактную строку без фоновых плашек.

## [2.18.0] - 2026-11-24

### Changed & Cleaned
- **Phase 1: Очистка мертвого кода и рудиментов структуры (TASK-051 – TASK-070)**:
  - Удален неиспользуемый SVG-оверлей виртуального указателя `#virtualCursor` из [index.html](file:///c:/DeskRemote/index.html) и заглушка `updateVirtualCursorTrackpad` в [webapp.js](file:///c:/DeskRemote/webapp.js).
  - Устранены фантомные запросы `document.getElementById` к удаленным элементам HUD (`decoderBadge`, `codecBadge`, `lanBadge`, `dockLangLabel`) в [webapp.js](file:///c:/DeskRemote/webapp.js).
  - Снята жесткая привязка версии в `TestFrontendV25Integration` ([backend_test.go:4322](file:///c:/DeskRemote/backend_test.go#L4322)) с автоматической сверкой против `AppVersion`.
  - Синхронизирован бейдж версии в настройках [index.html:314](file:///c:/DeskRemote/index.html#L314) и кэш-бастинг ассетов `?v=2.18.0`.
  - Удален устаревший лог-файл `deskremote.log.old` (10.4 МБ) из корня проекта.
  - Обновлено правило 4 в [GEMINI.md](file:///c:/DeskRemote/GEMINI.md), отражающее структуру с `webapp.css` и `webapp.js`.
  - Сохранен маршрут `/liquid-glass` и тестовый файл `liquid_glass_comparison.html` ввиду наличия активного обязательного unit-теста `TestLiquidGlassComparisonRoute`.

- **Phase 2: Нормализация цветовых токенов под активные темы (TASK-001 – TASK-011)**:
  - Заменены жестко зашитые инлайн HEX-цвета `#curtainBadge` и `#curtainInputBadge` на классы `.tag-curtain` и `.tag-curtain-input` с CSS-переменными `--accent-red` и `--accent-amber`.
  - Прогресс-бар загрузки файлов переведен с `#38bdf8` на `var(--primary)` и `var(--primary-gradient)`.
  - Бейджи кодека и эко-режима в настройках переведены на `--primary-glow` и `--accent-green`.
  - Чекбоксы и подписи декодеров (WebGPU/WebGL2/Video) и кодеков (Auto/HEVC/H.264) нормализованы под токены тем.
  - Кнопка сохранения настроек туннеля переведена на `var(--primary-gradient)`.
  - Сегменты Glass-to-Glass задержки `#pipeSegServer`, `#pipeSegNetwork`, `#pipeSegDecode`, `#pipeSegRender` и маркеры этапов переведены на переменные `--pipe-server`, `--pipe-network`, `--pipe-decode`, `--pipe-render` с палитрами для `classic`, `liquid-glass` и `glass-surface`.
  - Индикатор узкого места `#pipelineBottleneckVal` и блок LAN-рекомендаций переведены на тему оформления.

- **Phase 3: Адаптивность и мобильный компактный док (TASK-026 – TASK-030)**:
  - Добавлено медиа-правило `@media (hover: hover) and (pointer: fine)` для автоматического скрытия сенсорных кнопок трекпада (`#pillTrackpad`) и экранной клавиатуры (`#pillKeyboard`) на десктопах с мышью, высвобождая 88px ширины тулбара.
  - Разработан адаптивный компактный режим дока для мобильных экранов (`@media (max-width: 480px)`): сжаты отступы кнопок, скрыта редко используемая кнопка логаута `#logoutBtn` (доступная в настройках).
  - Оптимизирован бейдж телеметрии `#topTelemetry` на экранах `< 480px`: бейдж разрешения `#resBadge` скрыт по умолчанию для предотвращения горизонтального переполнения, бейджи пинга, битрейта и FPS отображаются в ультракомпактном формате.

## [2.17.2] - 2026-11-14

### Restored
- **Полный эффект темы `GlassSurface (Vue Bits)` и спекулярного блика во время стрима ([webapp.css](file:///c:/DeskRemote/webapp.css), [webapp.js](file:///c:/DeskRemote/webapp.js), [index.html](file:///c:/DeskRemote/index.html))**:
  - По запросу пользователя удалено правило `[data-theme="glass-surface"].stream-active`, чтобы 9-шаговый SVG-фильтр преломления `#glassFilterVueBits` (displacement map + хроматическая дисперсия RGB) и перерасчёт при ресайзе продолжали работать и поверх активного видеопотока.
  - Восстановлен динамический спекулярный блик `updateLightSpecular` для тем `liquid-glass` и `glass-surface` во время стрима с сохранением оптимизированного `requestAnimationFrame`-батчинга и разделения DOM reads/writes.
  - Обновлена версия ассетов до `?v=2.17.2` и проверка в [backend_test.go](file:///c:/DeskRemote/backend_test.go).

## [2.17.1] - 2026-11-14

### Fixed
- **Доработка размытия наложенного HUD поверх видео ([webapp.css](file:///c:/DeskRemote/webapp.css), [index.html](file:///c:/DeskRemote/index.html))**:
  - Плавающие элементы поверх активного 60 FPS видеопотока (`.quality-toast`, `.zoom-badge`, `#gameHUDExitBtn`, `.dpad-base`, `.game-btn`) переведены с жёсткого `blur(16px)`/`blur(12px)` на `--surface-blur`: в теме `classic` размытие полностью отключено (`none`), а в `liquid-glass` и `glass-surface.stream-active` ограничено `8px`.
  - Обновлён параметр кэш-бастинга ассетов до `?v=2.17.1` в `index.html` и добавлена регрессионная проверка в `TestOptimizationStagesOneToThree` ([backend_test.go](file:///c:/DeskRemote/backend_test.go)).

## [2.17.0] - 2026-11-14

### Added & Changed (Оптимизация по 3 этапам)
- **Этап 1 — Видеопоток и сеть ([encoder_detect.go](file:///c:/DeskRemote/encoder_detect.go), [capture_presets.go](file:///c:/DeskRemote/capture_presets.go), [capture.go](file:///c:/DeskRemote/capture.go), [webrtc_session.go](file:///c:/DeskRemote/webrtc_session.go))**:
  - Включён **Zero-Copy VRAM** на AMD AMF (`h264_amf`, `hevc_amf`) с сохранением автоматического fallback в `capture.go` при ошибке драйвера; несуществующий фильтр `scale_amf` заменён на реальный `vpp_amf=w=...:h=...`.
  - В `h264_amf` и `hevc_amf` добавлены `-enforce_hrd 1` и `-filler_data 0` для строгого соблюдения целевого битрейта и устранения всплесков CBR.
  - Внедрён адаптивный порог минимального битрейта `dynamicBitrateFloorLocked()` (`1200 kbps` для 1080p+, `800 kbps` для 720p+, `600 kbps` ниже) и подняты пороги GCC (`SendSideBWEInitialBitrate` до `4.5 Mbps`, `SendSideBWEMinBitrate` до `1.0 Mbps`) для сохранения читаемости текста под нагрузкой.
  - Увеличен гистерезис и кулдаун перезапуска `ffmpeg` в `queueBitrateReconfigureLocked` (`+30% / -25%`, дебаунс `4s`, кулдаун `25s`, общий helper `shouldReconfigureBitrate`), что сокращает лишние переинициализации захвата при джиттере сети.
- **Этап 2 — Клиентский рендеринг и ввод ([webapp.css](file:///c:/DeskRemote/webapp.css), [webapp.js](file:///c:/DeskRemote/webapp.js))**:
  - Отключён дорогостоящий `backdrop-filter: blur(24px)` в базовой теме `classic` (`--surface-blur: none`) и при авто-затухании `.hud-dimmed`; в `glass-surface` во время стрима (`.stream-active`) тяжёлый SVG-фильтр переключается на лёгкий `blur(8px) saturate(1.2)`. Добавлена изоляция слоёв `contain: layout style paint`, а анимация `#dropOverlay` переведена на композитируемый `opacity` с поддержкой `prefers-reduced-motion`.
  - Декодирующий поток `createEncodedStreams()` перенесён напрямую в Render Worker (`msg.type === 'streams'` через Transferable Streams с fallback на main thread), снижая джиттер доставки кадров.
  - Подключён суб-vsync ввод `pointerrawupdate` (в `isSecureContext` для обычной мыши и Pointer Lock) с кэшированием `getBoundingClientRect()` через `ResizeObserver`, а блики Liquid Glass батчатся в `requestAnimationFrame` и отключаются во время стрима.
  - Удалён ежесекундный вызов `applyLowLatencyToReceiver()` из `startTelemetryMonitoring()`, а обновление скрытых полей `#statsCard` выполняется только при открытой карточке статистики.
- **Этап 3 — Доставка ассетов и чистота репозитория ([http_routes.go](file:///c:/DeskRemote/http_routes.go), [index.html](file:///c:/DeskRemote/index.html))**:
  - Для `/webapp.css` и `/webapp.js` реализованы предсжатие `gzip.BestCompression`, вычисление SHA-256 `ETag`, ответы `304 Not Modified` по `If-None-Match` и `Cache-Control: immutable` для версионированных запросов (`?v=2.17.0`); у `handleIndexHTML` снят `no-store` для поддержки `bfcache`.
  - Удалены временные отладочные файлы и дампы из корня проекта; добавлен комплексный тест `TestOptimizationStagesOneToThree` в [backend_test.go](file:///c:/DeskRemote/backend_test.go).

## [2.16.2] - 2026-11-13

### Fixed & Changed
- **Архитектура инициализации и фоллбэков WebGPU / WebGL 2.0 ([webapp.js](file:///c:/DeskRemote/webapp.js))**:
  - **Безопасная инициализация WebGPU без блокировки `OffscreenCanvas`**: `canvas.getContext('webgpu')` теперь вызывается только после успешного создания `GPUDevice`, шейдеров и `RenderPipeline`. При отказе WebGPU `OffscreenCanvas` остаётся свободным для чистого переключения на WebGL 2.0.
  - **Отбор аппаратного GPU-адаптера и защита от кросс-GPU копий**: сначала запрашивается системный адаптер по умолчанию (совпадающий с аппаратным `VideoDecoder` на ноутбуках), затем `high-performance`; программные эмуляторы (`isFallbackAdapter`, SwiftShader, llvmpipe, Microsoft Basic Render Driver) отклоняются, чтобы исключить CPU-фризы.
  - **Каскадная инициализация и low-latency конвейер WebGL 2.0**: добавлен каскад параметров `getContext('webgl2', ...)` (от `{ alpha: false, desynchronized: true, ... }` до базового `{ alpha: false }`) для совместимости с разными драйверами; отключены `BLEND`/`DEPTH_TEST`/`CULL_FACE`; закэшированы `u_texture`/VAO/программа; добавлен однократный fallback на `texImage2D` (`glUseTexImageFallback`) и перехват `webglcontextlost`.
  - **Горячее переключение без разрыва WebRTC и автоэскалация**: `switchWorkerCanvasAndBackend()` переключает `WebGPU <-> WebGL 2.0` через свежий `<canvas>` и запрос IDR без вызова `setupWebRTC()`, а `backend_render_failed` автоматически переводит рендер `WebGPU -> WebGL 2.0 -> временный HTML5 <video>` без перезаписи настройки пользователя.
  - **Перепривязка ввода при пересоздании `<canvas>`**: `bindInputEvents()` отслеживает привязку на каждом элементе (`surface._inputBound`), сохраняя работу мыши, тача и колеса после смены бэкенда.
  - Добавлен тест `TestWebGPUWebGL2InitializationAndFallback` в [backend_test.go](file:///c:/DeskRemote/backend_test.go).

## [2.16.1] - 2026-11-13

### Fixed
- **Устранение визуальных артефактов при прогрузке экрана и во время работы**:
  - **Отключение `-intra_refresh_mb` для `h264_amf`** ([encoder_detect.go](file:///c:/DeskRemote/encoder_detect.go)): эмпирическая проверка битового потока показала, что `-intra_refresh_mb 136` отключает генерацию периодических IDR на AMD AMF (только 1 IDR на кадре `0`). Теперь энкодер формирует регулярные свежие IDR по `-g` (`1.0–2.0с`).
  - **Запрет переотправки устаревшего `lastIDR` и пост-кодировочного выброса P-кадров** ([capture.go](file:///c:/DeskRemote/capture.go)): добавлен счётчик `framesSinceIDR` — старый `lastIDR` больше не отправляется после того, как ушли последующие P-кадры; удалено отбрасывание уже закодированных P-кадров (`AdaptiveFPS`), разрывавшее опорную цепочку `frame_num`; добавлена атомарная упаковка `SPS`/`PPS`/`VPS` + slice в единый Annex-B `Sample` через `buildAnnexBSample`.
  - **Исправление цепочки опорных кадров и восстановления в WebCodecs Worker** ([webapp.js](file:///c:/DeskRemote/webapp.js)): при сбросе delta-кадра на переполнении очереди сбрасывается `workerHasKeyFrame = false` (без декодирования «битых» P-кадров); `isKeyFrame()` больше не принимает SPS (`nalType === 7`) на P-кадрах с `-header_spacing 1` за ключевой кадр; `msg.type === 'reset'` переконфигурирует `VideoDecoder`; единичная ошибка декодера восстанавливается запросом IDR вместо мгновенного постоянного отката на HTML5 `<video>`.
  - Добавлен модульный тест `TestArtifactPreventionKeyframeAndDecoderSafety` в [backend_test.go](file:///c:/DeskRemote/backend_test.go).

## [2.16.0] - 2026-11-05

### Added
- **Новая тема оформления GlassSurface (Vue Bits) с оптической дисперсией**:
  - Интегрирован оптический SVG-фильтр `#glassFilterVueBits` в `index.html` с расщеплением каналов R, G, B (`feColorMatrix`), смещением каналов (`feDisplacementMap`), склеиванием через `feBlend mode="screen"` и динамическим блюром (`feGaussianBlur`).
  - Добавлена новая опция темы `GlassSurface (Vue Bits)` в меню выбора тем (`#settingsThemeView`, `btnThemeGlassSurface`, `checkThemeGlassSurface`) с градиентным превью-индикатором RGB.
  - Реализован генератор динамической карты смещения (`generateVueBitsDisplacementMap`) в `webapp.js`, вычисляющий SVG Displacement Map в Data-URL в зависимости от реальных геометрических размеров активных карточек интерфейса и дока.
  - Настроены CSS-переменные темы `[data-theme="glass-surface"]` в `webapp.css` с многослойными oklch-тенями, глубокими фасками (`--surface-specular`), радужным контуром дисперсии (`--prism-border`) и стилями активных пилюль дока.
  - Добавлены проверки целостности новой темы в автоматические тесты `TestFrontendThemesIntegration` в `backend_test.go`.

## [2.15.4] - 2026-10-30

### Fixed
- **Устранение синего экрана после ввода PIN-кода (Stream Startup & WebRTC P2P)**:
  - Реализован Liquid Glass **Connecting & Diagnostics Overlay** (`#connectingOverlay`) в [`index.html`](file:///C:/DeskRemote/index.html) и [`webapp.css`](file:///C:/DeskRemote/webapp.css), предотвращающий отображение пустого синего фона контейнера во время WebRTC-рукопожатия и ожидания первого кадра.
  - Интерактивная карточка подключения в [`webapp.js`](file:///C:/DeskRemote/webapp.js) с неоновым спиннером, живыми статусами согласования и автоматическим плавным скрытием сразу после декодирования первого видеокадра (`firstFrameDecoded` или `video.onloadeddata`).
  - Таймер помощи (3.5 сек): при задержке P2P-пакетов через интернет пользователю автоматически выводятся кнопки прямого перехода по локальной сети LAN (`HTTPS :8443` / `HTTP :8080`) со сверхнизкой задержкой (1–2 мс).
  - Информативная диагностика ошибок (`failed` / `disconnected`): при блокировке прямого P2P брандмауэром/NAT отображаются кнопки «Повторить попытку», «Открыть по LAN» и «Ввести PIN заново» вместо пустого экрана.
  - Автоматический откат на HTML5 Video (`activateVideoFallback`): при сбое воркера WebCodecs (`init_failed` / `error`) видеопоток автоматически переключается на встроенный плеер.
  - Немедленный запрос ключевого кадра IDR (`broadcaster.RequestKeyframe()` и `requestKeyframe(true)`) сразу при установлении WebRTC-соединения (`connected`), ускоряющий появление картинки на клиенте.
  - Актуализация списка STUN-серверов в [`webrtc_session.go`](file:///C:/DeskRemote/webrtc_session.go) и [`webapp.js`](file:///C:/DeskRemote/webapp.js): удален нерезолвящийся `stun.yandex.net`, добавлены быстрые и стабильные серверы Google, Cloudflare и Sipnet.
  - Улучшены уведомления Telegram-бота ([`bot.go`](file:///C:/DeskRemote/bot.go)): четкое разделение ссылок для домашнего Wi-Fi (LAN) и интернета (Cloudflare Tunnel).

## [2.15.3] - 2026-10-15

### Added
- **Встроенный локальный HTTPS/WSS (TLS Auto-cert для прямого LAN)**:
  - Реализован встроенный генератор самоподписанных ECDSA TLS-сертификатов на кривой NIST P-256 (`crypto/ecdsa`, `crypto/x509`, `crypto/tls`) в новом модуле [`tls_cert.go`](file:///C:/DeskRemote/tls_cert.go).
  - Срок действия сертификата — 10 лет с поддержкой расширения Subject Alternative Names (SAN) для всех локальных сетевых адаптеров, loopback (`127.0.0.1`, `::1`), `localhost`, `deskremote.local` и локального имени хоста.
  - Автоматическое кэширование и персистентность сертификата (`cert.pem`, `key.pem`) в каталоге программы с валидацией актуальности текущего LAN IP и автоматическим перевыпуском при смене сетевого интерфейса.
  - Двойной параллельный режим работы веб-серверов: стандартный локальный HTTP (`:8080`) для связки с Cloudflare Tunnel (`cloudflared`) и защищенный HTTPS (`:8443`, WSS) для прямого LAN подключения.
  - Обеспечение `isSecureContext = true` в локальной сети: браузеры мобильных устройств и десктопов (Chrome, Safari, Edge, Firefox) получают полный доступ к современным веб-API (WebCodecs аппаратный видеодекодер, асинхронный доступ к буферу обмена `navigator.clipboard`) без флагов `--unsafely-treat-insecure-origin-as-secure`.
  - Эндпоинты экспорта сертификата `/cert.crt` и `/api/tls/cert` (`application/x-x509-ca-cert`) для быстрой установки корневого сертификата доверия на клиентские устройства.
  - Конфигурация портов через структуру `Config` (`http_port`, `tls_port`, `disable_tls`) и флаги командной строки `-http-port`, `-tls-port`, `-no-tls`.
  - Обновление системного трея Windows ([`tray_windows.go`](file:///C:/DeskRemote/tray_windows.go)): добавлены пункты копирования LAN HTTPS ссылки (`Скопировать LAN (Wi-Fi HTTPS 🔒)`) и прямой запуск защищенного интерфейса в браузере.
  - Обновление Telegram-бота ([`bot.go`](file:///C:/DeskRemote/bot.go)): отображение защищенной HTTPS LAN ссылки в сообщениях готовности туннеля, командах `/link` и `/status`.
  - Обновление веб-клиента ([`webapp.js`](file:///C:/DeskRemote/webapp.js)): приоритетное использование `lan_https_url` в блоке рекомендаций прямого LAN P2P.
  - Набор модульных тестов [`tls_test.go`](file:///C:/DeskRemote/tls_test.go) со 100% покрытием генерации сертификатов, валидации X.509/ECDSA, конфигов портов, эндпоинтов и живых HTTPS запросов.

## [2.15.2] - 2026-10-15

### Refactored
- **Модульная декомпозиция монолита захвата экрана (`capture.go`)**:
  - `capture.go` сокращен с 3 249 строк до ~2 050 строк за счет выделения специализированных модулей:
    - [`encoder_detect.go`](file:///C:/DeskRemote/encoder_detect.go): поиск путей FFmpeg, определение аппаратных кодировщиков (AMD AMF, NVIDIA NVENC, Intel QSV, libx264, HEVC) и проверка видеозахвата.
    - [`capture_presets.go`](file:///C:/DeskRemote/capture_presets.go): дискретные профили качества (eco, fast, balanced, high, quality, auto), расчет битрейта, минимизация VBV-буфера и телеметрия видеопотока.
    - [`capture_audio.go`](file:///C:/DeskRemote/capture_audio.go): loopback-захват системного звука через WASAPI с fallback на DirectShow, широковещатель `AudioBroadcaster` и хуки воркера.
    - [`capture.go`](file:///C:/DeskRemote/capture.go): концентрируется строго на захвате рабочего стола через Desktop Duplication API, разборе NALU/HEVC и трансляции кадров WebRTC.
- **Модульная декомпозиция тестового набора (`backend_test.go`)**:
  - `backend_test.go` сокращен с 6 513 строк до ~4 830 строк. Тесты распределены по изолированным тематическим файлам:
    - [`files_api_test.go`](file:///C:/DeskRemote/files_api_test.go): передача файлов, чанкованная загрузка/скачивание, безопасность путей, удаление и конвертация буфера обмена CF_DIB.
    - [`curtain_test.go`](file:///C:/DeskRemote/curtain_test.go): режим шторки (Curtain Mode), блокировка ввода, низкоуровневые хуки Win32, таймеры защиты (7s failsafe) и устойчивость к быстрым переподключениям.
    - [`windows_mgr_test.go`](file:///C:/DeskRemote/windows_mgr_test.go): перечисление окон Win32, превью эскизов, защита от утечек колбэков в Go runtime (2100 итераций) и потокобезопасный IPC-протокол воркера.
    - [`auth_test.go`](file:///C:/DeskRemote/auth_test.go): аутентификация по PIN, TTL токенов сессий, защита от перебора IP (Rate Limiter), CSP WebSocket и атомарное сохранение конфигурации.
  - Добавлена функция `readCaptureBundle` для прозрачной валидации параметров энкодеров в тестах, читающих исходные коды модулей захвата.

### Maintenance
- **Гигиена Git и репозитория**:
  - В [`.gitignore`](file:///C:/DeskRemote/.gitignore) добавлены правила исключения служебных каталогов (`.agents/`), временных дампов скриншотов (`*.png` в корне) и файлов документации (`*.docx`).
  - Сохранен 100% прогон всех 140+ модульных и бенчмарк-тестов (`go test -v .`).

## [2.15.1] - 2026-09-28

### Fixed
- **Коррекция стиля кнопок тулбара в классической теме (`webapp.css`)**:
  - Кнопки панели управления (`.dock-pill`) переведены на семантические токены темы `--pill-bg`, `--pill-border`, `--pill-bg-image` и `--pill-shadow`.
  - В теме «Классический» с кнопок полностью сняты эффекты жидкого стекла (линзовые каустики, блики и спекулярные белые микрофаски): теперь они имеют аутентичный полупрозрачный темный фон того же тона (`rgba(30, 41, 59, 0.60)`), тонкую границу `rgba(255, 255, 255, 0.08)` и мягкий ховер без глянца.
  - В теме «Liquid Glass 2.0» сохранен мягкий оптический стиль с деликатным сапфировым свечением.

## [2.15.0] - 2026-09-28

### Changed
- **Возвращение классического стиля DeskRemote и удаление стилей Apple Liquid Glass и Windows 11 Fluent (`webapp.css`, `webapp.js`, `index.html`)**:
  - Полностью удалены стили `apple-glass` (Apple Liquid Glass) и `fluent-mica` (Windows 11 Fluent) из разметки меню тем `index.html`, стилей `webapp.css` и JavaScript `webapp.js`.
  - Восстановлен оригинальный стиль **«Классический»** (`classic`):
    - Глубокое космическое темное стекло (`rgba(15, 23, 42, 0.85)` / `rgba(15, 23, 42, 0.92)`).
    - Фирменная верхняя 2px линия с акцентным цианово-синим градиентом на модальном окне авторизации.
    - Мягкое неоновое циановое свечение (`#0284c7`, `#38bdf8`) и деликатные границы `rgba(255, 255, 255, 0.12)`.
    - Аппаратное матовое размытие `blur(24px)` без радужных призматических контуров и динамических бликов.
  - Реализована плавная миграция сохраненных пользовательских настроек в `localStorage`: устаревшие темы автоматически перенаправляются на «Классический».

### Enhanced
- **Тонкая оптическая доводка Liquid Glass 2.0 (`webapp.css`)**:
  - **Устранение избыточных белых тонов**:
    - Убраны резкие белые микрофаски `rgba(255, 255, 255, 0.95)`, создававшие меловой контур.
    - Внутренний срез стекла (`--surface-specular`) переведен на полупрозрачные фаски `rgba(255, 255, 255, 0.32)` с мягким сапфировым рассеянием `rgba(100, 210, 255, 0.08)`.
    - Снижена непрозрачность контура хроматической дисперсии (`--dispersion-opacity` с 0.95 до 0.45) и смягчен призматический градиент (`--prism-border`).
    - Каустический верхний блик (`--glass-caustic-top`) смягчен до сапфирового свечения без резкой белизны.
    - Динамический блик за курсором/тачем (`::after`) оптимизирован для ненавязчивого светового слежения без засвечивания текста.
  - **Увеличенная прозрачность и деликатный блюр**:
    - Прозрачность подложки увеличена: `--surface-glass` переведена на кристальное `rgba(10, 16, 30, 0.18)`, `--surface-card` — на `rgba(10, 16, 32, 0.22)`.
    - Матовый блюр уменьшен с плотного `14px` до деликатного `blur(8px) saturate(180%) brightness(104%)`, обеспечивая отличную видимость рабочего стола через стекло.

### Tests
- **Обновление автотестов (`backend_test.go`)**:
  - В тесте `TestFrontendThemesIntegration` обновлены проверки селекторов тем `classic` и `liquid-glass`, элементов меню `btnThemeClassic` и `checkThemeClassic`.
  - Добавлены проверки гарантированного отсутствия удаленных стилей `apple-glass`, `fluent-mica`, `btnThemeApple`, `btnThemeFluent` в бандле.

## [2.14.0] - 2026-09-28

### Added
- **Внедрение оптической дизайн-системы Apple Liquid Glass (CSS Liquid Lens) как темы по умолчанию (`webapp.css`, `webapp.js`)**:
  - **Референсное оптическое стекло без просадки FPS**:
    - Переработана базовая тема оформления `:root, [data-theme="apple-glass"]`: переход с темного матового пластика на кристально прозрачное стекло (`rgba(15, 23, 42, 0.35)`).
    - Оптимальный аппаратный `blur(14px) saturate(240%) brightness(110%)` обеспечивает 100% совместимость со всеми браузерами (Safari iOS, Chrome, Firefox, Edge, Android) без отбрасывания свойств в WebKit.
    - 5-слойные преломляющие микрофаски Френеля (`--surface-specular`): верхний каустический срез с высокой отражающей способностью (`inset 0 2.5px 1px #fff`), глубокая внутренняя тень толщи стекла снизу (`inset 0 -2px 3px rgba(0,0,0,0.45)`) и внутреннее объемное циан-свечение.
  - **Призматическая хроматическая аберрация (`::before`)**:
    - Для карточки авторизации (`.auth-card`), всплывающих панелей (`.flyout-card`), нижнего пульта (`#bottomDock`) и верхней плашки телеметрии (`#topTelemetry`) реализован призматический спектральный микро-кант через `mask-composite: exclude` с радужным переливом на скругленных фасках.
  - **Динамический спекулярный блик за курсором и тачем (`::after`)**:
    - Радиальный источник света в режиме наложения `mix-blend-mode: color-dodge` плавно перемещается за курсором мыши на десктопе и пальцем при сенсорном управлении на мобильных устройствах.
  - **Строгая изоляция системных стилей**:
    - При выборе темы Windows 11 Fluent (`fluent-mica`) призматические эффекты автоматически отключаются, сохраняя аутентичный строгий дизайн Microsoft Mica.

## [2.13.0] - 2026-09-27

### Added
- **Интерактивная визуальная лаборатория оптического преломления Liquid Glass (`liquid_glass_comparison.html`)**:
  - Создана полноценная среда сравнительного анализа 4-х подходов к преломлению света на живом 60 FPS стриме:
    1. **Вариант 1 (Classic Frosted Glass)**: классический матовый глассморфизм macOS/iOS (равномерный blur, белая фаска 1px, нулевое преломление).
    2. **Вариант 2 (CSS Liquid Lens — Apple HIG)**: псевдо-оптическое моделирование (призматический радужный микро-контур `::before`, динамический спекулярный блик за курсором `::after` в режиме `color-dodge`, каустика Френеля, 60+ FPS без искажения текста).
    3. **Вариант 3 (SVG Fluid Wave)**: волновое геометрическое преломление фона через фрактальный шум (`feTurbulence` + `feDisplacementMap`), создающее эффект текучей воды/жидкого стекла.
    4. **Вариант 4 (SVG Chromatic Aberration)**: фотореалистичное 3-канальное спектральное расщепление каналов (RGB Split) с раздельными коэффициентами преломления для красного, зеленого и синего лучей (`feColorMatrix` + `feBlend`).
  - **Режимы визуализации**:
    - **Матрица 4-в-1 (Grid View)**: одновременное сопоставление всех четырех стилей над окном кода Windows 11 `main.go`.
    - **Интерактивная шторка (Split Slider)**: сравнение любых двух выбранных вариантов лицом к лицу с плавным перетаскиванием разделителя.
    - **Соло Фокус (Solo View)**: детальный разбор любого варианта с карточкой физических характеристик (IOR, FPS, читаемость, поддержка браузеров).
  - **Сменяемые тестовые полигоны (Backdrops)**:
    - Рабочий стол Windows 11 с окном редактора кода и иконками проводника (главный бенчмарк читаемости для DeskRemote).
    - Неоновый анимированный флюид для проверки каустики и цветопередачи.
    - Высококонтрастная геометрическая сетка для оценки искривления прямых линий.
    - Плотный типографический текст для проверки разборчивости шрифтов.
  - **Панель тюнинга в реальном времени (Bottom Tuner)**:
    - Регулировка силы искажения линзы (Displacement Scale от 0 до 60).
    - Интенсивность хроматической дисперсии призмы (0..100%).
    - Радиус матового размытия (Blur от 0 до 32px).
    - Чекбокс отслеживания источника света за курсором мыши.
  - **Выдвижной инспектор кода (Code Drawer)**:
    - Вкладки с готовыми сниппетами CSS и SVG для каждого варианта с кнопкой мгновенного копирования в буфер обмена.

## [2.12.1] - 2026-09-27

### Changed
- **Очистка верхнего HUD телеметрии и переход на компактные буквенные аббревиатуры разрешения (`index.html`, `webapp.js`, `backend_test.go`)**:
  - **Удалены избыточные бейджи из верхней плашки телеметрии**:
    - Убраны блоки `[LAN]` (`#lanBadge`), `[V]` / `[WC-GPU]` (`#decoderBadge`) и `[H.264]` / `[HEVC]` (`#codecBadge`), загромождавшие верхний статус-бар.
    - Вся подробная диагностика (тип соединения LAN/P2P, активный декодер WebCodecs/HTML5 Video, используемый кодек H.264/HEVC) в полном объеме сохранена и доступна по клику на плашку в карточке статистики (`statsCard`).
  - **Буквенные аббревиатуры разрешения экрана в телеметрии**:
    - Числовой формат разрешения (`1920×1080` / `1080p`) в бейдже `#resBadge` заменен на стандартные международные буквенные обозначения: `HD` (720p), `HD+` (900p), `FHD` (1080p), `QHD` (1440p), `UHD` (2160p / 4K), `UW-FHD`, `UW-QHD` и др.
    - Во всплывающей подсказке (tooltip) и в окне подробной статистики сохранено отображение точных физических пикселей потока (например, `1920×1080 (FHD)`).
  - **Обновление автотестов**:
    - Добавлен unit-тест `TestTopTelemetryHUDCleanedAndResolutionAcronyms` в `backend_test.go` для проверки отсутствия удаленных бейджей в DOM верхнего HUD и валидации словаря буквенных аббревиатур.

## [2.12.0] - 2026-09-27

### Added
- **Полноценная тема «Liquid Glass 2.0» в приложении DeskRemote (`index.html`, `webapp.css`, `webapp.js`)**:
  - В интерфейс DeskRemote интегрирован стиль оптического жидкого стекла в качестве переключаемой темы в меню «Настройки» → «Тема оформления».
  - **Аппаратное преломление линзы**: в `index.html` встроен SVG-фильтр `#lensRefraction` (`feTurbulence` + `feDisplacementMap`), искажающий элементы рабочего стола и фон за карточками и пультом управления.
  - **Динамический спекулярный блик**: в `webapp.js` добавлен обработчик движения курсора/касаний для эффекта перемещения источника света по поверхности стекла в реальном времени.
  - **Оптические дизайн-токены**:
    - Увеличенная прозрачность подложки (`rgba(15, 23, 42, 0.35)`).
    - Каустический эллиптический блик с циан-акцентом и 5-слойные микрофаски.
    - Динамический радиальный блик `::after` в режиме наложения `color-dodge`.
  - Относительные пути подключения `./webapp.css` и `./webapp.js` для корректной работы как через HTTP-сервер, так и при открытии `index.html` напрямую из файловой системы.
  - Обновлены тесты `TestFrontendThemesIntegration` в `backend_test.go` с проверкой селектора `data-theme="liquid-glass"` и элементов управления темой.

## [2.11.1] - 2026-09-27

### Fixed
- **Исправление отображения и интерактивности среды сравнения Liquid Glass (`liquid_glass_comparison.html`)**:
  - Устранен конфликт CSS Stacking Context (`z-index: 10`), из-за которого подложка рабочего стола перекрывала сравниваемые карточки в браузере.
  - Центрировано окно с кодом рабочего стола Windows 11 прямо под карточками для наглядной демонстрации оптического преломления текста и элементов через линзу жидкого стекла.
  - Расширена активная зона захвата разделителя шторки (`split-divider`) до 24px для стабильного перетаскивания мышью и сенсорным вводом.
  - Добавлена прямая передача элементов `this` в обработчик переключения режимов `setCompareMode`, исключающая ошибки в браузерах без глобального `window.event`.

## [2.11.0] - 2026-09-27

### Added
- **Интерактивная среда визуального сравнения Liquid Glass 2.0 (`liquid_glass_comparison.html`, `http_routes.go`)**:
  - Создан автономный модуль и маршрут `/liquid-glass` для прямого интерактивного сопоставления текущего стиля интерфейса (Apple Glass v2.10) и концепции истинного оптического жидкого стекла (True Liquid Glass 2.0).
  - Реализованы 4 режима визуализации:
    1. **Интерактивная шторка «До / После» (Split Slider)**: плавное разделение экрана с перетаскиванием ползунка для попиксельного сравнения компонентов.
    2. **Параллельный режим (Side-by-Side 50/50)**: отображение идентичных блоков интерфейса DeskRemote в двух стилях одновременно.
    3. **Фокус на текущем стиле**: отображение только классического матового глассморфизма.
    4. **Фокус на Liquid Glass**: отображение только оптического жидкого стекла.
  - **Анатомия Liquid Glass 2.0 в песочнице**:
    - Аппаратное преломление фона через встроенный SVG Displacement Filter (`<feTurbulence>` + `<feDisplacementMap>`) с динамическим искривлением подложки.
    - Динамический спекулярный блик (3D Specular Highlight), в реальном времени отслеживающий позицию курсора мыши и касаний.
    - Хроматическая аберрация (радужный призматический перелив) по контурам линзы.
    - Интерактивный отклик капли (Liquid Ripple) с расходящимися волнами при клике/тапе.
  - **Сменяемые тестовые фоны**:
    - Реалистичный рабочий стол Windows 11 Stream (окно с кодом и иконками проводника для проверки читаемости текста).
    - Анимированные флюидные неоновые блобы для оценки цветного преломления.
    - Высококонтрастная сетка для точного контроля оптических искажений линзы.
  - **Инспектор кода и панель параметров**: встроенный просмотрщик CSS-правил и SVG-фильтра с кнопками копирования и ползунками силы преломления, дисперсии и слежения за светом.
  - Добавлен автоматический unit-тест `TestLiquidGlassComparisonRoute` в `backend_test.go`.

## [2.10.1] - 2026-09-27

### Fixed
- **Устранение синего экрана при подключении WebRTC (`webrtc_session.go`)**:
  - В автоматическом режиме (`auto`) кодек видеопотока по умолчанию переведен на универсальный `H.264`, полностью поддерживаемый 100% браузеров (Chrome, Edge, Safari, Firefox, iOS, Android).
  - Аппаратный энкодер `HEVC` теперь активируется исключительно при явном выборе пользователем (`hevc` / `h265`), что исключает сбои декодирования и синий/темный экран в браузерах без нативной поддержки WebRTC HEVC.
- **Устранение ложной ошибки «Неверный PIN» при успешном входе (`index.html`, `webapp.js`)**:
  - Устранены дублирующиеся inline-обработчики событий на форме авторизации (`authForm` и `loginBtn`), вызывавшие двойную параллельную отправку запроса авторизации.
  - Добавлен флаг защиты `isAuthenticating`, блокирующий повторный вызов при отправке формы.
  - Перед открытием нового WebSocket-соединения очищаются обработчики старого сокета (`ws.onclose = null`), исключая ложное срабатывание ошибки разрыва соединения.
  - При получении `session_expired` сокет закрывается корректно без ложного вывода ошибки разрыва связи.
- **Восстановление уведомлений в Telegram-бот (`config.json`, `backend_test.go`)**:
  - Восстановлены параметры `telegram_bot_token` и `telegram_chat_id` в `config.json`.
  - Тест `TestConfigAPI` в `backend_test.go` изолирован: теперь он загружает конфигурацию с диска и надежно восстанавливает реальные настройки пользователя после завершения тестов.

## [2.10.0] - 2026-09-27

### Added
- **Полноценный оптический Liquid Glass (Hyper-Realistic Optical Glass)**:
  - Реализована оптическая архитектура жидкого стекла в соответствии с референсом Apple Vision / Industrial Design:
    - **Каустические линзовые блики (`--glass-caustic-top`)**: эллиптический градиент верхнего среза стекла с мягким сапфирово-бирюзовым свечением (`rgba(180, 235, 255, 0.5)`).
    - **Объемный сагиттальный глянец (`--glass-sheen`)**: диагональный световой поток с градиентом от 175° для глубины стеклянного тела.
    - **5-слойная спекулярная рефракция (`--surface-specular`)**: сложносоставная система внутренних микрофасок (верхняя световая грань 1.5px, нижний отблеск 1.5px, боковые микрограни 1px).
    - **Двухслойные тени рассеяния (`--shadow-card`, `--shadow-dock`)**: глубокая тень окклюзии окружения с амбиентным свечением.
  - Оптический Liquid Glass интегрирован во все ключевые поверхности интерфейса: `#topTelemetry`, `#bottomDock`, `.dock-pill`, `.flyout-card`, `.auth-card`, `.window-card`, `.theme-option-btn`.

### Changed
- **Удаление тем `slate-pro` и `swiss-minimal`**:
  - Полностью удалены стили `slate-pro` (Slate Pro) и `swiss-minimal` (Swiss Minimal) из стилей `webapp.css`, разметки меню тем `index.html` и логики JavaScript `webapp.js`.
  - В проекте сохранены два премиальных системных стиля:
    1. **`apple-glass` (Apple Liquid Glass)** — гиперреалистичное оптическое стекло с каустикой и глубокой рефракцией.
    2. **`fluent-mica` (Windows 11 Fluent)** — нативный стиль Windows с акрилом Mica и системным акцентом.

### Tests
- Интеграционный тест `TestFrontendThemesIntegration` в `backend_test.go` обновлен: проверена каустическая оптика Liquid Glass и гарантировано отсутствие удаленных стилей в бандле.

## [2.9.1] - 2026-09-27

### Enhanced
- **Комплексная доводка дизайн-системы до стандартов Apple Chief Designer (HIG × Industrial Craftsmanship)**:
  - **Спекулярные световые фаски (`--surface-specular`)**: на всех стеклянных поверхностях (`#bottomDock`, `.flyout-card`, `#authModal`, `.theme-option-btn`) добавлен верхний внутренний световой срез сапфирового стекла (`inset 0 1px 0 0 rgba(255, 255, 255, 0.22)`), создающий оптический эффект полированного кристалла.
  - **Эргономика тач-зон Apple HIG (≥ 44pt)**: высота элементов управления и кнопок панели (`.dock-pill`, `.icon-only`) оптимизирована для комфортного нажатия на сенсорных экранах без ложных срабатываний.
  - **Тактильная физика сжатия**: переход к пружинной компрессии `:active { transform: scale(0.965); }` для кнопок дока, настроек и клавиатуры с кривой отклика `cubic-bezier(0.25, 1, 0.5, 1)`.
  - **Формат Inset Grouped List в Настройках**:
    - Меню настроек переведено на классический формат iOS Settings с увеличенной высотой строк (48px).
    - Каждая категория настроек оформлена цветной скругленной подложкой-сквирклом с фирменными градиентами (`icon-blue`, `icon-teal`, `icon-green`, `icon-orange`, `icon-purple`, `icon-indigo`, `icon-pink`, `icon-gray`).
    - Стилизована кнопка навигации «‹ Назад» и левовыключенные секционные заголовки.
  - **Типографика и моноширинная стабильность**:
    - Подключен оптический трекинг Apple (`--tracking-title: -0.022em`, `--tracking-body: -0.011em`).
    - Для телеметрии и индикаторов активированы табличные цифры (`font-feature-settings: "tnum" 1`), предотвращающие дрожание верстки при тикании FPS, задержки и битрейта.
  - **Дифференциация всех 4 тем оформления**:
    - В `webapp.css` внедрены индивидуальные переопределения для каждого стиля:
      - `apple-glass`: мягкие сапфировые сквиркли, спекулярные блики, яркие системные акценты.
      - `slate-pro`: строгие микросетки, графитовые границы `#23272B`, монохромные сквиркли и титановые бейджи.
      - `fluent-mica`: нативный акрил Mica, скругления 6-8px, системный цвет `#0078D4`.
      - `swiss-minimal`: строгий функционализм Баухаус / Дитера Рамса, чистый контраст `#000000`/`#FFFFFF`, 2px углы, нулевой блюр.
  - **Модальное окно авторизации (`#authModal`)**:
    - Спекулярная стеклянная карточка, центрированное моноширинное поле ввода PIN с точками и нативная системная кнопка входа.

## [2.9.0] - 2026-09-27

### Added
- **Мульти-стилевая дизайн-система веб-интерфейса (`webapp.css`, `index.html`, `webapp.js`)**:
  - Интеграция профессионального дизайн-скилла `billythekidz/apple-design-skill` (Apple HIG) с поддержкой семантических дизайн-токенов (`CSS Custom Properties`).
  - Реализованы 4 выверенных стиля оформления с мгновенным переключением без перезагрузки страницы:
    1. **`apple-glass` (Apple Liquid Glass / visionOS HIG)** — матовое стекло `backdrop-filter: blur(28px) saturate(190%)`, сквирклы Apple G2, пружинные анимации `cubic-bezier(0.25, 1, 0.5, 1)`, спекулярные световые грани.
    2. **`slate-pro` (Slate Pro / Linear Dark)** — строгий инженерный монохром на базе глубокого графита (`#0B0D0E`), титанового акцента (`#EDEDED`) и деликатных 1px границ (`#23272B`) без размытий.
    3. **`fluent-mica` (Windows 11 Fluent & Mica)** — нативный стиль управляемой Windows-системы, тонированный акрил, микроскругления 8-12px, фирменный акцент Windows Blue (`#0078D4`).
    4. **`swiss-minimal` (Swiss Minimal / Braun)** — аскетичный высококонтрастный функционализм Баухаус (`#000000`/`#FFFFFF`), строгие формы 2px, мгновенный отклик 0ms.
  - Токенизация ключевых поверхностей интерфейса: док-панель `#bottomDock`, карточки Genie `.flyout-card`, модальное окно `#authModal`, бейдж телеметрии `#topTelemetry`.
  - Добавлен интерактивный подраздел выбора темы в меню настроек (`settingsThemeView`) с превью-индикаторами и сохранением выбора в `localStorage`.
  - Мгновенная инициализация сохраненной темы в `<head>` тега `<html>` для предотвращения мерцания (FOUC).
- **Автоматические тесты (`backend_test.go`)**:
  - Добавлен интеграционный тест `TestFrontendThemesIntegration`, проверяющий наличие селекторов всех 4 тем в CSS-бандле, элементов управления в HTML и функций `applyTheme`/`initTheme` в JS.

## [2.8.3] - 2026-09-26

### Fixed
- **Исправлена блокировка удаленного подключения при первичном PIN-коде (`http_routes.go`, `config.go`)**:
  - Устранена ложная блокировка HTTP 503 (`Local PIN setup required`) на `/ws` эндпоинте, из-за которой при переходе по ссылке Cloudflare Tunnel вход с правильным PIN из Telegram-бота завершался ошибкой `Неверный PIN или сервер недоступен`.
  - В `config.go` параметр `PINChangeRequired` для автоматически генерируемого 8-значного CSPRNG PIN переведен в `false`, делая сгенерированный PIN сразу доступным для безопасного подключения без принудительной локальной настройки.
  - В `config.json` флаг `pin_change_required` установлен в `false`.
- **Защита от ложного исчерпания попыток PIN при перезапуске сервера (`webrtc_session.go`, `webapp.js`)**:
  - При отправке клиентом устаревшего сессионного токена после рестарта сервера сервер больше не расценивает пустой PIN как неверную попытку ввода и не блокирует IP в `PinRateLimiter`.
  - Сервер теперь отправляет статус `session_expired`, а веб-клиент мгновенно очищает устаревший токен и запрашивает ввод актуального PIN без тряски формы и ошибок.
  - Улучшено сообщение об ошибке при обрыве соединения в `ws.onclose`: теперь отображается `Сервер недоступен или соединение разорвано` вместо вводящего в заблуждение `Неверный PIN`.
- **Синхронизация PIN-кода и команды управления в Telegram-боте (`bot.go`)**:
  - Метод `NotifyTunnelReady` теперь синхронизирует поле `b.pin`.
  - Добавлен метод `getActivePIN()`, динамически читающий актуальный PIN из `globalCfg`.
  - Добавлена команда `/pin` в Telegram-бот: вывод текущего PIN-кода и возможность смены (`/pin <новый_пин>`).
  - Добавлена команда `/unban` в Telegram-бот: мгновенный сброс счетчиков и разблокировка IP-адресов в `PinRateLimiter`.
  - Добавлен метод `ResetAll()` в `PinRateLimiter` (`auth.go`).
- **Автоматические тесты (`backend_test.go`)**:
  - Добавлен юнит-тест `TestPINAuthAndRateLimiterFixes`, проверяющий сброс блокировок, синхронизацию PIN в боте и обработку истекших токенов через WebSocket.

## [2.8.2] - 2026-09-26

### Added
- **Модуль исследования адаптивного битрейта и сетевой деградации (`network_adaptation_test.go`)**:
  - Реализован комплексный стенд симуляции динамических сетевых условий:
    - **Сценарий 1 (Резкий затор / Congestion)**: скачкообразное падение с 8000k до 1200k. Подтверждена скорость реакции: целевой битрейт сбрасывается ниже 1800k за 3 шага (~0.9 с), предотвращая буферблоат в сокете.
    - **Сценарий 2 (Восстановление Wi-Fi / Recovery)**: ступенчатый рост с 1200k до 8000k. Подтверждена гладкость нарастания по экспоненциальной кривой EWMA ($0.18 \times \text{GCC} + 0.82 \times \text{old}$) за 12–14 шагов без пилообразных перелетов (hunting/oscillation).
    - **Сценарий 3 (Высокий джиттер / Sawtooth Jitter)**: колебания $\pm 25\%$ вокруг 6000k. Подтверждена устойчивость к флуктуациям: зона нечувствительности 20% и 12-секундный кулдаун предотвращают ложные перезапуски FFmpeg.
    - **Сценарий 4 (Контентно-адаптивная децимация FPS)**: проверка снижения частоты кадров при отсутствии пользовательской активности, высвобождающая до 75–80% пропускной способности канала во время заторов.
  - Автоматическая генерация отчета [`ADAPTIVE_BITRATE_REPORT.md`](file:///c:/DeskRemote/ADAPTIVE_BITRATE_REPORT.md) с поминутной таблицей шагов адаптации.
- **Интеграционный тест валидации сетевой адаптации (`backend_test.go`)**:
  - Добавлен тест `TestStage3AdaptiveBitrateNetworkRecoveryAndJitter`, проверяющий строгие граничные условия (`600 <= bitrate <= ceiling`), веса коэффициентов сглаживания и триггеры экстренного снижения `severeDrop`.

## [2.8.1] - 2026-09-26

### Added
- **Автоматизированный бенчмаркинг кодеков и параметров передачи (`benchmark_encoder_test.go`)**:
  - Создан тестовый раннер `TestBenchmarkEncoderMatrix`, измеряющий производительность кодирования, размеры кадров, битрейт и задержки по расширенной матрице:
    - Разрешения: 720p (`1280x720`), 1080p (`1920x1080`), 1440p (`2560x1440`).
    - Частота кадров: 30, 60, 120 FPS.
    - Стратегии GOP: 0.5s, 1.0s, 2.0s и Intra-Refresh.
    - Размеры буфера VBV: 1.0x, 2.5x, 4.0x кадра.
    - Сравнение аппаратного GPU (`h264_amf`) и программного CPU (`libx264`).
  - Парсинг NALU-потока H.264 с расчетом коэффициента всплеска IDR-кадров (`IDR Spike Ratio = Peak IDR / Avg P`) и фактической скорости энкодера (`speed`).
  - Автоматическая генерация отчета `BENCHMARK_REPORT.md` со сводной таблицей и рекомендациями.

### Optimized
- **Калибровка GOP и VBV-буферизации по результатам эмпирических измерений (`capture.go`)**:
  - **Адаптивный размер GOP в `CalculateBitrateConfigWithPreset`**:
    - `eco` и `fast`: GOP установлен в $1.0 \times \text{FPS}$ с VBV-буфером в 1.0 кадр (`bitrate / fps`) для субфреймовой задержки и мгновенной реакции на сеть.
    - `balanced`: GOP увеличен до $1.5 \times \text{FPS}$ с VBV-буфером $2.5 \times \text{кадра}$ (снижение частоты тяжелых IDR-всплесков на 33% без потери качества).
    - `high`: GOP увеличен до $1.5 \times \text{FPS}$ с VBV-буфером $3.0 \times \text{кадра}$.
    - `quality`: GOP увеличен до $2.0 \times \text{FPS}$ с VBV-буфером $3.8 \times \text{кадра}$ (высвобождает до 25% битрейта от избыточных ключевых кадров для ультра-четкой детализации текста и мелких шрифтов).
    - Добавлено жесткое ограничение $\text{GOP} \in [15, 240]$.
  - **Защита от сетевых всплесков IDR**:
    - На программном CPU-кодеке `libx264` переход на `intra-refresh` снизил Spike Ratio с **3.12x до 2.23x** (размер пикового кадра уменьшился на 26%).
    - На аппаратных энкодерах увеличение GOP предотвращает отправку пачек по 70+ RTP-пакетов каждую секунду.
- **Интеграционный тест калибровки (`backend_test.go`)**:
  - Добавлен тест `TestStage2EncoderPresetGOPAndVBVTuning`, верифицирующий GOP-масштабирование, граничные условия и строгую иерархию буферов VBV (`quality > high > balanced > fast > eco`).

## [2.8.0] - 2026-09-26

### Added
- **Сквозной конвейер задержки доставки кадров (Glass-to-Glass Pipeline Breakdown)**:
  - В карточку телеметрии (`#statsCard`) внедрен визуальный интерактивный блок конвейера задержки (`#pipelineBreakdownCard`).
  - Сегментированный многоцветный индикатор в реальном времени отображает вклад каждого этапа:
    - 🔵 **Сервер (Захват + Энкодер)**: время захвата в DDA/GDI и аппаратного кодирования (`CaptureEncodeMs`).
    - 🟣 **Сеть (Транзит + Буфер)**: сетевая задержка в одну сторону ($RTT/2$) плюс буфер устранения джиттера WebRTC.
    - 🟢 **Клиент (Аппаратный декодер)**: точное время декодирования WebCodecs.
    - 🟠 **Клиент (Отображение)**: рендеринг готового фрейма на Canvas / WebGL.
  - Расчет перцентилей **p50 / p95** для каждого отдельного этапа и для суммарной сквозной задержки на скользящем окне из 120 сэмплов.
  - Автоматическое выявление узкого места (**Bottleneck Detection**): динамический анализ с подсветкой проблемного узла (сеть vs серверный кодек vs клиентский декодер).
- **Мониторинг фактического режима энкодера и времени его очереди в реальном времени (`capture.go`)**:
  - В процесс `ffmpeg.exe` добавлен флаг структурированного прогресса `-progress pipe:2`.
  - В потокобезопасном сканнере `stderr` реализован парсинг метрик кодека: реальный FPS (`fps=`), коэффициент скорости (`speed=...x`), дропы кадров захвата (`drop_frames=`) и дубликаты (`dup_frames=`).
  - Реализован расчет задержки очереди энкодера (`EncoderQueueLagMs`) на основе сопоставления астрономического времени и времени медиапотока (`out_time_us`).
  - Структура `VideoStreamTelemetry` расширена полями `encoder_actual_fps`, `encoder_speed`, `encoder_drop_frames`, `encoder_dup_frames`, `encoder_actual_bitrate_kbps`, `encoder_queue_lag_ms`, `is_hardware`, `capture_encode_p50_ms`, `capture_encode_p95_ms`.
  - В карточку статистики добавлены индикаторы режима энкодера (`[Hardware] NVENC/QSV/AMF` vs `[Software CPU] libx264`) и скорости с предупреждением при падении ниже $0.95\text{x}$ (перегрузка GPU/CPU).
- **Новый интеграционный тест (`backend_test.go`)**:
  - Добавлен тест `TestStage1PipelineAndEncoderTelemetry`, проверяющий обновление runtime-метрик энкодера, расчет перцентилей, сериализацию DataChannel JSON и наличие всех DOM-элементов в `index.html`.

## [2.7.10] - 2026-09-25

### Optimized
- **Lock-Free конвейер видеозахвата и доставки кадров (`capture.go`)**:
  - Флаг запроса ключевого кадра `keyframeRequested` переведен на атомарный тип `atomic.Bool` (`sync/atomic`).
  - В циклах доставки кадров H.264 (`runCaptureSession`) и HEVC (`runHEVCReaderLoop`) устранено постоянное блокирование мьютекса `b.mu.Lock()` на каждом видеокадре (60–120 FPS). Захват мьютекса теперь происходит исключительно в редкие моменты прихода RTCP PLI/FIR для извлечения SPS/PPS/VPS/IDR.
  - Бенчмарк `BenchmarkKeyframeCheck_Atomic` показал ускорение до **0.56 нс/оп** с **0 B/op** и **0 allocs/op**, полностью устранив задержки и mutex contention между видеопотоком и WebRTC-сессиями.
- **SIMD-ускорение парсинга битовых потоков HEVC / H.265 Annex B (`hevc.go`)**:
  - Поиск стартовых кодов `0x000001` и `0x00000001` в функции `findStartCode` переведен со скалярного побайтового цикла на векторные инструкции AVX2 / SSE4.2 через стандартный `bytes.Index(buf, hevcStartCode3)`.
  - Сканирование 64 КБ буфера NALU (`BenchmarkFindStartCode_SIMD`) ускорилось в разы и выполняется за ~9 мкс без единого выделения памяти в куче (`0 B/op, 0 allocs/op`).
  - В методе `H265Payloader.Payload` внедрено преаллоцирование емкости результирующего среза RTP-фрагментов с учетом MTU, предотвращающее промежуточные реаллокации памяти при фрагментации больших кадров.
- **Zero-Alloc COM-вызовы в подсистеме захвата звука WASAPI (`wasapi_windows.go`)**:
  - В функции `comCall` динамический `append` в куче заменен на фиксированный массив аргументов на стеке `var buf [8]uintptr`.
  - В цикле опроса звука 100 Hz (каждые 10 мс) устранены постоянные heap-аллокации при вызовах `GetBuffer` и `ReleaseBuffer`, что предотвращает сборки мусора (GC jitter) и устраняет микрозаикания звука Opus.
- **Zero-Alloc потоковая передача кадров через IPC между Службой и Worker (`worker_windows.go`)**:
  - Реализована функция `writeIPCSample(w, msgType, duration, data)` со стековым 13-байтовым заголовком, передающая сэмплы видео и аудио напрямую в сокет IPC без выделения временных буферов `make([]byte, 8+len(data))` и без лишних операций копирования памяти.
  - На IPC-мосту видеопотока 1080p/4K 60 FPS устранена паразитная нагрузка на GC объемом в десятки мегабайт в секунду.
- **Оптимизация очереди кадров и метрик задержки в WebWorker (`index.html`)**:
  - В `renderWorker` оптимизирована очистка карты временных меток декодирования `pendingDecodeTimes`: очистка старых записей переведена на пакетное удаление без создания лишних итераторов на каждом кадре.
  - Улучшено управление очередью кадров декодера WebCodecs при кратковременных всплесках сетевой задержки.
- **Новые бенчмарки и регрессионные тесты (`backend_test.go`)**:
  - Добавлены тесты `TestHEVCFindStartCodeEquivalence` и `TestWriteIPCSampleRoundtrip`.
  - Добавлены бенчмарки `BenchmarkFindStartCode_SIMD`, `BenchmarkWriteIPCSample_ZeroAlloc` и `BenchmarkKeyframeCheck_Atomic`.

## [2.7.9] - 2026-09-25

### Fixed
- **Надежная блокировка физической клавиатуры и мыши через низкоуровневые хуки (`curtain_windows.go`, `input_windows.go`)**:
  - Устранена критическая проблема использования монопольного вызова `BlockInput(1)`: вызов `BlockInput` жестко привязывал право отправки синтетического ввода к одному конкретному потоку ОС (Thread-Affinity Lock), из-за чего удаленные события мыши и клавиатуры, поступающие из WebRTC-горутин Go, полностью блокировались самой операционной системой Windows.
  - Вместо `BlockInput` реализована надежная архитектура на базе низкоуровневых хуков Windows API `WH_KEYBOARD_LL` (13) и `WH_MOUSE_LL` (14), запущенных на выделенном потоке с циклом обработки сообщений Win32 (`runtime.LockOSThread()`).
  - Все синтетические события ввода DeskRemote маркируются уникальной сигнатурой `dwExtraInfo = 0x4445534B` (`'DESK'`) и флагом `LLKHF_INJECTED`. Хуки прозрачно пропускают любые события удаленного пользователя, одновременно отсекая и поглощая (return 1) любой физический ввод от устройств на рабочем столе.
  - Ликвидировано требование обязательных прав администратора для блокировки локального ввода.
  - Реализован быстрый атомарный флаг `atomicCurtainInputActive` (`sync/atomic`), гарантирующий lock-free проверку активности блокировки во время высокочастотных перемещений курсора.
  - В `main.go` и `index.html` добавлена сквозная передача ошибок и тост-уведомлений, а также синхронизация состояния переключателей шторки.

## [2.7.8] - 2026-09-25

### Fixed & Optimized
- **Аппаратное ускорение H.265 / HEVC на стороне сервера (`capture.go`)**:
  - Устранена ошибка проверки аппаратных энкодеров HEVC (`testEncoder`): тестовое разрешение увеличено с `64x64` до `256x256`. Видеочипы AMD AMF, NVIDIA NVENC и Intel QSV отклоняли тестовые кадры `64x64`, так как минимальный размер Coding Tree Unit (CTU) для HEVC составляет 64x64. В результате тест падал, и сервер ошибочно переключался на тяжелый программный `libx265 (CPU)` со 100% нагрузкой на процессор. Теперь аппаратный `hevc_amf` (и аналоги) определяется и работает нативно на GPU.
  - Исправлен профиль кодирования HEVC в аргументах ffmpeg: параметр `-profile:v` принудительно устанавливается в `main` для HEVC вместо несовместимых `baseline`/`high`, предотвращая аварийное завершение сессии энкодера.
- **Безопасное переключение графических бэкендов в браузере (`index.html`)**:
  - Решена фундаментальная проблема спецификации WebGL/WebGPU (`Canvas has an existing context of a different type`). Создана функция `recreateCanvasElement()`, которая перед сменой бэкенда корректно завершает рабочий поток `renderWorker` и динамически пересоздает элемент `<canvas id="remoteCanvas">` в DOM, позволяя бесшовно переключаться между WebGPU, WebGL 2.0 и HTML5 Video.
- **Оптимизация текстурного конвейера WebGL 2.0 в Worker (`index.html`)**:
  - В функции `renderFrameWebGL2` устранено постоянное перевыделение видеопамяти GPU. Текстурный буфер выделяется один раз при изменении разрешения через `gl.texImage2D`, а затем обновляется через прямой `gl.texSubImage2D(..., frame)`. Это устраняет до ~500 МБ/с постоянных реаллокаций VRAM и микрофризы на 60 FPS.
- **Отказоустойчивость WebGPU и автопереключение (`index.html`)**:
  - В `renderFrameWebGPU` вызовы `gpuDevice.importExternalTexture` обернуты в обработчик исключений для предотвращения аварийной остановки цикла рендеринга при кратковременных сбоях.
  - Добавлен слушатель `gpuDevice.lost`, который при падении или сбросе видеодрайвера отправляет событие `gpu_device_lost` в основной поток и автоматически переключает клиент на стабильный WebGL 2.0.
- **Каскад уровней профилей WebCodecs для H.265 / HEVC (`index.html`)**:
  - Вместо жесткого ограничения устаревшим профилем `hev1.1.6.L93.B0` (Level 3.1, максимум 720p) внедрен интеллектуальный каскад `isConfigSupported`: проверяются `hev1.1.6.L123.B0` (Level 4.1 для 1080p60), `hvc1.1.6.L123.B0`, Level 5.0 (4K) и fallback до Level 3.1 сначала с `prefer-hardware`, а затем без ограничений.

## [2.7.7] - 2026-09-24

### Optimized
- **Атомарное кэширование геометрии мониторов Win32 (`input_windows.go`)**:
  - В функции `mapCoordsToPrimaryScreen` внедрено атомарное кэширование метрик экранов Windows (`screenBoundsData`, `atomic.Pointer[screenBoundsData]`) с TTL в 1 секунду.
  - Производительность горячего пути обработки координат курсора мыши возросла в **110 раз**: время выполнения снизилось с 1557 нс/оп до **14.1 нс/оп**, а выделения памяти в куче снизились с 48 B/op и 6 allocs/op до **абсолютного нуля** (`0 B/op, 0 allocs/op`), полностью устранив 10 Win32 syscalls (`GetSystemMetrics`) на каждое входящее событие мыши.
- **Устранение аллокаций матрицы битрейтов WebRTC (`capture.go`)**:
  - Карта `standardBitrateMatrix` вынесена на уровень пакета, исключив создание 6 вложенных хэш-таблиц в куче на каждый расчет битрейта WebRTC GCC BWE / пресетов (`CalculateBitrateConfigWithPreset` теперь выполняется за 30.9 нс без единой аллокации `0 B/op, 0 allocs/op`).
- **Бесперебойный Lock-Free броадкастинг видео и аудио (`capture.go`)**:
  - `ScreenBroadcaster` и `AudioBroadcaster` переведены на использование атомарных указателей `atomicTracks atomic.Pointer[[]SampleWriterTrack]` и `atomicTracks atomic.Pointer[[]*webrtc.TrackLocalStaticSample]`, а также атомарных флагов `hasWorkerFrameHook` / `hasWorkerAudioHook`.
  - Метод `broadcastSample` теперь работает полностью lock-free (22.8 нс на кадр, `0 B/op, 0 allocs/op`), устраняя конкурентную блокировку мьютекса `b.mu` между захватом 60-165 FPS и остальными подсистемами.
- **Пакетное объединение (Coalescing) сетевых пакетов IPC (`worker_windows.go`)**:
  - В функции `writeIPC` реализован единый 128-байтный стек-буфер для сообщений малого размера (события мыши, клавиатуры, пинги, управление шторкой), объединяющий 5-байтный заголовок и тело в один системный вызов `w.Write` (`WSASend`), что вдвое снижает системные вызовы ввода-вывода Windows.
  - В `readIPC` добавлена проверка `length == 0` с возвратом `nil`, исключающая выделение срезов в куче для управляющих сообщений без тела.
- **Оптимизация ресемплинга миниатюр окон (`windows_mgr.go`)**:
  - В `CaptureWindowThumbnail` предрассчитана таблица горизонтальных координат `xTable`, исключившая более 72 000 операций умножения с плавающей точкой, приведений типов и ветвлений из внутреннего цикла даунскейлинга скриншотов.
- **Статические типизированные буферы во фронтенде (`index.html`)**:
  - В функции `sendInput` внедрены предварительно выделенные статические буферы `Uint8Array` (`_buf_mm`, `_buf_mrel`, `_buf_md6`, `_buf_md2`, `_buf_mu6`, `_buf_mu2`, `_buf_mw`).
  - Полностью ликвидировано создание объектов `new Uint8Array` в браузере при высокочастотном вводе с мыши и тачпада (до 1000 Гц), предотвращая паузы сборщика мусора (GC) в движках V8 и WebKit.

## [2.7.6] - 2026-09-24

### Fixed
- **Ликвидация утечки слотов `syscall.NewCallback` (`windows_mgr.go`)**:
  - Устранена критическая ошибка переполнения внутренней таблицы колбэков среды выполнения Go (`runtime: callback table full`), лимит которой составляет 2000 записей.
  - Регистрация функции обратного вызова перечисления окон Windows перенесена в `sync.Once` (`enumWindowsCbOnce.Do`) на уровне пакета, а контекст и срез окон защищены мьютексом `enumWindowsMu`. Теперь функция колбэка выделяется ровно один раз за все время работы приложения, что подтверждено регрессионным тестом на 2100 итераций.
- **Устранение утечки дескрипторов `HICON` маленьких иконок (`windows_mgr.go`)**:
  - В `ExtractAppIconAsPNG` исключено создание неиспользуемого дескриптора `hSmall`: аргумент `phiconSmall` функции `ExtractIconExW` заменен на `0`, предотвращая утечку дескрипторов GDI/User32 в подсистеме Windows при запросе иконок приложений.
- **Потокобезопасная запись во фреймированный IPC-канал (`service_windows.go`)**:
  - В структуру `SessionManager` добавлено поле `writeMu sync.Mutex`.
  - В методе `safeWrite` обеспечена атомарная блокировка на весь цикл записи заголовка (5 байт) и тела сообщения через `writeIPC`, исключая интерливинг байт и повреждение кадров при высокочастотных параллельных событиях ввода (мышь на 250-1000 Гц и одновременное управление шторкой или запросы ключевых кадров).
- **Привязка интерактивного дочернего процесса Worker к Windows Job Object (`service_windows.go`)**:
  - В `checkAndSpawnWorker` добавлен вызов `assignProcessToJob(proc)`, гарантирующий автоматическое и чистое завершение всех дочерних рабочих процессов при остановке службы или перезапуске системы.
- **Инициализация `globalCfg` в десктопном режиме `main()` и устранение обхода авторизации (`main.go`)**:
  - В функцию `main()` внедрена явная инициализация глобальной конфигурации (`globalCfgMu.Lock(); globalCfg = cfg; globalCfgMu.Unlock()`), которая ранее производилась только в `startBackgroundServiceCore`.
  - Ликвидирована уязвимость неавторизованного доступа к REST эндпоинтам `/api/config` (GET и POST), при которой пустой `globalCfg.PIN` приводил к безусловному пропуску проверок.
- **Защита REST API от подбора PIN-кода через RateLimiter (`files_api.go`)**:
  - Функция `checkPINAuth` переведена на использование `rateLimiter.CheckAndVerify` с автоматическим фолбэком на `globalCfg.PIN`. Все 11 REST API эндпоинтов (файловый менеджер, настройки, управление окнами, буфер обмена) теперь надежно защищены от брутфорс-атак: после 5 неверных попыток IP-клиента временно блокируется.
- **Синхронизация и устранение гонки процессов `cloudflared.exe` при горячем рестарте туннеля (`main.go`)**:
  - Выделена унифицированная функция `runHotRestartableTunnel(ctx, tgBot, lanURL)`, обслуживающая как интерактивный режим `main()`, так и фоновую службу.
  - Добавлен канал завершения `tunnelDone`: при поступлении сигнала рестарта (`tunnelRestartChan`) приложение сначала отменяет контекст предыдущего процесса и ожидает его полного выхода перед запуском нового экземпляра `cloudflared`, предотвращая конфликт портов и гонку двух одновременно работающих процессов туннеля.
- **Устранение утечки файловых дескрипторов при пакетной загрузке файлов (`files_api.go`)**:
  - В цикле обработки входящих файлов `handleFileUploadAPI` вызовы `defer src.Close()` и `defer dst.Close()` вынесены в немедленно вызываемую анонимную функцию (IIFE), освобождая системные дескрипторы сразу после сохранения каждого файла. Добавлена генерация уникальных наносекундных таймстемпов и проверка на ошибку при пустом результате загрузки.
- **Явное закрытие пайпов `stdout` и `stderr` ffmpeg (`capture.go`)**:
  - В блоках `defer` функций `runSession` и `runAudioSession` добавлено явное закрытие дескрипторов пайпов `stdout` и `stderr`, исключающее застревание открытых дескрипторов при смене генерации захвата или рестарте видеокодека.
- **Восстановление иконки в системном трее при перезапуске Проводника (`tray_windows.go`)**:
  - Реализована регистрация сообщения `TaskbarCreated` через `RegisterWindowMessageW` и настройка фильтров UIPI (`ChangeWindowMessageFilter` / `ChangeWindowMessageFilterEx`). При падении или перезапуске `explorer.exe` DeskRemote автоматически пересоздает иконку в системном трее Windows.
- **Предотвращение залипания контекстного меню трея (`tray_windows.go`)**:
  - Сразу после вызова `TrackPopupMenu` отправляется сообщение `procPostMessageW.Call(hwnd, 0, 0, 0)` (`WM_NULL`), что в соответствии с рекомендациями Microsoft Windows API предотвращает залипание меню и обеспечивает его закрытие при клике мимо окна.
- **Атомарное сохранение файла конфигурации (`config.go`)**:
  - Метод `saveConfig` переведен на запись во временный файл `config.json.<PID>.tmp` с последующим атомарным замещением целевого файла через `os.Rename` и сохранением резервной копии `.bak`. Это исключает повреждение или обнуление конфигурации при внезапных сбоях питания или перезагрузках системы.
- **Валидация габаритов изображений буфера обмена (`clipboard_windows.go`)**:
  - В функции `ImageToDIB` и `DIBToImage` добавлено жесткое ограничение максимального разрешения (8192×8192), предотвращающее выделение чрезмерных объемов памяти и аварийное завершение (OOM) при обработке поврежденных данных буфера обмена.
- **Отказоустойчивость горутин WebRTC (`main.go`)**:
  - В фоновые горутины чтения RTCP (`ReadRTCP`), чтения аудио (`Read`), отправки уведомлений о качестве и обработчики DataChannel (`layout`, `dc.OnMessage`) внедрены защитные блоки `defer recover()`, предотвращающие падение всего сервера при сбоях в сетевом пайплайне.

## [2.7.5] - 2026-09-24

### Fixed
- **Устранение блокировки удаленного ввода при включении шторки экрана (`curtain_windows.go`)**:
  - **Многослойный оверлей со стилем `WS_EX_LAYERED`**: в вызов `CreateWindowExW` для окна шторки физического экрана `DeskRemoteCurtainOverlay` добавлен расширенный стиль `wsExLayered` (0x00080000) в сочетании с `wsExTransparent | wsExTopmost | wsExToolWindow | wsExNoActivate`. Сквозь окно настроена передача атрибутов `SetLayeredWindowAttributes` с флагом `LWA_ALPHA` (альфа 255), благодаря чему оверлей остается непрозрачным черным полотном для физического монитора, но полностью прозрачен для кликов мыши в Win32 API (`WM_NCHITTEST` -> `HTTRANSPARENT`), устраняя поглощение кликов.
  - **Предотвращение перехвата клавиатурного фокуса (`SW_SHOWNOACTIVATE`)**: заменен вызов `ShowWindow(hwnd, SW_SHOW)` на `ShowWindow(hwnd, SW_SHOWNOACTIVATE)` (0x0004). Оверлей больше не захватывает активный фокус клавиатуры у сторонних приложений (браузер, блокнот, игры, проводник), позволяя вводу с клавиатуры без задержек и помех передаваться в активное окно.
  - **Безопасное управление питанием физического дисплея**: проверено влияние `SC_MONITORPOWER` (2) — синтетические события `SendInput` (мышь и клавиатура) продолжают беспрепятственно обрабатываться операционной системой при активной шторке.
  - **Расширение тестов (`backend_test.go`)**: в тесты `TestCurtainClickThroughAndOverlayStyles` и `TestIndependentCurtainAndInputBlock` добавлены проверки наличия флага `WS_EX_LAYERED`, подтверждение пропуска кликов мыши сквозь оверлей и гарантия сохранения клавиатурного фокуса.

## [2.7.4] - 2026-09-24

### Added
- **Интеграция Graph-First Code Intelligence (`codebase-memory` MCP) и Архитектурный паспорт (ADR)**:
  - Создан и зашит в граф знаний проекта постоянный Архитектурный паспорт (ADR) со структурированными разделами `PURPOSE`, `STACK`, `ARCHITECTURE`, `PATTERNS`, `TRADEOFFS`, `PHILOSOPHY`, доступный агентам для мгновенного считывания контекста.
  - Добавлены скрипты быстрого запуска визуализатора графа в браузере: `open-graph-ui.bat` и `open-graph-ui.ps1` для открытия интерактивного 2D/3D интерфейса на `http://127.0.0.1:9749`.
  - В правила разработки (`GEMINI.md`) добавлено Правило 9 о предварительной проверке Blast Radius (`trace_path` / `detect_changes`) перед масштабными правками.
  - Директория локальной базы графа `.codebase-memory/` добавлена в `.gitignore`.

## [2.7.3] - 2026-09-24

### Fixed
- **Полное устранение появления чёрного окна консоли / Windows Terminal (`main.go` / `DeskRemote.exe`)**:
  - Исполняемые файлы `DeskRemote.exe` и `deskremote.exe` скомпилированы со строгим флагом графической подсистемы Windows GUI (`-ldflags "-H=windowsgui -s -w"` -> PE Subsystem 2), что навсегда исключает создание или присоединение окна командной строки / Windows Terminal при запуске из Проводника, ярлыков или автозагрузки.
  - В `main.go` внедрен программный предохранитель `hideConsoleWindowFailsafe()` в точке входа `main()`, который через Win32 API (`GetConsoleWindow` + `ShowWindow(SW_HIDE)`) мгновенно скрывает консольное окно даже в нестандартных сценариях запуска.

## [2.7.2] - 2026-09-18

### Fixed
- **Отображение исключительно реальных измеренных значений в верхнем HUD-меню (`#topTelemetry`)**:
  - Устранено жестко зашитое начальное значение разрешения `FHD`: бейдж `#resBadge` теперь скрыт до начала воспроизведения видеопотока и отображает строго фактические размеры декодированного кадра (`remoteCanvasWidth` × `remoteCanvasHeight` или `${actualH}p` на мобильных экранах).
  - Устранено зависание счетчика кадров: при статичном рабочем столе или заморозке видеопотока бейдж `#fpsBadge` своевременно обновляется и показывает реальное значение `0.0 FPS` вместо сохранения устаревших данных.
  - Теги сетевой телеметрии (`#latencyBadge`, `#bitrateBadge`, `#fpsBadge`, `#resBadge`, `#decoderBadge`, `#codecBadge`) скрыты до успешного установления WebRTC соединения, оставляя только статус подключения («Ожидание PIN...»).
  - Добавлена функция `resetTelemetryHUD()`, очищающая и скрывающая все бейджи и сбрасывающая телеметрию при разрыве соединения, ошибке или выходе из системы (`handleLogout`).

### Improved
- **Аудит карточки телеметрии (`#statsCard`) на 100% достоверность данных**:
  - **Полное устранение фиктивных констант времени декодирования**: удалена подстановка фальшивых значений `1.4 ms / 2.6 ms / 5.2 ms`. В WebCodecs Worker внедрен точный замер времени декодирования кадров через метки `performance.now()` и передача `decodeTime` в основной поток. В fallback-режиме HTML5 Video время вычисляется на основе стандартных RTP-метрик `report.totalDecodeTime / report.framesDecoded`. При отсутствии данных отображается честное `-- ms`.
  - **Фактическое разрешение стрима в деталях (`#statResolution`)**: отображаются реальные размеры декодированного видеопотока. При расхождении с выбранным в настройках целевым разрешением явно указывается: `1280×720 (запрос: 1920×1080)`.
  - **Достоверное определение сетевого транспорта (`#statNetworkType`)**: исправлена логика классификации соединения — `Direct LAN (P2P)` выставляется только при подтвержденных локальных `host`-кандидатах с обеих сторон (или RTT <= 3 мс), а при соединениях через интернет корректно различаются `Direct WAN (P2P NAT)` и `WebRTC Relay (TURN)`.
  - **Честный нулевой битрейт**: при активном стриминге без поступающих байтов (статичный экран) битрейт отображает `0 kbps` вместо плейсхолдера `-- Mbps`.

## [2.7.1] - 2026-09-17

### Changed
- **Центрирование и анимация появления меню активных окон (`#windowsCard` / `index.html`)**:
  - Карточка переключателя окон теперь открывается строго по центру экрана (как по горизонтали, так и по вертикали), аналогично системному окну Alt+Tab / Task View (`position: fixed; inset: 0; margin: auto`).
  - Добавлена плавная анимация масштабирования и появления из центра (`windowsCardPopOpen` / `windowsCardPopClose`), предотвращающая смещение окна вправо.
- **Оптимизация настроек и постоянный режим «Умный Авто» (`index.html` / `config.go` / `capture.go`)**:
  - Полностью удален подраздел «Профиль качества» из меню настроек (`#settingsMainView` и `#settingsPresetView`) для упрощения интерфейса и исключения необходимости ручной настройки технических параметров сжатия пользователем.
  - По умолчанию на сервере и клиенте активирован постоянный режим динамической авто-адаптации (`"auto"`).
  - Выбранные пользователем разрешение и FPS в разделе «Качество / FPS» выступают в роли жесткого верхнего предела (Target Ceiling): динамический авто-адаптер варьирует ступени качества и плавно снижает FPS (`60 → 50 → 40 → 30`) только при перегрузке или деградации сети, никогда не превышая заданный пользователем максимум.
  - Карточка авто-адаптации `#autoAdaptDiagCard` в панели телеметрии («📊 Статистика стрима») активна постоянно, наглядно информируя о текущей активной ступени сжатия (Tier), фактическом FPS, сетевой задержке (RTT), потерях пакетов и проценте стабильности соединения.

## [2.7.0] - 2026-09-17

### Added
- **Диспетчер активных окон и переключатель задач в Toolbar (Task Switcher / `#windowsCard` / `windows_mgr.go`)**:
  - Новая интерактивная иконка **«🪟 Активные окна»** (`#pillWindows`) в центральной группе тулбара (`#bottomDock`).
  - Всплывающая карточка `#windowsCard` с плавным открытием через Genie Effect:
    - Сетка карточек активных приложений с поддержкой как горизонтальной, так и адаптивной мобильной компоновки.
    - Извлечение системных иконок высокого разрешения приложений (`ExtractAppIconAsPNG` через `SHGetFileInfoW` / DIBSection -> Base64 PNG).
    - Генерация визуальных миниатюр (превью) содержимого окон в реальном времени через Win32 `PrintWindow(PW_RENDERFULLCONTENT)` и DWM, включая захват свернутых окон по `rcNormalPosition`.
    - Отображение заголовка окна, имени процесса и статуса (свернуто / активно).
    - Мгновенная активация и переключение фокуса на выбранное окно на хосте по клику (`ActivateWindow` с обходом ограничений `AttachThreadInput` + `SetForegroundWindow`).
    - Кнопка закрытия окна `[✕]` в шапке каждой карточки с отправкой `WM_CLOSE` и плавной анимацией удаления из UI.
    - Кнопка «🗕 Свернуть все» (Win+D) и кнопка мгновенного обновления списка `🔄`.
    - Всплывающие уведомления (Toast) при переключении или закрытии окон.
- **Новые HTTP API эндпоинты**:
  - `GET /api/windows` — получение списка всех активных окон рабочего стола с метаданными и иконками.
  - `GET /api/windows/thumbnail?hwnd=...` — генерация и отдача сжатых JPEG-миниатюр окна.
  - `POST /api/windows/action` — выполнение системных действий (`activate`, `close`, `minimize`).
  - Все эндпоинты защищены PIN-авторизацией.
- **Умная динамическая авто-адаптация качества и расширенная шкала пресетов (5 дискретных пресетов + Умный Авто / `#autoAdaptDiagCard` / `capture.go` / `index.html` / `worker_windows.go`)**:
  - **Исправление горячего применения пресетов в фоновой службе**:
    - Добавлен межпроцессный IPC опкод `ipcMsgPreset = 0x27` в `worker_windows.go` и метод `SendPreset` в `service_windows.go`.
    - При смене пресета в Web UI Windows Service теперь мгновенно передает команду интерактивному воркеру сессии, инициируя бесшовный перезапуск захвата экрана FFmpeg с новыми параметрами сжатия.
    - Автоматическая синхронизация текущего пресета при переподключении воркера.
  - **Расширенная линейка из 5 дискретных пресетов качества**:
    - **🌱 Эко (`eco`)**: 720p / 30 FPS, ~2.0 Mbps, буфер VBV 1 кадр, профиль Baseline. Режим максимального сбережения трафика для 3G/4G и лимитированных мобильных сетей.
    - **⚡ Быстрый (`fast`)** [По умолчанию]: 1080p / 60 FPS, ~8.0 Mbps, буфер VBV 1 кадр, ультранизкая задержка (18–22 мс).
    - **⚖️ Баланс (`balanced`)** [Рекомендуется для Wi-Fi]: 1080p / 60 FPS, ~9.2 Mbps (+15%), буфер VBV 2.5 кадра, High Profile, Spatial AQ. Устраняет до 80% пикселизации.
    - **🎬 Высокое качество (`high`)** [Hi-Res]: 1080p / 60 FPS, ~10.0 Mbps (+25%), буфер VBV 3.2 кадра, High Profile, Spatial AQ, повышенная резкость и детализация в динамике.
    - **💎 Максимальное качество (`quality`)** [Pro Max]: 1080p / 60 FPS, ~11.2 Mbps (+40%), буфер VBV 3.8 кадра, p3/quality, студийная четкость.
  - **🤖 Режим «Умный Авто» (`auto`)**:
    - Интеллектуальный динамический автопилот с непрерывной оценкой сетевых параметров в реальном времени: сглаженный RTT (EWMA с $\alpha = 0.3$), темп потерь пакетов ($\Delta \text{loss}$) и джиттер.
    - Плавное ступенчатое понижение FPS при ухудшении канала (60 → 50 → 40 → 30 FPS) без резких скачков качества и без разрывов потока.
    - Алгоритм гистерезиса: быстрое реагирование на ухудшение (2 секунды подтвержденной деградации) и осторожный, стабильный возврат наверх (7 секунд идеального канала).
    - Новый интерактивный блок диагностики `#autoAdaptDiagCard` в карточке телеметрии (`#statsCard`): текущий активный тир, FPS, RTT, потери пакетов и индекс стабильности сети (0–100%).
  - **Тестовый набор (`backend_test.go`)**:
    - Добавлен `TestFiveQualityPresetsAndAuto` для проверки всех 5 пресетов, режима авто и VBV-буферизации.
    - Добавлен `TestWorkerIPCPresetDispatch` для валидации сериализации и диспетчеризации IPC опкода `0x27`.
    - Обновлен `TestFrontendV25Integration` для проверки элементов v2.7.0.

## [2.6.0] - 2026-09-15

### Added
- **Настраиваемые профили качества кодирования в Web UI (`#settingsPresetView` / `capture.go` / `config.go`)**:
  - Новый подраздел «💎 Профиль качества» в меню настроек (`settingsMainView` и `settingsPresetView`).
  - Три переключаемых профиля с сохранением в `localStorage` и `config.json`:
    - **⚡ Быстрый (`fast`)** [По умолчанию]: Минимальная задержка (18–22 мс), строгий VBV буфер в 1 кадр (`bitrate / fps`, мин. 250k), профиль `baseline`, Spatial AQ отключен (`0`), энкодер `p1` / `veryfast`. Идеально для медленных сетей и слабого мобильного интернета.
    - **⚖️ Баланс (`balanced`)** [Рекомендуется для Wi-Fi]: Золотая середина (20–25 мс), расширенный VBV буфер ~2.5 кадра (мин. 400k), +15% битрейта, High Profile (CABAC + 8×8 DCT), Spatial AQ (`1`), энкодер `p2` / `balanced`. Устраняет до 80% артефактов и распада на макроблоки при динамичных сценах.
    - **💎 Максимальное качество (`quality`)** [Pro Max]: Визуальная четкость для игр и видео (25–35 мс), емкий VBV буфер ~3.8 кадра (мин. 650k), +40% битрейта (до 56 Mbps), энкодер `p3` / `quality`. Обеспечивает студийное качество и индекс VMAF > 90.
  - Динамическое горячее переключение профиля через WebRTC DataChannel и WebSocket сигнализацию (`msg.Preset` -> `broadcaster.SetQualityPreset`).
  - Поддержка `QualityPreset` в API конфигурации (`GET /api/config`, `POST /api/config`).
- **Повышение устойчивости WebRTC в сетях РФ**:
  - Добавлен сервер `stun:stun.yandex.net:3478` на первое место в списке ICE-серверов в бэкенде (`main.go`) и веб-клиенте (`index.html`), обеспечивающий быстрое прохождение NAT в условиях блокировок зарубежных STUN-серверов.
- **Тестовый набор (`backend_test.go`)**:
  - Добавлен `TestQualityPresetsLogic` для валидации параметров битрейтов, буферов VBV и энкодеров для всех трех пресетов (`fast`, `balanced`, `quality`).
  - Обновлен `TestFrontendV25Integration` с проверкой верстки и элементов профилей качества v2.6.0.

## [2.5.1] - 2026-09-14

### Changed
- **Устранение пикселизации в динамических сценах при Full HD (1080p)**:
  - **Relaxed Low-Latency VBV Buffer (`CalculateBitrateConfig` / `capture.go`)**: увеличен размер буфера VBV с жесткого 1 кадра (~250k) до адаптивного диапазона ~3.0–3.5 кадров (`bufsize := int(math.Round(float64(bitrate)/float64(fps)*3.5))`, минимум 350k). Исключает резкий скачок квантователя QP до 45 и распад изображения на макроблоки при динамике.
  - **H.264 High Profile по умолчанию (`detectBestVideoEncoder` / `capture.go`)**: переход с архаичного профиля `baseline` на современный `high` для NVIDIA NVENC, Intel QSV и libx264 (с автоматическим fallback на `baseline` при несовместимости). Активация энтропийного кодирования CABAC и матриц 8×8 DCT дает +15–20% к детализации на том же битрейте.
  - **Аппаратное пространственное квантование (Spatial AQ)**: для NVIDIA NVENC включен параметр `"-spatial_aq", "1"`, позволяющий GPU аппаратно перераспределять биты в пользу сложных движущихся текстур и граней.
  - **Сбалансированный пресет кодирования**: для NVIDIA NVENC пресет обновлен с `p1` до `p2` (`-preset p2 -tune ull`), что обеспечивает значительно более точный расчет векторов движения при минимальной прибавке кодирования (+0.3–0.4 мс).
  - **Динамическая адаптация буфера (GCC BWE)**: пропорциональное масштабирование VBV буфера при сетевых колебаниях пропускной способности.
- **Тестовый набор (`backend_test.go`)**:
  - Обновлены ассерты в `TestEncoderZeroLatencyTuningArgs` для валидации `"-spatial_aq", "1"`.

## [2.5.0] - 2026-09-13

### Added
- **Прогресс-бар загрузки файлов в реальном времени (`#uploadProgressWrap` / `index.html`)**:
  - Замена `fetch()` на `XMLHttpRequest` с отслеживанием `xhr.upload.onprogress` для отображения точного процента передачи данных.
  - Компактный глассморфизм-контейнер прогресса в футере проводника (`#filesCard`): имя файла, процент (`0–100%`) и анимированная полоса градиента с автоматическим плавным скрытием после завершения.
- **Drag-out файлов на мобильные устройства (Long-Press контекстное меню)**:
  - Обработка долгого нажатия (600 мс, `pointerdown`) на строку файла с тактильным откликом (`navigator.vibrate(60)`).
  - Всплывающее меню (`#fileCtxMenu`) с пунктом «💾 Сохранить на устройство», позволяющее быстро скачивать файлы на смартфон в один тап.
- **Управление Cloudflare Tunnel из веб-интерфейса (`#settingsTunnelView` / `main.go`)**:
  - Новый подраздел «☁️ Туннель и TURN-сервер» в меню настроек.
  - Эндпоинты `GET /api/config` и `POST /api/config` с авторизацией по PIN-коду и маскированием секретных токенов (`••••••••`).
  - Горячий перезапуск процесса `cloudflared` без остановки основного сервиса DeskRemote через канал сигналов `tunnelRestartChan`.
- **Настройка TURN-сервера в Web UI для корпоративных сетей**:
  - Поля для ввода адреса сервера (`turn:host:port`), логина и пароля в настройках с сохранением в `config.json`.
  - Автоматическое использование реле при симметричном NAT и блокировках P2P в корпоративных сетях и университетах.
- **Расширение набора автоматических тестов (`backend_test.go`)**:
  - Добавлен `TestConfigAPI`: проверка безопасности, маскирования токенов, обновления конфига и сигнала перезапуска туннеля.
  - Добавлен `TestFrontendV25Integration`: валидация верстки прогресс-бара, контекстного меню и полей ввода туннеля/TURN.

## [2.4.1] - 2026-09-13

### Changed
- **Виртуальный джойстик: 16 Румбов × 3 Кольца скорости** (`index.html`):
  - Заменена старая 8-секторная логика (45° на сектор) на 16-секторную (22.5° на сектор) с тремя радиальными кольцами.
  - **Кольцо 1 (25–50% наклона, изумрудное)**: `Ctrl + WASD` — медленный шаг / подкрадывание.
  - **Кольцо 2 (50–80% наклона, голубое)**: чистый `WASD` — обычный бег.
  - **Кольцо 3 (>80% наклона, красное)**: `Shift + WASD` — турбо-спринт.
  - Для 8 полукардинальных румбов (ENE, NNE, NNW, WNW, WSW, SSW, SSE, ESE) добавлен PWM-пульс второй клавиши (~5 Гц, скважность 50%).
  - Полный рефакторинг управления клавишами: `dpadHeldKeys` (Set), `dpadSetKeys()`, `dpadKeyDown/Up()`, `dpadStartPwm/dpadStopPwm()`.
  - `maxRadius` увеличен с 50 до 70 px для трёх зон дальности.

## [2.4.0] - 2026-09-13

### Added
- **End-to-End H.265 (HEVC) Ultra-Efficiency Video Pipeline**:
  - **Hardware Acceleration**: Hardware encoding via NVIDIA NVENC (`hevc_nvenc`), Intel QuickSync (`hevc_qsv`), AMD AMF (`hevc_amf`), with zero-latency software fallback (`libx265`).
  - **RFC 7798 RTP Payloader & NALU Parser (`hevc.go`)**: Custom RFC 7798 fragmentation unit (FU) and single-NALU payloader with full 2-byte header support (`VPS`, `SPS`, `PPS`, `IDR`, `CRA`, `Slice`).
  - **Parameter Set Caching & Recovery**: Continuous caching of `VPS` (32), `SPS` (33), `PPS` (34) parameter sets, immediately re-injected upon RTCP PLI/FIR feedback for 0-freeze keyframe recovery.
  - **Bitrate Reduction**: 35–50% bandwidth reduction for 1080p60 stream (~2.5–3.5 Mbps vs 5.5–7.5 Mbps for H.264) optimized for noisy university Wi-Fi and mobile LTE/5G.
  - **Client WebCodecs HEVC Decoder (`index.html`)**: Automatic hardware probe (`VideoDecoder.isConfigSupported`) for `hev1.*` / `hvc1.*` with graceful fallback to H.264.
  - **Interactive Codec Selector & HUD Indicator**: Codec selection (`Auto`, `H.265 / HEVC`, `H.264 / AVC`) in Settings Card and real-time `⚡ HEVC` badge in telemetry HUD.

## [2.3.0] - 2026-09-13

### Added
- **Native Multi-Touch Gestures Engine**:
  - **Smooth 2-finger kinetic momentum scroll**: natural friction physics (`requestAnimationFrame`) decaying at 0.92 per frame, mirroring Apple MacBook and iPad trackpads.
  - **2-finger tap**: instantaneous right-click (`RMB`) with haptic feedback.
  - **2-finger Pinch-to-Zoom & Pan**: optical zoom from 1.0x to 4.0x on video viewport `#videoWrapper` with focal point preservation and 2-finger smooth panning.
  - **Floating Zoom Badge (`#zoomBadge`)**: visual scale indicator (`🔍 1.5x ✕`) with 1-click or double-tap zoom reset.
  - **Accurate Zoom Coordinate Normalization**: viewport-scaled coordinate mapping ensuring clicks land precisely on the intended desktop pixel when zoomed.
  - **3-finger Windows Productivity Gestures**:
    - Swipe UP: Task View (`Win + Tab`)
    - Swipe DOWN: Show Desktop (`Win + D`)
    - Swipe LEFT: Switch to Next Virtual Desktop (`Ctrl + Win + Right`)
    - Swipe RIGHT: Switch to Previous Virtual Desktop (`Ctrl + Win + Left`)
    - Visual toast notification and haptic vibration for all 3-finger actions.

## [2.2.0] - 2026-09-13

### Added
- **Two-Way File Transfer & Explorer (`filesCard`)**:
  - Full-screen Drag-and-Drop overlay for uploading files from client browser directly to Windows Downloads folder.
  - Interactive file explorer flyout card (`filesCard`) in bottom dock: drives listing (`C:\`, `D:\`), quick access shortcuts (`Downloads`, `Desktop`, `Documents`), folder navigation with breadcrumbs.
  - Safe file upload (`POST /api/upload`), streaming download (`GET /api/download`), and file deletion (`DELETE /api/delete`) with path traversal protection and PIN authentication.
- **Rich Clipboard Synchronization (Images & Screenshots)**:
  - Windows Win32 Clipboard integration supporting bitmap images (`CF_DIB`).
  - Seamless `Ctrl+V` image paste from client browser directly into Windows system clipboard (ready for instant pasting in Photoshop, Paint, Word, Telegram, Discord).
  - Reverse screenshot retrieval: capture current Windows clipboard image and download/preview in client browser in 1 click.
  - Direct HTTP endpoints (`/api/clipboard/image`, `/api/clipboard/status`) with PIN authentication.

## [2.1.0] - 2026-09-13

### Added
- **Content-Adaptive Static FPS Clamping**:
  - Thread-safe user input activity tracker (`RecordUserActivity`) across DataChannel and WebSocket.
  - Automatic decimation of static desktop P-frames down to 8–10 FPS when idle (> 350 ms), reducing idle bandwidth by 85–90% (~50–150 kbps).
  - Instant (0 ms) return to full 60/120 FPS on any mouse movement, scroll, click, or keystroke.
- **WebRTC Leaky Bucket Packet Pacer**:
  - Integration of `gcc.NewLeakyBucketPacer` smoothing outbound RTP video packets across inter-frame intervals.
  - Complete elimination of Wi-Fi access point bufferbloat and micro-burst packet dropping.
  - Immediate unpaced path for DataChannel binary inputs (0 ms mouse response).
- **Windows QoS DSCP 46 (Expedited Forwarding)**:
  - Enhanced socket tagging supporting DSCP 46 (`TOS=0xB8`, Wi-Fi WMM `AC_VO` / `AC_VI`) alongside DSCP 34 (`AF41`).
  - Seamless prioritization over local network and congested Wi-Fi routers.
- **Next-Gen Video Codecs (AV1 & HEVC)**:
  - Probing and registration of AV1 (`video/AV1`) and H.265 (`video/H265`) in WebRTC MediaEngine with transparent fallback to H.264 Baseline.
- **Periodic Intra-Refresh Audio & Video Audit**:
  - Standardized Intra-Refresh parameters across NVENC, QSV, AMF, and x264 encoders, preventing periodic I-frame bitrate spikes.

## [2.0.0] - 2026-09-13

### Added
- **Windows System Service & Session 0 Architecture**:
  - Full system service support (`DeskRemote.exe -service install/start/stop/remove`), running under `NT AUTHORITY\SYSTEM`.
  - Seamless traversal of Session 0 isolation via `CreateProcessAsUserW` and session token duplication (`WTSQueryUserToken`).
  - Remote control through Windows Lock Screen, UAC elevation prompts, and Windows Logon screen (`winsta0\winlogon`).
  - Automatic child process lifecycle management via Windows Job Objects (`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`).
  - Secure IPC communication over local loopback with dynamic port allocation and token passing via private session environment block (`DESKREMOTE_IPC_TOKEN`).
- **Native Telegram Bot Integration**:
  - Remote PC management via Telegram Bot API (`bot.go`): real-time status reporting (CPU, RAM, uptime), desktop screenshot on demand, one-time OTP links for instant access, remote service/PC restart and shutdown.
- **Direct LAN Connection & Low-Latency Network Stack**:
  - Direct P2P LAN connection without internet or Cloudflare Tunnel (sub-3ms latency).
  - Network packet prioritization via Windows QoS DSCP 34 (`AF41` / Wi-Fi WMM `AC_VI`).
  - Automatic tunnel resilience with connection watchdog and restart loop.
- **Client-Side WebCodecs & Zero-Allocation Binary Protocol**:
  - Integration of browser WebCodecs API in web client for ultra-low-latency hardware-accelerated video decoding directly on GPU.
  - Zero-allocation binary input protocol over WebRTC DataChannel (32.8 ns parsing time, 0 heap allocs) supporting high-polling rate gaming mice up to 1000 Hz.
- **WASAPI Audio Capture & Privacy Curtain Mode**:
  - Native Windows WASAPI Loopback audio capture via COM interfaces (`IAudioClient`, `IAudioCaptureClient`).
  - Hardware/driver-level Privacy Curtain Mode (`curtain_windows.go`) blanking physical monitors during remote access with safety failsafe watchdog timer.
- **Comprehensive Security Hardening & Stability**:
  - Fixed 20 audit issues across security, stability, and memory management.
  - Rate limiting with brute-force protection and Cloudflare `CF-Ray` header verification.
  - Constant-time PIN verification (`subtle.ConstantTimeCompare`) preventing timing attacks.
  - WebSocket payload read limits (512 KB) and ICE candidate queue bounds preventing DoS.
  - Gzip compression for embedded web assets reducing transfer size by 79% (263 KB -> 55 KB).
  - Expanded test suite to 107 passing unit/integration tests and 10 E2E scenarios.

## [1.4.0] - 2026-09-04

### Added
- **Hardware Video Acceleration & 60 FPS**:
  - Automatic GPU encoder detection with dynamic probing: priority for AMD AMF (`h264_amf`), NVIDIA NVENC (`h264_nvenc`), Intel QuickSync (`h264_qsv`), with automatic fallback to optimized software `libx264`.
  - Upgraded video stream to **60 FPS** (16.6ms frame pacing) with zero-latency tuning (`-bf 0`, `-tune zerolatency` / `-usage ultralowlatency`).
  - Standardized on H.264 Constrained Baseline Profile (Level 3.1, `profile-level-id=42e01f`) for 100% native mobile hardware decoding without battery drain.
- **System Audio Streaming (DirectShow -> WebRTC Opus)**:
  - Added dedicated `AudioBroadcaster` singleton capturing Windows audio via DirectShow and encoding to low-delay Opus stereo at 64 kbps.
  - Multi-track WebRTC negotiation (`pc.addTransceiver('audio', ...)`) binding both video and audio into a single synchronized `MediaStream`.
  - Added interactive Audio Toggle button (🔊 / 🔇) in the floating dock with mobile autoplay compliance and state persistence.
- **Progressive Web App (PWA) & Screen WakeLock**:
  - Native PWA manifest (`/manifest.json`) and vector app icon (`/icon.svg`) for installing DeskRemote directly to home screen (standalone mode without browser URL bars).
  - Integrated Screen WakeLock API (`navigator.wakeLock.request('screen')`) to prevent mobile screens from sleeping or dimming while remotely controlling the PC, with auto-recovery on tab visibility change.

## [1.3.0] - 2026-09-03

### Added
- **Hybrid HUD & YouTube-Style Dock**:
  - Replaced legacy static layouts with a cinematic Hybrid HUD featuring a floating frosted-glass bottom toolbar.
  - Live WebRTC connection indicator (`● LIVE`), real-time session stopwatch timer, and latency tag (`12 ms`).
  - Red HD 1080p stream badge, fullscreen toggle, and instant PIN reset/disconnect button.
- **Cinematic Genie Effect Animation**:
  - Smooth macOS-like Genie morphing animation for flyout cards: windows dynamically expand and vacuum-shrink directly into the clicked dock pill button using `clip-path` morphing and cubic-bezier curves at 60 FPS.
- **Interactive Flyout Cards**:
  - **⚡ Quick Macros**: 1-click execution for `Win+D`, `Alt+Tab`, `Ctrl+Shift+Esc`, `Win+E`, `Ctrl+C`, `Ctrl+V`, `Win+L`, `Esc`.
  - **📋 Smart Clipboard**: Instant Unicode text dispatch with quick-fill chips for URLs and commands.
  - **🖱 Virtual Touch Trackpad**: Smooth touchpad zone with relative mouse motion (`mrel`), left/right click, and drag support.
  - **⌨ 5-Row On-Screen Keyboard**: Integrated virtual keyboard with illuminated modifier tags.
- **Auto-Dimming & Touch Ripples**:
  - Intelligent 3.5s auto-dimming of floating controls during active desktop work to prevent obscuring Windows taskbar/Start menu.
  - Cyan touch-ripple indicator providing instant physical visual confirmation of remote tap coordinates.

## [1.2.0] - 2026-09-03

### Added
- **Full-Size On-Screen Virtual Keyboard**:
  - Complete 5-row virtual keyboard for smartphones and tablets (Esc, numbers, QWERTY/ЙЦУКЕН letters, navigation arrows, Enter, Backspace, Tab, Caps, Shift, Ctrl, Alt, Win, Space).
  - One-tap language switcher (`🌐 RU / EN`) with full Cyrillic (ЙЦУКЕН) and Latin layouts.
  - Sticky modifiers (`Ctrl`, `Alt`, `Shift`, `Win`) for triggering keyboard shortcuts (`Ctrl+C`, `Ctrl+V`, `Alt+Tab`, `Win+D`) from mobile devices.
  - Direct text input field (`Ввести текст с телефона...`) with instantaneous clipboard paste (`pasteText` via `Ctrl+V`) for fast, error-free typing of whole sentences, passwords, and emojis from mobile software keyboards and voice input.
- **Complete Physical Keyboard Forwarding**:
  - Mapped all standard 104 keys (letters, digits, punctuation, brackets, math operators, functional keys F1-F12, navigation keys) directly from browser `e.code` to Windows virtual key codes.

## [1.1.0] - 2026-09-03

### Added
- **Full Keyboard & Typing Support**:
  - Direct Unicode keystroke injection (supports Russian Cyrillic, English, numbers, symbols, and any language without layout mismatch).
  - Virtual key code support for special keys (`Backspace`, `Enter`, `Tab`, `Escape`, `Delete`, `Arrow Keys`, `F1-F12`, `Win key`, modifiers).
  - Desktop keyboard integration: captures physical keyboard typing, shortcuts (`Ctrl+C`, `Ctrl+V`, `Ctrl+A`, `Ctrl+Z`), and special keys.
  - Mobile virtual keyboard toggle: added **"⌨ Клавиатура"** button to open the smartphone/tablet software keyboard.
  - Mobile Quick-Keys panel: handy touch buttons for `Esc`, `Tab`, `Win`, `Backspace`, and `Enter`.

## [1.0.2] - 2026-09-02

### Fixed
- **Mobile Browser Compatibility**:
  - Replaced button event bindings with robust form submission and numeric `inputmode` for mobile keyboards.
  - Fixed `localStorage` security exceptions in mobile private tabs/in-app webviews (Telegram, WhatsApp).
  - Added safe iOS Safari webkit fullscreen fallback and explicit `video.muted = true` handling for mobile autoplay policies.
  - Added visual loading indicator ("⏳ Вход...") on button tap.

## [1.0.1] - 2026-09-02

### Changed
- Disabled distracting Windows popup/balloon notification on startup when link is ready (link is still copied to clipboard silently, and tray tooltip updates to "DeskRemote: Активен").

## [1.0.0] - 2026-09-02

### Added
- **WebRTC Desktop Streaming**: Low-latency 60 FPS real-time screen streaming via VP8 (libvpx) & Pion WebRTC.
- **Zero-Config Cloudflare Tunnel**: Automatic HTTPS/WSS proxying with trycloudflare quick tunnels (bypasses NAT, firewalls, and restricted university/office networks without port forwarding).
- **Web Client UI**:
  - Auto-fullscreen mode on PIN submission.
  - Dedicated "⛶ На весь экран" toggle.
  - Full mobile & tablet touch support (taps, drags, multi-touch prevention).
  - PIN code access security modal.
- **Windows System Tray & Autostart**:
  - Background system tray icon with context menu.
  - 1-click clipboard copy of connection URL.
  - "Open in browser" / double-click launcher.
  - Autostart toggle via Windows registry (`HKCU\...\Run`).
- **CI/CD & Automation**:
  - GitHub Actions automated release pipeline.
  - One-click build script (`build.ps1`).
