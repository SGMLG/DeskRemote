//go:build windows

package main

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
	"golang.org/x/sys/windows"
)

const (
	mfVersion                = 0x00020070 // (MF_SDK_VERSION<<16)|MF_API_VERSION
	mfStartupLite            = 0x00000001
	mftEnumFlagHardware      = 0x00000004
	mftEnumFlagSortAndFilter = 0x00000040
	mftEnumHardwareOnlyFlags = mftEnumFlagHardware | mftEnumFlagSortAndFilter // 0x44

	mftMsgCommandFlush          = 0x00000000
	mftMsgCommandDrain          = 0x00000001
	mftMsgSetD3DManager         = 0x00000002
	mftMsgNotifyBeginStreaming  = 0x10000000
	mftMsgNotifyEndStreaming    = 0x10000001
	mftMsgNotifyEndOfStream     = 0x10000002
	mftMsgNotifyStartOfStream   = 0x10000003

	mftOutputStreamProvidesSamples uint32 = 0x00000100
	mfVideoInterlaceProgressive    uint32 = 2
	mfOutputDataBufferIncomplete   uint32 = 0x01000000

	meTransformUnknown        uint32 = 600
	meTransformNeedInput      uint32 = 601
	meTransformHaveOutput     uint32 = 602
	meTransformDrainComplete  uint32 = 603
	meTransformMarker         uint32 = 604

	mfEShutdown              uint32 = 0xC00D3E85
	mfETransformNeedMoreInp  uint32 = 0xC00D6D72
	mfETransformStreamChange uint32 = 0xC00D6D61
	mfENotAccepting          uint32 = 0xC00D36B5

	vtBool     uint16 = 11
	vtUI4      uint16 = 19
	variantTrue uint16 = 0xFFFF

	eAVEncCommonRateControlModeCBR uint32 = 0
	eAVEncH264VProfileMain         uint32 = 77
	eAVEncH265VProfileMain420_8    uint32 = 1

	mfMaxInFlightFrames = 4
)

var (
	modMFPlat                         = windows.NewLazySystemDLL("mfplat.dll")
	procMFStartup                     = modMFPlat.NewProc("MFStartup")
	procMFShutdown                    = modMFPlat.NewProc("MFShutdown")
	procMFTEnumEx                     = modMFPlat.NewProc("MFTEnumEx")
	procMFCreateMediaType             = modMFPlat.NewProc("MFCreateMediaType")
	procMFCreateSample                = modMFPlat.NewProc("MFCreateSample")
	procMFCreateMemoryBuffer          = modMFPlat.NewProc("MFCreateMemoryBuffer")
	procMFCreateDXGIDeviceManager     = modMFPlat.NewProc("MFCreateDXGIDeviceManager")
	procMFCreateDXGISurfaceBuffer     = modMFPlat.NewProc("MFCreateDXGISurfaceBuffer")
)

