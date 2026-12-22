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

/** How many URLs we remember request headers for. */
const MAX_HEADER_ENTRIES = 400;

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
const MAX_OBSERVATIONS = 300;

interface Registry {
  tabs: Record<number, TabMedia>;
  headers: Record<string, ForwardedHeaders>;
  headerOrder: string[];
  stats: DetectStats;
  /** When on, every response is recorded regardless of classification. */
  verbose: boolean;
}

const emptyStats = (): DetectStats => ({
  responses: 0,
  byType: {},
  fromWorkers: 0,
  notMedia: 0,
  lastEventAt: 0,
  workerStartedAt: Date.now(),
  listenerError: '',
});

const empty = (): Registry => ({
  tabs: {},
  headers: {},
  headerOrder: [],
  stats: emptyStats(),
  verbose: false,
});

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

  async hydrate(): Promise<void> {
    if (this.hydrated) return;
    try {
      const stored = await chrome.storage.session.get('registry');
      const r = stored['registry'] as Registry | undefined;
      if (r && typeof r === 'object' && r.tabs) {
        this.data = {
          tabs: r.tabs,
          headers: r.headers ?? {},
          headerOrder: r.headerOrder ?? [],
          // Counters are per worker lifetime: carrying them across a restart
          // would misrepresent "nothing has happened since the worker woke".
          stats: emptyStats(),
          verbose: r.verbose ?? false,
        };
      }
    } catch {
      // A failed hydrate costs the user a rescan, nothing more.
      this.data = empty();
    }
    this.hydrated = true;
  }

  /** Writes through on a short debounce: detection fires in bursts and each
   * write is a structured clone. */
  private scheduleFlush(): void {
    if (this.flushTimer !== null) return;
    this.flushTimer = setTimeout(() => {
      this.flushTimer = null;
      void chrome.storage.session.set({ registry: this.data }).catch(() => {});
    }, 60) as unknown as number;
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
    return this.data.verbose;
  }

  setVerbose(on: boolean): void {
    this.data.verbose = on;
    this.scheduleFlush();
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
  if (VAGUE_TYPES.has(type) && MANIFEST_HINTS.some((re) => re.test(full))) {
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
