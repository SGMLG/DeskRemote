//go:build windows

package main

import (
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	d3d11SDKVersion                    = 7
	d3dDriverTypeUnknown               = 0
	d3dDriverTypeHardware              = 1
	d3d11CreateDeviceBgraSupport       = 0x20
	d3d11CreateDeviceVideoSupport      = 0x800
	d3d11UsageDefault                  = 0
	d3d11BindShaderResource            = 0x8
	d3d11BindRenderTarget              = 0x20
	d3d11ResourceMiscGDICompatible     = 0x200
	d3d11VPIVDimensionTexture2D        = 1
	d3d11VPOVDimensionTexture2D        = 1
	d3d11VPUsagePlayback               = 0
	d3d11VPFrameFormatProgressive      = 0
	d3d11VPRotationIdentity            = 0
	d3d11VPRotation90                  = 1
	d3d11VPRotation180                 = 2
	d3d11VPRotation270                 = 3
	dxgiFormatR8G8B8A8UNorm            = 28
	dxgiFormatB8G8R8A8UNorm            = 87
	dxgiFormatNV12                     = 103
	dxgiModeRotationIdentity           = 1
	dxgiModeRotationRotate90           = 2
	dxgiModeRotationRotate180          = 3
	dxgiModeRotationRotate270          = 4
	dxgiErrorWaitTimeout        uint32 = 0x887A0027
	dxgiErrorAccessLost         uint32 = 0x887A0026
	dxgiErrorDeviceRemoved      uint32 = 0x887A0005
	dxgiErrorDeviceReset        uint32 = 0x887A0007
	nativeNV12PoolSize                 = 6

	winCursorShowing = 0x00000001
	winDINormal      = 0x0003
)

var (
	errDXGIAccessLost    = errors.New("dxgi output duplication access lost")
	errDXGIDeviceRemoved = errors.New("dxgi/d3d11 device removed or reset")
)

var (
	modD3D11                = windows.NewLazySystemDLL("d3d11.dll")
	procD3D11CreateDevice   = modD3D11.NewProc("D3D11CreateDevice")
	procGetCursorInfo       = user32.NewProc("GetCursorInfo")
	procGetIconInfo         = user32.NewProc("GetIconInfo")

	iidID3D10Multithread   = comGUID{0x9B7E4E00, 0x342C, 0x4106, [8]byte{0xA1, 0x9F, 0x4F, 0x27, 0x04, 0xF6, 0x89, 0xF0}}
	iidID3D11Texture2D     = comGUID{0x6F15AAF2, 0xD208, 0x4E89, [8]byte{0x9A, 0xB4, 0x48, 0x95, 0x35, 0xD3, 0x4F, 0x9C}}
	iidID3D11VideoDevice   = comGUID{0x10EC4D5B, 0x975A, 0x4689, [8]byte{0xB9, 0xE4, 0xD0, 0xAA, 0xC3, 0x0F, 0xE3, 0x33}}
	iidID3D11VideoContext  = comGUID{0x61F21C45, 0x3C0E, 0x4A74, [8]byte{0x9C, 0xEA, 0x67, 0x10, 0x0D, 0x9A, 0xD5, 0xE4}}
	iidIDXGIOutput1        = comGUID{0x00CDDEA8, 0x939B, 0x4B83, [8]byte{0xA3, 0x40, 0xA6, 0x85, 0x22, 0x66, 0x66, 0xCC}}
	iidIDXGIOutput5        = comGUID{0x80A07424, 0xAB52, 0x42EB, [8]byte{0x83, 0x3C, 0x0C, 0x42, 0xFD, 0x28, 0x2D, 0x98}}
	iidIDXGIResource       = comGUID{0x035F3AB4, 0x482E, 0x4E50, [8]byte{0xB4, 0x1F, 0x8A, 0x7F, 0x8B, 0xD8, 0x96, 0x0B}}
	iidIDXGISurface1       = comGUID{0x4AE63092, 0x6327, 0x4C1B, [8]byte{0x80, 0xAE, 0xBF, 0xE1, 0x2E, 0xA3, 0x2B, 0x86}}
	iidIDXGIDevice         = comGUID{0x54EC77FA, 0x1377, 0x44E6, [8]byte{0x8C, 0x32, 0x88, 0xFD, 0x5F, 0x44, 0xC8, 0x4C}}
)

