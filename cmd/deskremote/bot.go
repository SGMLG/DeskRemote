package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

var (
	modPowrprof         = windows.NewLazySystemDLL("powrprof.dll")
	procSetSuspendState = modPowrprof.NewProc("SetSuspendState")
)

// tgUpdate represents incoming Telegram update structure.
type tgUpdate struct {
	UpdateID int        `json:"update_id"`
	Message  *tgMessage `json:"message"`
}

type tgMessage struct {
	MessageID int     `json:"message_id"`
	Date      int64   `json:"date"`
	From      *tgUser `json:"from"`
	Chat      tgChat  `json:"chat"`
	Text      string  `json:"text"`
}

type tgUser struct {
	ID       int64  `json:"id"`
	UserName string `json:"username"`
}

type tgChat struct {
	ID int64 `json:"id"`
}

// ReplyKeyboardMarkup represents a Telegram custom reply keyboard.
type ReplyKeyboardMarkup struct {
	Keyboard       [][]KeyboardButton `json:"keyboard"`
	ResizeKeyboard bool               `json:"resize_keyboard"`
	IsPersistent   bool               `json:"is_persistent"`
}

type KeyboardButton struct {
	Text string `json:"text"`
}

// TelegramBot coordinates remote control of DeskRemote via Telegram Bot API.
type TelegramBot struct {
	token              string
	allowedChatID      int64
	pin                string
	startTime          time.Time
	currentURL         string
	currentLANURL      string
	currentLANHTTPSURL string
	urlMu              sync.RWMutex
	client             *http.Client
	ctx                context.Context
	cancel             context.CancelFunc
}

// NewTelegramBot constructs a new bot instance.
func NewTelegramBot(token string, allowedChatID int64, pin string) *TelegramBot {
	ctx, cancel := context.WithCancel(context.Background())
	return &TelegramBot{
		token:         strings.TrimSpace(token),
		allowedChatID: allowedChatID,
		pin:           pin,
		startTime:     time.Now(),
		client:        &http.Client{Timeout: 35 * time.Second},
		ctx:           ctx,
		cancel:        cancel,
	}
}

// Start launches the Telegram long-polling loop in a background goroutine.
func (b *TelegramBot) Start() {
	if b.token == "" {
		logToFile("[TelegramBot] Токен бота не задан, бот не будет запущен")
		return
	}

	logToFile(fmt.Sprintf("[TelegramBot] Запуск Telegram-бота (авторизованный Chat ID: %d)...", b.allowedChatID))
	go b.pollLoop()
}

// Stop cleanly stops the bot background routines.
func (b *TelegramBot) Stop() {
	if b.cancel != nil {
		b.cancel()
	}
}

// SetURL updates current active Cloudflare tunnel URL and optional LAN URL.
func (b *TelegramBot) SetURL(url string, lanURL ...string) {
	b.urlMu.Lock()
	b.currentURL = url
	if len(lanURL) > 0 && lanURL[0] != "" {
		b.currentLANURL = lanURL[0]
	}
	if len(lanURL) > 1 && lanURL[1] != "" {
		b.currentLANHTTPSURL = lanURL[1]
	}
	b.urlMu.Unlock()
}

// GetURL returns current active Cloudflare tunnel URL.
func (b *TelegramBot) GetURL() string {
	b.urlMu.RLock()
	defer b.urlMu.RUnlock()
	return b.currentURL
}

// GetLANURL returns current active LAN HTTP URL.
func (b *TelegramBot) GetLANURL() string {
	b.urlMu.RLock()
	defer b.urlMu.RUnlock()
	return b.currentLANURL
}

// GetLANHTTPSURL returns current active LAN HTTPS URL.
func (b *TelegramBot) GetLANHTTPSURL() string {
	b.urlMu.RLock()
	defer b.urlMu.RUnlock()
	return b.currentLANHTTPSURL
}

