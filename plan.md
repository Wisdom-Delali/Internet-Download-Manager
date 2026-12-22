# IDM Alternative for Chrome — Product Context and Plan

## Product summary

Build a Windows-first download manager for Chrome, inspired by IDM's fast, convenient workflow. The Chrome extension detects eligible video and audio media on the active tab and presents candidates in a minimal popup. When the user selects an item, the app downloads it to the user's computer, using parallel connections when the source supports them.

The priority is functionality and speed, not visual customization.

## Target user and platform

- Initial platform: Google Chrome on Windows.
- Product shape: Chrome extension paired with a Windows desktop companion if needed for reliable file access, download management, and segmented transfers.
- The app is for media the user is authorized to download. Detection and downloading must respect source-site restrictions.

## MVP scope

1. Detect eligible audio and video on the active tab.
2. Show detected items in a small popup, with useful metadata when available (for example, media type, title, and size).
3. Start a download when the user selects an item.
4. Provide a download queue with progress and pause, resume, cancel, and retry actions.
5. Maintain download history and preferences, including the save location and connection limits.
6. Use adaptive parallel downloading: use multiple byte ranges only when the server supports them and the resource can be safely assembled; otherwise fall back to a normal download.
7. Support direct media files and permitted, unencrypted HLS/DASH streams as an exploration target. Confirm practical scope during technical discovery.

## Desired user experience

- A minimal Chrome popup that makes detected media and the download action easy to find.
- A download should begin promptly after selection, with clear progress and outcome.
- Keep the controls focused on choosing media and managing downloads; avoid unnecessary setup or visual complexity.
- Communicate when a source cannot be downloaded or does not support parallel transfers rather than implying success.

## Technical direction to validate

- Use a Manifest V3 Chrome extension for tab interaction, candidate presentation, and user-initiated actions.
- Evaluate a small Windows companion connected through Chrome Native Messaging for file operations and download execution. This is the likely route for robust segmented downloads and a save path the user controls.
- A practical starting stack is TypeScript for the extension and .NET for the Windows companion. Confirm this with a small end-to-end prototype before committing to the architecture.
- Keep media detection narrow and permission-conscious. Investigate Chrome extension restrictions, cross-origin behavior, and what can be detected reliably without collecting unrelated page data.
- For HTTP downloads, verify byte-range support, response consistency, safe segment assembly, and fallback behavior. Treat HLS/DASH manifest and segment handling as a separate capability from HTTP range segmentation.
- Decide whether stream support needs remuxing or additional tools only after defining the expected output formats and evaluating distribution/licensing implications.

## Boundaries and non-goals

- Windows is the initial target; cross-platform support is not part of the MVP.
- Do not bypass DRM, encryption, paywalls, authentication, access controls, or site-imposed download restrictions.
- Do not attempt to download content the user is not authorized to save.
- Broad site-specific integrations, conversion/editing features, and a highly customizable interface are outside the initial scope unless later prioritized.

## Initial success criteria

- On a supported page, the user can identify an eligible media item and start its download from the popup.
- The queue reports meaningful progress and supports pause/resume, cancel, and retry without corrupting completed files.
- Parallel transfers are used only when safe and supported; unsupported sources download through a reliable fallback.
- The user can set a save location and find completed items in history.
- Unsupported or restricted media produces a clear, actionable status.

## Open questions for discovery

- Which Chrome APIs and detection techniques can reliably identify candidate media across ordinary pages while keeping permissions minimal?
- For the first release, should HLS/DASH mean downloading only unencrypted streams, and which output/container formats are required?
- What should happen when a stream has multiple audio/video renditions or the browser exposes only partial metadata?
- What are sensible default and maximum parallel-connection limits, and how should users change them?
- Should the MVP include a companion-app installer and automatic setup, or document manual installation initially?
- Which Windows versions should be supported?
