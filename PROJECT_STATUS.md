# Состояние проекта DeskRemote

Актуальная опорная заметка по состоянию репозитория на **2026-12-09** (**v3.0.0**).

## Текущая структура

- `main.go` — запуск приложения, флаги CLI (включая `-pin`, `-reset-totp`, `-capture-engine`), жизненный цикл и горячий перезапуск туннеля.
- `http_routes.go` — HTTP-маршруты, строгий динамический SHA-256 CSP (`script-src 'self' 'sha256-...' 'report-sample'`, `worker-src 'self'`, `COOP`/`CORP`/`Permissions-Policy`), Origin-защита, выдача сжатых `index.html`, `webapp.css`, `webapp.js`, `render-worker.js`, `web/*.js` и `/cert.crt` (`X-DeskRemote-TLS-Model: ca-v2`).
- `config.go`, `config_api.go` и `dpapi_windows.go` — конфигурация `config.json` (включая `capture_engine`: `auto`/`native`/`ffmpeg`), шифрование секретов (`tunnel_token`, `telegram_bot_token`, `turn_password`, `totp_secret`) через Windows DPAPI + NTFS ACL, генерация случайного 8-значного PIN и HTTP API настроек.
- `auth.go`, `totp.go`, `trusted_devices.go` и `auth_security_api.go` — независимые rate-limiter'ы для PIN и TOTP (per-IP и кросс-IP backoff внешних попыток), 12-часовые сессионные токены, одноразовые 3-минутные `login_token`, опциональная 2FA TOTP (RFC 6238, офлайн QR SVG через `rsc.io/qr@v0.2.0`, anti-replay) и 30-дневные доверенные устройства (SHA-256 хэши + `HttpOnly; SameSite=Strict` cookie `deskremote_device`).
- `tls_cert.go` — двухуровневый ECDSA P-256 TLS для локального HTTPS/WSS на порту 8443: 10-летний Root CA (`ca-cert.pem` + `ca-key.dpapi` под DPAPI + ACL) и 365-дневный серверный leaf (`cert.pem` / `key.pem`) с авто-ротацией через `GetCertificate`.
- `webrtc_session.go`, `webrtc_datachannel.go` и `nat_probe.go` — WebSocket-сигналинг, ICE/TURN over TLS/IPv6/GCC, RFC 5780 односокетная STUN-проба (`pion/stun/v4`), `peerSession`, диспетчеры DataChannel (`control` / `input-mouse`) и честный `keyframe_status` (`native_idr` / `cached_idr` / `queued_worker` / `queued_next_gop`).
- `capture.go`, `capture_pipeline.go`, `native_dxgi_windows.go`, `native_mf_encoder_windows.go`, `native_pipeline_windows.go`, `com_windows.go`, `capture_readers.go`, `capture_presets.go`, `monitors_windows.go`, `encoder_detect.go`, `hevc.go`, `capture_audio.go` — нативный Pure-Go конвейер видеозахвата `NativeVideoPipeline` (`DXGI Desktop Duplication` + `ID3D11VideoProcessor` BGRA→NV12 Zero-Copy + Media Foundation Async HW MFT H.264/HEVC, zero-restart ABR/VFR/курсор/`ForceIDR`) с авто-fallback на `FFmpegPipeline`, гибридное DXGI+Win32 перечисление и выбор монитора, захват звука (DirectShow / WASAPI).
- `wasapi_windows.go`, `input_windows.go`, `clipboard_windows.go`, `qos_windows.go` — Win32/COM-интеграция (WASAPI Loopback, `SendInput`, буфер обмена, DSCP QoS).
- `windows_mgr.go` — диспетчер окон Task Switcher (список, кэш иконок `HICON`, параллельный захват миниатюр).
- `curtain_windows.go` — режим приватности (шторка экрана `WDA_EXCLUDEFROMCAPTURE`, low-level хуки физического ввода, 7-секундный failsafe).
- `service_windows.go` и `worker_windows.go` — служба Windows Session 0 и воркер пользовательской сессии через локальный IPC.
- `tunnel.go`, `bot.go`, `tray_windows.go`, `network_lan.go`, `job_windows.go`, `autostart_windows.go` — Cloudflare Tunnel, Telegram-бот, системный трей, LAN IP и автозапуск.
- `files_api.go` — файловый проводник с ограничением корневых каталогов (`file_access_roots`).
- `index.html`, `webapp.css`, `webapp.js` (`type="module"`), `render-worker.js` и `web/*.js` — клиентский интерфейс PWA без сборщика, внешний WebCodecs/WebGPU/WebGL2-воркер, тач-управление, темы (включая AMOLED).
- `.github/workflows/ci.yml` — Windows CI (`go mod verify`, `go vet ./...`, `go test -short`, `go build`).