var (
	mfCategoryVideoEncoder = comGUID{0xF79EAC7D, 0xE545, 0x4387, [8]byte{0xBD, 0xEE, 0xD6, 0x47, 0xD7, 0xBD, 0xE4, 0x2A}}
	mfMediaTypeVideo       = comGUID{0x73646976, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}
	mfVideoFormatNV12      = comGUID{0x3231564E, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}
	mfVideoFormatH264      = comGUID{0x34363248, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}
	mfVideoFormatHEVC      = comGUID{0x43564548, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}

	mfMTMajorType          = comGUID{0x48EBA18E, 0xF8C9, 0x4687, [8]byte{0xBF, 0x11, 0x0A, 0x74, 0xC9, 0xF9, 0x6A, 0x8F}}
	mfMTSubtype            = comGUID{0xF7E34C9A, 0x42E8, 0x4714, [8]byte{0xB7, 0x4B, 0xCB, 0x29, 0xD7, 0x2C, 0x35, 0xE5}}
	mfMTFrameSize          = comGUID{0x1652C33D, 0xD6B2, 0x4012, [8]byte{0xB8, 0x34, 0x72, 0x03, 0x08, 0x49, 0xA3, 0x7D}}
	mfMTFrameRate          = comGUID{0xC459A2E8, 0x3D2C, 0x4E44, [8]byte{0xB1, 0x32, 0xFE, 0xE5, 0x15, 0x6C, 0x7B, 0xB0}}
	mfMTPixelAspectRatio   = comGUID{0xC6376A1E, 0x8D0A, 0x4027, [8]byte{0xBE, 0x45, 0x6D, 0x9A, 0x0A, 0xD3, 0x9B, 0xB6}}
	mfMTInterlaceMode      = comGUID{0xE2724BB8, 0xE676, 0x4806, [8]byte{0xB4, 0xB2, 0xA8, 0xD6, 0xEF, 0xB4, 0x4C, 0xCD}}
	mfMTAvgBitrate         = comGUID{0x20332624, 0xFB0D, 0x4D9E, [8]byte{0xBD, 0x0D, 0xCB, 0xF6, 0x78, 0x6C, 0x10, 0x2E}}
	mfMTMPEG2Profile       = comGUID{0xAD76A80B, 0x2D5C, 0x4E0B, [8]byte{0xB3, 0x75, 0x64, 0xE5, 0x20, 0x13, 0x70, 0x36}}

	mfTransformFriendlyName = comGUID{0x314FFBAE, 0x5B41, 0x4C95, [8]byte{0x9C, 0x19, 0x4E, 0x7D, 0x58, 0x6F, 0xAC, 0xE3}}
	mfTransformAsync        = comGUID{0xF81A699A, 0x649A, 0x497D, [8]byte{0x8C, 0x73, 0x29, 0xF8, 0xFE, 0xD6, 0xAD, 0x7A}}
	mfTransformAsyncUnlock  = comGUID{0xE5666D6B, 0x3422, 0x4EB6, [8]byte{0xA4, 0x21, 0xDA, 0x7D, 0xB1, 0xF8, 0xE2, 0x07}}
	mfSAD3D11Aware          = comGUID{0x206B4FC8, 0xFCF9, 0x4C51, [8]byte{0xAF, 0xE3, 0x97, 0x64, 0x36, 0x9E, 0x33, 0xA0}}
	mftEnumAdapterLuid      = comGUID{0x1D39518C, 0xE220, 0x4DA8, [8]byte{0xA0, 0x7F, 0xBA, 0x17, 0x25, 0x52, 0xD6, 0xB1}}

	iidIMFTransform          = comGUID{0xBF94C121, 0x5B05, 0x4E6F, [8]byte{0x80, 0x00, 0xBA, 0x59, 0x89, 0x61, 0x41, 0x4D}}
	iidIMFActivate           = comGUID{0x7FEE9E9A, 0x4A89, 0x47A6, [8]byte{0x89, 0x9C, 0xB6, 0xA5, 0x3A, 0x70, 0xFB, 0x67}}
	iidIMFMediaEventGenerator = comGUID{0x2CD0BD52, 0xBCD5, 0x4B89, [8]byte{0xB6, 0x2C, 0xEA, 0xDC, 0x0C, 0x03, 0x1E, 0x7D}}
	iidIMFShutdown           = comGUID{0x97EC2EA4, 0x0E42, 0x4937, [8]byte{0x97, 0xAC, 0x9D, 0x6D, 0x32, 0x88, 0x24, 0xE1}}
	iidICodecAPI             = comGUID{0x901DB4C7, 0x31CE, 0x41A2, [8]byte{0x85, 0xDC, 0x8F, 0xA0, 0xBF, 0x41, 0xB8, 0xDA}}
	iidIMF2DBuffer           = comGUID{0x7DC9D5F9, 0x9ED9, 0x44EC, [8]byte{0x9B, 0xBF, 0x06, 0x00, 0xBB, 0x58, 0x9F, 0xBB}}

	codecapiAVEncCommonLowLatency         = comGUID{0x9D3ECD55, 0x89E8, 0x490A, [8]byte{0x97, 0x0A, 0x0C, 0x95, 0x48, 0xD5, 0xA5, 0x6E}}
	codecapiAVEncCommonRateControlMode    = comGUID{0x1C0608E9, 0x370C, 0x4710, [8]byte{0x8A, 0x58, 0xCB, 0x61, 0x81, 0xC4, 0x24, 0x23}}
	codecapiAVEncCommonMeanBitRate        = comGUID{0xF7222374, 0x2144, 0x4815, [8]byte{0xB5, 0x50, 0xA3, 0x7F, 0x8E, 0x12, 0xEE, 0x52}}
	codecapiAVEncCommonMaxBitRate         = comGUID{0x9651EAE4, 0x39B9, 0x4EBF, [8]byte{0x85, 0xEF, 0xD7, 0xF4, 0x44, 0xEC, 0x74, 0x65}}
	codecapiAVEncMPVDefaultBPictureCount  = comGUID{0x8D390AAC, 0xDC5C, 0x4200, [8]byte{0xB5, 0x7F, 0x81, 0x4D, 0x04, 0xBA, 0xBA, 0xB2}}
	codecapiAVEncVideoMaxKeyframeDistance = comGUID{0x2987123A, 0xBA93, 0x4704, [8]byte{0xB4, 0x89, 0xEC, 0x3E, 0x5F, 0x6E, 0x0C, 0x51}}
	codecapiAVEncVideoForceKeyFrame       = comGUID{0x398C1B98, 0x8353, 0x475A, [8]byte{0x9E, 0xF2, 0x8F, 0x26, 0x5D, 0x26, 0x03, 0x45}}
	codecapiAVEncCommonBufferSize         = comGUID{0x0DB96574, 0xB6A4, 0x4C8B, [8]byte{0x81, 0x06, 0x37, 0x73, 0xDE, 0x03, 0x10, 0xCD}}
	codecapiAVEncCommonQualityVsSpeed     = comGUID{0x98332DF8, 0x03CD, 0x476B, [8]byte{0x89, 0xFA, 0x3F, 0x9E, 0x44, 0x2D, 0xEC, 0x9F}}
)

type mftRegisterTypeInfo struct {
	MajorType comGUID
	Subtype   comGUID
}

type mftOutputStreamInfo struct {
	DwFlags     uint32
	CbSize      uint32
	CbAlignment uint32
}

type mftOutputDataBuffer struct {
	DwStreamID uint32
	_          uint32
	PSample    unsafe.Pointer
	DwStatus   uint32
	_          uint32
	PEvents    unsafe.Pointer
}

// winVariant matches Windows VARIANT on amd64 (24 bytes).
type winVariant struct {
	VT        uint16
	Reserved1 uint16
	Reserved2 uint16
	Reserved3 uint16
	Val       uint64
	Pad       uint64
}

func makeVariantUI4(v uint32) winVariant {
	return winVariant{VT: vtUI4, Val: uint64(v)}
}

func makeVariantBool(b bool) winVariant {
	var raw uint16
	if b {
		raw = variantTrue
	}
	return winVariant{VT: vtBool, Val: uint64(raw)}
}

func packUint64Pair(hi, lo uint32) uint64 {
	return (uint64(hi) << 32) | uint64(lo)
}

var (
	mfRefMu    sync.Mutex
	mfRefCount int

	hwMFTProbeMu    sync.Mutex
	hwMFTProbeCache = make(map[string]bool)
)

func mfStartup() error {
	if err := procMFStartup.Find(); err != nil {
		return fmt.Errorf("mfplat.dll unavailable: %w", err)
	}
	mfRefMu.Lock()
	defer mfRefMu.Unlock()
	if mfRefCount == 0 {
		hr, _, _ := procMFStartup.Call(uintptr(mfVersion), uintptr(mfStartupLite))
		if !hrSucceeded(hr) {
			return hrError("MFStartup", hr)
		}
	}
	mfRefCount++
	return nil
}

func mfShutdown() {
	mfRefMu.Lock()
	defer mfRefMu.Unlock()
	if mfRefCount <= 0 {
		return
	}
	mfRefCount--
	if mfRefCount == 0 && procMFShutdown.Find() == nil {
		procMFShutdown.Call()
	}
}

func codecMFSubtype(codec string) comGUID {
	if strings.EqualFold(codec, "hevc") || strings.EqualFold(codec, "h265") {
		return mfVideoFormatHEVC
	}
	return mfVideoFormatH264
}

