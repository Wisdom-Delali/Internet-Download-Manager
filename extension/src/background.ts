import { CompanionPort } from './host.js';
import {
  MediaRegistry,
  classify,
  isHit,
  itemFromDom,
  itemId,
  reasonText,
  type DetectStats,
  type Observation,
} from './detect.js';
import type {
  CheckResult,
  DownloadSnapshot,
  StreamProbe,
  HistoryEntry,
  HostEvent,
  MediaItem,
  Prefs,
  UiMessage,
  UiState,
} from './protocol.js';

const registry = new MediaRegistry();

/** The companion's download list, mirrored here so the popup opens instantly
 * instead of waiting on a round trip. */
let downloads: DownloadSnapshot[] = [];
let companionInfo: UiState['companion'] = null;
let companionError: string | null = null;
let prefs: Prefs | null = null;

const port = new CompanionPort(onCompanionEvent, (connected, error) => {
  if (!connected) {
    companionInfo = null;
    companionError = error;
  }
});

function onCompanionEvent(e: HostEvent): void {
  const snap = e.download;
  const at = downloads.findIndex((d) => d.id === snap.id);
  if (at >= 0) downloads[at] = snap;
  else downloads.push(snap);

  updateBadge();

  if (e.event === 'done') {
    void notifyDone(snap);
  }
  // The popup may be closed; a failed send is normal and not worth logging.
  chrome.runtime.sendMessage({ kind: 'downloadUpdated', download: snap }).catch(() => {});
}

/** Badge shows how many transfers are active, which is the one piece of status
 * worth seeing without opening the popup. */
function updateBadge(): void {
  const active = downloads.filter(
    (d) => d.state === 'running' || d.state === 'queued',
  ).length;
  const failed = downloads.filter((d) => d.state === 'error').length;

  if (active > 0) {
    void chrome.action.setBadgeText({ text: String(active) });
    void chrome.action.setBadgeBackgroundColor({ color: '#2563eb' });
  } else if (failed > 0) {
    void chrome.action.setBadgeText({ text: '!' });
    void chrome.action.setBadgeBackgroundColor({ color: '#dc2626' });
  } else {
    void chrome.action.setBadgeText({ text: '' });
  }
}

async function notifyDone(snap: DownloadSnapshot): Promise<void> {
  if (prefs && !prefs.notifyOnDone) return;
  // Notifications are not requested as a permission, so the badge and the
  // popup carry the outcome. Kept as a seam for when the permission is added.
  updateBadge();
}

// ---------------------------------------------------------------------------
// Detection
//
// webRequest is used observationally, which MV3 still permits; only blocking
// use was removed. Two listeners are needed because the pieces arrive apart:
// the request headers that authorise the fetch, and the response headers that
// say what the resource actually is.
// ---------------------------------------------------------------------------

const MEDIA_TYPES: chrome.webRequest.ResourceType[] = [
  'media',
  'xmlhttprequest',
  'other',
  // A direct navigation to a media file, and media loaded by a plugin-style
  // element, are both legitimate and neither is 'media'.
  'main_frame',
  'sub_frame',
  'object',
];

/**
 * Smallest response worth offering. The floor exists to drop tracking pixels
 * and ad stings, not real media, so it is deliberately low: a short audio clip
 * can legitimately be well under a megabyte.
 */
const MIN_MEDIA_BYTES = 16 * 1024;

/**
 * Recent origins seen per tab, used to attribute a request that carries no tab
 * id of its own.
 *
 * Players increasingly fetch manifests and segments from a web worker or a
 * service worker. Chrome reports those with tabId -1, so dropping them loses
 * exactly the requests that matter most on a modern streaming page.
 */
const originToTab = new Map<string, number>();

/** Resolves the tab a request belongs to, falling back to its initiator. */
async function resolveTabId(details: {
  tabId: number;
  initiator?: string | undefined;
  documentUrl?: string | undefined;
}): Promise<number> {
  if (details.tabId >= 0) {
    const origin = details.initiator ?? originOf(details.documentUrl);
    if (origin) originToTab.set(origin, details.tabId);
    return details.tabId;
  }

  const origin = details.initiator ?? originOf(details.documentUrl);
  if (origin) {
    const known = originToTab.get(origin);
    if (known !== undefined) return known;
    // Ask Chrome which tab is showing this origin.
    try {
      const tabs = await chrome.tabs.query({ url: `${origin}/*` });
      const match = tabs.find((t) => t.id !== undefined);
      if (match?.id !== undefined) {
        originToTab.set(origin, match.id);
        return match.id;
      }
    } catch {
      // A malformed origin pattern; fall through to the active tab.
    }
  }

  // Last resort: the tab the user is looking at. A worker request with no
  // usable initiator is far more likely to belong to the visible tab than to
  // be discarded correctly.
  try {
    const [active] = await chrome.tabs.query({ active: true, currentWindow: true });
    if (active?.id !== undefined) return active.id;
  } catch {
    // No window; nothing to attribute to.
  }
  return -1;
}

