package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/oggreader"
	"golang.org/x/sys/windows"
)

var (
	hasWorkerAudioHook atomic.Bool
	workerAudioHookMu  sync.RWMutex
	workerAudioHook    func(data []byte, duration time.Duration)
)

// SetWorkerAudioHook registers a callback invoked whenever AudioBroadcaster emits an audio sample.
func SetWorkerAudioHook(fn func(data []byte, duration time.Duration)) {
	workerAudioHookMu.Lock()
	workerAudioHook = fn
	hasWorkerAudioHook.Store(fn != nil)
	workerAudioHookMu.Unlock()
}

// AudioBroadcaster implements a thread-safe singleton audio capture and distribution service.
// It captures Windows system audio via DirectShow, encodes with Opus, and broadcasts to clients.
type AudioBroadcaster struct {
	mu             sync.Mutex
	tracks         map[*webrtc.TrackLocalStaticSample]struct{}
	cachedTracks   []*webrtc.TrackLocalStaticSample
	atomicTracks   atomic.Pointer[[]*webrtc.TrackLocalStaticSample]
	running        bool
	generation     int
	cancelFunc     context.CancelFunc
	idleTimer      *time.Timer
	cmd            *exec.Cmd
	stdin          io.WriteCloser
	externalSource bool
}

var audioBroadcaster = &AudioBroadcaster{
	tracks: make(map[*webrtc.TrackLocalStaticSample]struct{}),
}

// RegisterTrack adds a track to receive audio frames and starts FFmpeg if needed.
func (b *AudioBroadcaster) RegisterTrack(track *webrtc.TrackLocalStaticSample) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
	}

	if b.externalSource {
		b.tracks[track] = struct{}{}
		b.updateCachedTracksLocked()
		logToFile(fmt.Sprintf("[AudioBroadcaster] Аудиотрек зарегистрирован (внешний источник, всего: %d)", len(b.tracks)))
		return
	}

	b.tracks[track] = struct{}{}
	b.updateCachedTracksLocked()
	logToFile(fmt.Sprintf("[AudioBroadcaster] Аудиотрек зарегистрирован (всего активных: %d)", len(b.tracks)))

	if !b.running {
		b.generation++
		gen := b.generation
		ctx, cancel := context.WithCancel(context.Background())
		b.cancelFunc = cancel
		b.running = true
		go b.captureLoop(ctx, gen)
	}
}

// UnregisterTrack removes a track from receiving audio frames.
func (b *AudioBroadcaster) UnregisterTrack(track *webrtc.TrackLocalStaticSample) {
	b.mu.Lock()
	defer b.mu.Unlock()

	delete(b.tracks, track)
	b.updateCachedTracksLocked()
	logToFile(fmt.Sprintf("[AudioBroadcaster] Аудиотрек отключен (осталось активных: %d)", len(b.tracks)))

	if b.externalSource {
		return
	}

	if len(b.tracks) == 0 && b.running {
		if b.idleTimer != nil {
			b.idleTimer.Stop()
		}
		b.idleTimer = time.AfterFunc(3*time.Second, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if len(b.tracks) == 0 && b.running {
				logToFile("[AudioBroadcaster] Нет активных клиентов более 3 секунд. Остановка аудиозахвата...")
				b.stopInternal()
			}
		})
	}
}

// Stop terminates the audio capture process immediately.
func (b *AudioBroadcaster) Stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopInternal()
}

func (b *AudioBroadcaster) updateCachedTracksLocked() {
	if len(b.tracks) == 0 {
		b.cachedTracks = nil
		b.atomicTracks.Store(nil)
		return
	}
	tracks := make([]*webrtc.TrackLocalStaticSample, 0, len(b.tracks))
	for t := range b.tracks {
		tracks = append(tracks, t)
	}
	b.cachedTracks = tracks
	b.atomicTracks.Store(&tracks)
}

func (b *AudioBroadcaster) stopInternal() {
	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
	}
	if b.cancelFunc != nil {
		b.cancelFunc()
		b.cancelFunc = nil
	}
	gracefulKill(b.cmd, b.stdin)
	b.running = false
	b.cmd = nil
	b.stdin = nil
	b.tracks = make(map[*webrtc.TrackLocalStaticSample]struct{})
	b.cachedTracks = nil
	b.atomicTracks.Store(nil)
	logToFile("[AudioBroadcaster] Захват аудио полностью остановлен")
}

// SetExternalSource toggles whether AudioBroadcaster receives frames externally (Worker IPC).
func (b *AudioBroadcaster) SetExternalSource(ext bool) {
	b.mu.Lock()
	b.externalSource = ext
	b.mu.Unlock()
}