// hasNativeHardwareMFT probes Windows Media Foundation strictly with hardware-only flags (0x44)
// for a D3D11-capable NV12 -> H264/HEVC encoder MFT. Results are cached for the process lifetime.
func hasNativeHardwareMFT(codec string) bool {
	key := "h264"
	if strings.EqualFold(codec, "hevc") || strings.EqualFold(codec, "h265") {
		key = "hevc"
	}
	hwMFTProbeMu.Lock()
	if cached, ok := hwMFTProbeCache[key]; ok {
		hwMFTProbeMu.Unlock()
		return cached
	}
	hwMFTProbeMu.Unlock()

	ok := probeHardwareMFTAvailable(key)
	hwMFTProbeMu.Lock()
	hwMFTProbeCache[key] = ok
	hwMFTProbeMu.Unlock()
	return ok
}

func probeHardwareMFTAvailable(codec string) bool {
	if err := procMFTEnumEx.Find(); err != nil {
		return false
	}
	uninit, err := coInitMTA()
	if err == nil {
		defer uninit()
	}
	if err := mfStartup(); err != nil {
		return false
	}
	defer mfShutdown()

	inType := mftRegisterTypeInfo{MajorType: mfMediaTypeVideo, Subtype: mfVideoFormatNV12}
	outType := mftRegisterTypeInfo{MajorType: mfMediaTypeVideo, Subtype: codecMFSubtype(codec)}
	var ppActivate *unsafe.Pointer
	var count uint32
	hr, _, _ := procMFTEnumEx.Call(
		uintptr(unsafe.Pointer(&mfCategoryVideoEncoder)),
		uintptr(mftEnumHardwareOnlyFlags),
		uintptr(unsafe.Pointer(&inType)),
		uintptr(unsafe.Pointer(&outType)),
		uintptr(unsafe.Pointer(&ppActivate)),
		uintptr(unsafe.Pointer(&count)),
	)
	if !hrSucceeded(hr) || count == 0 || ppActivate == nil {
		return false
	}
	ptrs := unsafe.Slice(ppActivate, count)
	for _, p := range ptrs {
		comRelease(p)
	}
	procCoTaskMemFree.Call(uintptr(unsafe.Pointer(ppActivate)))
	return true
}

func mfAttrGetString(attr unsafe.Pointer, key *comGUID) string {
	var buf [256]uint16
	var gotLen uint32
	hr := comCall(attr, 12 /* GetString */, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&gotLen)))
	if !hrSucceeded(hr) || gotLen == 0 {
		return ""
	}
	return utf16FixedToString(buf[:])
}

// NativeMFConfig configures a Pure-Go Windows Media Foundation hardware video encoder.
type NativeMFConfig struct {
	D3D11Device    unsafe.Pointer
	AdapterLuid    uint64
	Codec          string // "h264" or "hevc"
	Width          int
	Height         int
	FPS            int
	BitrateKbps    int
	MaxrateKbps    int
	GOP            int
	VBVBufferKbps  int
	QualityVsSpeed uint32
	OnFrame        func(data []byte, isKeyFrame bool, encodeDur time.Duration)
	OnError        func(err error)
}

// NativeMFEncoder wraps an asynchronous D3D11-aware hardware IMFTransform (AMD/NVIDIA/Intel).
type NativeMFEncoder struct {
	cfg           NativeMFConfig
	friendlyName  string
	dxgiMgr       unsafe.Pointer
	resetToken    uint32
	activate      unsafe.Pointer
	mft           unsafe.Pointer
	evGen         unsafe.Pointer
	codecAPI      unsafe.Pointer
	shutdown      unsafe.Pointer
	outFlags      uint32
	outBufSize    uint32

	mu               sync.Mutex
	closed           bool
	stopping         atomic.Bool
	inFlight         atomic.Int32
	frameIdx         int64
	lastSubmitAt     time.Time
	eventLoopStarted bool
	needInputCh      chan struct{}
	eventDoneCh      chan struct{}
	drainDoneCh      chan struct{}
}