// getActivePIN returns the current active server PIN from globalCfg, falling back to b.pin.
func (b *TelegramBot) getActivePIN() string {
	globalCfgMu.RLock()
	pin := globalCfg.PIN
	globalCfgMu.RUnlock()
	if pin != "" {
		return pin
	}
	b.urlMu.RLock()
	defer b.urlMu.RUnlock()
	return b.pin
}

func appendOneTimeLoginFragment(rawURL, token string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || token == "" {
		return trimmed
	}
	lower := strings.ToLower(trimmed)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return trimmed
	}
	if hashIdx := strings.IndexByte(trimmed, '#'); hashIdx >= 0 {
		trimmed = trimmed[:hashIdx]
	}
	return trimmed + "#login=" + token
}

func formatTelegramAccessLinks(wanURL, lanURL, lanHTTPS, loginToken string) string {
	var sb strings.Builder
	if lanHTTPS != "" || lanURL != "" {
		sb.WriteString("\n🏠 <b>В одной сети Wi-Fi (1-2 мс):</b>\n")
		if lanHTTPS != "" {
			sb.WriteString(fmt.Sprintf("🔒 <b>LAN (HTTPS):</b> %s\n", html.EscapeString(appendOneTimeLoginFragment(lanHTTPS, loginToken))))
		}
		if lanURL != "" {
			sb.WriteString(fmt.Sprintf("🌐 <b>LAN (HTTP):</b> %s\n", html.EscapeString(appendOneTimeLoginFragment(lanURL, loginToken))))
		}
	}
	if wanURL != "" {
		sb.WriteString(fmt.Sprintf("\n🌍 <b>Вне дома (через Интернет):</b>\n%s\n", html.EscapeString(appendOneTimeLoginFragment(wanURL, loginToken))))
	}
	if loginToken != "" {
		sb.WriteString("\n⏱ <i>Одноразовая ссылка входа действует 3 минуты (токен передаётся в #fragment и не попадает в HTTP-логи). Для безопасности постоянный PIN в чат не отправляется — он хранится в config.json на ПК.</i>")
	} else {
		sb.WriteString("\n🔐 <i>Для безопасности постоянный PIN в чат не отправляется — введите PIN из config.json на ПК.</i>")
	}
	return sb.String()
}

// NotifyTunnelReady sends automatic notification with a short-TTL one-time login link (no plaintext PIN).
func (b *TelegramBot) NotifyTunnelReady(url string, lanURL string, pin string, lanHTTPS ...string) {
	var httpsURL string
	if len(lanHTTPS) > 0 && lanHTTPS[0] != "" {
		httpsURL = lanHTTPS[0]
		b.SetURL(url, lanURL, httpsURL)
	} else {
		b.SetURL(url, lanURL)
	}
	b.urlMu.Lock()
	b.pin = pin
	b.urlMu.Unlock()
	if b.allowedChatID == 0 {
		return
	}

	loginToken, err := issueOneTimeLoginToken()
	if err != nil {
		logToFile(fmt.Sprintf("[TelegramBot] Не удалось выпустить одноразовый токен входа: %v", err))
		loginToken = ""
	}

	msg := "🟢 <b>DeskRemote готов к подключению!</b>\n" +
		formatTelegramAccessLinks(url, lanURL, httpsURL, loginToken) +
		"\n\n💡 <i>Чтобы получить новую одноразовую ссылку позже, нажмите «🔗 Ссылка» или отправьте /link.</i>"

	_ = b.sendMessage(b.allowedChatID, msg, b.mainKeyboard())
}

func (b *TelegramBot) mainKeyboard() ReplyKeyboardMarkup {
	curtainBtnText := "🕶️ Эко-сон / Шторка"
	if IsCurtainModeActive() {
		curtainBtnText = "⚡ Пробудить ПК"
	}
	return ReplyKeyboardMarkup{
		Keyboard: [][]KeyboardButton{
			{{Text: "🔗 Ссылка"}, {Text: "📸 Скриншот"}},
			{{Text: "📊 Статус"}, {Text: "🔒 Заблокировать"}},
			{{Text: curtainBtnText}, {Text: "⚡ Питание"}},
		},
		ResizeKeyboard: true,
		IsPersistent:   true,
	}
}

