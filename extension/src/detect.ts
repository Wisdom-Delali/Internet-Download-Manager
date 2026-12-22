import type {
  DetectStats,
  DomMediaReport,
  Observation,
  ForwardedHeaders,
  MediaItem,
  MediaKind,
} from './protocol.js';

/** Per-tab cap, so a page issuing hundreds of segment requests cannot grow the
 * registry without bound. */
const MAX_ITEMS_PER_TAB = 60;

/**
 * How many URLs we remember request headers for.
 *
 * Kept deliberately small. Each entry can carry a site's full Cookie header,
 * which on a large site runs to several kilobytes, and all of this is written
 * to session storage. Hundreds of them overflow the quota, at which point
 * every write fails and nothing persists at all.
 */
const MAX_HEADER_ENTRIES = 60;

/** Largest single header set worth keeping. One absurdly large cookie should
 * not be allowed to consume the whole storage budget. */
const MAX_HEADER_BYTES = 8 * 1024;

/** Headers worth forwarding. Everything else is either noise or something the
 * companion's transport must own. Cookie and Authorization are the two that
 * actually decide whether a gated media URL returns 200 or 403. */
const FORWARDABLE = new Set([
  'cookie',
  'authorization',
  'referer',
  'origin',
  'user-agent',
  'accept',
  'accept-language',
  'x-csrf-token',
  'x-xsrf-token',
]);

/** Extensions we treat as downloadable media when the MIME type is unhelpful,
 * which is common for CDNs that serve everything as octet-stream. */
const MEDIA_EXTENSIONS: Record<string, MediaKind> = {
  mp4: 'video', m4v: 'video', webm: 'video', mkv: 'video', mov: 'video',
  avi: 'video', flv: 'video', ogv: 'video', mpg: 'video', mpeg: 'video',
  ts: 'video', m2ts: 'video', '3gp': 'video',
  mp3: 'audio', m4a: 'audio', aac: 'audio', ogg: 'audio', oga: 'audio',
  opus: 'audio', flac: 'audio', wav: 'audio', wma: 'audio',
};

/** Streaming manifests. Out of scope for this release, but recognised so the
 * popup can say so rather than staying silently empty. */
const MANIFEST_EXTENSIONS = new Set(['m3u8', 'mpd']);

/** Segment requests from a stream: individually useless to download, and they
 * arrive in the hundreds. Filtered out so they never reach the list. */
function looksLikeStreamSegment(url: URL, size: number | null): boolean {
  const path = url.pathname.toLowerCase();
  if (/\bseg(ment)?[-_]?\d+/.test(path)) return true;
  if (/\bchunk[-_]?\d+/.test(path)) return true;
  if (/\/\d+\.(ts|m4s)$/.test(path)) return true;
  if (path.endsWith('.m4s')) return true;
  // A .ts under 4 MiB alongside a manifest is almost certainly a segment, not
  // a standalone transport-stream file.
  if (path.endsWith('.ts') && size !== null && size < 4 * 1024 * 1024) return true;
  return false;
}

export interface TabMedia {
  items: MediaItem[];
  /** Manifest URLs seen on this tab, to explain the unsupported case. */
  manifests: string[];
  /** Every media-ish response seen, with what was decided about it. This is
   * what makes an empty list explainable: without it, "nothing detected" and
   * "detected and filtered out" are indistinguishable. */
  observations?: Observation[];
}

export type { DetectStats, Observation };

/** Cap on remembered observations per tab. */
const MAX_OBSERVATIONS = 200;

interface Registry {
  tabs: Record<number, TabMedia>;
  headers: Record<string, ForwardedHeaders>;
  headerOrder: string[];
  stats: DetectStats;
}

const emptyStats = (): DetectStats => ({
  responses: 0,
  byType: {},
  fromWorkers: 0,
  notMedia: 0,
  lastEventAt: 0,
  workerStartedAt: Date.now(),
  listenerError: '',
  storageError: '',
});

const empty = (): Registry => ({
  tabs: {},
  headers: {},
  headerOrder: [],
  stats: emptyStats(),
});

/**
 * Storage is split across two keys rather than one.
 *
 * Request headers and page observations have very different sizes and
 * lifetimes, and writing them together means an overflow caused by one
 * silently destroys the other. Keeping them apart also means a quota failure
 * on the larger key still leaves the smaller one working.
 */
