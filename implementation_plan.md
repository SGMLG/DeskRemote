# Roadmap и план реализации DeskRemote

Актуальный план развития проекта с интегрированными волнами стабилизации и оптимизации интернета (`Wave 1–3`). Связан с каталогом задач в [TASKS_150.md](TASKS_150.md).

---

## Phase 0 — Гигиена репозитория ✅ *(Выполнено в v2.20.1, `b993efd`)*

- Добавление `*.pem`, `*.crt`, `*.key` в `.gitignore` и фиксация базовой истории `v2.16.0–v2.20.0` (`b41b00f`).
- Исправление предупреждений `go vet ./...` в `curtain_windows.go` и обновление `curtain_test.go`.
- Windows GitHub Actions CI (`.github/workflows/ci.yml`: `go mod verify`, `go vet ./...`, `go test -short -v -count=1 ./...`, GUI `go build`).
- Защита `TestDetectedEncoderPipeline` пропуском при отсутствии `ffmpeg.exe` и динамическая сверка `TestV220Features` с `AppVersion`.
- Перенос устаревших отчётов аудита в `docs/archive/`, синхронизация `README.md`, `PROJECT_STATUS.md`, `GEMINI.md` (правило **«Одна версия — один коммит»**) и корректировка статуса `TASK-121`.

---

## Wave 1 — Быстрая стабилизация и оптимизация интернета ✅ *(Выполнено в v2.20.2 – v2.21.1)*

- **Wave 1a (`v2.20.2`, `82cefb6`)**:
  - Убрано занижение входящего `SetReceiveMTU(1200)` (исходящий RTP MTU остаётся `1200`), аудио RTCP переведено на `rtpAudioSender.ReadRTCP()`.
  - Приоритет видео QoS/DSCP переведён с `DSCP_EF` (`AC_VO`) на `DSCP_AF41` (`WMM AC_VI`, RFC 8837).
  - Стабилизация `cloudflared` (`TASK-134`): `tunnel_protocol` (`auto`/`quic`/`http2`), exponential backoff (`2s → 60s`, jitter `±20%`, сброс через 60 с после регистрации), двухконтурный авто-фоллбэк QUIC → HTTP/2, передача фактического `GetHTTPPort()`.
- **Wave 1b (`v2.20.3`, `68278f5`)**:
  - Исправлен критический выход `captureLoop` в Worker после завершения `runCaptureSession` (`&& !hasWorkerFrameHook.Load()`).
  - Устранена самоотмена адаптивного битрейта GCC (`bitrateRestartGen` вместо `dynamicBitrateKbps != targetKbps`, отмена таймера при возврате в deadband, приоритет `severeDrop`, сброс в `UpdateQuality` до ветки `externalSource`).
  - Добавлен Worker IPC: `ipcMsgTelemetry` (`0x12`), `ipcMsgDynamicBitrate` (`0x28`, без двойного EWMA) и `ipcMsgCodec` (`0x2A`) с ресинхронизацией при переподключении Worker.
  - Запись `ADAPTIVE_BITRATE_REPORT.md` в `network_adaptation_test.go` перенесена в `t.TempDir()`.
- **Wave 1c (`v2.21.0`, `98c4ac2`)**:
  - Управляемый `PlayoutDelayController` (`PlayoutModeDisabled` / `PlayoutModeLANZero` / 30-пакетный `PlayoutModeWANReset`) с серверной валидацией `IsPrivateOrLocalIP`.
  - Адаптивный клиентский джиттер-буфер: `0 ms` только на подтверждённом приватном LAN (`RTT ≤ 5 мс`, исключая global IPv6 `2000::/3` и VPN), на WAN — `clamp(25..80 мс, jitter * 2 + RTT)` с гистерезисом `≥ 5 мс` (или `auto`), аудио catch-up порог `0.04 с` (LAN) / `0.15 с` (WAN).
  - Разделение DataChannel на `input-mouse` (`ordered: false, maxRetransmits: 0`, только `mm`/`mrel`) и `control` (`ordered: true`, клики, клавиатура, управление, телеметрия, legacy `"input"`), сброс `flushTrackpadDelta()` перед `md`/`mu`, унификация серверных обработчиков.
- **Wave 1d (`v2.21.1`)**:
  - Изоляция `peerSession` по монотонному поколению `activeGen`, 2-секундное grace-окно на `PeerConnectionStateDisconnected`, поддержка `ice_restart` и `reset_pc` на активном WebSocket.
  - Клиентская state-machine восстановления ICE (`disconnected` → grace 2 с → `triggerIceRestart()` с таймаутом 6 с → `reset_pc` + пересоздание `PeerConnection`), обнуление обработчиков старого `pc`.
  - WebSocket exponential backoff (`1s → 30s`, jitter `±25%`), **pong-watchdog (35 с)** для half-open сокетов, реакция на события `online` / `navigator.connection.change`.
  - В WebCodecs Render Worker добавлен `workerStreamGen` и передача `codec` в `init_decoder`.

---

