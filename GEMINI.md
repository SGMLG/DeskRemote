# Правила проекта DeskRemote

Windows-сервер удалённого доступа (Go 1.26, WebRTC Pion v4, Pure-Go DXGI + Media Foundation с fallback на FFmpeg, WASAPI, Cloudflare Tunnel; фронтенд — встроенные через `//go:embed` ES-модули со строгим SHA-256 CSP).

## 1. Команды проверки
- `go vet ./...`
- `go test -short ./...`
- `go build ./cmd/deskremote`
- Релизная сборка в `dist/`: `powershell -ExecutionPolicy Bypass -File .\build.ps1`
- E2E: `python tests/test_e2e.py`

## 2. Дисциплина работы и «Готово»
- **План до кода**: при правках в >2–3 файлах или изменении архитектуры сначала согласовать короткий план.
- **Минимальный дифф**: не рефакторить несвязанный код заодно.
- **Проверка обязательна**: считать задачу готовой только после `go vet ./...`, `go test -short ./...` и `go build ./cmd/deskremote` (для UI — также проверка CSP без `on*=` и UI smoke-тесты). Если проверка не запускалась — явно сообщить об этом.
- **Крупный рефакторинг**: при изменении общих структур/функций оценивать влияние через `codebase-memory` (`C-DeskRemote`).

## 3. Версии и Git
- При изменениях кода/функциональности обновлять SemVer (`PATCH` — баги/рефакторинг, `MINOR` — фичи/UI/настройки, `MAJOR` — архитектура/протоколы) синхронно в `VERSION`, `cmd/deskremote/version.go` (`AppVersion`), `cmd/deskremote/index.html` и `CHANGELOG.md`. Для правок документации и правил версию не менять.
- **1 задача = 1 чистый локальный коммит** после успешных проверок. Не добавлять в коммит логи, бинарники, `config.json` и `*.pem`.

## 4. Технические и защитные ограничения (НЕ НАРУШАТЬ)
- **Production**: не обновлять `C:\Program Files\DeskRemote\` и не запускать `scripts/deploy.ps1` без прямого запроса.
- **Секреты**: не логировать и не коммитить пароли, PIN, TOTP, токены Cloudflare и приватные ключи.
- **Windows / Кодировка**: все файлы строго в **UTF-8 без BOM**, команды совместимы с PowerShell, без порчи кириллицы.
- **Фоновые процессы**: любые вызовы `ffmpeg`/`cloudflared` — только с `cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}`.
- **COM / Win32 / DXGI / MF**: гарантированно освобождать ресурсы (`Release`, handles) на всех ветках выхода, сохранять рабочий fallback на FFmpeg.
- **Frontend / CSP**: никаких inline-атрибутов `on*=` (использовать `data-action` / `addEventListener`); при правках верстки/UI опираться на скилл `modern-web-guidance`.