const KEY_TABS = 'idm:tabs';
const KEY_HEADERS = 'idm:headers';

/** The verbose flag is a setting, not page data, so it lives in local storage
 * where it survives a browser restart and cannot be lost to a session-storage
 * quota failure. */
const KEY_VERBOSE = 'idm:verbose';

const emptyTab = (): TabMedia => ({ items: [], manifests: [], observations: [] });

/**
 * The detection registry.
 *
 * It is held in memory and written through to chrome.storage.session, because
 * an MV3 service worker is terminated when idle and module state goes with it.
 * Session storage is cleared when the browser closes, which is the right
 * lifetime for "what did I see on this tab".
 */
export class MediaRegistry {
  private data: Registry = empty();
  private hydrated = false;
  private flushTimer: number | null = null;
  private verboseFlag = false;

  async hydrate(): Promise<void> {
    if (this.hydrated) return;
    this.hydrated = true;
    this.data = empty();

    try {
      const stored = await chrome.storage.session.get([KEY_TABS, KEY_HEADERS]);
      const tabs = stored[KEY_TABS] as Registry['tabs'] | undefined;
      const headers = stored[KEY_HEADERS] as
        | { headers: Record<string, ForwardedHeaders>; order: string[] }
        | undefined;
      if (tabs && typeof tabs === 'object') this.data.tabs = tabs;
      if (headers && typeof headers === 'object') {
        this.data.headers = headers.headers ?? {};
        this.data.headerOrder = headers.order ?? [];
      }
    } catch (e) {
      // A failed hydrate costs the user a rescan, nothing more, but it must
      // not be invisible: it is the same failure mode as a failed write.
      this.data.stats.storageError = describeStorageError(e);
    }

    try {
      const local = await chrome.storage.local.get(KEY_VERBOSE);
      this.verboseFlag = local[KEY_VERBOSE] === true;
    } catch {
      this.verboseFlag = false;
    }
  }

  /**
   * Writes through on a short debounce: detection fires in bursts and each
   * write is a structured clone.
   *
   * Failures are recorded rather than swallowed. A silently failing write is
   * indistinguishable from a working one until the worker restarts and every
   * detection turns out to have been lost, which is exactly the bug this
   * replaces.
   */
  private scheduleFlush(): void {
    if (this.flushTimer !== null) return;
    this.flushTimer = setTimeout(() => {
      this.flushTimer = null;
      void this.flush();
    }, 60) as unknown as number;
  }

  async flush(): Promise<void> {
    // Shed progressively: the diagnostics log is the largest thing held and
    // the least important, so it is given up before the detected media is.
    // Giving up entirely would mean a single heavy page permanently disables
    // persistence, which is the failure this replaces.
    const budgets = [Infinity, 50, 20, 5, 0];
    let lastError = '';

    for (const budget of budgets) {
      if (budget !== Infinity) this.trimObservations(budget);
      try {
        await chrome.storage.session.set({ [KEY_TABS]: this.data.tabs });
        this.data.stats.storageError = '';
        lastError = '';
        break;
      } catch (e) {
        lastError = describeStorageError(e);
      }
    }
    if (lastError) this.data.stats.storageError = lastError;

    try {
      await chrome.storage.session.set({
        [KEY_HEADERS]: { headers: this.data.headers, order: this.data.headerOrder },
      });
    } catch {
      // Headers are a convenience: losing them costs credential forwarding
      // after a worker restart, not correctness.
    }
  }

  /** Caps every tab's observation log, used to recover from a full store. */
  private trimObservations(keep: number): void {
    for (const tab of Object.values(this.data.tabs)) {
      if (tab.observations && tab.observations.length > keep) {
        tab.observations = keep === 0 ? [] : tab.observations.slice(-keep);
      }
    }
  }

