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
- **Wave 1d (`v2.21.1`, `14a7c6d`)**:
  - Изоляция `peerSession` по монотонному поколению `activeGen`, 2-секундное grace-окно на `PeerConnectionStateDisconnected`, поддержка `ice_restart` и `reset_pc` на активном WebSocket.
  - Клиентская state-machine восстановления ICE (`disconnected` → grace 2 с → `triggerIceRestart()` с таймаутом 6 с → `reset_pc` + пересоздание `PeerConnection`), обнуление обработчиков старого `pc`.
  - WebSocket exponential backoff (`1s → 30s`, jitter `±25%`), **pong-watchdog (35 с)** для half-open сокетов, реакция на события `online` / `navigator.connection.change`.
  - В WebCodecs Render Worker добавлен `workerStreamGen` и передача `codec` в `init_decoder`.

---

## Phase 1 — Безопасность ✅ *(Выполнено в v2.21.2 – v2.22.1)*

- **Phase 1a (`v2.21.2`, `4c72a10`)**:
  - **Шифрование секретов `config.json` через Windows DPAPI (`TASK-135`, `dpapi_windows.go`, `config.go`)**: прозрачная миграция и шифрование `tunnel_token`, `telegram_bot_token` и `turn_password` (`CRYPTPROTECT_LOCAL_MACHINE | CRYPTPROTECT_UI_FORBIDDEN`, энтропия `DeskRemote-DPAPI-v1`, префикс `dpapi:`, fail-closed на повреждённых блоках) + ограничение NTFS ACL `restrictFileACLToPrivileged` (`SYSTEM`, `Administrators`, текущий пользователь). `pin` оставлен открытым для Quick Start / `tests/test_e2e.py`.
  - **Глобальный прогрессивный rate-limiting попыток PIN (`TASK-143`, `auth.go`)**: кросс-IP backoff после 3 неверных внешних попыток (`1s → 2s → 4s → 8s → 16s → cap 30s`, затухание 15 мин) с полным исключением `localhost` и приватных LAN.
- **Phase 1b (`v2.22.0`, `53752ae`)**:
  - **Двухуровневый локальный TLS (`tls_cert.go`, `http_routes.go`, `.gitignore`)**: долгоживущий Root CA ECDSA P-256 (`ca-cert.pem`, 10 лет, `IsCA=true`, `MaxPathLen=0`, ключ `ca-key.dpapi` под DPAPI + NTFS ACL) + 365-дневный серверный leaf (`cert.pem` / `key.pem`, `IsCA=false`, `≤ 825` дн.), динамическая ротация через `GetCertificate` при смене LAN IP, прозрачная миграция legacy `IsCA=true` `cert.pem`, `/cert.crt` с `X-DeskRemote-TLS-Model: ca-v2`.
  - **Одноразовые ссылки входа в Telegram (`bot.go`, `auth.go`, `webrtc_session.go`, `webapp.js`)**: отказ от отправки постоянного PIN в историю чата; 256-битный одноразовый токен (TTL 3 мин) передаётся в URL-фрагменте `#login=<token>`, сразу очищается через `history.replaceState` и обменивается по `/ws` на 12-часовой `session_token`; замаскировано (`[REDACTED]`) логирование открытого PIN при `/pin <newPIN>`.
- **Phase 1c (`v2.22.1`, `1e4a4cd`)**:
  - **Обновление зависимостей и аудит (`go.mod`, `qos_windows.go`)**: `github.com/pion/webrtc/v4` `v4.0.0 → v4.2.29` (перевод `qos_windows.go` с `pion/transport/v3` на `v5`, дефолтный `receiveMTU` стал `1500`), `pion/interceptor` `v0.1.37 → v0.1.53`, `pion/rtp` `v1.8.9 → v1.10.6`, `github.com/gorilla/websocket` `v1.5.3 → v1.5.4-0.20240701034025-d67f41855da4` (закрыт `GO-2026-6278`).
  - **Аудит `govulncheck`**: в `github.com/pion/*` и `github.com/gorilla/websocket` — 0 уязвимостей; оставшиеся находки относятся к stdlib `go1.25.0` и `golang.org/x/net@v0.58.0` (требуют обновления Go toolchain до `1.26.11+`).

---

## Wave 2 — Мобильные, корпоративные сети и экономия трафика ✅ *(Выполнено в v2.23.0 – v2.24.0)*

- **Wave 2a (`v2.23.0`, `6ae501b` — `TURN over TLS` + диагностика NAT + IPv6)**:
  - Поля `turn_tls_server` и `enable_ipv6` (`*bool`, по умолчанию `true`) в `config.go` / `config_api.go`, нормализация `parseTURNURLs` (`turns:` → `?transport=tcp`), единый `ICEServer` и кнопка `Проверить TURN` в `#settingsTunnelView` (через `addEventListener`, без `onclick`).
  - Удаление `SetNAT1To1IPs` (устраняет `ErrInvalidNAT1To1IPMapping` на ПК с ≥2 интерфейсами) → `SetInterfaceFilter(!isVirtualInterfaceName)` с проверкой `hasPhysicalInterface()` (fallback для VM), сокращение STUN-серверов с 7 до 3, явное управление `UDP4`/`UDP6` через `SetNetworkTypes`.
  - Двусторонняя диагностика NAT: `nat_probe.go` (RFC 5780 STUN mapping-тест на 1 сокете через `pion/stun/v4`, кэш 5 мин, асинхронное `type: "nat_info"`) + `classifyClientNATFromStats` по `pc.getStats()` с fallback для Safari/mDNS и честная подпись активного маршрута в `#statsCard`.
- **Wave 2b (`v2.24.0` — Статика VFR, `TASK-120`)**:
  - `adaptiveFPS` связан с `dupFrames` (`dup_frames=false` + `-fps_mode vfr` по умолчанию на DXGI; при GDI fallback принудительно `dup_frames=true`; `-rc cbr` на AMF сохранён), `static_vfr` в `Config` / API / `auth_ok` / DataChannel `control`, `ipcMsgDupFrames` (`0x29`) для Worker IPC.
  - Wall-clock RTP `Duration` (`computeVFRSampleDuration`, clamp `[frameDur/2, 2s]`), `minStableFrames = 1` при `!dupFrames` во всех 4 точках `capture.go`, защита `computeEncoderQueueLagMs` (`dup_frames` и `static_idle` в `VideoStreamTelemetry`), static-aware watchdog, зелёный статус в `nodeStream` / `#statEncoderQueue` и переключатель `#staticVfrCheckbox` в `#settingsQualityView`.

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