// NewNativeMFEncoder activates a D3D11-aware hardware MFT encoder matching the target codec and GPU adapter.
func NewNativeMFEncoder(cfg NativeMFConfig) (*NativeMFEncoder, error) {
	if cfg.D3D11Device == nil {
		return nil, fmt.Errorf("NewNativeMFEncoder: nil D3D11Device")
	}
	if cfg.FPS <= 0 {
		cfg.FPS = 60
	}
	if cfg.BitrateKbps <= 0 {
		cfg.BitrateKbps = 4000
	}
	if cfg.MaxrateKbps < cfg.BitrateKbps {
		cfg.MaxrateKbps = cfg.BitrateKbps * 5 / 4
	}
	if cfg.GOP <= 0 {
		cfg.GOP = cfg.FPS * 2
	}
	cfg.Width, cfg.Height = alignEvenDimensions(cfg.Width, cfg.Height)
	if strings.EqualFold(cfg.Codec, "hevc") || strings.EqualFold(cfg.Codec, "h265") {
		cfg.Codec = "hevc"
	} else {
		cfg.Codec = "h264"
	}

	if err := mfStartup(); err != nil {
		return nil, err
	}

	enc := &NativeMFEncoder{
		cfg:         cfg,
		needInputCh: make(chan struct{}, 8),
		eventDoneCh: make(chan struct{}),
		drainDoneCh: make(chan struct{}),
	}

	ok := false
	defer func() {
		if !ok {
			enc.Close()
		}
	}()

	// 1. Create DXGI device manager and bind D3D11Device.
	hr, _, _ := procMFCreateDXGIDeviceManager.Call(uintptr(unsafe.Pointer(&enc.resetToken)), uintptr(unsafe.Pointer(&enc.dxgiMgr)))
	if !hrSucceeded(hr) || enc.dxgiMgr == nil {
		return nil, hrError("MFCreateDXGIDeviceManager", hr)
	}
	hr = comCall(enc.dxgiMgr, 7 /* ResetDevice */, uintptr(cfg.D3D11Device), uintptr(enc.resetToken))
	if !hrSucceeded(hr) {
		return nil, hrError("IMFDXGIDeviceManager::ResetDevice", hr)
	}

	// 2. Enumerate strictly hardware MFTs (0x44) and activate first matching candidate.
	inType := mftRegisterTypeInfo{MajorType: mfMediaTypeVideo, Subtype: mfVideoFormatNV12}
	outType := mftRegisterTypeInfo{MajorType: mfMediaTypeVideo, Subtype: codecMFSubtype(cfg.Codec)}
	var ppActivate *unsafe.Pointer
	var count uint32
	hr, _, _ = procMFTEnumEx.Call(
		uintptr(unsafe.Pointer(&mfCategoryVideoEncoder)),
		uintptr(mftEnumHardwareOnlyFlags),
		uintptr(unsafe.Pointer(&inType)),
		uintptr(unsafe.Pointer(&outType)),
		uintptr(unsafe.Pointer(&ppActivate)),
		uintptr(unsafe.Pointer(&count)),
	)
	if !hrSucceeded(hr) || count == 0 || ppActivate == nil {
		return nil, fmt.Errorf("no hardware MFT found for %s", cfg.Codec)
	}
	rawActs := unsafe.Slice(ppActivate, count)
	acts := append([]unsafe.Pointer(nil), rawActs...)
	procCoTaskMemFree.Call(uintptr(unsafe.Pointer(ppActivate)))

	// Reorder candidates so matching AdapterLuid comes first when reported.
	selectedIdx := 0
	if cfg.AdapterLuid != 0 {
		for i, a := range acts {
			var actLuid uint64
			if hrSucceeded(comCall(a, 8 /* GetUINT64 */, uintptr(unsafe.Pointer(&mftEnumAdapterLuid)), uintptr(unsafe.Pointer(&actLuid)))) && actLuid == cfg.AdapterLuid {
				selectedIdx = i
				break
			}
		}
	}

	tryOrder := make([]int, 0, len(acts))
	tryOrder = append(tryOrder, selectedIdx)
	for i := range acts {
		if i != selectedIdx {
			tryOrder = append(tryOrder, i)
		}
	}

	var lastErr error
	for _, idx := range tryOrder {
		act := acts[idx]
		if err := enc.activateAndConfigureCandidate(act); err != nil {
			lastErr = err
			enc.resetCandidateHandles()
			continue
		}
		comAddRef(act)
		enc.activate = act
		break
	}
	for _, a := range acts {
		comRelease(a)
	}
	if enc.mft == nil {
		if lastErr == nil {
			lastErr = fmt.Errorf("failed to initialize hardware MFT for %s", cfg.Codec)
		}
		return nil, lastErr
	}

	// Start dedicated async event pump before emitting Begin/Start streaming.
	enc.eventLoopStarted = true
	go enc.eventLoop()

	if hr := comCall(enc.mft, 23 /* ProcessMessage */, uintptr(mftMsgNotifyBeginStreaming), 0); !hrSucceeded(hr) {
		return nil, hrError("MFT_MESSAGE_NOTIFY_BEGIN_STREAMING", hr)
	}
	if hr := comCall(enc.mft, 23 /* ProcessMessage */, uintptr(mftMsgNotifyStartOfStream), 0); !hrSucceeded(hr) {
		return nil, hrError("MFT_MESSAGE_NOTIFY_START_OF_STREAM", hr)
	}

	ok = true
	return enc, nil
}

func (e *NativeMFEncoder) resetCandidateHandles() {
	comRelease(e.shutdown)
	e.shutdown = nil
	comRelease(e.codecAPI)
	e.codecAPI = nil
	comRelease(e.evGen)
	e.evGen = nil
	comRelease(e.mft)
	e.mft = nil
}

func (e *NativeMFEncoder) activateAndConfigureCandidate(act unsafe.Pointer) error {
	var pMFT unsafe.Pointer
	hr := comCall(act, 33 /* IMFActivate::ActivateObject */, uintptr(unsafe.Pointer(&iidIMFTransform)), uintptr(unsafe.Pointer(&pMFT)))
	if !hrSucceeded(hr) || pMFT == nil {
		return hrError("ActivateObject", hr)
	}
	e.mft = pMFT
	e.friendlyName = mfAttrGetString(act, &mfTransformFriendlyName)
	if e.friendlyName == "" {
		e.friendlyName = "HW MFT (" + e.cfg.Codec + ")"
	}

	var attrs unsafe.Pointer
	hr = comCall(pMFT, 8 /* IMFTransform::GetAttributes */, uintptr(unsafe.Pointer(&attrs)))
	if !hrSucceeded(hr) || attrs == nil {
		return hrError("IMFTransform::GetAttributes", hr)
	}
	defer comRelease(attrs)

	var isAsync, d3d11Aware uint32
	comCall(attrs, 7 /* GetUINT32 */, uintptr(unsafe.Pointer(&mfTransformAsync)), uintptr(unsafe.Pointer(&isAsync)))
	if isAsync != 0 {
		hr = comCall(attrs, 21 /* SetUINT32 */, uintptr(unsafe.Pointer(&mfTransformAsyncUnlock)), 1)
		if !hrSucceeded(hr) {
			return hrError("SetUINT32(MF_TRANSFORM_ASYNC_UNLOCK)", hr)
		}
	}
	comCall(attrs, 7 /* GetUINT32 */, uintptr(unsafe.Pointer(&mfSAD3D11Aware)), uintptr(unsafe.Pointer(&d3d11Aware)))
	if d3d11Aware == 0 {
		return fmt.Errorf("MFT %s is not D3D11-aware", e.friendlyName)
	}

	evGen, err := comQueryInterface(pMFT, &iidIMFMediaEventGenerator)
	if err != nil {
		return fmt.Errorf("IMFMediaEventGenerator on %s: %w", e.friendlyName, err)
	}
	e.evGen = evGen
	if cAPI, err := comQueryInterface(pMFT, &iidICodecAPI); err == nil {
		e.codecAPI = cAPI
	}
	if sd, err := comQueryInterface(pMFT, &iidIMFShutdown); err == nil {
		e.shutdown = sd
	}

	// Bind DXGI Device Manager before configuring media types.
	hr = comCall(pMFT, 23 /* ProcessMessage */, uintptr(mftMsgSetD3DManager), uintptr(e.dxgiMgr))
	if !hrSucceeded(hr) {
		return hrError("MFT_MESSAGE_SET_D3D_MANAGER", hr)
	}

	// Configure low-latency CBR settings on ICodecAPI prior to SetOutputType/SetInputType.
	if e.codecAPI != nil {
		e.configureCodecAPILocked()
	}

	if err := e.configureOutputType(); err != nil {
		return err
	}
	if err := e.configureInputType(); err != nil {
		return err
	}
	// Re-apply ICodecAPI low-latency CBR settings after SetOutputType/SetInputType so driver defaults do not reset them.
	if e.codecAPI != nil {
		e.configureCodecAPILocked()
	}
	e.refreshOutputStreamInfo()
	return nil
}