  /** Records the headers Chrome used for a request, so the companion can reuse
   * them. Kept as a bounded FIFO. */
  rememberHeaders(url: string, headers: chrome.webRequest.HttpHeader[]): void {
    const picked: ForwardedHeaders = {};
    for (const h of headers) {
      if (!h.name || h.value === undefined) continue;
      if (FORWARDABLE.has(h.name.toLowerCase())) picked[h.name] = h.value;
    }
    if (Object.keys(picked).length === 0) return;

    // A single enormous cookie should not be able to exhaust the quota.
    let weight = 0;
    for (const [k, v] of Object.entries(picked)) weight += k.length + v.length;
    if (weight > MAX_HEADER_BYTES) {
      delete picked['Cookie'];
      delete picked['cookie'];
      if (Object.keys(picked).length === 0) return;
    }

    if (!(url in this.data.headers)) {
      this.data.headerOrder.push(url);
      while (this.data.headerOrder.length > MAX_HEADER_ENTRIES) {
        const oldest = this.data.headerOrder.shift();
        if (oldest !== undefined) delete this.data.headers[oldest];
      }
    }
    this.data.headers[url] = picked;
    this.scheduleFlush();
  }

  headersFor(url: string): ForwardedHeaders {
    return this.data.headers[url] ?? {};
  }

  /** Adds a candidate, replacing any earlier entry for the same URL on the
   * same tab so a reloaded page does not duplicate its media. */
  add(tabId: number, item: MediaItem): void {
    const tab = this.data.tabs[tabId] ?? emptyTab();
    const existing = tab.items.findIndex((i) => i.url === item.url);
    if (existing >= 0) {
      // Prefer the richer record: a DOM hit carries a real title, a network
      // hit carries a size. Merge rather than clobber.
      const prev = tab.items[existing]!;
      tab.items[existing] = {
        ...prev,
        ...item,
        size: item.size ?? prev.size,
        title: item.source === 'dom' ? item.title : prev.title || item.title,
      };
    } else {
      tab.items.push(item);
      if (tab.items.length > MAX_ITEMS_PER_TAB) {
        tab.items.splice(0, tab.items.length - MAX_ITEMS_PER_TAB);
      }
    }
    this.data.tabs[tabId] = tab;
    this.scheduleFlush();
  }

  addManifest(tabId: number, url: string): void {
    const tab = this.data.tabs[tabId] ?? emptyTab();
    if (!tab.manifests.includes(url)) {
      tab.manifests.push(url);
      if (tab.manifests.length > 20) tab.manifests.shift();
    }
    this.data.tabs[tabId] = tab;
    this.scheduleFlush();
  }

  /** Counts a response before any classification runs. */
  countResponse(type: string, fromWorker: boolean): void {
    const st = this.data.stats;
    st.responses++;
    st.byType[type] = (st.byType[type] ?? 0) + 1;
    if (fromWorker) st.fromWorkers++;
    st.lastEventAt = Date.now();
    this.scheduleFlush();
  }

  countNotMedia(): void {
    this.data.stats.notMedia++;
  }

  recordListenerError(message: string): void {
    this.data.stats.listenerError = message;
    this.scheduleFlush();
  }

  stats(): DetectStats {
    return this.data.stats;
  }

  get verbose(): boolean {
    return this.verboseFlag;
  }

  /**
   * Persists the verbose flag and resolves only once it is stored, so the
   * popup never reads back a value the write had not yet reached.
   */
  async setVerbose(on: boolean): Promise<void> {
    this.verboseFlag = on;
    await chrome.storage.local.set({ [KEY_VERBOSE]: on });
  }

  /** Observations across every tab, newest first, for when a request was
   * attributed to a tab other than the one being looked at. */
  allObservations(): Array<Observation & { tabId: number }> {
    const out: Array<Observation & { tabId: number }> = [];
    for (const [id, tab] of Object.entries(this.data.tabs)) {
      for (const o of tab.observations ?? []) {
        out.push({ ...o, tabId: Number(id) });
      }
    }
    return out.sort((a, b) => b.at - a.at);
  }

  /** Records what the detector saw and decided, for the diagnostics view. */
  observe(tabId: number, o: Observation): void {
    const tab = this.data.tabs[tabId] ?? emptyTab();
    const list = tab.observations ?? [];
    // Collapse repeats: a player re-requests the same URL constantly and the
    // list would otherwise be one segment URL three hundred times.
    const at = list.findIndex((x) => x.url === o.url);
    if (at >= 0) {
      list[at] = o;
    } else {
      list.push(o);
      if (list.length > MAX_OBSERVATIONS) list.splice(0, list.length - MAX_OBSERVATIONS);
    }
    tab.observations = list;
    this.data.tabs[tabId] = tab;
    this.scheduleFlush();
  }

