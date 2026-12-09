package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
)

func TestBuildCaptureFilterForMonitor(t *testing.T) {
	base := BuildCaptureFilterEx("h264_nvenc", 1920, 1080, 1920, 1080, 60, true, false, false, false)
	m0 := BuildCaptureFilterForMonitor("h264_nvenc", 1920, 1080, 1920, 1080, 60, true, false, false, false, 0)
	if base != m0 {
		t.Fatalf("outputIdx=0 must stay byte-identical: got %q, want %q", m0, base)
	}
	if strings.Contains(m0, "output_idx=") {
		t.Fatalf("outputIdx=0 should omit output_idx option, got %q", m0)
	}
	m2 := BuildCaptureFilterForMonitor("h264_nvenc", 1920, 1080, 1920, 1080, 60, true, false, true, true, 2)
	wantPrefix := "ddagrab=output_idx=2:framerate=60:draw_mouse=1:dup_frames=true"
	if !strings.HasPrefix(m2, wantPrefix) {
		t.Fatalf("expected prefix %q, got %q", wantPrefix, m2)
	}
}

func TestMergeDXGIAndWin32Monitors(t *testing.T) {
	// Win32 order intentionally reversed relative to DXGI EnumOutputs, plus a 3rd display on a secondary GPU.
	dxgi := []MonitorInfo{
		{DDAGrabIndex: 0, DeviceName: `\\.\DISPLAY2`, Left: -1920, Top: 0, Width: 1920, Height: 1080, CaptureBackend: "dxgi"},
		{DDAGrabIndex: 1, DeviceName: `\\.\DISPLAY1`, Left: 0, Top: 0, Width: 2560, Height: 1440, Primary: true, CaptureBackend: "dxgi"},
	}
	win32 := []MonitorInfo{
		{DDAGrabIndex: -1, DeviceName: `\\.\DISPLAY3`, Left: 2560, Top: 0, Width: 1080, Height: 1920},
		{DDAGrabIndex: -1, DeviceName: `\\.\DISPLAY2`, Left: -1920, Top: 0, Width: 1920, Height: 1080},
		{DDAGrabIndex: -1, DeviceName: `\\.\DISPLAY1`, Left: 0, Top: 0, Width: 2560, Height: 1440, Primary: true},
	}

	merged := mergeDXGIAndWin32Monitors(dxgi, true, win32, 1920, 1080)
	if len(merged) != 3 {
		t.Fatalf("expected 3 monitors, got %d", len(merged))
	}
	if !merged[0].Primary || merged[0].DeviceName != `\\.\DISPLAY1` || merged[0].DDAGrabIndex != 1 || merged[0].CaptureBackend != "dxgi" {
		t.Fatalf("unexpected primary slot 0: %+v", merged[0])
	}
	if merged[1].DeviceName != `\\.\DISPLAY2` || merged[1].DDAGrabIndex != 0 || merged[1].Left != -1920 || merged[1].CaptureBackend != "dxgi" {
		t.Fatalf("unexpected secondary DXGI slot 1: %+v", merged[1])
	}
	if merged[2].DeviceName != `\\.\DISPLAY3` || merged[2].DDAGrabIndex != -1 || merged[2].CaptureBackend != "gdi" {
		t.Fatalf("expected secondary-GPU display to tag DDAGrabIndex=-1/gdi, got %+v", merged[2])
	}
	for i, m := range merged {
		if m.Index != i {
			t.Fatalf("expected sequential index %d, got %d", i, m.Index)
		}
	}
}

func TestMergeDXGIAndWin32MonitorsFallbacks(t *testing.T) {
	// Empty lists produce synthetic primary screen.
	synth := mergeDXGIAndWin32Monitors(nil, false, nil, 1600, 900)
	if len(synth) != 1 || !synth[0].Primary || synth[0].Width != 1600 || synth[0].Height != 900 || synth[0].DDAGrabIndex != 0 {
		t.Fatalf("unexpected synthetic fallback monitor: %+v", synth)
	}
	// DXGI query failure must not downgrade Win32 displays to GDI.
	win32 := []MonitorInfo{
		{DeviceName: `\\.\DISPLAY1`, Width: 1920, Height: 1080, Primary: true},
		{DeviceName: `\\.\DISPLAY2`, Left: 1920, Width: 1920, Height: 1080},
	}
	noDXGI := mergeDXGIAndWin32Monitors(nil, false, win32, 1920, 1080)
	if noDXGI[0].CaptureBackend != "dxgi" || noDXGI[1].DDAGrabIndex != 1 {
		t.Fatalf("unexpected Win32-only fallback: %+v", noDXGI)
	}
}

func TestMapCoordsToMonitorNegativeAndPortrait(t *testing.T) {
	leftMon := MonitorInfo{Index: 1, Left: -1920, Top: -200, Width: 1920, Height: 1080}
	vx, vy, vw, vh := -1920, -200, 5560, 2120

	tx, ty := mapCoordsToMonitor(0.0, 0.0, leftMon, vx, vy, vw, vh)
	if tx != -1920 || ty != -200 {
		t.Fatalf("expected (-1920, -200), got (%d, %d)", tx, ty)
	}
	tx, ty = mapCoordsToMonitor(0.5, 0.5, leftMon, vx, vy, vw, vh)
	if tx != -960 || ty != 340 {
		t.Fatalf("expected (-960, 340), got (%d, %d)", tx, ty)
	}
	// Out-of-bounds input must clamp inside the targeted monitor rectangle.
	tx, ty = mapCoordsToMonitor(1.5, -0.5, leftMon, vx, vy, vw, vh)
	if tx != -1 || ty != -200 {
		t.Fatalf("expected clamped (-1, -200), got (%d, %d)", tx, ty)
	}

	portrait := MonitorInfo{Index: 2, Left: 2560, Top: 0, Width: 1080, Height: 1920}
	tx, ty = mapCoordsToMonitor(1.0, 1.0, portrait, vx, vy, vw, vh)
	if tx != 3639 || ty != 1919 {
		t.Fatalf("expected portrait bottom-right (3639, 1919), got (%d, %d)", tx, ty)
	}
}

