# Implementation Plan: Рефакторинг и декомпозиция кодовой базы DeskRemote

## Цель
Устранить критический технический долг кодовой базы:
1. Навести порядок в Git (исключить мусорные служебные артефакты агентов `.agents/`, скриншоты и бинарники).
2. Выполнить декомпозицию монолита `capture.go` (3 249 строк) на модульные домены (`encoder_detect.go`, `capture_presets.go`, `capture_broadcaster.go`, `capture_audio.go`).
3. Разбить монолитный файл тестов `backend_test.go` (5 991 строка, 140+ тестов) на предметные файлы (`auth_test.go`, `files_api_test.go`, `windows_mgr_test.go`, `curtain_test.go`, `capture_test.go`, `webrtc_test.go`, `frontend_test.go`).
4. Подтвердить 100% стабильность через `go test -v .` и `go build -v .`.
5. Инкрементировать версию до `2.15.2` (SemVer PATCH), обновить `VERSION`, `version.go`, `CHANGELOG.md`.
6. Актуализировать граф знаний проекта в `codebase-memory`.

## Порядок выполнения

### Шаг 1: Git-гигиена
- Добавить `.agents/`, `*.docx`, `*.png` в `.gitignore`.
- Снять лишние файлы со staging area (`git reset HEAD .agents/ iphone_*.png pc_swiftshader.png DeskRemote_Project_Brief.docx`).
- Зафиксировать стабильное состояние в коммит `v2.15.1`.

### Шаг 2: Декомпозиция `capture.go`
- `encoder_detect.go` — поиск FFmpeg, детекция аппаратных энкодеров (NVENC, AMF, QSV, libx264, HEVC).
- `capture_presets.go` — пресеты качества, битрейты, параметры VBV, генерация фильтров.
- `capture_broadcaster.go` — `ScreenBroadcaster`, цикл вещания, NALU парсинг, IDR запросы, RTP.
- `capture_audio.go` — аудио-захват WASAPI и DirectShow.

### Шаг 3: Декомпозиция `backend_test.go`
- Перенос соответствующих тестовых функций в отдельные `*_test.go` файлы по доменам.
- Сохранение полной обратной совместимости: имя пакета `main`, все тесты запускаются через `go test -v .`.

### Шаг 4: Верификация
- Полный прогон `go test -v .`.
- Компиляция `go build -v .`.

### Шаг 5: Версионирование и Граф
- `2.15.2` в `VERSION`, `version.go`, `CHANGELOG.md`.
- `index_repository` в `codebase-memory`.
