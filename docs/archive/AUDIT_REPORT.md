# Комплексный отчет по аудиту DeskRemote (Audit Report Matrix)

> Исторический снимок от 9 сентября 2026 года. Версия и результаты проверок в этом файле относятся к тому состоянию исходников; сверяйте выводы с актуальным кодом.

**Дата проведения аудита**: 09.09.2026  
**Целевая система**: DeskRemote (Windows x64, Go 1.22, Pion WebRTC v4, FFmpeg, Cloudflare Tunnel, Vanilla JS/HTML5)  
**Репозиторий/Директории**: `c:\DeskRemote` и `<scratch>\deskremote_build`  
**Статус верификации**: Проведена динамическая и статическая верификация, обнаружено **32 подтвержденных дефекта** (6 Critical, 9 High, 11 Medium, 6 Low).

---

## Сводная матрица дефектов

| ID | Область | Описание бага | Файл и строки | Критичность |
| :--- | :--- | :--- | :--- | :--- |
| **CRIT-01** | Frontend | `ReferenceError: setDecoderMode is not defined` при первом декодированном кадре | index.html:2538 | **CRITICAL** |
| **CRIT-02** | Frontend | `ReferenceError: fallbackToVideoElement is not defined` при клике «Выйти» (Logout) | index.html:3665 | **CRITICAL** |
| **CRIT-03** | Auth & Sec | Cross-Site WebSocket Hijacking (CSWSH) & полный обход SOP/CORS на LAN и WAN | main.go:34-52 | **CRITICAL** |
| **CRIT-04** | Concurrency | Зависание видеопотока всего сервера из-за синхронного `sendWS` без таймаутов | main.go:476-480, capture.go:1428 | **CRITICAL** |
| **CRIT-05** | WebRTC | Утечка треков и бесконечная работа FFmpeg при реконнекте (`unregOnce` баг) | main.go:670-690 | **CRITICAL** |
| **CRIT-06** | Frontend | Вечный черный экран на iOS Safari, Firefox и браузерах без WebCodecs | index.html:1583 | **CRITICAL** |
| **HIGH-01** | Архитектура | Рассинхронизация репозитория: в `c:\DeskRemote` отсутствуют `go.mod` и 9 `.go` файлов | c:\DeskRemote root | **HIGH** |
| **HIGH-02** | Frontend | Залипание клавиш-модификаторов (Ctrl, Alt, Shift, Win) при потере фокуса окна | index.html:4507-4519 | **HIGH** |
| **HIGH-03** | Input | Смещение курсора мыши и кликов в 2 раза на мультимониторных конфигурациях | capture.go:1164, input_windows.go:360-373 | **HIGH** |
| **HIGH-04** | Security | Утечка паролей и токенов в открытом виде в реестр Windows Run и `config.json` | autostart_windows.go:26-37, config.go:54 | **HIGH** |
| **HIGH-05** | Media | Отказ восстановления ключевого кадра RTCP PLI/FIR при Intra-Refresh кодировании | capture.go:699-719, 1405-1421 | **HIGH** |
| **HIGH-06** | Media | Окончательная смерть аудиозахвата при сбое аудиоустройства (нет retry loop) | capture.go:1607-1734 | **HIGH** |
| **HIGH-07** | Tunnel | Неработоспособность уведомлений при использовании именованного туннеля (`--token`) | tunnel.go:246-283 | **HIGH** |
| **HIGH-08** | Media/Conc | Принудительный `Kill()` процесса FFmpeg при динамической адаптации битрейта на 25% | capture.go:680-687 | **HIGH** |
| **HIGH-09** | Network | Отсутствие TURN-серверов приводит к невозможности соединения в сетях 4G/5G CGNAT | main.go:496-505 | **HIGH** |
| **MED-01** | Media | Передача Ogg-заголовков `OpusHead`/`OpusTags` как аудиопакетов в браузер | capture.go:1698-1734 | **MEDIUM** |
| **MED-02** | Media | DirectShow захватывает микрофон вместо системного звука динамиков ПК | capture.go:1567-1604 | **MEDIUM** |
| **MED-03** | Concurrency | Синхронный `time.Sleep` (до 100 мс) блокирует цикл обработки DataChannel | input_windows.go:551-567, main.go:740 | **MEDIUM** |
| **MED-04** | Concurrency | Удержание мьютекса `b.mu` во время сетевого I/O (`track.WriteSample`) | capture.go:954-961 | **MEDIUM** |
| **MED-05** | Input | Игнорирование клика в левом верхнем углу экрана `(0, 0)` из-за проверки `> 0` | input_windows.go:637, 658 | **MEDIUM** |
| **MED-06** | Input | Избыточная двойная отправка курсора мыши (`SetCursorPos` + `SendInput`) | input_windows.go:606, 621 | **MEDIUM** |
| **MED-07** | Security | Утечка памяти в `RateLimiter`: IP с попытками < 5 перманентно остаются в RAM | main.go:81-97, 117-148 | **MEDIUM** |
| **MED-08** | Runtime | Задержка завершения процесса на 3 секунды в `tunnel.go` (`time.Sleep` без `ctx`) | tunnel.go:302 | **MEDIUM** |
| **MED-09** | Encoding | Моджибейк в `deskremote.log` из-за вывода FFmpeg в кодировках CP866/CP1251 | tunnel.go:275, capture.go:1306 | **MEDIUM** |
| **MED-10** | Media | Мертвый код: поле `keyframeRequested` выставляется, но нигде не читается | capture.go:512, 701 | **MEDIUM** |
| **MED-11** | Security | Command Injection в `openBrowser` через спецсимволы `&` в URL (`cmd /c start`) | tray_windows.go:177 | **MEDIUM** |
| **MED-12** | Frontend | Дублирующее параллельное декодирование потока в `<video>` и в `VideoDecoder` | index.html:2561-2580, 3837 | **MEDIUM** |
| **LOW-01** | Frontend | Ложный бейдж «LAN» при подключении через интернет | index.html:4041 | **LOW** |
| **LOW-02** | Frontend | GC Churn: `gpuDevice.createBindGroup` вызывается каждый кадр без пула | index.html:2301-2307 | **LOW** |
| **LOW-03** | Bot | Ошибка 400 Bad Request в Telegram Bot из-за неэкранированных спецсимволов HTML | bot.go:283, 288 | **LOW** |
| **LOW-04** | Media | Искажение таймстампов RTP при генерации энкодером многослайсовых кадров | capture.go:1424, 1441 | **LOW** |
| **LOW-05** | Security | Отсутствие схемы `ws:` в CSP заголовке при подключении по чистому HTTP в LAN | main.go:155 | **LOW** |
| **LOW-06** | WebRTC | Сброс ICE-кандидатов, прибывших до завершения `SetRemoteDescription` | main.go:782-785 | **LOW** |