## Phase 1 — Безопасность *(рекомендуется следующей, перед Wave 2a)*

- **Двухуровневый локальный TLS (`tls_cert.go`)**: долгоживущий Root CA (ключ под ACL в `%ProgramData%` или DPAPI) + серверный leaf ≤ 825 дней с прозрачным перевыпуском при смене LAN IP и уведомлением о миграции.
- **Глобальный rate-limiting попыток PIN (`TASK-143`)**: экспоненциальный backoff по попыткам со всех внешних IP без жёсткой блокировки владельца (исключение для localhost/LAN).
- **Безопасная авторизация в Telegram-боте (`bot.go`)**: отказ от открытого PIN в сообщениях и `/pin` в пользу одноразовой ссылки с коротким TTL.
- **Шифрование секретов конфигурации (`TASK-135`)**: защита токена Cloudflare Tunnel, паролей TURN/TLS и секретов в `config.json` через Windows DPAPI.
- **Аудит зависимостей**: прогон `govulncheck` и обновление `github.com/pion/webrtc/v4` до актуального `v4.x`.

---

## Wave 2 — Мобильные, корпоративные сети и экономия трафика

- **Wave 2a (`TURN over TLS` + диагностика NAT + IPv6)**:
  - Поля `turn_tls_server` и `enable_ipv6` в `config.go` / `config_api.go`, нормализация `turns:host:443?transport=tcp` и кнопка `Проверить TURN` в UI (через `addEventListener`).
  - Удаление `SetNAT1To1IPs` (устраняет `ErrInvalidNAT1To1IPMapping` на ПК с ≥2 интерфейсами) → `SetInterfaceFilter(!isVirtualInterfaceName)` с fallback для VM, сокращение STUN-серверов с 7 до 3, явное управление `UDP4`/`UDP6`.
  - Двусторонняя диагностика NAT: `nat_probe.go` (RFC 5780 STUN mapping-тест на 1 сокете через `pion/stun/v3`) + JS-классификатор по `pc.getStats()` с fallback для Safari/iOS.
- **Wave 2b (Статика VFR, `TASK-120`)**:
  - Включение `dup_frames=false` + `-fps_mode vfr` на DXGI (сохраняя `-rc cbr` на AMF), `ipcMsgDupFrames` (`0x29`).
  - Wall-clock RTP `Duration`, `minStableFrames = 1` при `!dupFrames` во всех 4 точках `capture.go`, защита `encoderQueueLagMs` и static-aware watchdog / индикация в UI.

---

## Phase 2 — Подготовка к рефакторингу

- Сокращение 28 хрупких строковых UI-тестов до одного компактного smoke-теста критичных DOM ID и HTTP-маршрутов ассетов.
- Разбиение монолитного `backend_test.go` на тематические наборы (`TASK-136`).
- Отключение UPX по умолчанию в `build.ps1`.

---

## Phase 3 — Модульность и CSP (`TASK-116`, `TASK-142`)

- Перенос инлайн-обработчиков `on*=""` в `addEventListener`.
- Вынос WebCodecs/WebGPU/WebGL2 Render Worker из Blob URL в отдельный встроенный файл (`//go:embed`).
- Разделение `webapp.js` на нативные ES-модули без сборщика.
- Усиление CSP: `script-src 'self'` + SHA-256 хэш скрипта в `<head>` (сохраняя `style-src 'unsafe-inline'`).
- Окончательная декомпозиция `webrtc_session.go` и `capture.go` (с выделением `VideoPipeline`).

---

## Phase 4 — Функциональность

- Выбор монитора (`TASK-130`).
- Доверенные устройства или TOTP.
- Честный `keyframe_ack` (или удаление фиктивного подтверждения до нативного энкодера).

---

## Wave 3 / Phase 5 — v3.0.0 *(Нативный захват и кодирование, `TASK-118`, `TASK-119`, `TASK-121`)*

- **5.1**: Интерфейс `VideoPipeline` (`capture_pipeline.go`), обёртка `FFmpegPipeline` как fallback, общий `com_windows.go` с расширенным `comCall` (`[16]uintptr`), выделенный OS-thread + `OpenInputDesktop`/`SetThreadDesktop`.
- **5.2**: Pure-Go DXGI Desktop Duplication + Zero-Copy `BGRA → NV12` через `ID3D11VideoProcessor` (`native_dxgi_windows.go`), восстановление при `DXGI_ERROR_ACCESS_LOST`.
- **5.3**: Pure-Go Windows Media Foundation Async Hardware MFT (`native_mf_encoder_windows.go`) с мгновенным `CODECAPI_AVEncCommonMeanBitRate` и честным `CODECAPI_AVEncVideoForceKeyFrame`.
- **5.4** *(опционально)*: Прямые бэкенды `nvEncodeAPI64.dll` / `amfrt64.dll`.
- **5.5** *(опционально)*: Замена `ffmpeg.exe` в аудио (`capture_audio.go`) на `opus.dll` через `syscall.NewLazyDLL`.