type dxgiLUID struct {
	LowPart  uint32
	HighPart int32
}

type dxgiAdapterDesc1 struct {
	Description           [128]uint16
	VendorId              uint32
	DeviceId              uint32
	SubSysId              uint32
	Revision              uint32
	DedicatedVideoMemory  uintptr
	DedicatedSystemMemory uintptr
	SharedSystemMemory    uintptr
	AdapterLuid           dxgiLUID
	Flags                 uint32
}

type dxgiRational struct {
	Numerator   uint32
	Denominator uint32
}

type dxgiModeDesc struct {
	Width            uint32
	Height           uint32
	RefreshRate      dxgiRational
	Format           uint32
	ScanlineOrdering uint32
	Scaling          uint32
}

type dxgiSampleDesc struct {
	Count   uint32
	Quality uint32
}

type dxgiOutduplDesc struct {
	ModeDesc                   dxgiModeDesc
	Rotation                   uint32
	DesktopImageInSystemMemory int32
}

type dxgiOutduplPointerPosition struct {
	Position dxgiPoint
	Visible  int32
}

type dxgiPoint struct {
	X int32
	Y int32
}

type dxgiOutduplFrameInfo struct {
	LastPresentTime           int64
	LastMouseUpdateTime       int64
	AccumulatedFrames         uint32
	RectsCoalesced            int32
	ProtectedContentMaskedOut int32
	PointerPosition           dxgiOutduplPointerPosition
	TotalMetadataBufferSize   uint32
	PointerShapeBufferSize    uint32
}

type d3d11Texture2DDesc struct {
	Width          uint32
	Height         uint32
	MipLevels      uint32
	ArraySize      uint32
	Format         uint32
	SampleDesc     dxgiSampleDesc
	Usage          uint32
	BindFlags      uint32
	CPUAccessFlags uint32
	MiscFlags      uint32
}

type d3d11VPContentDesc struct {
	InputFrameFormat   uint32
	InputFrameRate     dxgiRational
	InputWidth         uint32
	InputHeight        uint32
	OutputFrameRate    dxgiRational
	OutputWidth        uint32
	OutputHeight       uint32
	Usage              uint32
}

type d3d11VPIVDesc struct {
	FourCC        uint32
	ViewDimension uint32
	MipSlice      uint32
	ArraySlice    uint32
}

type d3d11VPOVDesc struct {
	ViewDimension uint32
	MipSlice      uint32
	ArraySlice    uint32 // accommodates D3D11_TEX2D_ARRAY_VPOV union size cleanly
	ArraySize     uint32
}

// d3d11VideoProcessorStream matches D3D11_VIDEO_PROCESSOR_STREAM on amd64 (72 bytes).
type d3d11VideoProcessorStream struct {
	Enable               int32
	OutputIndex          uint32
	InputFrameOrField    uint32
	PastFrames           uint32
	FutureFrames         uint32
	_                    uint32 // explicit 8-byte alignment padding before pointer on amd64
	PpPastSurfaces       uintptr
	PInputSurface        unsafe.Pointer
	PpFutureSurfaces     uintptr
	PpPastSurfacesRight  uintptr
	PInputSurfaceRight   unsafe.Pointer
	PpFutureSurfacesRight uintptr
}

type winRect struct {
	Left, Top, Right, Bottom int32
}

type winCursorInfo struct {
	CbSize      uint32
	Flags       uint32
	HCursor     uintptr
	PtScreenPos dxgiPoint
}

type winIconInfo struct {
	FIcon    int32
	XHotspot uint32
	YHotspot uint32
	HbmMask  uintptr
	HbmColor uintptr
}

type nv12PoolSlot struct {
	tex        unsafe.Pointer
	outputView unsafe.Pointer
}