func (e *NativeMFEncoder) setCodecAPIUI4(key *comGUID, v uint32) uintptr {
	if e.codecAPI == nil {
		return 0x80004003
	}
	vr := makeVariantUI4(v)
	return comCall(e.codecAPI, 9 /* ICodecAPI::SetValue */, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&vr)))
}

func (e *NativeMFEncoder) setCodecAPIBool(key *comGUID, b bool) uintptr {
	if e.codecAPI == nil {
		return 0x80004003
	}
	vr := makeVariantBool(b)
	return comCall(e.codecAPI, 9 /* ICodecAPI::SetValue */, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&vr)))
}

func computeNativeVBVBytes(bitrateKbps, fps, vbvKbps int) uint32 {
	if fps <= 0 {
		fps = 60
	}
	if bitrateKbps <= 0 {
		bitrateKbps = 4000
	}
	vbvBytes := vbvKbps * 125
	twoFrames := (bitrateKbps * 125 * 2) / fps
	if twoFrames > vbvBytes {
		vbvBytes = twoFrames
	}
	if vbvBytes < 32768 {
		vbvBytes = 32768
	}
	if vbvBytes > 2097152 {
		vbvBytes = 2097152
	}
	return uint32(vbvBytes)
}

func (e *NativeMFEncoder) configureCodecAPILocked() {
	e.setCodecAPIBool(&codecapiAVEncCommonLowLatency, true)
	e.setCodecAPIUI4(&codecapiAVEncCommonRateControlMode, eAVEncCommonRateControlModeCBR)
	e.setCodecAPIUI4(&codecapiAVEncCommonMeanBitRate, uint32(e.cfg.BitrateKbps*1000))
	e.setCodecAPIUI4(&codecapiAVEncCommonMaxBitRate, uint32(e.cfg.MaxrateKbps*1000))
	e.setCodecAPIUI4(&codecapiAVEncCommonBufferSize, computeNativeVBVBytes(e.cfg.BitrateKbps, e.cfg.FPS, e.cfg.VBVBufferKbps))
	if e.cfg.QualityVsSpeed > 0 {
		qvs := e.cfg.QualityVsSpeed
		if qvs > 100 {
			qvs = 100
		}
		e.setCodecAPIUI4(&codecapiAVEncCommonQualityVsSpeed, qvs)
	}
	e.setCodecAPIUI4(&codecapiAVEncMPVDefaultBPictureCount, 0)
	e.setCodecAPIUI4(&codecapiAVEncVideoMaxKeyframeDistance, uint32(e.cfg.GOP))
}

func (e *NativeMFEncoder) createBaseVideoMediaType(subtype *comGUID) (unsafe.Pointer, error) {
	var mt unsafe.Pointer
	hr, _, _ := procMFCreateMediaType.Call(uintptr(unsafe.Pointer(&mt)))
	if !hrSucceeded(hr) || mt == nil {
		return nil, hrError("MFCreateMediaType", hr)
	}
	comCall(mt, 24 /* SetGUID */, uintptr(unsafe.Pointer(&mfMTMajorType)), uintptr(unsafe.Pointer(&mfMediaTypeVideo)))
	comCall(mt, 24 /* SetGUID */, uintptr(unsafe.Pointer(&mfMTSubtype)), uintptr(unsafe.Pointer(subtype)))
	comCall(mt, 22 /* SetUINT64 */, uintptr(unsafe.Pointer(&mfMTFrameSize)), uintptr(packUint64Pair(uint32(e.cfg.Width), uint32(e.cfg.Height))))
	comCall(mt, 22 /* SetUINT64 */, uintptr(unsafe.Pointer(&mfMTFrameRate)), uintptr(packUint64Pair(uint32(e.cfg.FPS), 1)))
	comCall(mt, 22 /* SetUINT64 */, uintptr(unsafe.Pointer(&mfMTPixelAspectRatio)), uintptr(packUint64Pair(1, 1)))
	comCall(mt, 21 /* SetUINT32 */, uintptr(unsafe.Pointer(&mfMTInterlaceMode)), uintptr(mfVideoInterlaceProgressive))
	return mt, nil
}

func (e *NativeMFEncoder) configureOutputType() error {
	sub := codecMFSubtype(e.cfg.Codec)
	mt, err := e.createBaseVideoMediaType(&sub)
	if err != nil {
		return err
	}
	comCall(mt, 21 /* SetUINT32 */, uintptr(unsafe.Pointer(&mfMTAvgBitrate)), uintptr(uint32(e.cfg.BitrateKbps*1000)))
	if e.cfg.Codec == "hevc" {
		comCall(mt, 21 /* SetUINT32 */, uintptr(unsafe.Pointer(&mfMTMPEG2Profile)), uintptr(eAVEncH265VProfileMain420_8))
	} else {
		comCall(mt, 21 /* SetUINT32 */, uintptr(unsafe.Pointer(&mfMTMPEG2Profile)), uintptr(eAVEncH264VProfileMain))
	}
	hr := comCall(e.mft, 16 /* SetOutputType */, 0, uintptr(mt), 0)
	comRelease(mt)
	if hrSucceeded(hr) {
		return nil
	}

	// Retry once without explicit MPEG2 profile attribute in case the hardware driver prefers its default profile.
	mtRetry, err := e.createBaseVideoMediaType(&sub)
	if err != nil {
		return hrError("IMFTransform::SetOutputType", hr)
	}
	defer comRelease(mtRetry)
	comCall(mtRetry, 21 /* SetUINT32 */, uintptr(unsafe.Pointer(&mfMTAvgBitrate)), uintptr(uint32(e.cfg.BitrateKbps*1000)))
	hrRetry := comCall(e.mft, 16 /* SetOutputType */, 0, uintptr(mtRetry), 0)
	if !hrSucceeded(hrRetry) {
		return hrError("IMFTransform::SetOutputType", hrRetry)
	}
	return nil
}