func TestBuildGDICaptureInputArgsWithOffset(t *testing.T) {
	mon := MonitorInfo{Index: 1, Left: -1920, Top: 120, Width: 1920, Height: 1080}
	joined := strings.Join(buildGDICaptureInputArgs(mon, 60, false), " ")
	for _, want := range []string{"-f gdigrab", "-framerate 60", "-draw_mouse 0", "-offset_x -1920", "-offset_y 120", "-video_size 1920x1080", "-i desktop"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in gdigrab args: %s", want, joined)
		}
	}
}

func TestResolveMonitorHotUnplugAndBroadcasterSelect(t *testing.T) {
	origOverride := monitorEnumOverride
	defer func() {
		monitorStateMu.Lock()
		monitorEnumOverride = origOverride
		cachedMonitors = nil
		monitorStateMu.Unlock()
	}()

	displays := []MonitorInfo{
		{Index: 0, DDAGrabIndex: 0, DeviceName: `\\.\DISPLAY1`, Label: "Монитор 1 (Основной) · 1920×1080", Width: 1920, Height: 1080, Primary: true, CaptureBackend: "dxgi"},
		{Index: 1, DDAGrabIndex: 1, DeviceName: `\\.\DISPLAY2`, Label: "Монитор 2 · 1080×1920", Left: 1920, Width: 1080, Height: 1920, CaptureBackend: "dxgi"},
	}
	monitorStateMu.Lock()
	monitorEnumOverride = func() []MonitorInfo { return displays }
	monitorStateMu.Unlock()

	b := &ScreenBroadcaster{
		tracks: make(map[SampleWriterTrack]struct{}),
		config: CaptureConfig{Width: 1920, Height: 1080, FPS: 60},
	}
	mon, list, err := b.SetMonitorIndex(1)
	if err != nil {
		t.Fatalf("unexpected SetMonitorIndex(1) error: %v", err)
	}
	if mon.Index != 1 || len(list) != 2 || b.GetMonitorIndex() != 1 {
		t.Fatalf("unexpected monitor state after select: mon=%+v len=%d idx=%d", mon, len(list), b.GetMonitorIndex())
	}
	// Switching 16:9 -> 9:16 resets explicit scaling to native (0x0) to avoid stretching.
	if b.config.Width != 0 || b.config.Height != 0 {
		t.Fatalf("expected native resolution reset on aspect ratio change, got %dx%d", b.config.Width, b.config.Height)
	}
	if _, _, err := b.SetMonitorIndex(5); err == nil {
		t.Fatal("expected error for out-of-range monitor index")
	}
	if _, _, err := b.SetMonitorIndex(-1); err == nil {
		t.Fatal("expected error for negative monitor index")
	}

	// Simulate unplugging display 1.
	displays = displays[:1]
	resolved, _, fellBack := ResolveActiveMonitor(1, true)
	if !fellBack || resolved.Index != 0 {
		t.Fatalf("expected fallback to primary index 0, got index=%d fellBack=%v", resolved.Index, fellBack)
	}
}

func TestMonitorIPCOpcodesRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	want := []MonitorInfo{
		{Index: 0, DDAGrabIndex: 0, DeviceName: `\\.\DISPLAY1`, Width: 1920, Height: 1080, Primary: true, CaptureBackend: "dxgi"},
		{Index: 1, DDAGrabIndex: -1, DeviceName: `\\.\DISPLAY2`, Left: -1280, Width: 1280, Height: 720, CaptureBackend: "gdi"},
	}
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeIPC(&buf, ipcMsgMonitors, raw); err != nil {
		t.Fatal(err)
	}
	var sel [4]byte
	binary.BigEndian.PutUint32(sel[:], 1)
	if err := writeIPC(&buf, ipcMsgSelectMonitor, sel[:]); err != nil {
		t.Fatal(err)
	}
	if err := writeIPC(&buf, ipcMsgGetMonitors, nil); err != nil {
		t.Fatal(err)
	}

	r := bytes.NewReader(buf.Bytes())
	typ, payload, err := readIPC(r)
	if err != nil || typ != ipcMsgMonitors {
		t.Fatalf("read ipcMsgMonitors failed: typ=0x%x err=%v", typ, err)
	}
	var got []MonitorInfo
	if err := json.Unmarshal(payload, &got); err != nil || !monitorsEqual(got, want) {
		t.Fatalf("decoded monitors mismatch: got=%+v want=%+v err=%v", got, want, err)
	}

	typ, payload, err = readIPC(r)
	if err != nil || typ != ipcMsgSelectMonitor || int(int32(binary.BigEndian.Uint32(payload))) != 1 {
		t.Fatalf("read ipcMsgSelectMonitor failed: typ=0x%x payload=%x err=%v", typ, payload, err)
	}

	typ, payload, err = readIPC(r)
	if err != nil || typ != ipcMsgGetMonitors || len(payload) != 0 {
		t.Fatalf("read ipcMsgGetMonitors failed: typ=0x%x len=%d err=%v", typ, len(payload), err)
	}
}