// NativeDXGICapturer captures a Windows desktop output via DXGI Desktop Duplication
// and converts/scales frames directly in VRAM from BGRA8 to NV12 via ID3D11VideoProcessor.
type NativeDXGICapturer struct {
	mu           sync.Mutex
	closed       bool
	outputIdx    int
	monLeft      int
	monTop       int
	requestedW   int
	requestedH   int
	fps          int
	sourceW      int
	sourceH      int
	outputW      int
	outputH      int
	rotation     uint32
	adapterLuid  uint64
	adapter      unsafe.Pointer
	output       unsafe.Pointer
	device       unsafe.Pointer
	context      unsafe.Pointer
	videoDevice  unsafe.Pointer
	videoContext unsafe.Pointer
	dupl         unsafe.Pointer

	stagingBGRA    unsafe.Pointer
	stagingSurf1   unsafe.Pointer
	stagingGDI     bool
	vpEnum         unsafe.Pointer
	vp             unsafe.Pointer
	vpInputView    unsafe.Pointer
	nv12Pool       []nv12PoolSlot
	nextPoolIdx    int
	lastNV12Slot   int
	hasLastNV12    bool
	frameAcquired  bool
}

func alignEvenDimensions(w, h int) (int, int) {
	if w < 2 {
		w = 2
	}
	if h < 2 {
		h = 2
	}
	return w &^ 1, h &^ 1
}

func isDXGIWaitTimeout(hr uintptr) bool {
	return uint32(hr) == dxgiErrorWaitTimeout
}

func isDXGIAccessLost(hr uintptr) bool {
	return uint32(hr) == dxgiErrorAccessLost
}

func isDXGIDeviceRemoved(hr uintptr) bool {
	code := uint32(hr)
	return code == dxgiErrorDeviceRemoved || code == dxgiErrorDeviceReset
}

func luidToUint64(l dxgiLUID) uint64 {
	return (uint64(uint32(l.HighPart)) << 32) | uint64(l.LowPart)
}

func rotatedDimensions(w, h int, rot uint32) (int, int) {
	if rot == dxgiModeRotationRotate90 || rot == dxgiModeRotationRotate270 {
		return h, w
	}
	return w, h
}

func dxgiRotationToVP(rot uint32) (enable int32, vpRot uint32) {
	switch rot {
	case dxgiModeRotationRotate90:
		return 1, d3d11VPRotation90
	case dxgiModeRotationRotate180:
		return 1, d3d11VPRotation180
	case dxgiModeRotationRotate270:
		return 1, d3d11VPRotation270
	default:
		return 0, d3d11VPRotationIdentity
	}
}

// setD3D11GPUThreadPriority elevates D3D11 GPU scheduling priority so DXGI capture and VideoProcessorBlt
// stay responsive even when a fullscreen game saturates GPU compute/3D queues.
func setD3D11GPUThreadPriority(device unsafe.Pointer) (int32, bool) {
	if device == nil {
		return 0, false
	}
	dxgiDev, err := comQueryInterface(device, &iidIDXGIDevice)
	if err != nil {
		return 0, false
	}
	defer comRelease(dxgiDev)

	for _, prio := range []int32{7, 5} {
		hr := comCall(dxgiDev, 10 /* IDXGIDevice::SetGPUThreadPriority */, uintptr(uint32(prio)))
		if hrSucceeded(hr) {
			return prio, true
		}
	}
	return 0, false
}

