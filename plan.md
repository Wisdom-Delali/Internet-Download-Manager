# IDM Alternative for Chrome — Product Context and Plan

## Product summary

A Windows-first download manager for Chrome, inspired by IDM's fast,
convenient workflow. The Chrome extension detects eligible video and audio
media on the active tab and presents candidates in a minimal popup. When the
user selects an item, the app downloads it to the user's computer, using
parallel connections when the source supports them.

The priority is functionality and speed, not visual customization.

## Status

The MVP is built and working. See [README.md](README.md) to install and run it.

| Capability | State |
| --- | --- |
| Detect audio/video on the active tab | Done (network observation plus DOM scan) |
| Popup list with type, title and size | Done |
| Start a download from the popup | Done |
| Queue with pause, resume, cancel, retry | Done |
| History and preferences | Done |
| Adaptive parallel downloading with fallback | Done, 1 to 16 connections |
| HLS/DASH streams | **Cut from this release.** Detected and reported as unsupported |

Verified by fifteen tests in `companion/internal/download` plus an end-to-end
run over the real network: an 8-connection transfer is byte-identical to a
single-connection one, pause and resume mid-transfer reassemble correctly, and
a source that changes under a paused download is rejected rather than spliced.

## Decisions taken

These were open questions in the first draft. They are settled.

- **Platform.** Windows 10 1809 and later, and Windows 11. Chrome on Windows.
- **Architecture.** MV3 extension plus a Go companion over Chrome Native
  Messaging. The companion is not optional: Chrome's `downloads` API offers no
  byte-range control and no arbitrary save path, so both headline features
  require it.
- **Companion language.** Go, for a single static executable with no runtime to
  install, and for the concurrency primitives segmented transfer needs.
- **Credentials.** The extension forwards the headers Chrome itself sent for
  the resource, cookies included. This is what makes signed-in media work. It is
  user-visible and can be turned off in settings, in which case identifying
  headers are stripped before the request leaves the companion.
- **Connection limits.** Default 8, maximum 16, minimum 1 (which disables
  splitting). Files under 1 MiB are never split.
- **Streams.** HLS and DASH are out of this release. They need manifest
  parsing, rendition selection and remuxing, which is a second project of
  comparable size to the first. Manifests are detected so the popup can say so.
- **Install.** A PowerShell script that builds the binary and writes the native
  messaging registration. No MSI for now.

## Boundaries and non-goals

- Windows only; cross-platform is not in scope.
- Do not bypass DRM, encryption, paywalls, authentication, access controls, or
  site-imposed download restrictions.
- Broad site-specific integrations, conversion and editing features, and a
  highly customizable interface stay out of scope unless later prioritized.

## What is worth doing next

Roughly in order of value for the effort.

1. **Narrow the permissions.** `host_permissions` is currently all http and
   https origins, which observational `webRequest` needs but which is more than
   the job requires. Moving to `activeTab` plus per-site grants is the single
   biggest improvement to the extension's trustworthiness, at the cost of a
   permission prompt per site.
2. **A save-folder picker.** The settings field is a typed path today. Chrome
   cannot open a native folder dialog, but the companion can.
3. **Per-download bandwidth limits and a concurrent-download cap.** The queue
   currently starts everything at once.
4. **HLS downloading**, if it earns its place: parse the manifest, let the user
   pick a rendition, fetch segments in parallel, and remux to MP4. Requires
   bundling ffmpeg, which brings roughly 80 MB and a licensing decision.
5. **An installer** that registers the host without a PowerShell prompt.
6. **Checksum display** on completion, for users who want to verify a file.

## Known limits

- `blob:` sources cannot be downloaded by a separate process, so they are not
  offered. Many streaming players use them, which is the main reason a video
  can play on screen yet not appear in the list.
- Detection depends on traffic, so media that has not begun loading is not
  found until it does. The rescan button covers the DOM half of this.
- A download whose server sends no `Content-Length` shows progress without a
  percentage, because there is no total to measure against.
- The companion trusts the extension that Chrome launched it for. The native
  messaging registration names a single extension ID, which is the boundary.
