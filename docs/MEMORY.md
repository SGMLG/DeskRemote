# DeskRemote Project Memory

## Правила репозитория
- **Версионирование**: Пересчитывать и повышать версию проекта (`VERSION`, `version.go`, `CHANGELOG.md`) после каждого внесённого изменения в соответствии с SemVer (PATCH / MINOR / MAJOR).
- **Архивация (ZIP)**: НЕ архивировать и не упаковывать релиз в ZIP каждый раз после проверок или сборок. Упаковка в ZIP выполняется ИСКЛЮЧИТЕЛЬНО тогда, когда пользователь явно об этом попросит!
- **Развертывание в Program Files**: НЕ обновлять и не перезаписывать файлы в `C:\Program Files\DeskRemote\` автоматически. Это стабильный Production. Обновление через `deploy.ps1` выполняется ИСКЛЮЧИТЕЛЬНО по прямому запросу пользователя после полной проверки в `C:\DeskRemote`.
- **Стек**: Go 1.22, WebRTC (Pion v4), Cloudflare Tunnel, FFmpeg, Windows Win32 API (`user32.dll`, `kernel32.dll`), Vanilla JS / CSS3 (встроен в бинарник через `//go:embed index.html`).
- **Тесты**: E2E сценарии в `tests/test_e2e.py` (Playwright Chromium).