// NewNativeDXGICapturer initializes D3D11, DXGI Desktop Duplication, ID3D11VideoProcessor,
// and an NV12 VRAM texture pool for the specified primary-adapter output index.
func NewNativeDXGICapturer(outputIdx, monLeft, monTop, targetW, targetH, fps int) (*NativeDXGICapturer, error) {
	if outputIdx < 0 {
		outputIdx = 0
	}
	if fps <= 0 {
		fps = 60
	}
	if err := procCreateDXGIFactory1.Find(); err != nil {
		return nil, fmt.Errorf("dxgi.dll unavailable: %w", err)
	}
	if err := procD3D11CreateDevice.Find(); err != nil {
		return nil, fmt.Errorf("d3d11.dll unavailable: %w", err)
	}

	var factory unsafe.Pointer
	hr, _, _ := procCreateDXGIFactory1.Call(uintptr(unsafe.Pointer(&iidIDXGIFactory1)), uintptr(unsafe.Pointer(&factory)))
	if !hrSucceeded(hr) || factory == nil {
		return nil, hrError("CreateDXGIFactory1", hr)
	}
	defer comRelease(factory)

	var adapter unsafe.Pointer
	hr = comCall(factory, 12 /* EnumAdapters1 */, 0, uintptr(unsafe.Pointer(&adapter)))
	if !hrSucceeded(hr) || adapter == nil {
		return nil, hrError("EnumAdapters1(0)", hr)
	}

	c := &NativeDXGICapturer{
		outputIdx:    outputIdx,
		monLeft:      monLeft,
		monTop:       monTop,
		requestedW:   targetW,
		requestedH:   targetH,
		fps:          fps,
		adapter:      adapter,
		lastNV12Slot: -1,
	}

	ok := false
	defer func() {
		if !ok {
			c.Close()
		}
	}()

	var aDesc dxgiAdapterDesc1
	if hrSucceeded(comCall(adapter, 10 /* GetDesc1 */, uintptr(unsafe.Pointer(&aDesc)))) {
		c.adapterLuid = luidToUint64(aDesc.AdapterLuid)
	}

	var output unsafe.Pointer
	hr = comCall(adapter, 7 /* EnumOutputs */, uintptr(outputIdx), uintptr(unsafe.Pointer(&output)))
	if !hrSucceeded(hr) || output == nil {
		return nil, hrError(fmt.Sprintf("EnumOutputs(%d)", outputIdx), hr)
	}
	c.output = output

	featureLevels := [3]uint32{0xb100, 0xb000, 0xa100} // 11_1, 11_0, 10_1
	var flOut uint32
	hr, _, _ = procD3D11CreateDevice.Call(
		uintptr(adapter),
		uintptr(d3dDriverTypeUnknown),
		0,
		uintptr(d3d11CreateDeviceBgraSupport|d3d11CreateDeviceVideoSupport),
		uintptr(unsafe.Pointer(&featureLevels[0])),
		uintptr(len(featureLevels)),
		uintptr(d3d11SDKVersion),
		uintptr(unsafe.Pointer(&c.device)),
		uintptr(unsafe.Pointer(&flOut)),
		uintptr(unsafe.Pointer(&c.context)),
	)
	if !hrSucceeded(hr) || c.device == nil || c.context == nil {
		return nil, hrError("D3D11CreateDevice", hr)
	}

	mt, err := comQueryInterface(c.device, &iidID3D10Multithread)
	if err != nil {
		return nil, fmt.Errorf("ID3D10Multithread: %w", err)
	}
	comCall(mt, 5 /* SetMultithreadProtected */, 1)
	comRelease(mt)
	_, _ = setD3D11GPUThreadPriority(c.device)

	c.videoDevice, err = comQueryInterface(c.device, &iidID3D11VideoDevice)
	if err != nil {
		return nil, fmt.Errorf("ID3D11VideoDevice: %w", err)
	}
	c.videoContext, err = comQueryInterface(c.context, &iidID3D11VideoContext)
	if err != nil {
		return nil, fmt.Errorf("ID3D11VideoContext: %w", err)
	}

	if err := c.initDuplicationAndProcessorLocked(); err != nil {
		return nil, err
	}

	ok = true
	return c, nil
}