func (e *NativeMFEncoder) configureInputType() error {
	// Prefer a compatible NV12 input type from the MFT when exposed, otherwise build one explicitly.
	mt, err := e.createBaseVideoMediaType(&mfVideoFormatNV12)
	if err != nil {
		return err
	}
	defer comRelease(mt)
	hr := comCall(e.mft, 15 /* SetInputType */, 0, uintptr(mt), 0)
	if !hrSucceeded(hr) {
		return hrError("IMFTransform::SetInputType(NV12)", hr)
	}
	return nil
}

func (e *NativeMFEncoder) refreshOutputStreamInfo() {
	var osi mftOutputStreamInfo
	if hrSucceeded(comCall(e.mft, 7 /* GetOutputStreamInfo */, 0, uintptr(unsafe.Pointer(&osi)))) {
		e.outFlags = osi.DwFlags
		e.outBufSize = osi.CbSize
	}
	if e.outBufSize < 262144 {
		e.outBufSize = 262144
	}
}

func (e *NativeMFEncoder) handleStreamChange() error {
	var availMT unsafe.Pointer
	hr := comCall(e.mft, 14 /* GetOutputAvailableType */, 0, 0, uintptr(unsafe.Pointer(&availMT)))
	if !hrSucceeded(hr) || availMT == nil {
		return hrError("GetOutputAvailableType(0,0)", hr)
	}
	defer comRelease(availMT)
	hr = comCall(e.mft, 16 /* SetOutputType */, 0, uintptr(availMT), 0)
	if !hrSucceeded(hr) {
		return hrError("SetOutputType(stream-change)", hr)
	}
	e.refreshOutputStreamInfo()
	return nil
}

func (e *NativeMFEncoder) eventLoop() {
	defer close(e.eventDoneCh)
	if uninit, err := coInitMTA(); err == nil {
		defer uninit()
	}

	for {
		var ev unsafe.Pointer
		hr := comCall(e.evGen, 3 /* IMFMediaEventGenerator::GetEvent */, 0 /* MF_EVENT_FLAG_NONE (blocking) */, uintptr(unsafe.Pointer(&ev)))
		if !hrSucceeded(hr) || ev == nil {
			if !e.stopping.Load() && uint32(hr) != mfEShutdown && e.cfg.OnError != nil {
				e.cfg.OnError(hrError("IMFMediaEventGenerator::GetEvent", hr))
			}
			return
		}

		var evType uint32
		comCall(ev, 33 /* IMFMediaEvent::GetType */, uintptr(unsafe.Pointer(&evType)))
		var evStatus int32
		comCall(ev, 35 /* IMFMediaEvent::GetStatus */, uintptr(unsafe.Pointer(&evStatus)))
		comRelease(ev)

		if evStatus < 0 && !e.stopping.Load() {
			if e.cfg.OnError != nil {
				e.cfg.OnError(hrError(fmt.Sprintf("MFT event %d status", evType), uintptr(uint32(evStatus))))
			}
			return
		}

		switch evType {
		case meTransformNeedInput:
			select {
			case e.needInputCh <- struct{}{}:
			default:
			}
		case meTransformHaveOutput:
			if err := e.drainSingleOutput(); err != nil && !e.stopping.Load() {
				if e.cfg.OnError != nil {
					e.cfg.OnError(err)
				}
				return
			}
		case meTransformDrainComplete:
			select {
			case <-e.drainDoneCh:
			default:
				close(e.drainDoneCh)
			}
			return
		}
	}
}

func (e *NativeMFEncoder) drainSingleOutput() error {
	for {
		var outSample unsafe.Pointer
		providesSamples := (e.outFlags & mftOutputStreamProvidesSamples) != 0
		if !providesSamples {
			var s unsafe.Pointer
			hr, _, _ := procMFCreateSample.Call(uintptr(unsafe.Pointer(&s)))
			if !hrSucceeded(hr) || s == nil {
				return hrError("MFCreateSample(output)", hr)
			}
			var buf unsafe.Pointer
			hr, _, _ = procMFCreateMemoryBuffer.Call(uintptr(e.outBufSize), uintptr(unsafe.Pointer(&buf)))
			if !hrSucceeded(hr) || buf == nil {
				comRelease(s)
				return hrError("MFCreateMemoryBuffer", hr)
			}
			comCall(s, 42 /* IMFSample::AddBuffer */, uintptr(buf))
			comRelease(buf)
			outSample = s
		}

		odb := mftOutputDataBuffer{
			DwStreamID: 0,
			PSample:    outSample,
		}
		var status uint32
		hr := comCall(e.mft, 25 /* IMFTransform::ProcessOutput */, 0, 1, uintptr(unsafe.Pointer(&odb)), uintptr(unsafe.Pointer(&status)))
		if odb.PEvents != nil {
			comRelease(odb.PEvents)
		}
		code := uint32(hr)
		if code == mfETransformStreamChange {
			if outSample != nil {
				comRelease(outSample)
			}
			if err := e.handleStreamChange(); err != nil {
				return err
			}
			continue
		}
		if code == mfETransformNeedMoreInp {
			if outSample != nil {
				comRelease(outSample)
			}
			return nil
		}
		if !hrSucceeded(hr) {
			if outSample != nil {
				comRelease(outSample)
			}
			return hrError("IMFTransform::ProcessOutput", hr)
		}

		sample := odb.PSample
		if sample == nil {
			sample = outSample
		}
		if sample != nil {
			e.emitOutputSample(sample)
			comRelease(sample)
		}
		return nil
	}
}

func (e *NativeMFEncoder) emitOutputSample(sample unsafe.Pointer) {
	e.mu.Lock()
	submittedAt := e.lastSubmitAt
	e.mu.Unlock()
	if e.inFlight.Load() > 0 {
		e.inFlight.Add(-1)
	}
	var encodeDur time.Duration
	if !submittedAt.IsZero() {
		encodeDur = time.Since(submittedAt)
	}

	var buf unsafe.Pointer
	hr := comCall(sample, 41 /* IMFSample::ConvertToContiguousBuffer */, uintptr(unsafe.Pointer(&buf)))
	if !hrSucceeded(hr) || buf == nil {
		return
	}
	defer comRelease(buf)

	var pData *byte
	var curLen uint32
	hr = comCall(buf, 3 /* IMFMediaBuffer::Lock */, uintptr(unsafe.Pointer(&pData)), 0, uintptr(unsafe.Pointer(&curLen)))
	if !hrSucceeded(hr) || pData == nil || curLen == 0 {
		if hrSucceeded(hr) {
			comCall(buf, 4 /* Unlock */)
		}
		return
	}
	raw := make([]byte, curLen)
	copy(raw, unsafe.Slice(pData, curLen))
	comCall(buf, 4 /* Unlock */)

	isKey := hasAnnexBKeyframe(e.cfg.Codec, raw)
	if e.cfg.OnFrame != nil && len(raw) > 0 {
		e.cfg.OnFrame(raw, isKey, encodeDur)
	}
}