---

## Подробное описание и доказательная база

### 1. [CRIT-01] Frontend: ReferenceError `setDecoderMode is not defined`
* **Файл**: `index.html`, строка 2538
* **Код**:
  ```javascript
  2536: if (!firstFrameDecoded) {
  2537:     firstFrameDecoded = true;
  2538:     setDecoderMode('webcodecs');
  2539:     hideResumeOverlay();
  2540:     updateDecoderBadge();
  2541:     setStatus(currentDecoderBackend === 'webgpu' ? 'В сети [WC-GPU]' : 'В сети [WC-GL2]', 'connected');
  2542:     console.log(`[Render Worker] Ультранизколатентный поток активен [${currentDecoderBackend === 'webgpu' ? 'WC-GPU' : 'WC-GL2'}]`);
  2543: }
  ```
* **Механика**: В недавнем коммите функция `setDecoderMode` была удалена из `index.html` (в `backend_test.go:2477` проверяется её отсутствие). Однако вызов `setDecoderMode('webcodecs')` остался на строке 2538. На первом же декодированном кадре в основном потоке падает необработанное исключение `ReferenceError: setDecoderMode is not defined`. Оверлей не скрывается, статусы и бейджи не обновляются.

### 2. [CRIT-02] Frontend: ReferenceError `fallbackToVideoElement is not defined`
* **Файл**: `index.html`, строка 3665
* **Код**:
  ```javascript
  3663: function handleLogout() {
  3664:     isUserLoggedOut = true;
  3665:     fallbackToVideoElement();
  3666:     releaseWakeLock();
  3667:     hideResumeOverlay();
  3668:     clearTimeout(reconnectTimer);
  3669:     clearInterval(statsInterval);
  3670:     safeStorageRemove('deskremote_pin');
  3671:     if (ws) { ws.close(); ws = null; }
  3672:     if (pc) { pc.close(); pc = null; }
  3673:     authModal.style.display = 'flex';
  ```