func (c *NativeDXGICapturer) initDuplicationAndProcessorLocked() error {
	var dupl unsafe.Pointer
	if out5, err := comQueryInterface(c.output, &iidIDXGIOutput5); err == nil {
		formats := [1]uint32{dxgiFormatB8G8R8A8UNorm}
		hr := comCall(out5, 26 /* DuplicateOutput1 */, uintptr(c.device), 0, 1, uintptr(unsafe.Pointer(&formats[0])), uintptr(unsafe.Pointer(&dupl)))
		comRelease(out5)
		if !hrSucceeded(hr) {
			dupl = nil
		}
	}
	if dupl == nil {
		out1, err := comQueryInterface(c.output, &iidIDXGIOutput1)
		if err != nil {
			return fmt.Errorf("IDXGIOutput1: %w", err)
		}
		hr := comCall(out1, 22 /* DuplicateOutput */, uintptr(c.device), uintptr(unsafe.Pointer(&dupl)))
		comRelease(out1)
		if !hrSucceeded(hr) || dupl == nil {
			return hrError("DuplicateOutput", hr)
		}
	}
	c.dupl = dupl

	var duplDesc dxgiOutduplDesc
	comCall(dupl, 7 /* GetDesc */, uintptr(unsafe.Pointer(&duplDesc)))
	if duplDesc.ModeDesc.Format != dxgiFormatB8G8R8A8UNorm && duplDesc.ModeDesc.Format != dxgiFormatR8G8B8A8UNorm {
		return fmt.Errorf("unsupported DXGI duplication pixel format: %d", duplDesc.ModeDesc.Format)
	}
	srcW := int(duplDesc.ModeDesc.Width)
	srcH := int(duplDesc.ModeDesc.Height)
	if srcW <= 0 || srcH <= 0 {
		return fmt.Errorf("invalid DXGI duplication bounds: %dx%d", srcW, srcH)
	}
	c.rotation = duplDesc.Rotation
	effSrcW, effSrcH := rotatedDimensions(srcW, srcH, c.rotation)

	outW := c.requestedW
	outH := c.requestedH
	if outW <= 0 || outH <= 0 {
		outW, outH = effSrcW, effSrcH
	}
	outW, outH = alignEvenDimensions(outW, outH)

	if c.stagingBGRA == nil || c.sourceW != srcW || c.sourceH != srcH || c.outputW != outW || c.outputH != outH {
		c.releasePipelineResourcesLocked()
		c.sourceW = srcW
		c.sourceH = srcH
		c.outputW = outW
		c.outputH = outH
		if err := c.allocateVideoProcessorLocked(srcW, srcH, effSrcW, effSrcH, outW, outH, duplDesc.ModeDesc.Format); err != nil {
			return err
		}
	}
	return nil
}

