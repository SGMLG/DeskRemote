# Implementation Plan: Интеграция темы GlassSurface (Vue Bits) в DeskRemote (v2.16.0)

## Цель задачи
Добавить в настройки DeskRemote выбор новой оптической темы оформления **GlassSurface (Vue Bits)** («как есть» на основе компонента Vue Bits с хроматической аберрацией, displacement map, расщеплением RGB-каналов и глубокими oklch-тенями).

---

## 1. Изменения в кодовой базе

### A. `index.html`
1. **SVG-фильтр преломления с хроматической дисперсией**:
   - Добавить в блок `<svg ...><defs>` фильтр `<filter id="glassFilterVueBits">` с элементами:
     - `<feImage id="glassFeImage">` для динамической карты смещения (displacement map).
     - `<feDisplacementMap id="glassRedChannel">` + `<feColorMatrix>` (красный канал).
     - `<feDisplacementMap id="glassGreenChannel">` + `<feColorMatrix>` (зеленый канал).
     - `<feDisplacementMap id="glassBlueChannel">` + `<feColorMatrix>` (синий канал).
     - `<feBlend mode="screen">` для объединения каналов (эффект хроматической аберрации).
     - `<feGaussianBlur id="glassGaussianBlur" stdDeviation="0.7">`.
2. **Кнопка переключения темы в подменю `#settingsThemeView`**:
   - Добавить карточку выбора `btnThemeGlassSurface`:
     - Название: **GlassSurface (Vue Bits)**.
     - Описание: *Оптическое преломление с хроматической аберрацией RGB, displacement map и глубокими фасками oklch*.
     - Цветовой превью-индикатор (RGB gradient) и галочка `checkThemeGlassSurface`.
3. **Валидация темы в `<head>`**:
   - Разрешить тему `'glass-surface'` в раннем скрипте предотвращения мигания темы (FOUC).

### B. `webapp.css`
1. **Селектор `[data-theme="glass-surface"]`**:
   - Задать CSS-переменные темы:
     - `--theme-name: "GlassSurface (Vue Bits)";`
     - `--surface-glass: hsl(0 0% 0% / 0.15);`
     - `--surface-glass-border: rgba(255, 255, 255, 0.22);`
     - `--surface-card: hsl(0 0% 0% / 0.25);`
     - `--surface-blur: url(#glassFilterVueBits) saturate(1.2);`
     - `--surface-specular` со спецификацией теней из Vue Bits (`color-mix(in oklch, ...)` inset тени и многослойное затенение).
     - Радужный кант `--prism-border: linear-gradient(135deg, rgba(255, 0, 85, 0.5) 0%, rgba(0, 255, 170, 0.5) 50%, rgba(0, 119, 255, 0.5) 100%);`
     - Стили для активных пилюль дока и кнопок настроек в фиолетово-призматической гамме.
2. **Фоллбек для браузеров**:
   - Graceful degradation через `@supports not (backdrop-filter: url(#test))` для Firefox/Safari на плотный CSS блюр `blur(12px) saturate(1.8) brightness(1.2)`.

### C. `webapp.js`
1. **Словарь и логика переключения**:
   - Добавить `'glass-surface': 'GlassSurface (Vue Bits)'` в `THEME_NAMES`.
   - В функцию `applyTheme(themeKey)` добавить управление `btnThemeGlassSurface` и `checkThemeGlassSurface`.
2. **Генератор карты смещения (Displacement Map)**:
   - Реализовать функцию `generateVueBitsDisplacementMap(w, h)`: построение SVG с линейными градиентами (red/blue) в Data URI.
   - Реализовать `updateVueBitsFilter(w, h)`: установка Data URI в `feImage`, настройка масштабов искажения `distortionScale: -180` со смещениями `redOffset: 0`, `greenOffset: 10`, `blueOffset: 20` и каналов `xChannelSelector="R"`, `yChannelSelector="G"`.
   - Динамический пересчет размеров карты через `ResizeObserver` при открытии карточек и изменении окна.

### D. `backend_test.go`
1. **Расширение тестов `TestFrontendThemesIntegration`**:
   - Добавить проверки наличия `data-theme="glass-surface"`, `id="btnThemeGlassSurface"`, `id="checkThemeGlassSurface"`, `id="glassFilterVueBits"`, `id="glassFeImage"`.

### E. Версионирование
1. **Инкремент SemVer**:
   - Обновить версию с `2.15.4` до `2.16.0` (MINOR: добавление новой пользовательской темы и визуального модуля).
   - Файлы: `VERSION`, `version.go`, `CHANGELOG.md`.

---

## 2. Верификация
1. Компиляция проекта: `go build -v .`
2. Запуск тестов бэкенда: `go test -v -run TestFrontendThemesIntegration .` и `go test -v .`
3. Проверка запуска и переключения тем без регрессий.
