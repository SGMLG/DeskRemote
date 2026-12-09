# Состояние проекта DeskRemote

Актуальная опорная заметка по состоянию репозитория на **2026-12-09** (**v2.20.1**).

## Текущая структура

- `main.go` — запуск приложения, флаги CLI, жизненный цикл и горячий перезапуск туннеля.
- `http_routes.go` — HTTP-маршруты, CSP/Origin-защита, выдача сжатых `index.html`, `webapp.css`, `webapp.js` и `/cert.crt`.
- `config.go` и `config_api.go` — конфигурация `config.json`, генерация случайного 8-значного PIN и HTTP API настроек.
- `auth.go` — PIN rate limiter по IP и 12-часовые сессионные токены.
- `tls_cert.go` — самоподписанный ECDSA TLS-сертификат для локального HTTPS/WSS на порту 8443.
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
- Прямой LAN-доступ работает по HTTP (`8080`) и HTTPS/WSS (`8443`) с самоподписанным ECDSA-сертификатом (`/cert.crt` или `/api/tls/cert`).
- Файловый API ограничен папками `Downloads`, `Desktop`, `Documents` по умолчанию. Список настраивается массивом абсолютных путей `file_access_roots` в `config.json`.
- Сессионный токен случайный, действует 12 часов и отзывается при выходе.
- Запросы API ограничены по размеру (128 MiB); загрузка одного файла ограничена 64 MiB. Изменяющие API-запросы проверяют `Origin`.
- Сценарий сборки и содержимое архива описаны в [BUILDING.md](BUILDING.md); ZIP формируется только из явного allowlist и только по явному запросу.

## Исторические отчёты и roadmap

Отчёты аудита от 9 и 13 сентября 2026 года перенесены в архив: `docs/archive/AUDIT_REPORT.md`, `docs/archive/AUDIT_REPORT_NEW.md`, `docs/archive/CODE_REVIEW_DEEP.md` и `docs/archive/audit_results.json`. Они отражают старые снимки кода и не являются подтверждением текущего состояния. Актуальный поэтапный план работ ведётся в [implementation_plan.md](implementation_plan.md) и [TASKS_150.md](TASKS_150.md).

## Проверки этой итерации (v2.20.1)

Выполнено и подтверждено после финальной правки:
- `go vet ./...` — 0 ошибок, код выхода `0`.
- `go test -v -run TestCurtainLowLevelHookFilter .` — `PASS` (`0.282s`).
- `go test -short -v .` — `PASS` (`6.435s`, все тесты пройдены, без пропусков в локальном окружении).
- `go build -v -ldflags "-H=windowsgui -s -w" -o "$env:TEMP\deskremote_verify.exe" .` — сборка успешна, код выхода `0` (временный бинарник удалён после проверки).