func (c *NativeDXGICapturer) allocateVideoProcessorLocked(rawSrcW, rawSrcH, effSrcW, effSrcH, outW, outH int, srcFmt uint32) error {
	// 1. Allocate intermediate BGRA VRAM surface (prefer GDI_COMPATIBLE for zero-copy optional server cursor).
	bgraDesc := d3d11Texture2DDesc{
		Width:      uint32(rawSrcW),
		Height:     uint32(rawSrcH),
		MipLevels:  1,
		ArraySize:  1,
		Format:     srcFmt,
		SampleDesc: dxgiSampleDesc{Count: 1, Quality: 0},
		Usage:      d3d11UsageDefault,
		BindFlags:  d3d11BindRenderTarget | d3d11BindShaderResource,
		MiscFlags:  d3d11ResourceMiscGDICompatible,
	}
	hr := comCall(c.device, 5 /* CreateTexture2D */, uintptr(unsafe.Pointer(&bgraDesc)), 0, uintptr(unsafe.Pointer(&c.stagingBGRA)))
	if hrSucceeded(hr) && c.stagingBGRA != nil {
		c.stagingGDI = true
		if surf1, qErr := comQueryInterface(c.stagingBGRA, &iidIDXGISurface1); qErr == nil {
			c.stagingSurf1 = surf1
		}
	} else {
		bgraDesc.MiscFlags = 0
		hr = comCall(c.device, 5 /* CreateTexture2D */, uintptr(unsafe.Pointer(&bgraDesc)), 0, uintptr(unsafe.Pointer(&c.stagingBGRA)))
		if !hrSucceeded(hr) || c.stagingBGRA == nil {
			return hrError("CreateTexture2D(stagingBGRA)", hr)
		}
		c.stagingGDI = false
	}

	// 2. Create ID3D11VideoProcessorEnumerator & ID3D11VideoProcessor.
	contentDesc := d3d11VPContentDesc{
		InputFrameFormat: d3d11VPFrameFormatProgressive,
		InputFrameRate:   dxgiRational{Numerator: uint32(c.fps), Denominator: 1},
		InputWidth:       uint32(effSrcW),
		InputHeight:      uint32(effSrcH),
		OutputFrameRate:  dxgiRational{Numerator: uint32(c.fps), Denominator: 1},
		OutputWidth:      uint32(outW),
		OutputHeight:     uint32(outH),
		Usage:            d3d11VPUsagePlayback,
	}
	hr = comCall(c.videoDevice, 10 /* CreateVideoProcessorEnumerator */, uintptr(unsafe.Pointer(&contentDesc)), uintptr(unsafe.Pointer(&c.vpEnum)))
	if !hrSucceeded(hr) || c.vpEnum == nil {
		return hrError("CreateVideoProcessorEnumerator", hr)
	}
	hr = comCall(c.videoDevice, 4 /* CreateVideoProcessor */, uintptr(c.vpEnum), 0, uintptr(unsafe.Pointer(&c.vp)))
	if !hrSucceeded(hr) || c.vp == nil {
		return hrError("CreateVideoProcessor", hr)
	}

	vpivDesc := d3d11VPIVDesc{
		FourCC:        0,
		ViewDimension: d3d11VPIVDimensionTexture2D,
		MipSlice:      0,
		ArraySlice:    0,
	}
	hr = comCall(c.videoDevice, 8 /* CreateVideoProcessorInputView */, uintptr(c.stagingBGRA), uintptr(c.vpEnum), uintptr(unsafe.Pointer(&vpivDesc)), uintptr(unsafe.Pointer(&c.vpInputView)))
	if !hrSucceeded(hr) || c.vpInputView == nil {
		return hrError("CreateVideoProcessorInputView", hr)
	}

	// Configure BT.709 color conversion & rects.
	// Input: RGB full range (0..255) => Nominal_Range=2 (0x20), RGB_Range=0.
	inColorSpace := uint32(0x20)
	comCall(c.videoContext, 28 /* VideoProcessorSetStreamColorSpace */, uintptr(c.vp), 0, uintptr(unsafe.Pointer(&inColorSpace)))
	// Output: YCbCr BT.709 (0x04) + Studio 16..235 (0x10) => 0x14.
	outColorSpace := uint32(0x14)
	comCall(c.videoContext, 15 /* VideoProcessorSetOutputColorSpace */, uintptr(c.vp), uintptr(unsafe.Pointer(&outColorSpace)))

	comCall(c.videoContext, 37 /* VideoProcessorSetStreamAutoProcessingMode */, uintptr(c.vp), 0, 0)

	if rotEn, vpRot := dxgiRotationToVP(c.rotation); rotEn != 0 {
		comCall(c.videoContext, 63 /* VideoProcessorSetStreamRotation */, uintptr(c.vp), 0, uintptr(rotEn), uintptr(vpRot))
	}

	srcRect := winRect{0, 0, int32(effSrcW), int32(effSrcH)}
	dstRect := winRect{0, 0, int32(outW), int32(outH)}
	comCall(c.videoContext, 30 /* VideoProcessorSetStreamSourceRect */, uintptr(c.vp), 0, 1, uintptr(unsafe.Pointer(&srcRect)))
	comCall(c.videoContext, 31 /* VideoProcessorSetStreamDestRect */, uintptr(c.vp), 0, 1, uintptr(unsafe.Pointer(&dstRect)))
	comCall(c.videoContext, 13 /* VideoProcessorSetOutputTargetRect */, uintptr(c.vp), 1, uintptr(unsafe.Pointer(&dstRect)))

	// 3. Pre-allocate NV12 VRAM ring pool (6 textures + cached output views).
	nv12Desc := d3d11Texture2DDesc{
		Width:      uint32(outW),
		Height:     uint32(outH),
		MipLevels:  1,
		ArraySize:  1,
		Format:     dxgiFormatNV12,
		SampleDesc: dxgiSampleDesc{Count: 1, Quality: 0},
		Usage:      d3d11UsageDefault,
		BindFlags:  d3d11BindRenderTarget | d3d11BindShaderResource,
	}
	vpovDesc := d3d11VPOVDesc{ViewDimension: d3d11VPOVDimensionTexture2D}

	c.nv12Pool = make([]nv12PoolSlot, 0, nativeNV12PoolSize)
	for i := 0; i < nativeNV12PoolSize; i++ {
		var tex, outView unsafe.Pointer
		hr = comCall(c.device, 5 /* CreateTexture2D */, uintptr(unsafe.Pointer(&nv12Desc)), 0, uintptr(unsafe.Pointer(&tex)))
		if !hrSucceeded(hr) || tex == nil {
			return hrError(fmt.Sprintf("CreateTexture2D(NV12[%d])", i), hr)
		}
		hr = comCall(c.videoDevice, 9 /* CreateVideoProcessorOutputView */, uintptr(tex), uintptr(c.vpEnum), uintptr(unsafe.Pointer(&vpovDesc)), uintptr(unsafe.Pointer(&outView)))
		if !hrSucceeded(hr) || outView == nil {
			comRelease(tex)
			return hrError(fmt.Sprintf("CreateVideoProcessorOutputView[%d]", i), hr)
		}
		c.nv12Pool = append(c.nv12Pool, nv12PoolSlot{tex: tex, outputView: outView})
	}
	c.nextPoolIdx = 0
	c.lastNV12Slot = -1
	c.hasLastNV12 = false
	return nil
}