// BroadcastExternalSample pushes an audio sample from an external source (Worker IPC) to all connected WebRTC tracks.
func (b *AudioBroadcaster) BroadcastExternalSample(sample media.Sample) {
	b.broadcastSample(sample)
}

// StartWorkerCapture starts the audio capture loop for the interactive session worker.
func (b *AudioBroadcaster) StartWorkerCapture(ctx context.Context) {
	b.mu.Lock()
	if !b.running {
		b.generation++
		gen := b.generation
		b.cancelFunc = func() {}
		b.running = true
		go b.captureLoop(ctx, gen)
	}
	b.mu.Unlock()
}

func (b *AudioBroadcaster) broadcastSample(sample media.Sample) {
	if hasWorkerAudioHook.Load() {
		workerAudioHookMu.RLock()
		aHook := workerAudioHook
		workerAudioHookMu.RUnlock()
		if aHook != nil {
			aHook(sample.Data, sample.Duration)
		}
	}

	tracksPtr := b.atomicTracks.Load()
	if tracksPtr == nil {
		return
	}
	for _, track := range *tracksPtr {
		_ = track.WriteSample(sample)
	}
}

// detectAudioDevice finds the best DirectShow audio device name or alternative ID.
func detectAudioDevice(ffmpegPath string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", "-list_devices", "true", "-f", "dshow", "-i", "dummy")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	_ = cmd.Run()

	scanner := bufio.NewScanner(&stderr)
	var devices []string
	var altNames []string

	reName := regexp.MustCompile(`"([^"]+)"\s+\(audio\)`)
	reAlt := regexp.MustCompile(`Alternative name "(@device_[^"]+)"`)

	for scanner.Scan() {
		line := scanner.Text()
		if m := reName.FindStringSubmatch(line); len(m) > 1 {
			devices = append(devices, m[1])
		}
		if m := reAlt.FindStringSubmatch(line); len(m) > 1 {
			altNames = append(altNames, m[1])
		}
	}

	if len(altNames) > 0 {
		logToFile(fmt.Sprintf("[Audio] Найдено аудиоустройство DirectShow (ID: %s)", altNames[0]))
		return altNames[0]
	}
	if len(devices) > 0 {
		logToFile(fmt.Sprintf("[Audio] Найдено аудиоустройство DirectShow: %s", devices[0]))
		return devices[0]
	}

	logToFile("[Audio] Звуковые устройства DirectShow не обнаружены")
	return ""
}