  /** Replaces a stored item, used to attach a probe result to a stream. */
  update(tabId: number, itemId: string, patch: Partial<MediaItem>): void {
    const tab = this.data.tabs[tabId];
    if (!tab) return;
    const at = tab.items.findIndex((i) => i.id === itemId);
    if (at < 0) return;
    tab.items[at] = { ...tab.items[at]!, ...patch };
    this.scheduleFlush();
  }

  forTab(tabId: number): TabMedia {
    return this.data.tabs[tabId] ?? emptyTab();
  }

  findItem(tabId: number, itemId: string): MediaItem | undefined {
    return this.forTab(tabId).items.find((i) => i.id === itemId);
  }

  findItemAnywhere(itemId: string): MediaItem | undefined {
    for (const tab of Object.values(this.data.tabs)) {
      const hit = tab.items.find((i) => i.id === itemId);
      if (hit) return hit;
    }
    return undefined;
  }

  clearTab(tabId: number): void {
    delete this.data.tabs[tabId];
    this.scheduleFlush();
  }
}

/** Why a response was not offered, for the diagnostics view. */
export type RejectReason =
  | 'not-http'
  | 'bad-url'
  | 'stream-segment'
  | 'not-media'
  | 'too-small';

export interface Classification {
  kind: MediaKind;
  filename: string;
  manifest: boolean;
  /** 'confirmed' when the content type or extension proves it; 'probable'
   * when only the URL shape suggests it. A probable manifest is still listed,
   * because the companion sniffs the body and will say if it was wrong. */
  confidence: 'confirmed' | 'probable';
}

/**
 * URL shapes that usually mean a streaming manifest even when the server
 * gives no useful content type. Many players serve playlists from paths with
 * no extension at all, such as /api/playlist?id=123, which is the single most
 * common reason a page's video is not detected.
 */
const MANIFEST_HINTS = [
  /\.m3u8(\b|$)/i,
  /\.mpd(\b|$)/i,
  /\bmaster\.m3u/i,
  /\/manifest(\b|\/|$)/i,
  /\bplaylist\.(m3u8?|json)\b/i,
  /\/hls\//i,
  /\/dash\//i,
  /[?&](type|format)=(hls|dash|m3u8|mpd)\b/i,
];

/**
 * Extensions that are never a manifest, however manifest-like the rest of the
 * URL looks. A path containing /hls/ is a strong hint, but a stream's own
 * subtitle, thumbnail and key files sit on that same path and are not
 * playlists. Without this, every subtitle track is offered as a video.
 */
const NEVER_MANIFEST_EXTENSIONS = new Set([
  'vtt', 'srt', 'ass', 'ssa', 'ttml', 'dfxp', 'sbv', 'sub',
  'key', 'bin', 'jpg', 'jpeg', 'png', 'webp', 'gif', 'svg',
  'js', 'css', 'html', 'htm', 'woff', 'woff2', 'ttf', 'wasm',
  'ts', 'm4s', 'aac', 'mp4', 'm4a', 'webm',
]);

/** Content types that are a manifest beyond doubt. */
function isManifestType(type: string): boolean {
  return (
    type.includes('mpegurl') ||
    type.includes('dash+xml') ||
    type === 'application/x-mpegurl' ||
    type === 'application/vnd.apple.mpegurl'
  );
}

/** Types a manifest is commonly, and wrongly, served as. */
const VAGUE_TYPES = new Set([
  '',
  'text/plain',
  'application/json',
  'application/octet-stream',
  'binary/octet-stream',
  'application/xml',
  'text/xml',
]);

/**
 * Classifies a response. Returns a Classification when the response is worth
 * offering, or a reason when it is not.
 *
 * The order matters. A manifest is checked first, because a playlist can carry
 * a name that otherwise looks like a segment. Segments are discarded next,
 * since a page playing one video issues hundreds of them and listing each
 * would bury the thing the user actually wants.
 */