// SubmitNV12 waits for METransformNeedInput (within timeoutMs) and passes an NV12 ID3D11Texture2D
// directly to the hardware encoder via MFCreateDXGISurfaceBuffer without CPU copying.
func (e *NativeMFEncoder) SubmitNV12(nv12Tex unsafe.Pointer, timeoutMs int) error {
	if nv12Tex == nil {
		return fmt.Errorf("SubmitNV12: nil texture")
	}
	if e.stopping.Load() {
		return fmt.Errorf("encoder stopping")
	}
	if e.inFlight.Load() >= mfMaxInFlightFrames {
		return fmt.Errorf("encoder in-flight queue full (%d)", mfMaxInFlightFrames)
	}

	timer := time.NewTimer(time.Duration(timeoutMs) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-e.needInputCh:
	case <-e.eventDoneCh:
		return fmt.Errorf("encoder event loop stopped")
	case <-timer.C:
		return fmt.Errorf("timeout waiting for METransformNeedInput")
	}

	var buf unsafe.Pointer
	hr, _, _ := procMFCreateDXGISurfaceBuffer.Call(
		uintptr(unsafe.Pointer(&iidID3D11Texture2D)),
		uintptr(nv12Tex),
		0, // subresource 0
		0, // fBottomUpWhenLinear = FALSE
		uintptr(unsafe.Pointer(&buf)),
	)
	if !hrSucceeded(hr) || buf == nil {
		return hrError("MFCreateDXGISurfaceBuffer", hr)
	}
	defer comRelease(buf)

	// Query 2D contiguous length when exposed by IMF2DBuffer so NV12 buffer size reflects driver stride.
	if buf2D, err := comQueryInterface(buf, &iidIMF2DBuffer); err == nil && buf2D != nil {
		var contigLen uint32
		if hrSucceeded(comCall(buf2D, 7 /* IMF2DBuffer::GetContiguousLength */, uintptr(unsafe.Pointer(&contigLen)))) && contigLen > 0 {
			comCall(buf, 6 /* IMFMediaBuffer::SetCurrentLength */, uintptr(contigLen))
		}
		comRelease(buf2D)
	}
	var sample unsafe.Pointer
	hr, _, _ = procMFCreateSample.Call(uintptr(unsafe.Pointer(&sample)))
	if !hrSucceeded(hr) || sample == nil {
		return hrError("MFCreateSample(input)", hr)
	}
	defer comRelease(sample)

	comCall(sample, 42 /* AddBuffer */, uintptr(buf))

	e.mu.Lock()
	if e.closed || e.mft == nil {
		e.mu.Unlock()
		return fmt.Errorf("encoder closed")
	}
	idx := e.frameIdx
	e.frameIdx++
	frameDur100Ns := int64(10_000_000 / e.cfg.FPS)
	sampleTime := idx * frameDur100Ns
	e.lastSubmitAt = time.Now()
	e.mu.Unlock()

	comCall(sample, 36 /* SetSampleTime */, uintptr(sampleTime))
	comCall(sample, 38 /* SetSampleDuration */, uintptr(frameDur100Ns))

	e.inFlight.Add(1)
	hr = comCall(e.mft, 24 /* IMFTransform::ProcessInput */, 0, uintptr(sample), 0)
	if !hrSucceeded(hr) {
		e.inFlight.Add(-1)
		if uint32(hr) == mfENotAccepting {
			return fmt.Errorf("MFT not accepting input")
		}
		return hrError("IMFTransform::ProcessInput", hr)
	}
	return nil
}

// SetBitrate dynamically updates CBR MeanBitRate and MaxBitRate via ICodecAPI with zero restarts.
func (e *NativeMFEncoder) SetBitrate(kbps, maxrateKbps int) error {
	if kbps <= 0 {
		return nil
	}
	if maxrateKbps < kbps {
		maxrateKbps = kbps * 5 / 4
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.codecAPI == nil {
		return fmt.Errorf("ICodecAPI unavailable")
	}
	hr := e.setCodecAPIUI4(&codecapiAVEncCommonMeanBitRate, uint32(kbps*1000))
	e.setCodecAPIUI4(&codecapiAVEncCommonMaxBitRate, uint32(maxrateKbps*1000))
	e.setCodecAPIUI4(&codecapiAVEncCommonBufferSize, computeNativeVBVBytes(kbps, e.cfg.FPS, 0))
	if !hrSucceeded(hr) {
		return hrError("ICodecAPI::SetValue(MeanBitRate)", hr)
	}
	e.cfg.BitrateKbps = kbps
	e.cfg.MaxrateKbps = maxrateKbps
	return nil
}

// ForceIDR instructs the hardware MFT to emit an instantaneous IDR frame on the next submitted input.
func (e *NativeMFEncoder) ForceIDR() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.codecAPI == nil {
		return fmt.Errorf("ICodecAPI unavailable")
	}
	hr := e.setCodecAPIUI4(&codecapiAVEncVideoForceKeyFrame, 1)
	if !hrSucceeded(hr) {
		return hrError("ICodecAPI::SetValue(ForceKeyFrame)", hr)
	}
	return nil
}

func (e *NativeMFEncoder) FriendlyName() string {
	return e.friendlyName
}

func (e *NativeMFEncoder) InFlightCount() int32 {
	return e.inFlight.Load()
}

