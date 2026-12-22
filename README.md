# Media Downloader

A Windows download manager for Chrome, in the spirit of IDM: it finds media on
the page you are on and fetches it over several connections at once.

It is two pieces. A Manifest V3 extension watches the tab and presents what it
found. A small Go companion does the actual transfer, because Chrome's own
download API offers no control over byte ranges and no say in where a file
lands. They talk over Chrome Native Messaging.

## What works today

- Detects audio and video on the active tab, from both network traffic and the
  page's own `<video>` and `<audio>` elements.
- Downloads with up to 16 parallel byte ranges where the server supports them,
  and falls back to a single stream where it does not, saying which it used.
- Pause, resume, cancel and retry. Resume survives closing the browser: progress
  is recorded next to the part file and picked up on the next start.
- Forwards the cookies and headers the tab itself used, so media behind a
  sign-in downloads rather than returning 403.
- **Add URL.** Paste any link to have the companion check it and say what it
  is: a direct file, an HLS or DASH stream, or something it cannot take, with
  the reason. If it can be taken, it starts from the same panel.
- Preferences for save folder and connection count, plus download history.
- **HLS and DASH streams.** Manifests are parsed, the available qualities are
  listed with size estimates, and segments are fetched in parallel and remuxed
  to MP4 with ffmpeg. Separate video and audio tracks are muxed together.

## What does not

- **DRM-protected or encrypted media.** Widevine, PlayReady, FairPlay and
  AES-128 HLS are detected and refused with a message saying so. Out of scope,
  deliberately.
- **Live streams.** A live manifest has no end, so there is nothing to finish
  downloading. Detected and refused.
- **`blob:` sources.** These name an object assembled inside the page, so there
  is nothing a separate process can fetch. They are skipped rather than listed
  and then failing.
- Anything other than Windows.

## Installing

Requires Windows 10 1809 or later and [Go](https://go.dev/dl/) to build the
companion. Node is needed only if you change the extension's TypeScript.

[ffmpeg](https://ffmpeg.org/download.html) is needed for stream downloads, to
join segments into an MP4. Direct file downloads do not need it. If it is on
PATH it is found automatically; the popup says so when it is missing.
`winget install Gyan.FFmpeg` installs it.

```powershell
# 1. Build the extension
cd extension
npm install
npm run build

# 2. Load it: chrome://extensions, enable Developer mode,
#    "Load unpacked", choose the extension\ folder.
#    Copy the 32-character extension ID it is given.

# 3. Build and register the companion
cd ..\install
.\install.ps1 -ExtensionId <paste the ID here>
```

Restart Chrome and open the extension's popup. If it reports the companion is
unavailable, the extension ID in the registration does not match the one Chrome
assigned; re-run `install.ps1` with the right one.

`uninstall.ps1` removes the registration, and the data folder unless you pass
`-KeepData`.

## Using it

Open a page with media and play it. Detection is driven by real traffic, so a
video that has not started usually has nothing to find yet; the refresh button
in the popup rescans.

Pick an item and press **Download**. The queue shows progress, speed and
whether the transfer was split. A download that could not be split says why,
which is usually that the server ignores `Range`.

A stream shows **Qualities** instead. Pressing it reads the manifest and lists
the available renditions, highest first, with an estimated size. Probing is on
demand rather than automatic because a master playlist with twenty qualities
costs twenty requests to enumerate. Stream progress is reported in segments
rather than bytes, since a manifest states a bitrate rather than a size.

## Layout

```
companion/            Go native messaging host
  cmd/idmhost/        entry point, message dispatch, CLI test modes
  internal/nm/        Chrome native messaging framing
  internal/download/  probe, segment planner, workers, resume state,
                      stream jobs and ffmpeg remuxing
  internal/stream/    HLS and DASH manifest parsing (no network, pure parsing)
  internal/store/     preferences and history
extension/            Manifest V3 extension
  src/protocol.ts     the contract shared with the companion
  src/background.ts   detection, companion port, queue state
  src/detect.ts       classification and the per-tab registry
  src/content.ts      DOM scanning (a classic script, not a module)
  src/popup.ts        the UI
install/              registration scripts
```

## Testing the companion on its own

The host runs standalone, which is the quickest way to check a stubborn URL:

```powershell
companion\bin\idmhost.exe -probe https://example.com/video.mp4
companion\bin\idmhost.exe -get https://example.com/video.mp4 -n 8 -o C:\Temp

companion\bin\idmhost.exe -check https://example.com/some/link
companion\bin\idmhost.exe -stream https://example.com/master.m3u8
companion\bin\idmhost.exe -get-stream https://example.com/master.m3u8 -quality hls-3 -o C:\Temp
```

`-probe` reports whether ranges are genuinely supported, the size, the
validator, and if not segmentable, why not. `-stream` lists a manifest's
qualities, or the reason it is refused, which is the quickest way to tell
whether a page's video can be downloaded at all. `-check` is the same question
asked without knowing the answer first: it probes the URL, sniffs the body when
the content type is too vague to settle it, and reports which of the two the
link is, or why it is neither.

```powershell
cd companion
go test ./...
```

## Notes on the design

**Range support is proven, not assumed.** `Accept-Ranges` is advisory and often
wrong behind a CDN, so the probe requests a single byte and reads the answer. A
`206` with a parseable `Content-Range` total is the only thing accepted as
proof; a `200` means the server ignored the header and the transfer falls back.

**A resumed range is always conditional.** Every segment request after the first
carries `If-Range`. If the resource changed while the download was paused, the
server answers `200` with the whole body, which is detected and fails the job.
Splicing two versions of a file together would produce a plausible-looking,
corrupt result, which is worse than an error.

**Forwarded headers are filtered both ways.** The extension forwards only
headers Chrome actually sent, and never invents a `Referer` from the page URL,
because sources with hotlink protection reject a `Referer` they do not expect.
The companion strips hop-by-hop headers and keeps `Range`, `If-Range` and
`Accept-Encoding` under its own control. If a server still refuses, the probe
retries with progressively fewer identifying headers and reports which set
worked.

**Streams are refused rather than half-handled.** Encryption, DRM and live
manifests each produce a specific message naming the cause. A partially
downloadable stream is worse than a refused one: it yields a file that looks
right and does not play. For the same reason a rendition with separate audio
will not start at all without ffmpeg, instead of silently saving a video with
no sound.

**Stream progress is counted in segments.** A manifest states a bitrate, not a
size, so a byte total would be an estimate that drifts past 100% or stops
short. Segments fetched against segments planned is exact.

**The service worker's lifetime is borrowed from the port.** MV3 kills an idle
worker after about 30 seconds. Downloads do not run in the worker, so this is
harmless; the progress events the companion pushes keep the port busy for
exactly as long as something is transferring.

## Permissions, and why

`host_permissions` covers all http and https origins, which is broad. It is
what observational `webRequest` needs to see media responses on an arbitrary
page. The extension reads response headers to classify media and request
headers to forward them; it does not read page content beyond `<video>` and
`<audio>` elements, and nothing is sent anywhere but the local companion.

Narrowing this to a per-site permission is the obvious next improvement, at the
cost of making the user grant access per site.

## Licence and use

Download only what you are allowed to. The tool does not bypass DRM,
authentication, paywalls or access controls, and is not intended to.