// RecreateDuplication attaches the OS thread to the active Windows input desktop
// and reinitializes IDXGIOutputDuplication (and VideoProcessor if resolution changed).
func (c *NativeDXGICapturer) RecreateDuplication() (resolutionChanged bool, newSrcW, newSrcH int, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false, 0, 0, fmt.Errorf("capturer closed")
	}
	_ = attachThreadToInputDesktop()
	if c.dupl != nil {
		if c.frameAcquired {
			comCall(c.dupl, 14 /* ReleaseFrame */)
			c.frameAcquired = false
		}
		comRelease(c.dupl)
		c.dupl = nil
	}
	oldW, oldH := c.sourceW, c.sourceH
	if initErr := c.initDuplicationAndProcessorLocked(); initErr != nil {
		return false, 0, 0, initErr
	}
	return c.sourceW != oldW || c.sourceH != oldH, c.sourceW, c.sourceH, nil
}

// AcquireFrameNV12 grabs the next desktop frame, converts it in VRAM to NV12, and flushes the D3D11 queue.
func (c *NativeDXGICapturer) AcquireFrameNV12(timeoutMs uint32, drawMouse bool) (nv12Tex unsafe.Pointer, poolIdx int, timedOut bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.dupl == nil {
		return nil, -1, false, fmt.Errorf("dxgi duplication not active")
	}

	var frameInfo dxgiOutduplFrameInfo
	var desktopRes unsafe.Pointer
	hr := comCall(c.dupl, 8 /* AcquireNextFrame */, uintptr(timeoutMs), uintptr(unsafe.Pointer(&frameInfo)), uintptr(unsafe.Pointer(&desktopRes)))
	if isDXGIWaitTimeout(hr) {
		return nil, -1, true, nil
	}
	if isDXGIAccessLost(hr) {
		return nil, -1, false, errDXGIAccessLost
	}
	if isDXGIDeviceRemoved(hr) {
		return nil, -1, false, errDXGIDeviceRemoved
	}
	if !hrSucceeded(hr) || desktopRes == nil {
		return nil, -1, false, hrError("AcquireNextFrame", hr)
	}
	c.frameAcquired = true

	if frameInfo.AccumulatedFrames == 0 && frameInfo.LastPresentTime == 0 && !drawMouse {
		comRelease(desktopRes)
		comCall(c.dupl, 14 /* ReleaseFrame */)
		c.frameAcquired = false
		return nil, -1, true, nil
	}

	tex2D, qErr := comQueryInterface(desktopRes, &iidID3D11Texture2D)
	comRelease(desktopRes)
	if qErr != nil {
		comCall(c.dupl, 14 /* ReleaseFrame */)
		c.frameAcquired = false
		return nil, -1, false, qErr
	}

	comCall(c.context, 47 /* CopyResource */, uintptr(c.stagingBGRA), uintptr(tex2D))
	comRelease(tex2D)
	comCall(c.dupl, 14 /* ReleaseFrame */)
	c.frameAcquired = false

	if drawMouse && c.stagingGDI && c.stagingSurf1 != nil {
		c.overlayCursorOnStagingLocked()
	}

	if len(c.nv12Pool) == 0 {
		return nil, -1, false, fmt.Errorf("empty NV12 pool")
	}
	slotIdx := c.nextPoolIdx
	c.nextPoolIdx = (c.nextPoolIdx + 1) % len(c.nv12Pool)
	slot := c.nv12Pool[slotIdx]

	stream := d3d11VideoProcessorStream{
		Enable:        1,
		PInputSurface: c.vpInputView,
	}
	hr = comCall(c.videoContext, 53 /* VideoProcessorBlt */, uintptr(c.vp), uintptr(slot.outputView), 0, 1, uintptr(unsafe.Pointer(&stream)))
	if !hrSucceeded(hr) {
		return nil, -1, false, hrError("VideoProcessorBlt", hr)
	}
	comCall(c.context, 111 /* Flush */)

	c.lastNV12Slot = slotIdx
	c.hasLastNV12 = true
	return slot.tex, slotIdx, false, nil
}