* **Механика**: Функция `fallbackToVideoElement` была заменена в проекте на `resetWorkerDecoder()` (проверяется тестом `backend_test.go:2075`), но на строке 3665 остался вызов старой функции. При нажатии на кнопку выхода «Выйти» обработчик моментально крашится с `ReferenceError`. Соединения WebSocket и RTCPeerConnection не закрываются, PIN-код не удаляется из хранилища, окно авторизации не открывается.

### 3. [CRIT-03] Auth & Security: Cross-Site WebSocket Hijacking (CSWSH) на LAN и WAN
* **Файл**: `main.go`, строки 34–52
* **Код**:
  ```go
  34: var upgrader = websocket.Upgrader{
  35: 	CheckOrigin: func(r *http.Request) bool {
  36: 		origin := r.Header.Get("Origin")
  37: 		if origin == "" { return true }
  38: 		if strings.HasSuffix(origin, r.Host) || strings.HasSuffix(origin, ".trycloudflare.com") {
  39: 			return true
  40: 		}
  43: 		// Allow any LAN private IP origin (RFC 1918) or loopback
  44: 		host, _, err := net.SplitHostPort(r.Host)
  45: 		if err != nil { host = r.Host }
  46: 		if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || IsPrivateIPv4(ip)) {
  47: 			return true
  48: 		}
  49: 		return false
  50: 	},
  51: }
  ```
* **Механика**:
  1. Строки 44–48: Проверяется `r.Host` (адрес назначения сервера), а не заголовок `Origin` клиента! Если пользователь открывает сервер по локальной сети (`http://192.168.1.x:8080`), `r.Host` принадлежит частной подсети, и `CheckOrigin` возвращает `true` для АБСОЛЮТНО ЛЮБОГО источника в мире (`Origin: https://evil.com`).
  2. Строка 38: `strings.HasSuffix(origin, ".trycloudflare.com")` разрешает подключение с любого сайта, размещенного на Cloudflare Quick Tunnels. Вредоносная страница может установить WebSocket к серверу жертвы и слать команды управления рабочим столом.

### 4. [CRIT-04] Concurrency: Зависание видеопотока из-за синхронного `sendWS` без таймаута
* **Файл**: `main.go`, строки 476–480, 638–668; `capture.go`, строка 1428
* **Код**:
  ```go
  476: sendWS := func(msg SignalMessage) {
  477:     wsMutex.Lock()
  478:     defer wsMutex.Unlock()
  479:     _ = ws.WriteJSON(msg)
  480: }
  ...
  1428: b.notifyQualityApplied(resStr, targetFPS)
  ```
* **Механика**: В `sendWS` нет вызова `ws.SetWriteDeadline`. На первом кадре захвата экрана горутина чтения вывода FFmpeg `runCaptureSession` синхронно вызывает `b.notifyQualityApplied`, который вызывает `sendWS`. Если сокет любого клиента завис или буфер переполнен, `ws.WriteJSON` блокирует всю горутину чтения FFmpeg. Пайп stdout FFmpeg заполняется, кодирование видео останавливается намертво.

### 5. [CRIT-05] WebRTC: Утечка треков и бесконечная работа FFmpeg при реконнекте (`unregOnce`)
* **Файл**: `main.go`, строки 670–690
* **Код**:
  ```go
  670: var unregOnce sync.Once
  671: unregisterAll := func() {
  672:     unregOnce.Do(func() {
  673:         broadcaster.RemoveFallbackListener(fallbackListenerID)
  674:         broadcaster.RemoveQualityAppliedListener(appliedListenerID)
  675:         broadcaster.UnregisterTrack(videoTrack)
  676:         audioBroadcaster.UnregisterTrack(audioTrack)
  677:     })
  678: }
  ```
* **Механика**: Если при кратковременном сетевом сбое WebRTC переходит в `PeerConnectionStateDisconnected`, срабатывает `unregisterAll()` и `unregOnce` «сгорает». При восстановлении связи треки регистрируются повторно через `broadcaster.RegisterTrack(videoTrack)`. Однако при закрытии вкладки браузера `defer unregisterAll()` больше не может сработать, так как `unregOnce` уже использован. Треки навсегда зависают в памяти, а FFmpeg продолжает бесконечно кодировать видео.