function originOf(url: string | undefined): string | undefined {
  if (!url) return undefined;
  try {
    return new URL(url).origin;
  } catch {
    return undefined;
  }
}

/**
 * Listener registration is wrapped because a missing permission throws here,
 * and an unregistered listener is indistinguishable from a page with no media.
 * The failure is recorded so the Scan view can report it.
 */
function registerListeners(): void {
  if (typeof chrome.webRequest === 'undefined') {
    void registry.hydrate().then(() =>
      registry.recordListenerError(
        'chrome.webRequest is unavailable. The webRequest permission is missing or was denied.',
      ),
    );
    return;
  }
  try {
    installListeners();
  } catch (e) {
    const message = e instanceof Error ? e.message : String(e);
    void registry.hydrate().then(() =>
      registry.recordListenerError(`Could not watch network requests: ${message}`),
    );
  }
}

function installListeners(): void {
chrome.webRequest.onBeforeSendHeaders.addListener(
  (details) => {
    if (!details.requestHeaders) return;
    // Captured for every candidate request, because at this point we do not yet
    // know the content type. Worker requests are kept too: their tab id is -1
    // but their headers are exactly the ones a gated segment URL needs.
    registry.rememberHeaders(details.url, details.requestHeaders);
  },
  { urls: ['http://*/*', 'https://*/*'], types: MEDIA_TYPES },
  // extraHeaders is required for Cookie to be visible at all in MV3.
  ['requestHeaders', 'extraHeaders'],
);

chrome.webRequest.onHeadersReceived.addListener(
  (details) => {
    void handleResponse(details);
  },
  { urls: ['http://*/*', 'https://*/*'], types: MEDIA_TYPES },
  ['responseHeaders'],
);
}

registerListeners();

async function handleResponse(
  details: chrome.webRequest.WebResponseHeadersDetails,
): Promise<void> {
  const headers = details.responseHeaders ?? [];
  const get = (name: string): string =>
    headers.find((h) => h.name.toLowerCase() === name)?.value ?? '';

  const mime = get('content-type');
  const lengthRaw = get('content-length');
  const size = lengthRaw ? Number.parseInt(lengthRaw, 10) : null;
  const sized = size !== null && Number.isFinite(size) && size > 0 ? size : null;

  const verdict = classify(details.url, mime, sized);
  const fromWorker = details.tabId < 0;

  await registry.hydrate();

  // Counted before anything is filtered, so that "the listeners never fired"
  // and "everything was filtered out" can be told apart.
  registry.countResponse(String(details.type), fromWorker);

  const boring = !isHit(verdict) && verdict.rejected === 'not-media';
  if (boring) {
    registry.countNotMedia();
    // Normally skipped: logging every script and stylesheet would bury the
    // list. Verbose mode keeps them, which is the only way to see a media URL
    // that is being misclassified as something else.
    if (!registry.verbose) return;
  }

  const tabId = await resolveTabId(details);
  if (tabId < 0) return;

  const record = (listed: boolean, reason: string): void => {
    registry.observe(tabId, {
      url: details.url,
      mime: mime.split(';')[0]!.trim(),
      size: sized,
      type: String(details.type),
      fromWorker,
      listed,
      reason,
      at: Date.now(),
    });
  };

  if (!isHit(verdict)) {
    record(false, reasonText(verdict.rejected));
    return;
  }

  let pageUrl = '';
  let tabTitle = '';
  try {
    const tab = await chrome.tabs.get(tabId);
    pageUrl = tab.url ?? '';
    tabTitle = tab.title ?? '';
  } catch {
    // The tab closed between the response and now.
  }

  if (verdict.manifest) {
    // A manifest is a candidate in its own right: the segments behind it are
    // the video. It is listed separately from direct files because picking one
    // requires choosing a quality first.
    registry.addManifest(tabId, details.url);
    registry.add(tabId, {
      id: itemId(tabId, details.url),
      url: details.url,
      kind: 'stream',
      mime: mime.split(';')[0]!.trim(),
      size: null,
      title: tabTitle || verdict.filename,
      filename: verdict.filename,
      source: 'network',
      pageUrl,
      tabId,
      detectedAt: Date.now(),
    });
    record(
      true,
      verdict.confidence === 'confirmed'
        ? 'stream manifest'
        : 'probable stream manifest, to be confirmed when read',
    );
    updateBadge();
    return;
  }

  // Tiny media responses are usually ads, beacons or poster audio stings.
  if (sized !== null && sized < MIN_MEDIA_BYTES) {
    record(false, reasonText('too-small'));
    return;
  }

  registry.add(tabId, {
    id: itemId(tabId, details.url),
    url: details.url,
    kind: verdict.kind,
    mime: mime.split(';')[0]!.trim(),
    size: sized,
    title: tabTitle || verdict.filename,
    filename: verdict.filename,
    source: 'network',
    pageUrl,
    tabId,
    detectedAt: Date.now(),
  });
  record(true, 'listed');
  updateBadge();
}

