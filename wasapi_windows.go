package main

import (
	"context"
	"fmt"
	"io"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modOle32             = windows.NewLazySystemDLL("ole32.dll")
	procCoInitializeEx   = modOle32.NewProc("CoInitializeEx")
	procCoUninitialize   = modOle32.NewProc("CoUninitialize")
	procCoCreateInstance = modOle32.NewProc("CoCreateInstance")
	procCoTaskMemFree    = modOle32.NewProc("CoTaskMemFree")
)

type comGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	clsidMMDeviceEnumerator = comGUID{0xBCDE0395, 0xE52F, 0x467C, [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidIMMDeviceEnumerator  = comGUID{0xA95664D2, 0x9614, 0x4F35, [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidIAudioClient         = comGUID{0x1CB9AD4C, 0xDBFA, 0x4C32, [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	iidIAudioCaptureClient  = comGUID{0xC8ADBD64, 0xE71E, 0x48A0, [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
)

const (
	comCLSCTX_ALL              = 23
	comCOINIT_MULTITHREADED    = 0x0
	comERender                 = 0
	comEConsole                = 0
	audclntShareModeShared     = 0
	audclntStreamFlagsLoopback = 0x00020000
	audclntBufferFlagsSilent   = 0x2
)

type waveFormatEx struct {
	WFormatTag      uint16
	NChannels       uint16
	NSamplesPerSec  uint32
	NAvgBytesPerSec uint32
	NBlockAlign     uint16
	WBitsPerSample  uint16
	CbSize          uint16
}

type comVtbl *[1024]uintptr

// comCall executes a method from an interface vtable in a GC-safe manner.
func comCall(obj unsafe.Pointer, index int, args ...uintptr) uintptr {
	if obj == nil {
		return 0x80004003 // E_POINTER
	}
	vtable := *(*comVtbl)(obj)
	method := vtable[index]
	var buf [8]uintptr
	buf[0] = uintptr(obj)
	n := copy(buf[1:], args)
	r1, _, _ := syscall.SyscallN(method, buf[:1+n]...)
	return r1
}

// WASAPIAudioFormat describes the native playback stream format.
type WASAPIAudioFormat struct {
	Channels      int
	SampleRate    int
	BitsPerSample int
	BlockAlign    int
}

// GetWASAPIDefaultFormat queries the default playback endpoint format (e.g. 48000Hz, 2ch, 32-bit float).
func GetWASAPIDefaultFormat() (*WASAPIAudioFormat, error) {
	r, _, _ := procCoInitializeEx.Call(0, uintptr(comCOINIT_MULTITHREADED))
	defer procCoUninitialize.Call()
	if int32(r) < 0 && r != 0x80010106 {
		return nil, fmt.Errorf("CoInitializeEx failed: 0x%x", r)
	}

	var enumerator unsafe.Pointer
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)),
		0,
		uintptr(comCLSCTX_ALL),
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)),
		uintptr(unsafe.Pointer(&enumerator)),
	)
	if int32(hr) < 0 || enumerator == nil {
		return nil, fmt.Errorf("CoCreateInstance MMDeviceEnumerator failed: 0x%x", hr)
	}
	defer comCall(enumerator, 2) // Release

	var device unsafe.Pointer
	hr = comCall(enumerator, 4, uintptr(comERender), uintptr(comEConsole), uintptr(unsafe.Pointer(&device)))
	if int32(hr) < 0 || device == nil {
		return nil, fmt.Errorf("GetDefaultAudioEndpoint failed: 0x%x", hr)
	}
	defer comCall(device, 2) // Release

	var audioClient unsafe.Pointer
	hr = comCall(device, 3,
		uintptr(unsafe.Pointer(&iidIAudioClient)),
		uintptr(comCLSCTX_ALL),
		0,
		uintptr(unsafe.Pointer(&audioClient)),
	)
	if int32(hr) < 0 || audioClient == nil {
		return nil, fmt.Errorf("Activate IAudioClient failed: 0x%x", hr)
	}
	defer comCall(audioClient, 2) // Release

	var pwfx *waveFormatEx
	hr = comCall(audioClient, 8, uintptr(unsafe.Pointer(&pwfx)))
	if int32(hr) < 0 || pwfx == nil {
		return nil, fmt.Errorf("GetMixFormat failed: 0x%x", hr)
	}
	defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(pwfx)))

	return &WASAPIAudioFormat{
		Channels:      int(pwfx.NChannels),
		SampleRate:    int(pwfx.NSamplesPerSec),
		BitsPerSample: int(pwfx.WBitsPerSample),
		BlockAlign:    int(pwfx.NBlockAlign),
	}, nil
}