## Важные текущие правила

- При первом запуске в `config.json` создаётся случайный 8-значный PIN (`PINChangeRequired` по умолчанию `false`, доступ работает сразу; сменить PIN можно флагом `-pin <6–16 цифр>` или через локальный `/api/auth/pin`).
- Прямой LAN-доступ работает по HTTP (`8080`) и HTTPS/WSS (`8443`) с двухуровневым ECDSA TLS (`/cert.crt` или `/api/tls/cert` отдают Root CA PEM; при обновлении с `≤ v2.21.2` требуется однократная переустановка сертификата).
- Секреты `tunnel_token`, `telegram_bot_token`, `turn_password` и `totp_secret` в `config.json` шифруются Windows DPAPI (`dpapi:`), доступ к `config.json`, `ca-key.dpapi` и `key.pem` ограничен NTFS ACL (`SYSTEM`, `Administrators`, текущий пользователь).
- Telegram-бот выдаёт одноразовые 3-минутные ссылки входа во фрагменте `#login=<token>` без отправки постоянного PIN в чат; клиент сразу очищает фрагмент через `history.replaceState`.
- Файловый API ограничен папками `Downloads`, `Desktop`, `Documents` по умолчанию. Список настраивается массивом абсолютных путей `file_access_roots` в `config.json`.
- Сессионный токен случайный, действует 12 часов и отзывается при выходе.
- Запросы API ограничены по размеру (128 MiB); загрузка одного файла ограничена 64 MiB. Изменяющие API-запросы проверяют `Origin`.
- Сценарий сборки и содержимое архива описаны в [BUILDING.md](BUILDING.md); ZIP формируется только из явного allowlist и только по явному запросу.

## Исторические отчёты и roadmap

Отчёты аудита от 9 и 13 сентября 2026 года перенесены в архив: `docs/archive/AUDIT_REPORT.md`, `docs/archive/AUDIT_REPORT_NEW.md`, `docs/archive/CODE_REVIEW_DEEP.md` и `docs/archive/audit_results.json`. Они отражают старые снимки кода и не являются подтверждением текущего состояния. Актуальный поэтапный план работ ведётся в [implementation_plan.md](implementation_plan.md) и [TASKS_150.md](TASKS_150.md).

## Проверки этой итерации (v2.27.2, Go 1.26.12 + Phase 2–4 завершены)

Выполнено и подтверждено:
- `v2.24.1`–`v2.25.2` (`907ea56`, `d26fc7a`, `a031deb`, `b6f71cc`, `340bc8b` — Phase 2 и Phase 3): `go vet`, `go test -short`, GUI `go build` и headless Playwright smoke (`PASS`).
- `v2.26.0` (`b0aa6af` — Phase 4a, выбор монитора `TASK-130`): ES-модуль `webapp.js` syntax check, `go vet ./...`, `go test -short -count=1 .` (`PASS`, `10.549s`), GUI `go build` (`PASS`).
- `v2.27.0` (`5c6873a` — Phase 4b, TOTP 2FA + доверенные устройства 30 дн.): `webapp.js` + `web/copy-command.js` syntax check, `go mod verify`, `go vet ./...`, `go test -short -count=1 .` (`PASS`, `10.749s`), GUI `go build` (`PASS`), headless Playwright Chromium smoke (`CSP_VIOLATIONS = []`, `PAGE_ERRORS = []`, `CONSOLE_ERRORS = []`, QR SVG `220×220`, Invoker Commands copy `Скопировано`).
- `v2.27.1` (`77a6229` — Phase 4c, честный `keyframe_status` и синхронизация документации): `go vet ./...`, `go test -short -count=1 .` (`PASS`, `10.521s`), GUI `go build` (`PASS`).
- `v2.27.2` (обновление toolchain Go `1.25.0 → 1.26.12` и `golang.org/x/*`): `go mod verify`, `go vet ./...`, `go test -short -count=1 .`, GUI `go build` (`PASS`).
- Аудит `govulncheck@v1.10.0 ./...` (`GOTOOLCHAIN=go1.26.12`, `v2.27.2`): `No vulnerabilities found` (`exit 0`) — закрыты все 38 stdlib и 5 `golang.org/x/net` находок.