func (c *NativeDXGICapturer) overlayCursorOnStagingLocked() {
	var hdc uintptr
	hr := comCall(c.stagingSurf1, 11 /* IDXGISurface1::GetDC */, 0 /* Discard=FALSE */, uintptr(unsafe.Pointer(&hdc)))
	if !hrSucceeded(hr) || hdc == 0 {
		return
	}
	defer comCall(c.stagingSurf1, 12 /* IDXGISurface1::ReleaseDC */, 0)

	var ci winCursorInfo
	ci.CbSize = uint32(unsafe.Sizeof(ci))
	ret, _, _ := procGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci)))
	if ret == 0 || (ci.Flags&winCursorShowing) == 0 || ci.HCursor == 0 {
		return
	}

	x := int(ci.PtScreenPos.X) - c.monLeft
	y := int(ci.PtScreenPos.Y) - c.monTop
	var ii winIconInfo
	if ok, _, _ := procGetIconInfo.Call(ci.HCursor, uintptr(unsafe.Pointer(&ii))); ok != 0 {
		if ii.HbmMask != 0 {
			procDeleteObject.Call(ii.HbmMask)
		}
		if ii.HbmColor != 0 {
			procDeleteObject.Call(ii.HbmColor)
		}
		x -= int(ii.XHotspot)
		y -= int(ii.YHotspot)
	}
	procDrawIconEx.Call(hdc, uintptr(int32(x)), uintptr(int32(y)), ci.HCursor, 0, 0, 0, 0, uintptr(winDINormal))
}

// LastNV12Texture returns the most recently converted NV12 texture pointer (nil if none yet).
func (c *NativeDXGICapturer) LastNV12Texture() unsafe.Pointer {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hasLastNV12 || c.lastNV12Slot < 0 || c.lastNV12Slot >= len(c.nv12Pool) {
		return nil
	}
	return c.nv12Pool[c.lastNV12Slot].tex
}

func (c *NativeDXGICapturer) D3D11Device() unsafe.Pointer {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.device
}

func (c *NativeDXGICapturer) AdapterLuid() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.adapterLuid
}

func (c *NativeDXGICapturer) OutputSize() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.outputW, c.outputH
}

func (c *NativeDXGICapturer) SourceSize() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sourceW, c.sourceH
}

func (c *NativeDXGICapturer) releasePipelineResourcesLocked() {
	for _, slot := range c.nv12Pool {
		comRelease(slot.outputView)
		comRelease(slot.tex)
	}
	c.nv12Pool = nil
	c.lastNV12Slot = -1
	c.hasLastNV12 = false

	comRelease(c.vpInputView)
	c.vpInputView = nil
	comRelease(c.vp)
	c.vp = nil
	comRelease(c.vpEnum)
	c.vpEnum = nil
	comRelease(c.stagingSurf1)
	c.stagingSurf1 = nil
	comRelease(c.stagingBGRA)
	c.stagingBGRA = nil
	c.stagingGDI = false
}

// Close releases all D3D11 and DXGI COM objects held by the capturer.
func (c *NativeDXGICapturer) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	if c.dupl != nil {
		if c.frameAcquired {
			comCall(c.dupl, 14 /* ReleaseFrame */)
			c.frameAcquired = false
		}
		comRelease(c.dupl)
		c.dupl = nil
	}
	c.releasePipelineResourcesLocked()
	comRelease(c.videoContext)
	c.videoContext = nil
	comRelease(c.videoDevice)
	c.videoDevice = nil
	comRelease(c.context)
	c.context = nil
	comRelease(c.device)
	c.device = nil
	comRelease(c.output)
	c.output = nil
	comRelease(c.adapter)
	c.adapter = nil
}
