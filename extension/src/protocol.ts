// Shared vocabulary between the popup, the service worker and the Go companion.
// The companion's JSON field names are mirrored here exactly; changing one
// without the other silently breaks a message rather than failing to compile.

/** The registered native messaging host name. Must match the host manifest. */
export const HOST_NAME = 'com.wudis.idm.companion';

export type MediaKind = 'video' | 'audio' | 'stream' | 'unknown';

/** How a candidate came to our attention. */
export type DetectionSource = 'network' | 'dom';

/** A downloadable item detected on a tab. */
export interface MediaItem {
  id: string;
  url: string;
  kind: MediaKind;
  mime: string;
  /** Bytes, or null when the server did not say. */
  size: number | null;
  /** Best available label: a page-supplied title, else the filename. */
  title: string;
  filename: string;
  source: DetectionSource;
  /** Page the item was found on, for history and Referer. */
  pageUrl: string;
  tabId: number;
  detectedAt: number;
}

/** One quality level offered by a stream manifest. */
export interface Rendition {
  id: string;
  type: 'muxed' | 'video' | 'audio';
  label: string;
  width: number;
  height: number;
  bandwidth: number;
  codecs: string;
  language?: string;
  /** Set when this rendition needs a separate audio track muxed in, which
   * requires ffmpeg. */
  audioId?: string;
  duration: number;
  estimatedBytes: number;
  container: string;
}

/** What a stream manifest turned out to be. */
export interface StreamManifest {
  url: string;
  kind: 'hls' | 'dash';
  live: boolean;
  renditions: Rendition[];
  /** Set when the stream cannot be downloaded at all; renditions is then
   * unusable. Encryption and live streams are the two common causes. */
  refusal?: string;
}

export interface StreamProbe {
  manifest: StreamManifest;
  /** The renditions a user may pick: audio-only tracks are excluded unless the
   * stream has no video. */
  renditions: Rendition[];
  hasFFmpeg: boolean;
}

/** The verdict on a URL the user pasted in. */
export interface CheckResult {
  url: string;
  finalUrl: string;
  kind: 'file' | 'stream' | 'unknown';
  downloadable: boolean;
  /** A single line stating the verdict. */
  summary: string;
  /** Explains a refusal, or adds what else is worth knowing. */
  detail?: string;
  filename: string;
  contentType?: string;
  file?: ProbeResult;
  stream?: StreamManifest;
  renditions?: Rendition[];
  hasFFmpeg: boolean;
}

/** Request headers captured from the tab's own request for this URL. */
export type ForwardedHeaders = Record<string, string>;

export interface ProbeResult {
  url: string;
  finalUrl: string;
  size: number;
  segmentable: boolean;
  resumable: boolean;
  validator: string;
  filename: string;
  contentType: string;
  reason: string;
  status: number;
}

export type DownloadState =
  | 'queued'
  | 'running'
  | 'paused'
  | 'completed'
  | 'error'
  | 'canceled';

/** The companion's view of one download. */
export interface DownloadSnapshot {
  id: string;
  url: string;
  filename: string;
  dest: string;
  state: DownloadState;
  error?: string;
  received: number;
  total: number;
  speed: number;
  connections: number;
  segmented: boolean;
  /** -1 when the total is unknown. */
  percent: number;
  etaSeconds: number;
  /** Stream downloads report progress in segments, since the byte total is
   * only an estimate derived from the manifest's bitrate. */
  segmentsDone?: number;
  segmentsTotal?: number;
  /** True while segments are being joined and remuxed, after the last byte. */
  assembling?: boolean;
  /** Why the transfer was not segmented, when it was not. */
  note?: string;
}

export interface HistoryEntry {
  id: string;
  url: string;
  filename: string;
  dest: string;
  size: number;
  state: DownloadState;
  error?: string;
  segmented: boolean;
  pageUrl?: string;
  finishedAt: string;
}

export interface Prefs {
  saveDir: string;
  connections: number;
  maxHistory: number;
  askEachTime: boolean;
  forwardCreds: boolean;
  notifyOnDone: boolean;
  schemaVersion: number;
}

/** Message names the companion understands. */
export type HostRequestType =
  | 'ping'
  | 'probe'
  | 'start'
  | 'pause'
  | 'resume'
  | 'cancel'
  | 'retry'
  | 'remove'
  | 'list'
  | 'history'
  | 'clearHistory'
  | 'getPrefs'
  | 'setPrefs'
  | 'reveal'
  | 'probeStream'
  | 'startStream'
  | 'check';

export interface HostRequest {
  id: string;
  type: HostRequestType;
  payload?: unknown;
}

export interface HostResponse<T = unknown> {
  id: string;
  ok: boolean;
  result?: T;
  error?: string;
}

export interface HostEvent {
  type: 'event';
  event: 'progress' | 'done';
  download: DownloadSnapshot;
}

export function isHostEvent(msg: unknown): msg is HostEvent {
  return (
    typeof msg === 'object' &&
    msg !== null &&
    (msg as { type?: unknown }).type === 'event'
  );
}

/** Messages the popup and content script send to the service worker. */
export type UiMessage =
  | { kind: 'getState'; tabId?: number }
  | { kind: 'start'; itemId: string }
  | { kind: 'checkUrl'; url: string }
  | { kind: 'startUrl'; url: string; filename: string }
  | { kind: 'startStreamUrl'; url: string; renditionId: string; filename: string }
  | { kind: 'probeStream'; itemId: string }
  | { kind: 'startStream'; itemId: string; renditionId: string }
  | { kind: 'pause'; downloadId: string }
  | { kind: 'resume'; downloadId: string }
  | { kind: 'cancel'; downloadId: string }
  | { kind: 'retry'; downloadId: string }
  | { kind: 'remove'; downloadId: string }
  | { kind: 'reveal'; path: string }
  | { kind: 'getPrefs' }
  | { kind: 'setPrefs'; prefs: Partial<Prefs> }
  | { kind: 'getHistory' }
  | { kind: 'clearHistory' }
  | { kind: 'rescan'; tabId: number }
  | { kind: 'setVerbose'; on: boolean }
  | { kind: 'domMedia'; items: DomMediaReport[] };

/** What the content script reports from the page's own DOM. */
export interface DomMediaReport {
  url: string;
  kind: MediaKind;
  title: string;
  /** Duration in seconds when the element exposes it. */
  duration: number | null;
}

/** One response the detector looked at, and what it decided about it. */
export interface Observation {
  url: string;
  mime: string;
  size: number | null;
  /** The webRequest resource type, such as media or xmlhttprequest. */
  type: string;
  /** True when the request came from a worker and carried no tab id. */
  fromWorker: boolean;
  listed: boolean;
  reason: string;
  at: number;
}

/**
 * Counters taken before any filtering runs. They exist to separate two
 * failures that look identical from the popup: the listeners never fired, and
 * the listeners fired but everything was classified away.
 */
export interface DetectStats {
  responses: number;
  byType: Record<string, number>;
  fromWorkers: number;
  notMedia: number;
  lastEventAt: number;
  workerStartedAt: number;
  listenerError: string;
  /** Set when saving detection state failed, which silently loses everything
   * recorded since the worker started. */
  storageError: string;
}

/** The popup's whole view, assembled by the service worker. */
export interface UiState {
  /** Null when the companion is unreachable. */
  companion: {
    version: string;
    defaultSaveDir: string;
    maxConnections: number;
    hasFFmpeg: boolean;
    ffmpegPath: string;
  } | null;
  companionError: string | null;
  items: MediaItem[];
  downloads: DownloadSnapshot[];
  prefs: Prefs | null;
  tabUrl: string;
}