// A navigation invalidates whatever was found on the old page.
chrome.tabs.onUpdated.addListener((tabId, info) => {
  if (info.status === 'loading' && info.url) {
    void registry.hydrate().then(() => registry.clearTab(tabId));
  }
});

chrome.tabs.onRemoved.addListener((tabId) => {
  void registry.hydrate().then(() => registry.clearTab(tabId));
});

// ---------------------------------------------------------------------------
// UI messaging
// ---------------------------------------------------------------------------

chrome.runtime.onMessage.addListener((msg: UiMessage, sender, sendResponse) => {
  // Returning true keeps the channel open for the async reply below.
  void handleUiMessage(msg, sender)
    .then((result) => sendResponse({ ok: true, result }))
    .catch((e: unknown) =>
      sendResponse({ ok: false, error: e instanceof Error ? e.message : String(e) }),
    );
  return true;
});

async function handleUiMessage(
  msg: UiMessage,
  sender: chrome.runtime.MessageSender,
): Promise<unknown> {
  await registry.hydrate();

  switch (msg.kind) {
    case 'domMedia': {
      const tabId = sender.tab?.id;
      if (tabId === undefined) return null;
      const pageUrl = sender.tab?.url ?? '';
      for (const report of msg.items) {
        const item = itemFromDom(tabId, pageUrl, report);
        if (item) registry.add(tabId, item);
      }
      updateBadge();
      return null;
    }

    case 'getState':
      return buildState(msg.tabId);

    case 'start':
      return startDownload(msg.itemId);

    case 'checkUrl':
      return checkUrl(msg.url);

    case 'startUrl':
      return startUrl(msg.url, msg.filename);

    case 'startStreamUrl':
      return startStreamUrl(msg.url, msg.renditionId, msg.filename);

    case 'probeStream':
      return probeStream(msg.itemId);

    case 'startStream':
      return startStream(msg.itemId, msg.renditionId);

    case 'pause':
      return syncAfter(port.request('pause', { downloadId: msg.downloadId }));

    case 'resume':
      return syncAfter(port.request('resume', { downloadId: msg.downloadId }));

    case 'cancel':
      return syncAfter(port.request('cancel', { downloadId: msg.downloadId }));

    case 'retry':
      return syncAfter(port.request('retry', { downloadId: msg.downloadId }));

    case 'remove':
      await port.request('remove', { downloadId: msg.downloadId });
      downloads = downloads.filter((d) => d.id !== msg.downloadId);
      updateBadge();
      return null;

    case 'reveal':
      return port.request('reveal', { path: msg.path });

    case 'getPrefs':
      prefs = await port.request<Prefs>('getPrefs');
      return prefs;

    case 'setPrefs':
      prefs = await port.request<Prefs>('setPrefs', { ...prefs, ...msg.prefs });
      return prefs;

    case 'getHistory':
      return port.request<{ history: HistoryEntry[] }>('history');

    case 'clearHistory':
      return port.request('clearHistory');

    case 'rescan':
      return rescan(msg.tabId);

    case 'setVerbose':
      // Awaited, so the reply means the flag is stored. Replying early let the
      // popup read back the old value and flip its own checkbox off again.
      await registry.setVerbose(msg.on);
      return { verbose: registry.verbose };

    default:
      throw new Error(`unknown message: ${JSON.stringify(msg)}`);
  }
}

