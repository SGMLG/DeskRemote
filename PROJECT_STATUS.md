# Состояние проекта DeskRemote

Актуальная опорная заметка по состоянию репозитория на **2026-12-09** (**v2.24.0**).

## Текущая структура

- `main.go` — запуск приложения, флаги CLI, жизненный цикл и горячий перезапуск туннеля.
- `http_routes.go` — HTTP-маршруты, CSP/Origin-защита, выдача сжатых `index.html`, `webapp.css`, `webapp.js` и `/cert.crt` (`X-DeskRemote-TLS-Model: ca-v2`).
- `config.go`, `config_api.go` и `dpapi_windows.go` — конфигурация `config.json`, шифрование секретов (`tunnel_token`, `telegram_bot_token`, `turn_password`) через Windows DPAPI + NTFS ACL, генерация случайного 8-значного PIN и HTTP API настроек.
- `auth.go` — per-IP и глобальный кросс-IP прогрессивный backoff PIN для внешних попыток (`localhost`/LAN исключены), 12-часовые сессионные токены и одноразовые 3-минутные `login_token`.
- `tls_cert.go` — двухуровневый ECDSA P-256 TLS для локального HTTPS/WSS на порту 8443: 10-летний Root CA (`ca-cert.pem` + `ca-key.dpapi` под DPAPI + ACL) и 365-дневный серверный leaf (`cert.pem` / `key.pem`) с авто-ротацией через `GetCertificate`.
- `webrtc_session.go` — WebSocket-сигналинг, ICE/TURN/GCC, DataChannel ввод и телеметрия.
- `capture.go`, `capture_presets.go`, `encoder_detect.go`, `hevc.go`, `capture_audio.go` — захват экрана и звука (FFmpeg / NVENC / AMF / QSV / libx264, DirectShow / WASAPI), адаптивный битрейт и H.264/HEVC парсеры.
- `wasapi_windows.go`, `input_windows.go`, `clipboard_windows.go`, `qos_windows.go` — Win32/COM-интеграция (WASAPI Loopback, `SendInput`, буфер обмена, DSCP QoS).
- `windows_mgr.go` — диспетчер окон Task Switcher (список, кэш иконок `HICON`, параллельный захват миниатюр).
- `curtain_windows.go` — режим приватности (шторка экрана `WDA_EXCLUDEFROMCAPTURE`, low-level хуки физического ввода, 7-секундный failsafe).
- `service_windows.go` и `worker_windows.go` — служба Windows Session 0 и воркер пользовательской сессии через локальный IPC.
- `tunnel.go`, `bot.go`, `tray_windows.go`, `network_lan.go`, `job_windows.go`, `autostart_windows.go` — Cloudflare Tunnel, Telegram-бот, системный трей, LAN IP и автозапуск.
- `files_api.go` — файловый проводник с ограничением корневых каталогов (`file_access_roots`).
- `index.html`, `webapp.css`, `webapp.js` — клиентский интерфейс PWA, WebCodecs/WebGPU/WebGL2-рендерер, тач-управление, темы (включая AMOLED).
- `.github/workflows/ci.yml` — Windows CI (`go mod verify`, `go vet ./...`, `go test -short`, `go build`).

## Важные текущие правила

- При первом запуске в `config.json` создаётся случайный 8-значный PIN (`PINChangeRequired` по умолчанию `false`, доступ работает сразу; сменить PIN можно флагом `-pin <6–16 цифр>` или через локальный `/api/auth/pin`).
- Прямой LAN-доступ работает по HTTP (`8080`) и HTTPS/WSS (`8443`) с двухуровневым ECDSA TLS (`/cert.crt` или `/api/tls/cert` отдают Root CA PEM; при обновлении с `≤ v2.21.2` требуется однократная переустановка сертификата).
- Секреты `tunnel_token`, `telegram_bot_token` и `turn_password` в `config.json` шифруются Windows DPAPI (`dpapi:`), доступ к `config.json`, `ca-key.dpapi` и `key.pem` ограничен NTFS ACL (`SYSTEM`, `Administrators`, текущий пользователь).
- Telegram-бот выдаёт одноразовые 3-минутные ссылки входа во фрагменте `#login=<token>` без отправки постоянного PIN в чат; клиент сразу очищает фрагмент через `history.replaceState`.
- Файловый API ограничен папками `Downloads`, `Desktop`, `Documents` по умолчанию. Список настраивается массивом абсолютных путей `file_access_roots` в `config.json`.
- Сессионный токен случайный, действует 12 часов и отзывается при выходе.
- Запросы API ограничены по размеру (128 MiB); загрузка одного файла ограничена 64 MiB. Изменяющие API-запросы проверяют `Origin`.
- Сценарий сборки и содержимое архива описаны в [BUILDING.md](BUILDING.md); ZIP формируется только из явного allowlist и только по явному запросу.

## Исторические отчёты и roadmap

Отчёты аудита от 9 и 13 сентября 2026 года перенесены в архив: `docs/archive/AUDIT_REPORT.md`, `docs/archive/AUDIT_REPORT_NEW.md`, `docs/archive/CODE_REVIEW_DEEP.md` и `docs/archive/audit_results.json`. Они отражают старые снимки кода и не являются подтверждением текущего состояния. Актуальный поэтапный план работ ведётся в [implementation_plan.md](implementation_plan.md) и [TASKS_150.md](TASKS_150.md).

## Проверки этой итерации (v2.24.0, Wave 2 завершена)

Выполнено и подтверждено:
- `v2.23.0` (`6ae501b` — TURN over TLS 443, `nat_probe.go` на `pion/stun/v4`, `enable_ipv6`, `SetInterfaceFilter`, диагностика NAT): `go mod verify`, `node --check webapp.js`, `go vet ./...`, `go test -short -count=1 .` (`PASS`, `12.422s`), GUI `go build` (`PASS`).
- `v2.24.0` (Wave 2b — DXGI Static VFR `dup_frames=false` + `-fps_mode vfr`, `ipcMsgDupFrames 0x29`, wall-clock RTP `Duration`, static-aware watchdog, `TASK-120`): `node --check webapp.js`, `go vet ./...`, `go test -short -count=1 .` (`PASS`, `10.196s`), GUI `go build` (`PASS`).
- Аудит `govulncheck@v1.1.4 ./...` (`GOTOOLCHAIN=go1.25.0`, выполнен в `v2.22.1`): 0 уязвимостей в `github.com/pion/*` (`webrtc/v4 v4.2.29`) и `github.com/gorilla/websocket`; оставшиеся 38 записей относятся к `go1.25.0` stdlib (из них 5 также привязаны к `golang.org/x/net@v0.58.0`, требуют Go `>= 1.26.0` / `1.26.11+`).