### 6. [CRIT-06] Frontend: Вечный черный экран на iOS Safari, Firefox и браузерах без WebCodecs
* **Файл**: `index.html`, строка 1583
* **Код**:
  ```html
  1583: <video id="remoteVideo" autoplay playsinline webkit-playsinline x5-playsinline muted style="display:none;"></video>
  ```
* **Механика**: `<video>` скрыт атрибутом `style="display:none;"`. На устройствах iOS Safari и в браузерах без поддержки WebCodecs `setupWebCodecsPipeline` завершается с `false`, но fallback на `<video>` отсутствует. Экран остается полностью черным.

---

## Архитектурные и инфраструктурные дефекты

### [HIGH-01] Неполное дерево файлов в `c:\DeskRemote`
* **Файл**: `c:\DeskRemote`
* **Механика**: В рабочей директории `c:\DeskRemote` отсутствуют `go.mod`, `go.sum`, `input_windows.go`, `bot.go`, `config.go`, `job_windows.go`, `network_lan.go`, `tray_windows.go`, `tunnel.go`, `version.go`, `autostart_windows.go`. Все эти файлы присутствуют в `<scratch>\deskremote_build`. Попытка сборки в `c:\DeskRemote` приводит к ошибке отсутствия `go.mod`.

### [HIGH-02] Залипание клавиш-модификаторов
* **Файл**: `index.html`, строки 4507–4519
* **Код**:
  ```javascript
  4507: window.addEventListener('blur', () => {
  4508:     if (window.isGameMode) {
  4509:         releaseAllGameKeys();
  4510:         sendInput({ t: "reset_keys" });
  4511:     }
  4512: });
  ```
* **Механика**: Сброс клавиш при `blur` выполняется ТОЛЬКО при условии `window.isGameMode`. В обычном режиме удаленного доступа при потере фокуса окна (Alt+Tab, переключение монитора) клавиши Ctrl/Alt/Shift остаются зажатыми на хосте Windows.

### [HIGH-03] Мультимониторный сдвиг мыши
* **Файл**: `capture.go:1164`, `input_windows.go:360-373, 628-631`
* **Механика**: `ddagrab` в FFmpeg по умолчанию захватывает только основной монитор (1920x1080). При этом `getVirtualScreenBounds()` использует `SM_CXVIRTUALSCREEN`, который для двух мониторов возвращает 3840x1080. Формула `targetX := vx + int(msg.X * float64(vw))` растягивает координаты клика клиента на оба монитора, из-за чего клик смещается вправо в 2 раза и улетает на невидимый монитор.

### [HIGH-04] Открытое сохранение токенов в реестр Windows
* **Файл**: `autostart_windows.go:26-37`
* **Механика**: При включении автозапуска вся командная строка (`os.Args`) со всеми токенами (`-token`, `-tg-token`, `-pin`) открытым текстом записывается в ветку реестра `HKCU\Software\Microsoft\Windows\CurrentVersion\Run\DeskRemote`.

### [HIGH-05] Отсутствие генерации IDR при Intra-Refresh
* **Файл**: `capture.go:699-719, 1405-1421`
* **Механика**: Все аппаратные и программные энкодеры работают в режиме Intra-Refresh. При потере пакетов клиент шлет RTCP PLI/FIR, но `RequestKeyframe` пытается отправить `b.lastIDR`, который пуст или безнадежно устарел.

### [HIGH-06] Перманентная остановка аудиозахвата
* **Файл**: `capture.go:1607-1734`
* **Механика**: В `AudioBroadcaster.captureLoop` отсутствует цикл повторных попыток `for { ... }`. При любой ошибке пайпа или аудиоустройства горутина завершается, и звук пропадает до полного перезапуска сервера.

### [HIGH-07] Игнорирование ссылок для именованных туннелей
* **Файл**: `tunnel.go:246-283`
* **Механика**: Именованные туннели с токеном не содержат строк `trycloudflare.com`. Функция `startCloudflareTunnel` ждет только этот домен и никогда не вызывает `onURLReady`.

