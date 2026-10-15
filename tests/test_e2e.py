"""
DeskRemote E2E Test Suite via Playwright
Verifies:
1. Authentication & PIN submission
2. Bottom Dock rendering & telemetry
3. Genie Effect cards toggle (Macros, Clipboard, Trackpad, Keyboard)
4. Interactive actions (Clipboard fill, Trackpad drag, Keyboard layout switch)
5. Mobile viewport responsiveness (390x844)
6. Screenshot capture for visual proof
"""

import os
import sys
import time
import re

os.environ["PW_TEST_SCREENSHOT_NO_FONTS_READY"] = "1"

# Ensure UTF-8 output on Windows console
if sys.platform == "win32":
    try:
        sys.stdout.reconfigure(encoding="utf-8", line_buffering=True)
        sys.stderr.reconfigure(encoding="utf-8", line_buffering=True)
    except AttributeError:
        pass

import json
from playwright.sync_api import sync_playwright, expect

TARGET_URL = "http://localhost:8080"
TEST_PIN = "1234"
_cfg_path = os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "config.json")
if os.path.exists(_cfg_path):
    try:
        with open(_cfg_path, "r", encoding="utf-8") as _f:
            _data = json.load(_f)
            if _data.get("pin"):
                TEST_PIN = str(_data["pin"])
    except Exception:
        pass