func (b *TelegramBot) powerKeyboard() ReplyKeyboardMarkup {
	return ReplyKeyboardMarkup{
		Keyboard: [][]KeyboardButton{
			{{Text: "🔒 Погрузить в сон"}, {Text: "⚡ Пробудить ПК"}},
			{{Text: "💤 Спящий режим (S3)"}, {Text: "ℹ️ Данные WoL"}},
			{{Text: "⚠️ Выключить ПК (30с)"}, {Text: "🔄 Перезагрузить ПК (30с)"}},
			{{Text: "❌ Отменить выключение"}, {Text: "🔙 Главное меню"}},
		},
		ResizeKeyboard: true,
		IsPersistent:   true,
	}
}

func (b *TelegramBot) pollLoop() {
	defer func() {
		if r := recover(); r != nil {
			logToFile(fmt.Sprintf("[TelegramBot] Критическая паника в pollLoop: %v", r))
		}
	}()

	offset := 0
	for {
		select {
		case <-b.ctx.Done():
			logToFile("[TelegramBot] Цикл опроса завершен")
			return
		default:
		}

		updates, nextOffset, err := b.getUpdates(offset)
		if err != nil {
			if b.ctx.Err() != nil {
				return
			}
			time.Sleep(3 * time.Second)
			continue
		}

		offset = nextOffset
		for _, u := range updates {
			if u.Message == nil {
				continue
			}
			func() {
				defer func() {
					if r := recover(); r != nil {
						logToFile(fmt.Sprintf("[TelegramBot] Паника при обработке сообщения: %v", r))
					}
				}()
				b.handleMessage(u.Message)
			}()
		}
	}
}