/** Re-runs the content script so the DOM is scanned again on demand. */
async function rescan(tabId: number): Promise<null> {
  try {
    await chrome.scripting.executeScript({
      target: { tabId, allFrames: true },
      files: ['dist/content.js'],
    });
  } catch {
    // Restricted pages (the Web Store, chrome://) refuse injection. Network
    // detection still applies, so this is not worth surfacing as an error.
  }
  return null;
}

async function syncAfter<T>(p: Promise<T>): Promise<T> {
  const result = await p;
  const snap = result as unknown as DownloadSnapshot;
  if (snap && typeof snap.id === 'string') {
    const at = downloads.findIndex((d) => d.id === snap.id);
    if (at >= 0) downloads[at] = snap;
    else downloads.push(snap);
    updateBadge();
  }
  return result;
}

/** Begins a download for a detected item, forwarding the headers Chrome used so
 * cookie-gated sources behave the same for the companion as for the tab. */
async function startDownload(id: string): Promise<DownloadSnapshot> {
  const item = registry.findItemAnywhere(id);
  if (!item) throw new Error('that item is no longer in the list; rescan the page');

  // Only headers Chrome genuinely sent for this request are forwarded. It is
  // tempting to synthesise a Referer from the page URL when none was captured,
  // but that actively breaks sources with hotlink protection, which reject a
  // Referer they do not expect. An absent Referer is itself information: the
  // request succeeded without one.
  const headers = { ...registry.headersFor(item.url) };

  const snap = await port.request<DownloadSnapshot>('start', {
    id: `${item.id}-${Date.now().toString(36)}`,
    url: item.url,
    headers,
    filename: item.filename,
    connections: prefs?.connections ?? 0,
  });
  const at = downloads.findIndex((d) => d.id === snap.id);
  if (at >= 0) downloads[at] = snap;
  else downloads.push(snap);
  updateBadge();
  return snap;
}

/**
 * Checks a URL the user pasted in. Headers already captured for that exact URL
 * are reused, so a link copied out of a signed-in page behaves the same as one
 * started from the detected list.
 */
async function checkUrl(url: string): Promise<CheckResult> {
  return port.request<CheckResult>('check', {
    url,
    headers: registry.headersFor(url),
  });
}

/** Starts a direct download for a pasted URL. */
async function startUrl(url: string, filename: string): Promise<DownloadSnapshot> {
  const snap = await port.request<DownloadSnapshot>('start', {
    id: `url-${Date.now().toString(36)}`,
    url,
    headers: registry.headersFor(url),
    filename,
    connections: prefs?.connections ?? 0,
  });
  rememberDownload(snap);
  return snap;
}

/** Starts a stream download for a pasted manifest URL. */
async function startStreamUrl(
  url: string,
  renditionId: string,
  filename: string,
): Promise<DownloadSnapshot> {
  const snap = await port.request<DownloadSnapshot>('startStream', {
    id: `url-${Date.now().toString(36)}`,
    manifestUrl: url,
    renditionId,
    headers: registry.headersFor(url),
    filename: titleToFilename(filename),
    connections: prefs?.connections ?? 0,
  });
  rememberDownload(snap);
  return snap;
}

/** Adds or replaces a download in the mirrored list. */
function rememberDownload(snap: DownloadSnapshot): void {
  const at = downloads.findIndex((d) => d.id === snap.id);
  if (at >= 0) downloads[at] = snap;
  else downloads.push(snap);
  updateBadge();
}

/**
 * Asks the companion what qualities a manifest offers. This is deliberately
 * on demand rather than automatic: probing a master playlist fetches one media
 * playlist per variant, which on a stream with twenty renditions is twenty
 * extra requests nobody asked for.
 */
async function probeStream(id: string): Promise<StreamProbe> {
  const item = registry.findItemAnywhere(id);
  if (!item) throw new Error('that item is no longer in the list; rescan the page');

  const probe = await port.request<StreamProbe>('probeStream', {
    url: item.url,
    headers: registry.headersFor(item.url),
  });
  if (probe.manifest.refusal) {
    throw new Error(probe.manifest.refusal);
  }
  return probe;
}