### [HIGH-08] Принудительное убийство FFmpeg (`Kill()`) при адаптации битрейта
* **Файл**: `capture.go:680-687`
* **Механика**: В алгоритме адаптации битрейта (GCC BWE) при сетевых колебаниях на 25% сервер вызывает `cmd.Process.Kill()`, полностью уничтожая процесс захвата экрана FFmpeg. Это вызывает черный экран у клиента длительностью от 500 до 1500 мс, сброс аппаратного контекста D3D11/NVENC/AMF и ошибочный переход на медленный софтверный кодек `libx264`.

### [HIGH-09] Отсутствие TURN-релея гарантирует отказ соединения через симметричные NAT и 4G/5G
* **Файл**: `main.go:496-505`
* **Механика**: Cloudflare Tunnel проксирует только TCP (порт 80/443). Весь медиа-трафик WebRTC идет строго по UDP. В конфигурации указаны исключительно STUN-серверы. При симметричном NAT (CGNAT мобильных операторов 4G/5G или корпоративный файрвол) STUN-пробитие невозможно, и соединение падает в `PeerConnectionStateFailed`.

### [MED-07] Утечка памяти в RateLimiter (попытки < 5 перманентно остаются в RAM)
* **Файл**: `main.go:81-97, 117-148`
* **Механика**: Фоновый таймер очистки `init()` итерируется только по карте `rateLimiter.lockouts`. Если IP совершил от 1 до 4 неудачных попыток, он никогда не попадает в `lockouts`. Карта `rateLimiter.attempts` для таких IP никогда не очищается и перманентно утекает в RAM до перезапуска процесса.

### [MED-10] Мертвый код: поле `keyframeRequested` выставляется, но нигде не читается
* **Файл**: `capture.go:512, 701`
* **Механика**: Поле `keyframeRequested` выставляется в `true` при вызове `RequestKeyframe()`, но нигде в цикле захвата или аргументах FFmpeg не проверяется и не сбрасывается.

### [MED-11] Уязвимость Command Injection в `openBrowser` через `cmd.exe /c start`
* **Файл**: `tray_windows.go:177`
* **Механика**: Команда `cmd := exec.Command("cmd", "/c", "start", "", url)` уязвима к разделителю команд `&` в URL (например, в строке запроса `?pin=1234&auth=token`). Командный процессор `cmd.exe` интерпретирует `&` как разделитель команд.

### [MED-12] Дублирующее параллельное декодирование потока
* **Файл**: `index.html:2561-2580, 3837-3841`
* **Механика**: Поток назначается элементу `<video>` (`video.srcObject = vStream; video.play()`), и одновременно создается `receiver.createEncodedStreams()` для отправки в `VideoDecoder` воркера. В результате браузер декодирует видеопоток дважды, вдвое увеличивая нагрузку на GPU/CPU и расход батареи.

### [LOW-06] Сброс ранних ICE-кандидатов до `SetRemoteDescription`
* **Файл**: `main.go:782-785`
* **Механика**: Если удаленный ICE-кандидат приходит по WebSocket раньше, чем завершится асинхронный вызов `SetRemoteDescription`, вызов `AddICECandidate` завершается с ошибкой и кандидат безвозвратно теряется вместо сохранения в буфер ожидания.

---

## Рекомендации по устранению

1. **Исправить фронтенд-краши**:
   - В `index.html#L2538` удалить вызов `setDecoderMode('webcodecs');`.
   - В `index.html#L3665` заменить `fallbackToVideoElement();` на `resetWorkerDecoder();`.
   - В `index.html#L1583` реализовать переключение стиля `video.style.display = 'block'` при отсутствии поддержки WebCodecs.
   - В `index.html#L4507` убрать проверку `if (window.isGameMode)` для вызова `sendInput({ t: "reset_keys" })`.
2. **Устранить критические уязвимости безопасности**:
   - В `main.go#L34-L52` исправить `CheckOrigin`, извлекая хост именно из `Origin` и проверяя его соответствие текущему хосту либо доверенному списку.
   - В `main.go#L476` добавить `ws.SetWriteDeadline(time.Now().Add(2 * time.Second))` перед `WriteJSON`.
   - В `main.go#L670` переписать `unregisterAll` без `sync.Once` для поддержки многократных реконнектов.
3. **Синхронизировать кодовую базу**:
   - Скопировать недостающие 9 `.go` файлов, `go.mod` и `go.sum` из `<scratch>\deskremote_build` в `c:\DeskRemote`.