// StartWASAPILoopbackCapturer starts capturing default speaker output and piping raw PCM to writer.
func StartWASAPILoopbackCapturer(ctx context.Context, writer io.Writer, wg *sync.WaitGroup) error {
	format, err := GetWASAPIDefaultFormat()
	if err != nil {
		return err
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() {
			if r := recover(); r != nil {
				logToFile(fmt.Sprintf("[WASAPI] Паника в потоке захвата звука: %v", r))
			}
		}()

		r, _, _ := procCoInitializeEx.Call(0, uintptr(comCOINIT_MULTITHREADED))
		defer procCoUninitialize.Call()
		if int32(r) < 0 && r != 0x80010106 {
			logToFile(fmt.Sprintf("[WASAPI] CoInitializeEx failed in capture goroutine: 0x%x", r))
			return
		}

		var enumerator unsafe.Pointer
		hr, _, _ := procCoCreateInstance.Call(
			uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)),
			0,
			uintptr(comCLSCTX_ALL),
			uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)),
			uintptr(unsafe.Pointer(&enumerator)),
		)
		if int32(hr) < 0 || enumerator == nil {
			logToFile(fmt.Sprintf("[WASAPI] Ошибка создания MMDeviceEnumerator: 0x%x", hr))
			return
		}
		defer comCall(enumerator, 2)

		var device unsafe.Pointer
		hr = comCall(enumerator, 4, uintptr(comERender), uintptr(comEConsole), uintptr(unsafe.Pointer(&device)))
		if int32(hr) < 0 || device == nil {
			logToFile(fmt.Sprintf("[WASAPI] Ошибка получения устройства воспроизведения по умолчанию: 0x%x", hr))
			return
		}
		defer comCall(device, 2)

		var audioClient unsafe.Pointer
		hr = comCall(device, 3,
			uintptr(unsafe.Pointer(&iidIAudioClient)),
			uintptr(comCLSCTX_ALL),
			0,
			uintptr(unsafe.Pointer(&audioClient)),
		)
		if int32(hr) < 0 || audioClient == nil {
			logToFile(fmt.Sprintf("[WASAPI] Ошибка активации IAudioClient: 0x%x", hr))
			return
		}
		defer comCall(audioClient, 2)

		var pwfx *waveFormatEx
		hr = comCall(audioClient, 8, uintptr(unsafe.Pointer(&pwfx)))
		if int32(hr) < 0 || pwfx == nil {
			logToFile(fmt.Sprintf("[WASAPI] Ошибка GetMixFormat: 0x%x", hr))
			return
		}
		defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(pwfx)))

		// 100ms buffer for ultra-low latency loopback
		hnsBufferDuration := uintptr(1000000) // 100ms (100 * 10000)
		hr = comCall(audioClient, 3,
			uintptr(audclntShareModeShared),
			uintptr(audclntStreamFlagsLoopback),
			hnsBufferDuration,
			0,
			uintptr(unsafe.Pointer(pwfx)),
			0,
		)
		if int32(hr) < 0 {
			logToFile(fmt.Sprintf("[WASAPI] Ошибка инициализации loopback: 0x%x", hr))
			return
		}

		var captureClient unsafe.Pointer
		hr = comCall(audioClient, 14,
			uintptr(unsafe.Pointer(&iidIAudioCaptureClient)),
			uintptr(unsafe.Pointer(&captureClient)),
		)
		if int32(hr) < 0 || captureClient == nil {
			logToFile(fmt.Sprintf("[WASAPI] Ошибка получения IAudioCaptureClient: 0x%x", hr))
			return
		}
		defer comCall(captureClient, 2)

		hr = comCall(audioClient, 10) // Start
		if int32(hr) < 0 {
			logToFile(fmt.Sprintf("[WASAPI] Ошибка запуска аудиоклиента: 0x%x", hr))
			return
		}
		defer comCall(audioClient, 11) // Stop

		logToFile(fmt.Sprintf("[WASAPI] Аппаратный захват звука активен: %d Hz, %d ch, %d-bit",
			format.SampleRate, format.Channels, format.BitsPerSample))

		// 10ms of silence buffer when output is silent
		silenceFrames := format.SampleRate / 100 // 10ms worth of frames
		silenceBytes := silenceFrames * format.BlockAlign
		silenceBuf := make([]byte, silenceBytes)

		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}

			for {
				var data *byte
				var numFramesRead uint32
				var flags uint32
				// IAudioCaptureClient::GetBuffer(&data, &numFramesRead, &flags, nil, nil) -> index 3
				hr = comCall(captureClient, 3,
					uintptr(unsafe.Pointer(&data)),
					uintptr(unsafe.Pointer(&numFramesRead)),
					uintptr(unsafe.Pointer(&flags)),
					0,
					0,
				)
				if int32(hr) < 0 || numFramesRead == 0 {
					break
				}

				byteLen := int(numFramesRead) * format.BlockAlign
				if (flags & audclntBufferFlagsSilent) != 0 {
					// Audio is silent: write exact byteLen silence bytes in chunks so Opus encoder clock remains in sync
					for written := 0; written < byteLen; {
						chunk := min(len(silenceBuf), byteLen-written)
						n, err := writer.Write(silenceBuf[:chunk])
						if err != nil {
							break
						}
						written += n
					}
				} else if data != nil {
					// Real audio PCM samples
					pcmSlice := unsafe.Slice(data, byteLen)
					_, _ = writer.Write(pcmSlice)
				}

				// IAudioCaptureClient::ReleaseBuffer(numFramesRead) -> index 4
				comCall(captureClient, 4, uintptr(numFramesRead))
			}
		}
	}()

	return nil
}