func (b *TelegramBot) getUpdates(offset int) ([]tgUpdate, int, error) {
	reqURL := fmt.Sprintf("https://api.telegram.org/bot%s/getUpdates?offset=%d&timeout=25", b.token, offset)
	req, err := http.NewRequestWithContext(b.ctx, "GET", reqURL, nil)
	if err != nil {
		return nil, offset, err
	}

	resp, err := b.client.Do(req)
	if err != nil {
		return nil, offset, err
	}
	defer resp.Body.Close()

	var result struct {
		OK     bool       `json:"ok"`
		Result []tgUpdate `json:"result"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, offset, err
	}

	maxOffset := offset
	for _, u := range result.Result {
		if u.UpdateID >= maxOffset {
			maxOffset = u.UpdateID + 1
		}
	}

	return result.Result, maxOffset, nil
}

func (b *TelegramBot) handleMessage(msg *tgMessage) {
	chatID := msg.Chat.ID
	fromUser := "unknown"
	if msg.From != nil {
		fromUser = msg.From.UserName
	}

	// Security: Whitelist Check
	if b.allowedChatID == 0 {
		logToFile(fmt.Sprintf("[TelegramBot] Отклонено сообщение от ChatID: %d. Бот не привязан к владельцу.", chatID))
		_ = b.sendMessage(chatID, "⛔ <b>Бот не настроен.</b>\nЗапустите сервер с флагом -tg-chat <ID>.", nil)
		return
	}
	if chatID != b.allowedChatID {
		logToFile(fmt.Sprintf("[TelegramBot] Отклонено неавторизованное сообщение от ChatID: %d (@%s)", chatID, fromUser))
		_ = b.sendMessage(chatID, "⛔ <b>Доступ запрещен.</b>\nЭтот бот привязан к личному ПК владельца DeskRemote.", nil)
		return
	}

	// Ignore stale messages queued before bot startup (e.g. accidental sleep/shutdown clicks while offline)
	if msg.Date > 0 && msg.Date < b.startTime.Unix()-5 {
		logToFile(fmt.Sprintf("[TelegramBot] Пропуск устаревшей команды: %s (отправлена в %s, бот запущен в %s)", msg.Text, time.Unix(msg.Date, 0).Format("15:04:05"), b.startTime.Format("15:04:05")))
		return
	}

	rawText := strings.TrimSpace(msg.Text)
	// Strip Unicode variation selector FE0F (common across iOS/Android emoji pickers)
	cleanText := strings.ReplaceAll(rawText, "\ufe0f", "")
	cleanLower := strings.ToLower(strings.TrimSpace(cleanText))
	logText := rawText
	if (strings.HasPrefix(cleanLower, "/pin ") || strings.HasPrefix(cleanLower, "pin ") || strings.HasPrefix(cleanLower, "пин ")) && len(strings.Fields(rawText)) > 1 {
		logText = strings.Fields(rawText)[0] + " [REDACTED]"
	}
	logToFile(fmt.Sprintf("[TelegramBot] Команда от владельца: %s", logText))

	switch {
	case cleanLower == "/start" || cleanLower == "/help" || cleanLower == "меню" || strings.Contains(cleanLower, "главное меню"):
		welcome := "👋 <b>Панель управления DeskRemote</b>\n\n" +
			"Используйте кнопки меню для удаленного контроля компьютера.\n\n" +
			"🔑 <b>Управление доступом:</b>\n" +
			"• <code>/link</code> — выпустить одноразовую ссылку входа (3 мин)\n" +
			"• <code>/pin</code> — получить одноразовую ссылку (постоянный PIN скрыт)\n" +
			"• <code>/pin &lt;новый_пин&gt;</code> — задать новый PIN (от 6 до 16 цифр)\n" +
			"• <code>/unban</code> — снять блокировку IP после неверных попыток"
		_ = b.sendMessage(chatID, welcome, b.mainKeyboard())

	case cleanLower == "/link" || strings.Contains(cleanLower, "ссылк"):
		url := b.GetURL()
		lanURL := b.GetLANURL()
		lanHTTPS := b.GetLANHTTPSURL()
		if url == "" && lanURL == "" && lanHTTPS == "" {
			_ = b.sendMessage(chatID, "⏳ Туннель и сеть инициализируются, подождите пару секунд...", b.mainKeyboard())
			return
		}
		loginToken, err := issueOneTimeLoginToken()
		if err != nil {
			logToFile(fmt.Sprintf("[TelegramBot] Не удалось выпустить одноразовый токен входа: %v", err))
			loginToken = ""
		}
		reply := "🔗 <b>Одноразовая ссылка подключения DeskRemote:</b>\n" +
			formatTelegramAccessLinks(url, lanURL, lanHTTPS, loginToken)
		_ = b.sendMessage(chatID, reply, b.mainKeyboard())

	case strings.HasPrefix(cleanLower, "/pin") || cleanLower == "пин" || cleanLower == "pin":
		parts := strings.Fields(rawText)
		if len(parts) <= 1 {
			url := b.GetURL()
			lanURL := b.GetLANURL()
			lanHTTPS := b.GetLANHTTPSURL()
			reply := "🔐 <b>Для безопасности постоянный PIN-код не отображается в истории Telegram.</b>\n" +
				"Посмотреть его можно локально в <code>config.json</code> на компьютере, а сменить командой <code>/pin &lt;новый_пин&gt;</code> (6–16 цифр)."
			if url != "" || lanURL != "" || lanHTTPS != "" {
				if loginToken, err := issueOneTimeLoginToken(); err == nil {
					reply += "\n" + formatTelegramAccessLinks(url, lanURL, lanHTTPS, loginToken)
				}
			}
			_ = b.sendMessage(chatID, reply, b.mainKeyboard())
			return
		}
		newPIN := strings.TrimSpace(parts[1])
		if !validPIN(newPIN) {
			_ = b.sendMessage(chatID, "❌ <b>Недопустимый PIN-код.</b> PIN должен содержать от 6 до 16 цифр (только 0-9).", b.mainKeyboard())
			return
		}
		globalCfgMu.Lock()
		globalCfg.PIN = newPIN
		globalCfg.PINChangeRequired = false
		_ = saveConfig(globalCfg)
		globalCfgMu.Unlock()
		b.urlMu.Lock()
		b.pin = newPIN
		b.urlMu.Unlock()
		rateLimiter.ResetAll()
		logToFile("[TelegramBot] PIN-код успешно изменен владельцем через Telegram (значение скрыто)")
		_ = b.sendMessage(chatID, "✅ <b>PIN-код успешно изменен!</b>\n🔓 Все ограничения попыток ввода сброшены.\n<i>Для безопасности новое значение не дублируется в чате — при желании удалите своё сообщение с PIN и используйте /link для входа.</i>", b.mainKeyboard())

	case cleanLower == "/unban" || strings.Contains(cleanLower, "разбан") || strings.Contains(cleanLower, "сброс блокировок"):
		rateLimiter.ResetAll()
		logToFile("[TelegramBot] Владелец сбросил все блокировки IP через Telegram (/unban)")
		_ = b.sendMessage(chatID, "🔓 <b>Все блокировки IP сброшены.</b> Вы можете повторить ввод PIN-кода в веб-интерфейсе.", b.mainKeyboard())

	case cleanLower == "/screen" || strings.Contains(cleanLower, "скрин"):
		_ = b.sendMessage(chatID, "📸 <i>Делаю снимок экрана...</i>", nil)
		imgData, err := captureScreenshotJPEG()
		if err != nil {
			_ = b.sendMessage(chatID, fmt.Sprintf("❌ Ошибка захвата экрана: %s\n<i>(Возможно, экран Windows заблокирован)</i>", html.EscapeString(err.Error())), b.mainKeyboard())
			return
		}
		caption := fmt.Sprintf("🖥 Снимок экрана (%s)", time.Now().Format("15:04:05"))
		if err := b.sendPhoto(chatID, imgData, caption); err != nil {
			_ = b.sendMessage(chatID, fmt.Sprintf("❌ Ошибка отправки фото в Telegram: %s", html.EscapeString(err.Error())), b.mainKeyboard())
		}

	case cleanLower == "/status" || strings.Contains(cleanLower, "статус"):
		uptime := time.Since(b.startTime).Round(time.Second)
		activeClients := broadcaster.GetActiveClientsCount()

		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		memUsageMB := float64(m.Alloc) / 1024 / 1024

		lanLine := ""
		if lan := b.GetLANURL(); lan != "" {
			lanLine += fmt.Sprintf("\n🏠 <b>LAN (HTTP):</b> %s", html.EscapeString(lan))
		}
		if lanHTTPS := b.GetLANHTTPSURL(); lanHTTPS != "" {
			lanLine += fmt.Sprintf("\n🔒 <b>LAN (HTTPS):</b> %s", html.EscapeString(lanHTTPS))
		}

		curtainStatus := "Включен (активен)"
		sActive, iActive := GetCurtainState()
		if sActive && iActive {
			curtainStatus = "Эко-сон (монитор затемнен, ввод заблокирован)"
		} else if sActive {
			curtainStatus = "Шторка экрана (монитор затемнен, ввод активен)"
		} else if iActive {
			curtainStatus = "Блокировка ввода (клавиатура и мышь заблокированы)"
		}

		statusMsg := fmt.Sprintf(
			"📊 <b>Статус сервера DeskRemote</b>\n\n"+
				"⏱ <b>Время работы:</b> %s\n"+
				"🖥 <b>Экран:</b> %s\n"+
				"👥 <b>Активных клиентов WebRTC:</b> %d\n"+
				"🧠 <b>Память (RAM):</b> %.1f МБ\n"+
				"🔗 <b>Туннель:</b> %s%s",
			uptime, curtainStatus, activeClients, memUsageMB, html.EscapeString(b.GetURL()), lanLine,
		)
		_ = b.sendMessage(chatID, statusMsg, b.mainKeyboard())

	case cleanLower == "/lock" || strings.Contains(cleanLower, "заблокир"):
		logToFile("[TelegramBot] Блокировка экрана по команде из Telegram")
		procLockWorkStation.Call()
		_ = b.sendMessage(chatID, "🔒 <b>Экран Windows заблокирован.</b>\n<i>(Для возобновления удаленного просмотра потребуется ввести пароль/PIN на физическом ПК)</i>", b.mainKeyboard())

	case cleanLower == "/power" || (strings.Contains(cleanLower, "питан") && !strings.Contains(cleanLower, "выключ")):
		powerPrompt := "⚡ <b>Управление питанием компьютера:</b>\n\n" +
			"Выберите действие:"
		_ = b.sendMessage(chatID, powerPrompt, b.powerKeyboard())

	case cleanLower == "/curtain_on" || strings.Contains(cleanLower, "погрузить в сон") || strings.Contains(cleanLower, "эко-сон") || strings.Contains(cleanLower, "шторк"):
		logToFile("[TelegramBot] Погружение ПК в эко-сон (Curtain Mode)")
		_ = SetCurtainMode(true)
		if globalSessionMgr != nil && globalSessionMgr.IsConnected() {
			_ = globalSessionMgr.SendCurtain(true)
		}
		reply := "🕶️ <b>Компьютер переведен в эко-сон (Curtain Mode):</b>\n\n" +
			"• 🖥 <b>Физические мониторы:</b> Погашены (энергосбережение DPMS)\n" +
			"• ⌨️ <b>Локальный ввод:</b> Мышь и клавиатура за столом заблокированы\n" +
			"• ⚡ <b>Потребление:</b> GPU и CPU сбросили частоты\n" +
			"• 🔗 <b>Удаленный доступ:</b> Активен! Вы можете подключаться и управлять с телефона.\n\n" +
			"<i>Чтобы включить мониторы обратно за столом, нажмите «⚡ Пробудить ПК».</i>"
		_ = b.sendMessage(chatID, reply, b.mainKeyboard())

	case cleanLower == "/curtain_off" || cleanLower == "/wake" || strings.Contains(cleanLower, "пробуд") || strings.Contains(cleanLower, "разбуд"):
		logToFile("[TelegramBot] Пробуждение ПК из Curtain Mode")
		_ = SetCurtainMode(false)
		if globalSessionMgr != nil && globalSessionMgr.IsConnected() {
			_ = globalSessionMgr.SendCurtain(false)
		}
		reply := "⚡ <b>Компьютер пробужден!</b>\n\n" +
			"• 🖥 Физические мониторы включены\n" +
			"• ⌨️ Локальный ввод за ПК разблокирован\n" +
			"• 🔗 Система готова к работе как за столом, так и удаленно."
		_ = b.sendMessage(chatID, reply, b.mainKeyboard())

	case cleanLower == "/sleep" || strings.Contains(cleanLower, "s3") || strings.Contains(cleanLower, "спящий"):
		logToFile("[TelegramBot] Запрос перехода в спящий режим (S3)")
		_ = b.sendMessage(chatID, "💤 <b>Перевод компьютера в спящий режим (Sleep S3)...</b>\n\n<i>Для пробуждения используйте Wake-on-LAN через ваш роутер (команда /wol_info) или нажмите кнопку питания на системном блоке.</i>", b.mainKeyboard())
		go func() {
			time.Sleep(1500 * time.Millisecond)
			procSetSuspendState.Call(0, 0, 0)
		}()

	case cleanLower == "/wol" || cleanLower == "/wol_info" || strings.Contains(cleanLower, "wol"):
		info := GetPrimaryAdapterInfo()
		reply := "🔌 <b>Параметры для Wake-on-LAN (WoL):</b>\n\n" +
			fmt.Sprintf("• <b>Сетевой адаптер:</b> %s\n", html.EscapeString(info.Name)) +
			fmt.Sprintf("• <b>MAC-адрес:</b> <code>%s</code>\n", html.EscapeString(info.MACAddress)) +
			fmt.Sprintf("• <b>Локальный IP:</b> <code>%s</code>\n", html.EscapeString(info.IPAddress)) +
			"• <b>Порт WoL:</b> <code>9</code> (UDP Broadcast)\n\n" +
			"💡 <i>Вставьте этот MAC-адрес в настройки вашего роутера (Keenetic, ASUS, OpenWrt), чтобы включать компьютер удаленно из любой точки мира через приложение роутера!</i>"
		_ = b.sendMessage(chatID, reply, b.powerKeyboard())

	case cleanLower == "/shutdown" || strings.Contains(cleanLower, "выключ"):
		cmd := exec.Command("shutdown", "/s", "/t", "30", "/c", "Выключение по запросу через DeskRemote Telegram Bot")
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		_ = cmd.Run()
		_ = b.sendMessage(chatID, "⚠️ <b>Компьютер выключится через 30 секунд!</b>\nЕсли передумали, нажмите «❌ Отменить выключение».", b.powerKeyboard())

	case cleanLower == "/reboot" || strings.Contains(cleanLower, "перезагруз"):
		cmd := exec.Command("shutdown", "/r", "/t", "30", "/c", "Перезагрузка по запросу через DeskRemote Telegram Bot")
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		_ = cmd.Run()
		_ = b.sendMessage(chatID, "🔄 <b>Компьютер перезагрузится через 30 секунд!</b>\nЕсли передумали, нажмите «❌ Отменить выключение».", b.powerKeyboard())

	case cleanLower == "/abort" || strings.Contains(cleanLower, "отмен"):
		cmd := exec.Command("shutdown", "/a")
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		_ = cmd.Run()
		_ = b.sendMessage(chatID, "✅ <b>Запланированное выключение/перезагрузка отменены.</b>", b.mainKeyboard())

	default:
		_ = b.sendMessage(chatID, "❓ Неизвестная команда. Выберите действие на клавиатуре:", b.mainKeyboard())
	}
}

func (b *TelegramBot) sendMessage(chatID int64, text string, replyMarkup any) error {
	payload := map[string]any{
		"chat_id":    chatID,
		"text":       text,
		"parse_mode": "HTML",
	}
	if replyMarkup != nil {
		payload["reply_markup"] = replyMarkup
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	reqURL := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", b.token)
	req, err := http.NewRequestWithContext(b.ctx, "POST", reqURL, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

func (b *TelegramBot) sendPhoto(chatID int64, photoData []byte, caption string) error {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	_ = writer.WriteField("chat_id", strconv.FormatInt(chatID, 10))
	if caption != "" {
		_ = writer.WriteField("caption", caption)
	}

	part, err := writer.CreateFormFile("photo", "screenshot.jpg")
	if err != nil {
		return err
	}
	if _, err := io.Copy(part, bytes.NewReader(photoData)); err != nil {
		return err
	}
	_ = writer.Close()

	reqURL := fmt.Sprintf("https://api.telegram.org/bot%s/sendPhoto", b.token)
	req, err := http.NewRequestWithContext(b.ctx, "POST", reqURL, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// captureScreenshotJPEG captures a high-quality single frame of the Windows desktop using FFmpeg.
func captureScreenshotJPEG() ([]byte, error) {
	ffmpegPath := getFFmpegPath()
	if !fileExists(ffmpegPath) {
		return nil, fmt.Errorf("ffmpeg.exe не найден (%s)", ffmpegPath)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()

	tempPath := filepath.Join(os.TempDir(), fmt.Sprintf("deskremote_snap_%d.jpg", time.Now().UnixNano()))
	defer os.Remove(tempPath)

	cmd := exec.CommandContext(ctx, ffmpegPath,
		"-hide_banner",
		"-loglevel", "error",
		"-f", "gdigrab",
		"-draw_mouse", "1",
		"-i", "desktop",
		"-vframes", "1",
		"-q:v", "3",
		"-y",
		tempPath,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ошибка выполнения ffmpeg: %w", err)
	}

	data, err := os.ReadFile(tempPath)
	if err != nil {
		return nil, fmt.Errorf("ошибка чтения скриншота: %w", err)
	}
	return data, nil
}