export function classify(
  url: string,
  mime: string,
  size: number | null,
): Classification | { rejected: RejectReason } {
  let parsed: URL;
  try {
    parsed = new URL(url);
  } catch {
    return { rejected: 'bad-url' };
  }
  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
    return { rejected: 'not-http' };
  }

  const ext = extensionOf(parsed.pathname);
  const filename = filenameOf(parsed);
  const type = mime.split(';')[0]!.trim().toLowerCase();
  const full = parsed.pathname + parsed.search;

  // 1. A manifest proven by its type or extension.
  if (MANIFEST_EXTENSIONS.has(ext) || isManifestType(type)) {
    return { kind: 'stream', filename, manifest: true, confidence: 'confirmed' };
  }

  // 2. A manifest the URL strongly suggests, served with an unhelpful type.
  //    Worth listing: the companion reads the body and reports the truth, so a
  //    false positive costs one request, while a miss costs the whole feature.
  //    An extension that rules a manifest out wins over the hint, so a
  //    stream's own subtitles and thumbnails are not offered as video.
  if (
    VAGUE_TYPES.has(type) &&
    !NEVER_MANIFEST_EXTENSIONS.has(ext) &&
    MANIFEST_HINTS.some((re) => re.test(full))
  ) {
    return { kind: 'stream', filename, manifest: true, confidence: 'probable' };
  }

  if (looksLikeStreamSegment(parsed, size)) {
    return { rejected: 'stream-segment' };
  }

  if (type.startsWith('video/')) {
    return { kind: 'video', filename, manifest: false, confidence: 'confirmed' };
  }
  if (type.startsWith('audio/')) {
    return { kind: 'audio', filename, manifest: false, confidence: 'confirmed' };
  }

  // 3. The type was unhelpful: fall back to the extension. Requiring a known
  //    media extension here is what keeps the list free of every image and
  //    script on the page.
  const byExt = MEDIA_EXTENSIONS[ext];
  if (byExt && VAGUE_TYPES.has(type)) {
    return { kind: byExt, filename, manifest: false, confidence: 'confirmed' };
  }

  return { rejected: 'not-media' };
}

/** Narrows a classify result to a usable hit. */
export function isHit(
  v: Classification | { rejected: RejectReason },
): v is Classification {
  return !('rejected' in v);
}

/** Human wording for the diagnostics list. */
export function reasonText(reason: RejectReason): string {
  switch (reason) {
    case 'stream-segment':
      return 'looks like one segment of a stream';
    case 'not-media':
      return 'content type is not audio or video';
    case 'too-small':
      return 'too small to be real media';
    case 'not-http':
      return 'not an http or https URL';
    case 'bad-url':
      return 'URL could not be parsed';
  }
}

export function extensionOf(pathname: string): string {
  const base = pathname.split('/').pop() ?? '';
  const dot = base.lastIndexOf('.');
  return dot > 0 ? base.slice(dot + 1).toLowerCase() : '';
}

export function filenameOf(url: URL): string {
  const base = url.pathname.split('/').filter(Boolean).pop() ?? '';
  if (!base) return 'download';
  try {
    return decodeURIComponent(base);
  } catch {
    return base;
  }
}

/** A stable id for a URL on a tab, so repeated detection does not renumber the
 * list under the user's cursor. */
export function itemId(tabId: number, url: string): string {
  let hash = 2166136261;
  const key = `${tabId}\u0000${url}`;
  for (let i = 0; i < key.length; i++) {
    hash ^= key.charCodeAt(i);
    hash = Math.imul(hash, 16777619);
  }
  return `i${(hash >>> 0).toString(36)}`;
}

/** Builds an item from what the content script found in the page's DOM. */
export function itemFromDom(
  tabId: number,
  pageUrl: string,
  report: DomMediaReport,
): MediaItem | null {
  const info = classify(report.url, '', null);
  const hit = isHit(info) ? info : null;
  let parsed: URL;
  try {
    parsed = new URL(report.url);
  } catch {
    return null;
  }
  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return null;

  const filename = hit?.filename ?? filenameOf(parsed);
  return {
    id: itemId(tabId, report.url),
    url: report.url,
    kind: report.kind !== 'unknown' ? report.kind : hit?.kind ?? 'unknown',
    mime: '',
    size: null,
    title: report.title || filename,
    filename,
    source: 'dom',
    pageUrl,
    tabId,
    detectedAt: Date.now(),
  };
}

/** Turns a storage rejection into something the Scan view can show. */
function describeStorageError(e: unknown): string {
  const message = e instanceof Error ? e.message : String(e);
  if (/quota/i.test(message)) {
    return `Session storage is full, so detections were being lost: ${message}`;
  }
  return `Could not save detection state: ${message}`;
}
