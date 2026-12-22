import { CompanionPort } from './host.js';
import {
  MediaRegistry,
  classify,
  itemFromDom,
  itemId,
} from './detect.js';
import type {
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
];

chrome.webRequest.onBeforeSendHeaders.addListener(
  (details) => {
    if (details.tabId < 0 || !details.requestHeaders) return;
    // Captured for every candidate request, because at this point we do not yet
    // know the content type. The registry bounds how many are kept.
    registry.rememberHeaders(details.url, details.requestHeaders);
  },
  { urls: ['http://*/*', 'https://*/*'], types: MEDIA_TYPES },
  // extraHeaders is required for Cookie to be visible at all in MV3.
  ['requestHeaders', 'extraHeaders'],
);

chrome.webRequest.onHeadersReceived.addListener(
  (details) => {
    if (details.tabId < 0) return;
    void handleResponse(details);
  },
  { urls: ['http://*/*', 'https://*/*'], types: MEDIA_TYPES },
  ['responseHeaders'],
);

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

  const hit = classify(details.url, mime, sized);
  if (!hit) return;

  await registry.hydrate();

  let pageUrlForManifest = '';
  let tabTitleForManifest = '';
  if (hit.manifest) {
    // A manifest is a candidate in its own right: the segments behind it are
    // the video. It is listed separately from direct files because picking one
    // requires choosing a quality first.
    registry.addManifest(details.tabId, details.url);
    try {
      const tab = await chrome.tabs.get(details.tabId);
      pageUrlForManifest = tab.url ?? '';
      tabTitleForManifest = tab.title ?? '';
    } catch {
      // The tab closed between the response and now.
    }
    registry.add(details.tabId, {
      id: itemId(details.tabId, details.url),
      url: details.url,
      kind: 'stream',
      mime: mime.split(';')[0]!.trim(),
      size: null,
      title: tabTitleForManifest || hit.filename,
      filename: hit.filename,
      source: 'network',
      pageUrl: pageUrlForManifest,
      tabId: details.tabId,
      detectedAt: Date.now(),
    });
    updateBadge();
    return;
  }

  // Tiny media responses are usually ads, beacons or poster audio stings.
  if (sized !== null && sized < 64 * 1024) return;

  let pageUrl = '';
  let tabTitle = '';
  try {
    const tab = await chrome.tabs.get(details.tabId);
    pageUrl = tab.url ?? '';
    tabTitle = tab.title ?? '';
  } catch {
    // The tab closed between the response and now.
  }

  const item: MediaItem = {
    id: itemId(details.tabId, details.url),
    url: details.url,
    kind: hit.kind,
    mime: mime.split(';')[0]!.trim(),
    size: sized,
    title: tabTitle || hit.filename,
    filename: hit.filename,
    source: 'network',
    pageUrl,
    tabId: details.tabId,
    detectedAt: Date.now(),
  };
  registry.add(details.tabId, item);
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
async function buildState(explicitTabId?: number): Promise<UiState & { manifests: string[] }> {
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
  };
}

// Reconnect on startup so downloads adopted from a previous session appear.
chrome.runtime.onStartup.addListener(() => {
  void registry.hydrate();
  port.connect();
});

chrome.runtime.onInstalled.addListener(() => {
  void registry.hydrate();
  port.connect();
});