// Close drains and shuts down the async hardware MFT without deadlocking on GetEvent(0).
func (e *NativeMFEncoder) Close() {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	e.stopping.Store(true)
	mft := e.mft
	sd := e.shutdown
	evGen := e.evGen
	evStarted := e.eventLoopStarted
	e.mu.Unlock()

	if mft != nil && evGen != nil && evStarted {
		comCall(mft, 23 /* ProcessMessage */, uintptr(mftMsgNotifyEndOfStream), 0)
		comCall(mft, 23 /* ProcessMessage */, uintptr(mftMsgCommandDrain), 0)
		select {
		case <-e.drainDoneCh:
		case <-e.eventDoneCh:
		case <-time.After(250 * time.Millisecond):
		}
		comCall(mft, 23 /* ProcessMessage */, uintptr(mftMsgNotifyEndStreaming), 0)
	}
	if sd != nil {
		comCall(sd, 3 /* IMFShutdown::Shutdown */)
	}
	if evGen != nil && evStarted {
		select {
		case <-e.eventDoneCh:
		case <-time.After(250 * time.Millisecond):
		}
	}

	e.mu.Lock()
	e.resetCandidateHandles()
	if e.activate != nil {
		comCall(e.activate, 34 /* IMFActivate::ShutdownObject */)
		comRelease(e.activate)
		e.activate = nil
	}
	if e.dxgiMgr != nil {
		comRelease(e.dxgiMgr)
		e.dxgiMgr = nil
	}
	e.mu.Unlock()
	mfShutdown()
}

// splitAnnexBNALs splits an Annex-B buffer with mixed 3/4-byte start codes into raw NAL slices.
func splitAnnexBNALs(stream []byte) [][]byte {
	var out [][]byte
	EmitHEVCNALUs(stream, func(nalu []byte) {
		if len(nalu) > 0 {
			out = append(out, nalu)
		}
	})
	return out
}

func hasAnnexBKeyframe(codec string, raw []byte) bool {
	isKey := false
	EmitHEVCNALUs(raw, func(nalu []byte) {
		if len(nalu) == 0 {
			return
		}
		if strings.EqualFold(codec, "hevc") {
			if IsHEVCKeyframe(GetHEVCNALUType(nalu)) {
				isKey = true
			}
		} else {
			if h264reader.NalUnitType(nalu[0]&0x1F) == h264reader.NalUnitTypeCodedSliceIdr {
				isKey = true
			}
		}
	})
	return isKey
}

type nalParamCache struct {
	vps            []byte
	sps            []byte
	pps            []byte
	lastIDR        []byte
	framesSinceIDR int
}

// packAccessUnitSample splits a complete MFT Annex-B Access Unit into a single WebRTC media.Sample
// (preserving one RTP timestamp per frame even when an AU contains multiple slices), drops AUD,
// caches parameter sets + full multi-slice IDR, and prepends VPS/SPS/PPS before keyframes or on request.
func packAccessUnitSample(codec string, raw []byte, cache *nalParamCache, keyframeRequested *atomic.Bool, duration time.Duration) (sample media.Sample, hasSlice bool, isKeyframe bool) {
	nalus := splitAnnexBNALs(raw)
	if len(nalus) == 0 {
		return media.Sample{}, false, false
	}

	var (
		hasPendingParams bool
		outSlices        [][]byte
		idrOnly          [][]byte
	)

	isHEVC := strings.EqualFold(codec, "hevc")
	for _, nalu := range nalus {
		if len(nalu) == 0 {
			continue
		}
		if isHEVC {
			if len(nalu) < 2 {
				continue
			}
			nt := GetHEVCNALUType(nalu)
			switch nt {
			case HEVC_NAL_AUD:
				continue
			case HEVC_NAL_VPS:
				if !bytes.Equal(cache.vps, nalu) {
					cache.vps = append(cache.vps[:0], nalu...)
				}
				hasPendingParams = true
				continue
			case HEVC_NAL_SPS:
				if !bytes.Equal(cache.sps, nalu) {
					cache.sps = append(cache.sps[:0], nalu...)
				}
				hasPendingParams = true
				continue
			case HEVC_NAL_PPS:
				if !bytes.Equal(cache.pps, nalu) {
					cache.pps = append(cache.pps[:0], nalu...)
				}
				hasPendingParams = true
				continue
			}
			if IsHEVCKeyframe(nt) {
				isKeyframe = true
				hasSlice = true
				idrOnly = append(idrOnly, nalu)
				outSlices = append(outSlices, nalu)
			} else if IsHEVCSlice(nt) {
				hasSlice = true
				outSlices = append(outSlices, nalu)
			} else {
				outSlices = append(outSlices, nalu)
			}
		} else {
			nt := h264reader.NalUnitType(nalu[0] & 0x1F)
			switch nt {
			case h264reader.NalUnitTypeAUD:
				continue
			case h264reader.NalUnitTypeSPS:
				if !bytes.Equal(cache.sps, nalu) {
					cache.sps = append(cache.sps[:0], nalu...)
				}
				hasPendingParams = true
				continue
			case h264reader.NalUnitTypePPS:
				if !bytes.Equal(cache.pps, nalu) {
					cache.pps = append(cache.pps[:0], nalu...)
				}
				hasPendingParams = true
				continue
			case h264reader.NalUnitTypeCodedSliceIdr:
				isKeyframe = true
				hasSlice = true
				idrOnly = append(idrOnly, nalu)
				outSlices = append(outSlices, nalu)
			case h264reader.NalUnitTypeCodedSliceNonIdr:
				hasSlice = true
				outSlices = append(outSlices, nalu)
			default:
				outSlices = append(outSlices, nalu)
			}
		}
	}

	if !hasSlice {
		return media.Sample{}, false, false
	}

	injectParams := hasPendingParams
	if isKeyframe {
		cache.framesSinceIDR = 0
		cache.lastIDR = bytes.Join(idrOnly, []byte{0x00, 0x00, 0x00, 0x01})
		injectParams = true
		if keyframeRequested != nil {
			keyframeRequested.Store(false)
		}
	} else {
		cache.framesSinceIDR++
		if keyframeRequested != nil && keyframeRequested.CompareAndSwap(true, false) {
			injectParams = true
		}
	}

	var assembled [][]byte
	if injectParams {
		if isHEVC && len(cache.vps) > 0 {
			assembled = append(assembled, cache.vps)
		}
		if len(cache.sps) > 0 {
			assembled = append(assembled, cache.sps)
		}
		if len(cache.pps) > 0 {
			assembled = append(assembled, cache.pps)
		}
	}
	assembled = append(assembled, outSlices...)

	return media.Sample{
		Data:     buildAnnexBSample(assembled...),
		Duration: duration,
	}, true, isKeyframe
}