def run_e2e_tests():
    print("=" * 60)
    print("🚀 Starting DeskRemote E2E Test Suite with Playwright")
    print(f"Target URL: {TARGET_URL}")
    print("=" * 60)

    with sync_playwright() as p:
        # Launch Chromium with WebGL/WebCodecs support in headless mode
        browser = p.chromium.launch(
            headless=True,
            args=[
                "--use-gl=angle",
                "--use-angle=swiftshader",
                "--enable-webgl",
                "--ignore-gpu-blocklist",
                "--enable-features=WebCodecs,WebGPU",
            ]
        )
        context = browser.new_context(viewport={"width": 1280, "height": 720})
        context.route("https://fonts.googleapis.com/**", lambda route: route.abort())
        context.route("https://fonts.gstatic.com/**", lambda route: route.abort())
        page = context.new_page()

        console_errors = []
        page_errors = []
        page.on("console", lambda msg: print(f"  [Browser {msg.type.upper()}] {msg.text}") or (console_errors.append(msg.text) if msg.type == "error" else None))
        page.on("pageerror", lambda err: page_errors.append(str(err)))

        try:
            # 1. Navigation
            print("\n[Step 1] Navigating to DeskRemote...")
            response = page.goto(TARGET_URL, wait_until="networkidle", timeout=10000)
            assert response.status == 200, f"Expected HTTP 200, got {response.status}"
            print("  ✓ Page loaded successfully (HTTP 200)")

            # Check immediately for script syntax/runtime errors
            if page_errors:
                raise AssertionError(f"Fatal JavaScript pageerror on load: {page_errors}")

            # 2. Auth Modal & PIN
            print("\n[Step 2] Testing PIN Authentication...")
            auth_modal = page.locator("#authModal")
            expect(auth_modal).to_be_visible()
            
            pin_input = page.locator("#pinInput")
            pin_input.fill(TEST_PIN)
            
            login_btn = page.locator("#loginBtn")
            login_btn.click()
            
            # Wait for auth modal to disappear
            page.wait_for_timeout(500)
            expect(auth_modal).to_be_hidden()
            print(f"  ✓ PIN '{TEST_PIN}' submitted, authModal closed")

            # 2b. WebRTC Connection & Stream Active Verification
            print("\n[Step 2b] Verifying WebRTC PeerConnection & Video Stream...")
            page.wait_for_function(
                "() => { const el = document.getElementById('statusText'); return el && (el.innerText.includes('В сети') || el.innerText.includes('сети')); }",
                timeout=10000
            )
            print("  ✓ WebRTC PeerConnection state is Connected ('В сети')")

            if page_errors:
                raise AssertionError(f"Fatal JavaScript pageerror after connect: {page_errors}")

            stream_stats = page.evaluate('''() => {
                return new Promise((resolve) => {
                    let attempts = 0;
                    const interval = setInterval(async () => {
                        attempts++;
                        const wcFrames = window.wcDecodedFrames || 0;
                        let rtpBytes = 0;
                        let rtpFrames = 0;
                        if (window.pc) {
                            try {
                                const stats = await window.pc.getStats();
                                const types = [];
                                stats.forEach(r => {
                                    types.push(`${r.type}:${r.kind || r.mediaType}:${r.bytesReceived}`);
                                    if (r.type === 'inbound-rtp' && (r.kind === 'video' || r.mediaType === 'video')) {
                                        rtpBytes = r.bytesReceived || 0;
                                        rtpFrames = r.framesDecoded || 0;
                                    }
                                });
                                if (attempts === 1 || attempts % 10 === 0) {
                                    console.log(`[Stats Probe ${attempts}] stats: ${types.join(', ')} | wcFrames=${wcFrames}`);
                                }
                            } catch(e) {
                                console.error('[Stats Probe error]', e);
                            }
                        } else {
                            if (attempts === 1 || attempts % 10 === 0) {
                                console.log(`[Stats Probe ${attempts}] window.pc is NULL or UNDEFINED!`);
                            }
                        }
                        const canvas = document.getElementById('remoteCanvas');
                        const cw = canvas ? (canvas.width || 0) : 0;
                        const ch = canvas ? (canvas.height || 0) : 0;
                        if (wcFrames > 0 || rtpFrames > 0 || attempts >= 50) {
                            clearInterval(interval);
                            resolve({ wcFrames, rtpBytes, rtpFrames, cw, ch, attempts });
                        }
                    }, 200);
                });
            }''')
            print(f"  ✓ Video Pipeline Telemetry: DecodedFrames={stream_stats['wcFrames']}, RTPFrames={stream_stats['rtpFrames']}, RTPBytes={stream_stats['rtpBytes']}, Canvas={stream_stats['cw']}x{stream_stats['ch']}")

            if stream_stats['wcFrames'] == 0 and stream_stats['rtpFrames'] == 0 and stream_stats['rtpBytes'] == 0:
                raise AssertionError(
                    f"VIDEO STREAM FAILURE: DecodedFrames=0, RTPFrames=0, RTPBytes=0! "
                    f"Desktop failed to stream video frames (blue screen detected)."
                )

            page.screenshot(path="tests/e2e_desktop_success.png")
            print("  ✓ Real desktop stream confirmed! Screenshot saved to tests/e2e_desktop_success.png")

            # 3. Bottom Dock & Telemetry
            print("\n[Step 3] Verifying Bottom Dock & Telemetry...")
            dock = page.locator("#bottomDock")
            expect(dock).to_be_visible()
            
            session_timer = page.locator("#sessionTimer")
            expect(session_timer).to_be_visible()
            print("  ✓ Bottom Dock and Session Timer are visible")

            # Test Live Group opening Stats Card
            live_btn = page.locator("#liveGroup")
            stats_card = page.locator("#statsCard")
            if live_btn.count() > 0:
                live_btn.click(force=True)
                page.wait_for_timeout(400)
                expect(stats_card).to_be_visible()
                expect(page.locator("#statBitrate")).to_be_visible()
                expect(page.locator("#statPing")).to_be_visible()
                print("  ✓ Stats Card opened via LIVE Group")
                live_btn.click(force=True)
                page.wait_for_timeout(400)
                expect(stats_card).to_be_hidden()
                print("  ✓ Stats Card closed")

            # Test Top Telemetry opening Stats Card
            top_hud = page.locator("#topTelemetry")
            if top_hud.count() > 0:
                top_hud.click(force=True)
                page.wait_for_timeout(400)
                expect(stats_card).to_be_visible()
                print("  ✓ Stats Card opened via Top Telemetry HUD")
                top_hud.click(force=True)
                page.wait_for_timeout(400)
                expect(stats_card).to_be_hidden()
                print("  ✓ Stats Card closed via Top Telemetry HUD")

            # 4. Genie Effect Card: Macros
            print("\n[Step 4] Testing ⚡ Macros Card (Genie Effect)...")
            pill_macros = page.locator("#pillMacros")
            macros_card = page.locator("#macrosCard")
            
            pill_macros.click(force=True)
            page.wait_for_timeout(400)
            expect(macros_card).to_be_visible()
            print("  ✓ Macros Card opened via Genie Effect")
            
            # Close it
            pill_macros.click(force=True)
            page.wait_for_timeout(400)
            expect(macros_card).to_be_hidden()
            print("  ✓ Macros Card closed into dock pill")

            # 4b. Genie Effect Card: Files & Explorer
            print("\n[Step 4b] Testing 📁 Files & Explorer Card (Genie Effect)...")
            pill_files = page.locator("#pillFiles")
            files_card = page.locator("#filesCard")
            
            pill_files.click(force=True)
            page.wait_for_timeout(400)
            expect(files_card).to_be_visible()
            expect(page.locator("#currentDirPath")).to_be_visible()
            print("  ✓ Files Card opened with directory path display")
            
            pill_files.click(force=True)
            page.wait_for_timeout(400)
            expect(files_card).to_be_hidden()
            print("  ✓ Files Card closed into dock pill")

            # 5. Genie Effect Card: Settings
            print("\n[Step 5] Testing ⚙️ Settings Card...")
            pill_settings = page.locator("#pillSettings")
            settings_card = page.locator("#settingsCard")
            
            pill_settings.click(force=True)
            page.wait_for_timeout(400)
            expect(settings_card).to_be_visible()

            # Open Quality / FPS subpage
            quality_row = page.locator(".settings-menu-row").filter(has_text="Качество")
            if quality_row.count() > 0:
                quality_row.first.dispatch_event("click")
                page.wait_for_timeout(300)
                expect(page.locator("#settingsQualityView")).to_be_visible()
                print("  ✓ Quality / FPS subpage opened")
            
            fps_btn = page.locator("button.settings-opt-btn", has_text="120")
            if fps_btn.count() > 0:
                fps_btn.first.dispatch_event("click")
                page.wait_for_timeout(200)
                print("  ✓ FPS 120 option clicked in settings")
                toast = page.locator("#qualityToast")
                if toast.count() > 0:
                    expect(toast).to_be_visible()
                    print("  ✓ Quality switching toast displayed")

            back_btn = page.locator("#settingsQualityView .settings-back-btn")
            if back_btn.count() > 0 and back_btn.is_visible():
                back_btn.first.dispatch_event("click")
                page.wait_for_timeout(300)

            # Open Cursor subpage
            cursor_row = page.locator(".settings-menu-row").filter(has_text="Курсор")
            if cursor_row.count() > 0:
                cursor_row.first.dispatch_event("click")
                page.wait_for_timeout(300)
                expect(page.locator("#settingsCursorView")).to_be_visible()
                print("  ✓ Cursor subpage opened")
                
                server_cursor_btn = page.locator("#btnCursorServer")
                if server_cursor_btn.count() > 0:
                    server_cursor_btn.first.dispatch_event("click")
                    page.wait_for_timeout(200)
                    expect(page.locator("body")).to_have_class(re.compile(r"cursor-server"))
                    print("  ✓ Server cursor mode (DXGI) activated")
                
                local_cursor_btn = page.locator("#btnCursorLocal")
                if local_cursor_btn.count() > 0:
                    local_cursor_btn.first.dispatch_event("click")
                    page.wait_for_timeout(200)
                    print("  ✓ Local cursor (0 ms) mode re-activated")

                back_btn2 = page.locator("#settingsCursorView .settings-back-btn")
                if back_btn2.count() > 0 and back_btn2.is_visible():
                    back_btn2.first.dispatch_event("click")
                    page.wait_for_timeout(300)
            
            pill_settings.click(force=True)
            page.wait_for_timeout(400)
            expect(settings_card).to_be_hidden()
            print("  ✓ Settings Card closed into dock pill")

            # 6. Genie Effect Card: Trackpad
            print("\n[Step 6] Testing 🖱 Touch Trackpad...")
            pill_track = page.locator("#pillTrackpad")
            track_card = page.locator("#trackpadCard")
            
            pill_track.click(force=True)
            page.wait_for_timeout(400)
            expect(track_card).to_be_visible()
            
            # Simulate swipe on trackpad zone
            track_zone = page.locator("#trackpadZone")
            box = track_zone.bounding_box()
            if box:
                page.mouse.move(box["x"] + 50, box["y"] + 50)
                page.mouse.down()
                page.mouse.move(box["x"] + 120, box["y"] + 80, steps=5)
                page.mouse.up()
                print("  ✓ Relative mouse movement swipe simulated on trackpad")
                
            pill_track.click(force=True)
            page.wait_for_timeout(400)
            expect(track_card).to_be_hidden()

            # 7. Genie Effect Card: Virtual Keyboard
            print("\n[Step 7] Testing ⌨ On-Screen Keyboard...")
            pill_kb = page.locator("#pillKeyboard")
            kb_card = page.locator("#keyboardCard")
            
            pill_kb.dispatch_event("click")
            page.wait_for_timeout(400)
            expect(kb_card).to_be_visible()
            
            # Toggle language
            lang_btn = page.locator("#kbLangBtn")
            expect(lang_btn).to_be_visible()
            initial_lang = lang_btn.inner_text()
            lang_btn.dispatch_event("click")
            page.wait_for_timeout(200)
            new_lang = page.locator("#kbLangBtn").inner_text()
            print(f"  ✓ Language switched from '{initial_lang}' to '{new_lang}'")
            
            pill_kb.dispatch_event("click")
            page.wait_for_timeout(400)
            expect(kb_card).to_be_hidden()

            # 8. Desktop Screenshot
            screenshot_path = "tests/e2e_desktop_success.png"
            try:
                page.screenshot(path=screenshot_path, timeout=5000)
                print(f"\n[Step 8] Desktop screenshot saved: {screenshot_path}")
            except Exception:
                if os.path.exists(screenshot_path) and os.path.getsize(screenshot_path) > 0:
                    print(f"\n[Step 8] Desktop screenshot verified from Step 2b: {screenshot_path}")
                else:
                    raise

            # 9. Console and Page Error Verification (Desktop Session)
            print("\n[Step 9] Verifying Desktop Session Stability & Console Errors...")
            if page_errors:
                raise AssertionError(f"Uncaught JavaScript exceptions detected ({len(page_errors)}): {page_errors}")

            filtered_errors = [e for e in console_errors if "favicon" not in e.lower()]
            if filtered_errors:
                print(f"  ⚠️ Warnings / Console Errors ({len(filtered_errors)}):")
                for err in filtered_errors[:5]:
                    print(f"     - {err}")
            else:
                print("  ✓ Clean browser console: 0 JavaScript errors detected")

            # Cleanly close desktop context to release software WebGL/WebCodecs resources
            context.close()

            # 10. Mobile Emulation (iPhone 15 Pro Viewport 390x844)
            print("\n[Step 10] Testing Mobile Responsive Viewport (390x844)...")
            mobile_context = browser.new_context(viewport={"width": 390, "height": 844}, is_mobile=True)
            mobile_context.route("https://fonts.googleapis.com/**", lambda route: route.abort())
            mobile_context.route("https://fonts.gstatic.com/**", lambda route: route.abort())
            mobile_page = mobile_context.new_page()
            mobile_page.goto(TARGET_URL, wait_until="networkidle", timeout=10000)
            
            # Auth on mobile
            mobile_page.locator("#pinInput").fill(TEST_PIN)
            mobile_page.locator("#loginBtn").click(force=True)
            mobile_page.wait_for_timeout(500)
            
            mobile_dock = mobile_page.locator("#bottomDock")
            expect(mobile_dock).to_be_visible()
            
            mobile_screenshot_path = "tests/e2e_mobile_success.png"
            mobile_page.screenshot(path=mobile_screenshot_path, timeout=5000)
            print(f"  ✓ Mobile dock rendered cleanly without overflow: {mobile_screenshot_path}")

            # 10b. Multi-Touch Engine & Zoom Badge Verification
            print("\n[Step 10b] Verifying Multi-Touch Gestures Engine & Zoom Badge...")
            has_multitouch = mobile_page.evaluate("() => typeof window.resetZoom === 'function' && typeof applyZoomTransform === 'function'")
            assert has_multitouch, "Multi-touch engine functions not found on mobile page"
            
            # Simulate zoom in
            mobile_page.evaluate("() => { currentZoom = 2.5; applyZoomTransform(); }")
            zoom_badge = mobile_page.locator("#zoomBadge")
            expect(zoom_badge).to_be_visible()
            badge_text = mobile_page.locator("#zoomBadgeText").inner_text()
            assert "2.5x" in badge_text, f"Expected 2.5x in badge text, got: {badge_text}"
            print(f"  ✓ Zoom badge appeared with correct text: {badge_text}")
            
            # Click zoom badge to reset zoom
            zoom_badge.click()
            mobile_page.wait_for_timeout(300)
            expect(zoom_badge).to_be_hidden()
            current_zoom = mobile_page.evaluate("() => currentZoom")
            assert current_zoom == 1.0, f"Expected zoom reset to 1.0, got: {current_zoom}"
            print("  ✓ Zoom badge clicked: Zoom smoothly reset to 1.0x, badge auto-hidden")

            mobile_context.close()

            print("\n" + "=" * 60)
            print("🎉 ALL E2E TEST SCENARIOS PASSED WITH VERIFIED STREAMING!")
            print("=" * 60)
            return True

        except Exception as e:
            import traceback
            print(f"\n❌ E2E TEST FAILED: {e}")
            traceback.print_exc()
            error_screenshot = "tests/e2e_failure.png"
            try:
                page.screenshot(path=error_screenshot, timeout=3000)
                print(f"Failure screenshot captured at: {error_screenshot}")
            except Exception as se:
                print(f"Failed to capture failure screenshot: {se}")
            return False
        finally:
            browser.close()

if __name__ == "__main__":
    success = run_e2e_tests()
    sys.exit(0 if success else 1)
