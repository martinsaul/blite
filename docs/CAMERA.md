# Cameras as a share source

## Status (December 2026)

| # | Scope | State |
|---|---|---|
| C1 | gst device monitor, caps flattening, typed bus errors | released (d9aad94) |
| C2 | `internal/camera`, `blite -cameras`, Windows plugins `jpeg videofilter directshow` | released (d9aad94) |
| C3 | `camera:` source in media | branch `camera-share` |
| C4 | session and app | branch `camera-share` |
| C5 | UI | partly, branch `camera-share`: a *Cameras* section in both pickers |
| C6-C8 | picker preview, paired audio, picture-in-picture | not started |

Where the code differs from the plan below:

- **Pipeline:** the camera's launch string (source, mode caps, leaky queue,
  MJPEG decoder) feeds dev's `captureChain` and pacer like any capture. A
  camera's end of stream stops at the pacer's `fresh` appsink, so the pacer
  reports it (`pacer.reportEOS`); the stall watchdog restarts its clock
  while the capture is paused for nobody watching (`VideoSource.SetIdle`).
- **Step-downs:** no separate `camCap`. A camera steps down like a screen
  (`s.res` lower, `resWant` keeps the choice and is retried later);
  `FitSource` then fits the camera below the chosen size.
- **Fit notes:** two whole sentences ("Your camera gives at most 720p at
  30 fps; sharing at that." and "...; sharing at 720p at 10 fps."), so they
  are catalog keys.
- **UI:** no third home tile yet. The picker behind *A window* (and
  *Share a window...* in a call) lists cameras under *Cameras*, and the web
  UI has a *Cameras* group. No privacy button and no picker preview yet.
- **Audio:** cameras share no sound by default; the paired microphone (C7)
  isn't built.
- **Camera and screen at once:** not built (see section 7).

## Trying it without a camera

`BLITE_FAKE_CAMERAS=1` adds three test cameras (an MJPEG 720p30 webcam, a
YUY2 1080p60 capture card, and one whose stream ends after 20 frames) to
`blite -cameras`, both pickers and `-source camera:test-mjpeg720`.

## The November plan


The plan as written in November 2026, before C1. The status section below says what was built and where it differs.

### Findings that changed the plan

1. **The GStreamer bindings have no device monitor.** `internal/gst/gst.go` is a small hand-written cgo layer: launch, find by name, pull, push, bus errors, counters. Device listing, a caps reader and hotplug messages have to be added as new C helpers. That is about 150 lines and follows the existing pattern.
2. **Windows plugin bundling** (`scripts/build-windows.sh`, the `plugins=` list, checked against the 1.28 MSVC SDK in `~/.cache/blite-winsdk`):
   - **Already bundled:** `mediafoundation`, which provides `mfvideosrc` (properties `device-path`, `device-name`, `device-index`; it can output `image/jpeg`) and `mfdeviceprovider`. Also bundled: `libav` (`avdec_mjpeg`), `compositor`, `wasapi2` (`wasapi2deviceprovider`, which exposes `device.id` and `device.enumerator-name`), and `qsv` (`qsvjpegdec`).
   - **In the SDK but not bundled:** `winks` (`ksvideosrc`), `directshow` (`dshowvideosrc`, `dshowdeviceprovider`), `jpeg` (`jpegdec`, which needs `jpeg8.dll`; the objdump walk copies it) and `videofilter` (`videoflip`).
   - **Recommendation:** add `jpeg videofilter directshow` to the list. Don't ship `winks`: `ksvideosrc` is the legacy path and sees the same Kernel Streaming devices as Media Foundation. The camera that needs a fallback is **OBS Virtual Camera, which is a DirectShow filter**. Neither `mfvideosrc` nor `ksvideosrc` lists it; `dshowvideosrc` does. The PO should confirm this on the laptop.
3. **Linux packaging** (`scripts/build-deb.sh`): the package already depends on `plugins-good` (`v4l2src`, `jpegdec`, `videoflip`) and `gstreamer1.0-pipewire` (`pipewiresrc`). Nothing new is needed.
4. **The PipeWire device provider hides `v4l2deviceprovider`** by default. Call `gst_device_monitor_set_show_all_devices(TRUE)` and remove duplicates ourselves.
5. **Windows device paths can't go into a `gst_parse_launch` string.** A path like `\\?\usb#vid_...{guid}\global` has backslashes, which the parser treats as escapes. Set the path with `Element.SetString` after `launch()` and before `p.start()`. `startVideoSource` already gets its elements by name at that point, so this fits.
6. **Wayland:** `capture.List` fails without X11. Camera listing must not depend on it, so Wayland users can still share a camera.
7. **Protocol: each peer gets one own video track**, `"screen"` (`rtc/mesh.go` `newPeer`). Quality layers are switched inside that one track by `forwarder`; they are not separate simulcast tracks. Relays add `screen-low` plus N slot tracks per relayed member. A second own track would change the protocol (details in section 7).

---

## 1. Device enumeration

**New package `internal/camera`.** Keep `capture` for screens and windows; it imports gst, and there is no import cycle.

**gst shim, new file `internal/gst/devices.go` with C helpers:**
- `blite_list_devices(const char *classes, ...)`: creates a `GstDeviceMonitor`, adds a filter for `"Video/Source"` (and `"Audio/Source"` for section 4), sets show-all-devices to TRUE, then start, `get_devices`, stop.
- For each device it returns: display name, device class, a flattened copy of `gst_device_get_properties` (`device.api`, `device.path`, `api.v4l2.path`, `object.serial`, `node.name`, `device.id`), and **flattened caps**.
- Caps are flattened in C, not parsed from strings in Go. Each caps structure becomes `{media, format, w|wmin..wmax, h|hmin..hmax, fps list or range}`. Lists and ranges are expanded in C.
- Go API:
  - `gst.ListDevices(class string) ([]Device, error)`
  - `gst.NewDeviceWatch(class) (*DeviceWatch, error)` with `Next(timeout) (DeviceEvent, bool)`. It reads `GST_MESSAGE_DEVICE_ADDED`, `_REMOVED` and `_CHANGED` with `gst_bus_timed_pop_filtered`, so no GLib main loop is needed.
  - `Close()`
- Test hook: `gst.ParseCapsModes(capsString)`, so the flattening can be tested on the dev host without a device.

**`internal/camera`:**
```go
type Camera struct {
    ID      string // 12 hex chars: sha256(backend + "\x00" + stable path)[:6]
    Name    string // friendly; duplicates get " (2)"
    Backend string // "mf" | "dshow" | "v4l2" | "pipewire" | "test"
    Path    string // device-path / /dev/v4l/by-id/... / object.serial; never shown, never logged
    Modes   []Mode
    Audio   string // paired audio input (section 4), "" if none
}
func List() ([]Camera, error)                 // cached 5 s; runs off the UI thread
func Lookup(id string) (Camera, error)        // ErrNotFound -> "camera isn't connected"
func Watch(ctx context.Context, changed func())
```
- **Backend choice and duplicates:**
  - Windows: use the Media Foundation devices, then add DirectShow devices whose path doesn't match any Media Foundation path (case-insensitive). Those are virtual cameras such as OBS.
  - Linux: use `v4l2` devices, then add PipeWire devices whose `api.v4l2.path` isn't already listed. Those are libcamera-only cameras, for example Intel IPU6 laptops. `v4l2loopback` shows up through v4l2.
- **Stable IDs:** hash the most stable path available.
  - Windows: the symbolic-link device path, which is stable per device and USB port.
  - Linux: resolve `device.path` through the `/dev/v4l/by-id/*` symlinks. If there is no match, use `/dev/videoN`; that is the case for v4l2loopback, which has a fixed `video_nr`.
  - Hashing keeps the source string free of escaping problems and keeps USB serials out of logs and `/api/state`.
  - If a saved ID no longer resolves (for example the camera moved to another USB port) and exactly one camera has the same name, use that camera.
- **Source string:** `camera:<id>`, for example `camera:3f9a01c2b7e4`. Fake devices for tests use `camera:test-mjpeg720`, `camera:test-yuy2-1080p60` and `camera:test-fail`.
- **Hotplug:** list on demand when the picker opens, plus the Refresh button. While the picker is open, a `camera.Watch` goroutine re-lists on device events. A monitor never runs in the background otherwise. An unplug during a call is caught by the pipeline (section 6).
- `BLITE_FAKE_CAMERAS=1` adds the test devices to `List()`, for `cmd/blite-uidemo`, the width tests and a no-hardware smoke test on Windows.
- New flag `blite -cameras` in `cmd/blite/main.go`, next to `-sources`. It prints each camera's ID, name, backend, its modes, the mode chosen for each built-in preset, and (on Windows) the privacy registry state. This is the first tool for the PO.

## 2. Formats and negotiation

**Picking the mode is a pure Go function in `camera/mode.go`, chosen before launch.** Don't leave it to GStreamer caps negotiation, so it can be unit-tested and logged.
```go
type Mode struct{ Media, Format string; W, H int; FPSNum, FPSDen int; /* ranges */ }
func PickMode(ms []Mode, wantH, wantFPS int) Mode
```
Ranking:
1. Modes with fps ≥ min(wantFPS, 30), because motion matters for cameras.
2. Among those, the smallest height ≥ wantH. Otherwise the largest height. This avoids decoding 4K MJPEG to send 720p.
3. fps closest to wantFPS, and at least it.
4. 16:9 before 4:3.
5. Raw before MJPEG when both qualify. USB2 cameras advertise raw 1080p only at about 5 fps, so step 1 already rules that out.
6. Raw formats in the order NV12 > YUY2 > others.
7. A width or height *range* (v4l2loopback, PipeWire, OBS) is clamped to the wanted size.

**`Fit(cam, LayerOpts) (LayerOpts, Mode, note string)`:**
- Resolution becomes the largest of 720p, 1080p and 2160p whose height is ≤ the mode height. 720p is the floor; a 480p webcam is scaled up and letterboxed by the existing `videoscale`.
- FPS becomes min(preset fps, mode fps), rounded to a step of 5, so 29.97 becomes 30.
- The note reads, for example, "Your camera gives at most 720p at 30 fps; sharing at that."

**Pipeline**, a new `cameraElements` in `media/camera.go`, called from `targetElements` for `kind == "camera"`:
```
<src name=camsrc> ! <image/jpeg|video/x-raw,format=F>,width=W,height=H,framerate=N/D
  ! queue max-size-buffers=2 leaky=downstream [! jpegdec max-errors=-1 | avdec_mjpeg max-errors=-1]
  ! videoconvert ! videoscale ! videorate ! video/x-raw,format=NV12,...   (existing chain)
```
- Source per backend:
  - `mfvideosrc` with `device-path`
  - `dshowvideosrc` with `device`
  - `v4l2src` with `device`
  - `pipewiresrc` with `target-object`
  - for tests, `videotestsrc is-live=true pattern=smpte [! jpegenc]`
- The device property is set after `launch()` through `p.element("camsrc").SetString(...)`.
- MJPEG decoder: `jpegdec` if `gst.HasFactory` finds it, otherwise `avdec_mjpeg`. `max-errors=-1` stops one corrupt frame from a cheap capture card from ending the share.
- `sourceElements` currently returns only a string. Change it to return `(desc string, configure func(*Pipeline) error, err)`, or pass the camera path through a small struct.
- `ValidSource` must only parse `camera:<id>`. It must not open the device.
- **Capture cards at 1080p60:** they usually offer raw NV12 or YUY2 at 1080p60. With the 1080p60 preset the convert and scale steps pass frames through unchanged. MS2109 cards only give MJPEG 1080p30, and the fps clamp handles that. Risk: software YUY2→NV12 conversion at 1080p60 on a weak CPU. `checkEncodeRate` already logs this, and `share stats` shows `offeredFPS`.

## 3. How a camera fits the source model

- **Session** (`session.go`):
  - `startSourceLocked` calls `media.FitSource(kind, LayerOpts)`. It returns the options unchanged for screens and windows.
  - Store the result in new fields, `s.srcRes` and `s.srcFPS`, and set `s.resNote`.
  - `syncMeshShareConfig`, `highFPSLocked` (as one more cap) and the `current` checks in `checkEncodeRate`/`cpuStep` use the effective values.
  - `s.res` stays the user's choice, so going back to a screen restores it. This is the main change in session.
- **Encoder, slow viewers, layers:**
  - Camera video is motion. Add `ShareOptions.EffectiveSlowViewerFor(kind)`: `SlowAuto` on a camera gives `SlowResolution`, the same as game mode, so it keeps the frame rate and lowers the resolution. `cpuStep` and `modeForOptions` use it. Faces at 15 fps look worse than faces at 540p.
  - Keep the encoder settings as they are in v1: CBR, 2 s GOP, forced keyframes on layer switch and loss, and spatial-aq on NVENC. The comments in `media.go` explain why per-source properties are risky across hardware encoder generations.
  - The bitrate table is generous for 720p30 camera video, and sensor noise uses the headroom. Re-check against `share stats` from the PO laptop before adding a camera bitrate factor.
  - Layers and renditions don't change: HIGH, LOW and rendition 540/720/1080 are built from the fitted resolution. `newKind` already resets renditions on a source switch.
- **App** (`app.go`, `presets.go`):
  - `SetSource` and `nameSource` accept `camera:`. The name comes from `camera.Lookup`, never the ID.
  - `isCameraSource` and `audioForSource` treat a camera like a screen (sound off; section 4).
  - `App.Sources()` (legacy web UI) adds cameras as `capture.Target{Kind: "camera"}`.
  - Resume and rejoin carry `camera:<id>`. If the camera is missing, show the error from `startSource` and fall back to not sharing.
- **Logging:** the ID is already a hash, so `"sharing source=camera:3f9a…"` is safe to log.

## 4. Audio

**Recommendation: the default is sound off for every camera**, which matches the M15 rule that a screen starts with sound off.
- A webcam microphone in a call that probably already has Discord voice doubles your voice and picks up the call from the speakers. There is no echo cancellation in the pipeline.

**Offer a "This device's sound" choice** when a paired audio input exists, and **remember the choice per camera ID** in `appSettings` (`CameraSound map[string]bool`).
- Someone using a capture card turns it on once, and it stays on for that card.
- Detecting capture cards by name to switch audio on automatically would be fragile, so don't.

Implementation:
- `audio.Selection{Mode: "device", Device: id}`.
- Windows `Sharer.Capture`: `wasapi2src device="<endpoint id>" low-latency=true` (not loopback).
- Linux: `pipewiresrc target-object=<alsa input node.name>`.
- Pairing:
  - Windows: compare the USB **container ID** with `cfgmgr32` calls. For the camera: `CM_Get_Device_Interface_PropertyW(InstanceId)`, then `CM_Locate_DevNodeW`, then `DEVPKEY_Device_ContainerId`. For the microphone: the endpoint's devnode `SWD\MMDEVAPI\<id>`. No COM is needed.
  - Linux: compare sysfs parents. `/sys/class/video4linux/videoN/device/..` must equal `/sys/class/sound/cardM/device/..`; then find the PipeWire node with `api.alsa.card=M` using the existing `pw-dump`.
- Both OSes or neither, per the "no platform-exclusive features" rule.

## 5. UI

- **Icon:** add `cameraPath` (the Material "videocam" shape) and `cameraWhiteRes`/`cameraAccentRes` in `nui/theme.go`.
- **Home** (`views.go`):
  - Add a third tile, `tileCamera`, titled "A camera". `tilesGrid` becomes `NewGridWithColumns(3, …)`.
  - Its subtitle is the camera name (`SourceName`), and it is active when `Source` starts with `camera:`. It is disabled during a mandatory update.
  - It is always shown, so the layout doesn't jump. The picker says "No cameras found."
  - Risk: three tiles in narrow layouts and long languages. Extend `width_test.go` across the 28 languages, and fall back to two rows below a width threshold if needed.
- **Picker** (`dialogs.go`):
  - Generalize `sourceDialog` to `sourceDialog(kind)`, where `kind` is windows, cameras or all.
  - Camera rows show the camera icon, the name and a status line: "In use by another app", "Being shared", or "Blocked by Windows privacy settings".
  - Refresh, plus live updates from `camera.Watch` while the dialog is open.
  - In a call, add "Share a camera...", or make "Share something else..." open the "all" picker with sections.
- **Picker preview, its own milestone (C6):**
  - Selecting a row starts a preview of that camera only, at 320×180 and 10 fps, mirrored. It feeds a `canvas.Image` through `media.StartCameraPreview(src, w, h, fps, onFrame func(*image.RGBA))` using `appsink`, with RGBA caps.
  - A "Share this camera" button confirms. Tapping a row doesn't share, so the camera light never comes on without the user asking.
  - The preview stops **before** `SetSource` is called and when the dialog closes, for any reason.
  - Never preview the camera that is being shared; on Linux the second open fails with `EBUSY`.
  - Busy and privacy problems show up here, before going live.
- **Self-preview mirroring:** in `startVideoSource`'s preview branch, add `videoflip method=horizontal-flip` only for camera sources. Viewers get the image unmirrored. There's no setting in v1.
- **Busy or missing camera:** `SetSource` returns a sorted, translated error, which `u.do` shows. If the camera stops during sharing, the note goes in `srcNote` (section 6).
- **Translations:** about 12 new strings, including "A camera", "Camera: {{.Name}}", "No cameras found.", "Share this camera", the busy, privacy and disconnected messages, the camera fit note and "This device's sound". All 28 files are updated in the same milestone that adds the string.

## 6. Privacy and robustness

- **Releasing the device:**
  - `Pipeline.Stop` sets the pipeline to NULL, which closes the device and turns the light off.
  - `startSourceLocked` already stops the old source before starting the new one, so switching cameras or restarting for a resolution change is safe.
  - Check that the tray Quit path and `Session.Close` stop the source.
  - Add a `LiveVideoSources()` assertion in tests.
- **Typed bus errors:**
  - Extend `blite_bus_pop` to also return the GError `domain` and `code`, as `gst.BusError{Domain, Code, Msg, Debug}`.
  - `camera.Classify(err) Reason` returns `Busy`, `Denied`, `Gone` or `Other`:
    - Busy: `GST_RESOURCE_ERROR_BUSY`, or the HRESULT `0xC00DABE0` (MF_E_VIDEO_RECORDING_DEVICE_INUSE).
    - Denied: `NOT_AUTHORIZED` or `OPEN_READ*` with `EACCES` on Linux; `0x80070005` on Windows.
    - Gone: `ENODEV`, or the camera is missing from `camera.Lookup`.
  - The exact strings `mfvideosrc` produces need to be captured on the PO laptop.
- **Windows privacy:**
  - `camera/privacy_windows.go` reads `HKCU` and `HKLM` `...\CapabilityAccessManager\ConsentStore\webcam` and the `\NonPackaged` `Value` (`"Deny"`) using `x/sys/windows/registry`.
  - When it is blocked, say so and show an "Open camera settings" button that opens `ms-settings:privacy-webcam`.
  - The Linux counterpart is a permission message (the `video` group). It is error handling, not an extra feature.
- **Unplug during a call:**
  - `watchSource` gets a camera branch. A bus error leads to `cameraGone` (re-list once, similar to `windowClosed`). The note is "Sharing stopped: your camera was disconnected."
  - Add a **stall watchdog**: for camera sources, if `OfferedFrames()` hasn't grown for 3 s, treat the camera as lost. Cameras always deliver frames, and `mfvideosrc` may stall on unplug instead of reporting an error. The existing 2 s ticker and counter already support this.
  - Reconnecting automatically when the camera comes back is not in v1.
- **The camera light:**
  - It is on only while sharing or while the picker preview runs.
  - Listing devices doesn't stream. Check on the laptop that the Media Foundation listing doesn't flash the light, because it activates the media source to read its formats.

## 7. Camera and screen at once

- **What the protocol supports now:** each peer has one own video track. Layers and renditions are switched inside it. Relays carry one slot track per relayed member, and `resize{origin}` has no track field.
- **A second track** would need new track IDs and renegotiation, a build gate (like `proto.MultiRelayBuild`), double the relay slots, feeds and the grid keyed by member *and* track, `resize` and `sending` messages with a track ID, and splitting the upload budget. That is a project in its own right.
- **Picture-in-picture**, mixed locally with `compositor` (bundled on both OSes), needs no protocol change. It works with old builds, relays and E2EE. The camera and screen branches feed one `compositor`, which feeds the existing tee.
- **Recommendation:** not in v1. Ship the camera as its own source first, then PiP as v1.1 (milestone C8). Build a second track only if viewers ask to arrange the two separately.

## 8. Testing

**Unit tests that run on the dev host, no camera needed:**
- `camera.PickMode` and `Fit` table tests using real mode lists: C920 (MJPEG 1080p30, YUY2 1080p5), MS2109, Elgato 1080p60 NV12, v4l2loopback with ranges, OBS (DirectShow), a 4:3 480p webcam, 29.97 fps.
- `gst.ParseCapsModes` with list and range caps strings.
- ID hashing and the same-name fallback; duplicate-name suffixes; `Classify` with recorded error strings.
- `media`: `StartVideoSourceOpts("camera:test-mjpeg720"/"camera:test-yuy2-1080p60")` produces access units on every layer. This covers `jpegenc`→`jpegdec`. Also check that the preview is mirrored (read a left-edge pixel of `smpte` from the intervideo channel, as in `preview_test.go`), and that no source is left running after `Stop` (`leak_test.go`).
- `session`:
  - A camera source makes `SlowAuto` resolve to `SlowResolution`.
  - The fit clamps the top layer, and switching back to a screen restores `s.res`.
  - `camera:test-fail` (videotestsrc `num-buffers` ending in EOS) gives the disconnected note.
  - A stall hook trips the watchdog.
- `app`: `audioForSource("camera:…")` gives `none`, and the per-camera remembered choice gives `device`.
- `nui`: `width_test.go` with three tiles and `BLITE_FAKE_CAMERAS` across languages; the picker with fake cameras.
- Cross-compile check: `GOOS=windows` build of `internal/camera` (registry and cfgmgr32 code).
- Optional on a Linux machine with root: `modprobe v4l2loopback`, then `gst-launch videotestsrc ! v4l2sink`.

**Verifying on Windows without hardware here:** the dev host has no camera and Wine doesn't run Media Foundation, so it comes down to builds and a checklist for the PO.
1. `blite.exe -cameras`: the webcam and (if OBS is installed) OBS Virtual Camera are listed with modes. Send the output.
2. `blite.exe -headless -create -source camera:<id> -view count -for 20s` and `-res 1080p`: the log should show the chosen mode and `share stats` should show `offeredFPS` near 30.
3. In the app: the camera tile, picker, preview, Go live, mirrored self-view, and a second device seeing it unmirrored.
4. Busy: open the Windows Camera app first. Privacy: turn off "Let desktop apps access your camera". Unplug during sharing. Stop sharing and Quit: the light goes off each time.
5. Send the logs. They give the real `mfvideosrc` error strings for `Classify`.

## 9. Milestones

Each is one reviewable change on top of the M15 work.

| # | Scope | Files | Risks |
|---|---|---|---|
| **C1** | gst device monitor, caps flattening, typed bus errors | `internal/gst/gst.go` (bus error), new `internal/gst/devices.go`, tests | cgo against GStreamer 1.20–1.28 and MinGW; providers hidden by PipeWire |
| **C2** | `internal/camera`: List, Lookup, IDs, PickMode, Fit, fake cameras, `-cameras` flag; bundle `jpeg videofilter directshow` | new `internal/camera/{camera,mode,ids}.go`, `privacy_windows.go`, `cmd/blite/main.go`, `scripts/build-windows.sh` | Listing delay; light flash during the Media Foundation listing; DirectShow/Media Foundation duplicates. **PO checkpoint 1** (`-cameras`) |
| **C3** | `camera:` source in media: launch, device property, MJPEG decode, mirrored preview, ValidSource | `internal/media/media.go` (`sourceElements`, `targetElements`, `startVideoSource`), new `media/camera.go`, tests | Device path escaping (solved by setting the property); CPU cost of 1080p60 conversion |
| **C4** | Session and app: effective res/fps and note, slow-viewer rule for cameras, watchdog and unplug/busy/denied notes, nameSource, audio off, Sources | `internal/session/session.go` (`startSourceLocked`, `syncMeshShareConfig`, `highFPSLocked`, `watchSource`, `checkEncodeRate`/`cpuStep`), `internal/app/{app,presets}.go`, tests | The effective-res change spreads through rate control. **PO checkpoint 2** (headless share) |
| **C5** | UI: icon, third tile, camera picker and in-call entry, privacy button, 28 translations | `internal/nui/{theme,views,dialogs,widgets}.go`, `width_test.go`, `internal/i18n/translations/*.json`, `cmd/blite-uidemo/main.go` | Three tiles in long languages. **PO checkpoint 3** (full UI) |
| **C6** | Picker preview, mirrored, with busy status inline | new `media/campreview.go`, `nui/dialogs.go` | Preview and share fighting over the device; stopping cleanly on dialog close |
| **C7** | Paired microphone or capture-card audio, remembered per camera | `internal/audio/{audio,wasapi_windows,pipewire_linux}.go`, new `camera/pair_{windows,linux}.go`, `app/layout.go`, `nui/sharesheet.go` (`audioSegOptions`) | Container ID and sysfs matching; echo warning |
| **C8** (follow-up) | Camera picture-in-picture over the screen with `compositor` | `media/media.go`, `nui/sharesheet.go` | CPU cost; two capture sources running at once |