async function startStream(id: string, renditionId: string): Promise<DownloadSnapshot> {
  const item = registry.findItemAnywhere(id);
  if (!item) throw new Error('that item is no longer in the list; rescan the page');

  const snap = await port.request<DownloadSnapshot>('startStream', {
    id: `${item.id}-${Date.now().toString(36)}`,
    manifestUrl: item.url,
    renditionId,
    headers: registry.headersFor(item.url),
    filename: titleToFilename(item.title || item.filename),
    connections: prefs?.connections ?? 0,
  });
  const at = downloads.findIndex((d) => d.id === snap.id);
  if (at >= 0) downloads[at] = snap;
  else downloads.push(snap);
  updateBadge();
  return snap;
}

/**
 * Turns a page title into a usable base filename. A stream has no filename of
 * its own worth using, since the manifest is almost always called master.m3u8
 * or index.mpd, so the page's title is the only human-meaningful name.
 */
function titleToFilename(title: string): string {
  const cleaned = title
    .replace(/[<>:"/\\|?*\x00-\x1f]/g, ' ')
    .replace(/\s+/g, ' ')
    .trim();
  return cleaned.slice(0, 120) || 'stream';
}

/** Assembles everything the popup renders in one round trip. */
async function buildState(
  explicitTabId?: number,
): Promise<
  UiState & {
    manifests: string[];
    observations: Observation[];
    stats: DetectStats;
    verbose: boolean;
    hostAccess: { origin: string; granted: boolean } | null;
    otherTabObservations: Array<Observation & { tabId: number }>;
  }
> {
  let tabId = explicitTabId;
  let tabUrl = '';
  if (tabId === undefined) {
    const [active] = await chrome.tabs.query({ active: true, currentWindow: true });
    tabId = active?.id;
    tabUrl = active?.url ?? '';
  } else {
    try {
      tabUrl = (await chrome.tabs.get(tabId)).url ?? '';
    } catch {
      tabUrl = '';
    }
  }

  // Chrome lets the user restrict an extension to "on click" per site, which
  // withholds the host permission even though the manifest asks for it. The
  // listeners then see nothing at all on that site, which is indistinguishable
  // from a page with no media unless it is checked explicitly.
  let hostAccess: { origin: string; granted: boolean } | null = null;
  const origin = originOf(tabUrl);
  if (origin) {
    try {
      const granted = await chrome.permissions.contains({ origins: [`${origin}/*`] });
      hostAccess = { origin, granted };
    } catch {
      // A scheme permissions cannot describe, such as chrome://.
      hostAccess = null;
    }
  }

  // A ping both confirms the companion is there and refreshes the list, which
  // matters after the service worker has been restarted.
  try {
    companionInfo = await port.ping();
    companionError = null;
    const listed = await port.list();
    downloads = listed.downloads ?? [];
    if (!prefs) prefs = await port.request<Prefs>('getPrefs');
  } catch (e) {
    companionInfo = null;
    companionError = e instanceof Error ? e.message : String(e);
  }
  updateBadge();

  const tab = tabId === undefined ? { items: [], manifests: [] } : registry.forTab(tabId);
  const items = [...tab.items].sort((a, b) => {
    // Largest first: on a page with several renditions the big one is almost
    // always the one wanted.
    if (a.size !== null && b.size !== null && a.size !== b.size) return b.size - a.size;
    if (a.size !== null && b.size === null) return -1;
    if (a.size === null && b.size !== null) return 1;
    return b.detectedAt - a.detectedAt;
  });

  return {
    companion: companionInfo,
    companionError,
    items,
    downloads: [...downloads].reverse(),
    prefs,
    tabUrl,
    manifests: tab.manifests,
    observations: [...(tab.observations ?? [])].reverse(),
    stats: registry.stats(),
    verbose: registry.verbose,
    hostAccess,
    // Shown when the active tab has nothing: a request attributed to another
    // tab is a real possibility for worker traffic, and silently showing an
    // empty list would hide it.
    otherTabObservations: registry
      .allObservations()
      .filter((o) => o.tabId !== tabId)
      .slice(0, 50),
  };
}

// Reconnect on startup so downloads adopted from a previous session appear.
chrome.runtime.onStartup.addListener(() => {
  void registry.hydrate();
  port.connect();
});

// Hydrate immediately on worker start, so counters and observations are live
// before the first request arrives rather than after it.
void registry.hydrate();

chrome.runtime.onInstalled.addListener(() => {
  void registry.hydrate();
  port.connect();
});