func (b *AudioBroadcaster) captureLoop(ctx context.Context, gen int) {
	defer func() {
		b.mu.Lock()
		if b.generation == gen {
			b.running = false
			b.cmd = nil
			b.cancelFunc = nil
		}
		b.mu.Unlock()
	}()

	for {
		if ctx.Err() != nil {
			return
		}

		workerAudioHookMu.RLock()
		hasHook := workerAudioHook != nil
		workerAudioHookMu.RUnlock()

		b.mu.Lock()
		if (len(b.tracks) == 0 && !hasHook) || b.generation != gen {
			b.mu.Unlock()
			return
		}
		b.mu.Unlock()

		err := b.runAudioSession(ctx, gen)
		if ctx.Err() != nil {
			return
		}

		b.mu.Lock()
		if (len(b.tracks) == 0 && !hasHook) || b.generation != gen {
			b.mu.Unlock()
			return
		}
		b.mu.Unlock()

		logToFile(fmt.Sprintf("[Audio] Сессия аудио завершилась (%v), повтор через 2 секунды...", err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (b *AudioBroadcaster) runAudioSession(ctx context.Context, gen int) error {
	ffmpegPath := getFFmpegPath()
	var cmd *exec.Cmd
	var wasapiCancel context.CancelFunc
	var wasapiWG sync.WaitGroup

	wasapiFormat, wasapiErr := GetWASAPIDefaultFormat()
	if wasapiErr == nil && wasapiFormat != nil && wasapiFormat.SampleRate > 0 && wasapiFormat.Channels > 0 {
		logToFile(fmt.Sprintf("[Audio] Инициализация нативного WASAPI Loopback захвата (%d Hz, %d ch, %d-bit)...",
			wasapiFormat.SampleRate, wasapiFormat.Channels, wasapiFormat.BitsPerSample))
		cmd = exec.CommandContext(ctx, ffmpegPath,
			"-hide_banner",
			"-f", "f32le",
			"-ar", fmt.Sprintf("%d", wasapiFormat.SampleRate),
			"-ac", fmt.Sprintf("%d", wasapiFormat.Channels),
			"-i", "pipe:0",
			"-vn",
			"-c:a", "libopus",
			"-b:a", "64k",
			"-vbr", "on",
			"-application", "lowdelay",
			"-frame_duration", "20",
			"-page_duration", "20000",
			"-f", "ogg", "pipe:1",
		)
	} else {
		// Fallback to DirectShow
		audioDevice := detectAudioDevice(ffmpegPath)
		if audioDevice == "" {
			logToFile("[Audio] Аудиозахват пропущен: ни WASAPI, ни DirectShow аудиоустройства не найдены")
			return fmt.Errorf("аудиоустройство не найдено")
		}
		logToFile(fmt.Sprintf("[Audio] Запуск DirectShow захвата звука (%s -> Opus 64k)...", audioDevice))
		cmd = exec.CommandContext(ctx, ffmpegPath,
			"-hide_banner",
			"-f", "dshow",
			"-i", "audio="+audioDevice,
			"-vn",
			"-c:a", "libopus",
			"-b:a", "64k",
			"-vbr", "on",
			"-application", "lowdelay",
			"-frame_duration", "20",
			"-page_duration", "20000",
			"-f", "ogg", "pipe:1",
		)
	}

	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW | windows.ABOVE_NORMAL_PRIORITY_CLASS,
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		logToFile(fmt.Sprintf("[Audio] Ошибка создания stdin пайпа: %v", err))
		return err
	}

	if wasapiFormat != nil {
		wasapiCtx, cancel := context.WithCancel(ctx)
		wasapiCancel = cancel
		defer func() {
			wasapiCancel()
			wasapiWG.Wait()
		}()
		if err := StartWASAPILoopbackCapturer(wasapiCtx, stdin, &wasapiWG); err != nil {
			logToFile(fmt.Sprintf("[Audio] Сбой старта WASAPI capturer: %v", err))
		}
	}

	b.mu.Lock()
	b.cmd = cmd
	b.stdin = stdin
	b.mu.Unlock()

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		logToFile(fmt.Sprintf("[Audio] Ошибка создания stdout пайпа: %v", err))
		return err
	}

	stderr, _ := cmd.StderrPipe()
	if stderr != nil {
		go func() {
			scanner := bufio.NewScanner(stderr)
			for scanner.Scan() {
				line := decodeConsoleOutput(scanner.Bytes())
				if len(line) > 0 {
					logToFile("[ffmpeg-audio] " + line)
				}
			}
		}()
	}

	if err := cmd.Start(); err != nil {
		logToFile(fmt.Sprintf("[Audio] Не удалось запустить ffmpeg для аудио: %v", err))
		return err
	}
	_ = assignProcessToJob(cmd.Process)

	defer func() {
		if stdout != nil {
			_ = stdout.Close()
		}
		if stderr != nil {
			_ = stderr.Close()
		}
		if cmd != nil && cmd.Process != nil {
			b.mu.Lock()
			currentStdin := b.stdin
			b.mu.Unlock()
			if currentStdin != nil {
				go func() {
					io.WriteString(currentStdin, "q")
					currentStdin.Close()
				}()
			}
			done := make(chan struct{})
			go func() {
				_ = cmd.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		}
		b.mu.Lock()
		if b.generation == gen {
			b.cmd = nil
			b.stdin = nil
		}
		b.mu.Unlock()
	}()

	ogg, _, err := oggreader.NewWith(stdout)
	if err != nil {
		logToFile(fmt.Sprintf("[Audio] Ошибка Ogg парсера: %v", err))
		return err
	}
	logToFile("[Audio] Opus аудиопоток успешно инициализирован")

	var lastGranule uint64
	firstPage := true
	for {
		if ctx.Err() != nil {
			logToFile("[Audio] Захват аудио завершен по контексту")
			return nil
		}

		pageData, pageHeader, err := ogg.ParseNextPage()
		if err != nil {
			if errors.Is(err, io.EOF) {
				logToFile("[Audio] Аудиопоток завершен (EOF)")
			} else if ctx.Err() == nil {
				logToFile(fmt.Sprintf("[Audio] Ошибка чтения страницы Ogg: %v", err))
			}
			return err
		}

		if len(pageData) >= 8 {
			magic := string(pageData[:8])
			if magic == "OpusHead" || magic == "OpusTags" {
				continue
			}
		}

		sampleDuration := 20 * time.Millisecond
		if firstPage {
			// Skip duration calculation on the first page to avoid
			// a huge duration from initial GranulePosition offset.
			firstPage = false
		} else {
			sampleCount := float64(pageHeader.GranulePosition - lastGranule)
			if sampleCount > 0 {
				sampleDuration = time.Duration((sampleCount/48000.0)*1000) * time.Millisecond
			}
		}
		lastGranule = pageHeader.GranulePosition

		b.broadcastSample(media.Sample{
			Data:     pageData,
			Duration: sampleDuration,
		})
	}
}
