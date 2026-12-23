import type {
  CheckResult,
  DetectStats,
  DownloadSnapshot,
  Observation,
  Rendition,
  StreamProbe,
  HistoryEntry,
  MediaItem,
  Prefs,
  UiMessage,
  UiState,
} from './protocol.js';
import { mediaSignature } from './mediaview.js';

type FullState = UiState & {
  manifests: string[];
  observations: Observation[];
  stats: DetectStats;
  verbose: boolean;
  hostAccess: { origin: string; granted: boolean } | null;
  otherTabObservations: Array<Observation & { tabId: number }>;
};

/** Sends a message to the service worker and unwraps its reply. */
async function send<T>(msg: UiMessage): Promise<T> {
  const res = (await chrome.runtime.sendMessage(msg)) as
    | { ok: true; result: T }
    | { ok: false; error: string }
    | undefined;
  if (!res) throw new Error('the extension service worker did not respond');
  if (!res.ok) throw new Error(res.error);
  return res.result;
}

// --- formatting -----------------------------------------------------------

function bytes(n: number | null): string {
  if (n === null || n < 0) return 'unknown size';
  if (n < 1024) return `${n} B`;
  const units = ['KB', 'MB', 'GB', 'TB'];
  let v = n / 1024;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v < 10 ? v.toFixed(1) : Math.round(v)} ${units[i]}`;
}

function rate(n: number): string {
  return n <= 0 ? '' : `${bytes(n)}/s`;
}

function eta(seconds: number): string {
  if (seconds < 0) return '';
  if (seconds < 60) return `${Math.max(1, Math.round(seconds))}s left`;
  const m = Math.floor(seconds / 60);
  if (m < 60) return `${m}m left`;
  return `${Math.floor(m / 60)}h ${m % 60}m left`;
}

function when(iso: string): string {
  const t = new Date(iso);
  if (Number.isNaN(t.getTime())) return '';
  const mins = Math.round((Date.now() - t.getTime()) / 60000);
  if (mins < 1) return 'just now';
  if (mins < 60) return `${mins}m ago`;
  const hours = Math.round(mins / 60);
  if (hours < 24) return `${hours}h ago`;
  return t.toLocaleDateString();
}

// --- DOM helpers ----------------------------------------------------------

function el<K extends keyof HTMLElementTagNameMap>(
  tag: K,
  className?: string,
  text?: string,
): HTMLElementTagNameMap[K] {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

function need<T extends HTMLElement>(id: string): T {
  const node = document.getElementById(id);
  if (!node) throw new Error(`missing element #${id}`);
  return node as T;
}

/** Builds the shared row shell used by both media candidates and downloads. */
function row(
  badge: string,
  title: string,
  meta: (string | null)[],
  actions: HTMLElement[],
  extraClass = '',
): HTMLLIElement {
  const li = el('li', `item ${extraClass}`.trim());
  li.appendChild(el('span', 'item__kind', badge));

  const body = el('div', 'item__body');
  const titleEl = el('div', 'item__title', title);
  titleEl.title = title;
  body.appendChild(titleEl);

  const parts = meta.filter((m): m is string => Boolean(m));
  if (parts.length > 0) {
    const metaEl = el('div', 'item__meta');
    parts.forEach((part, i) => {
      if (i > 0) metaEl.appendChild(el('span', 'sep', '\u00b7'));
      metaEl.appendChild(document.createTextNode(part));
    });
    metaEl.title = parts.join(' \u00b7 ');
    body.appendChild(metaEl);
  }
  li.appendChild(body);

  const actionsEl = el('div', 'item__actions');
  actions.forEach((a) => actionsEl.appendChild(a));
  li.appendChild(actionsEl);
  return li;
}

function button(
  label: string,
  onClick: () => void,
  variant = 'btn--quiet',
): HTMLButtonElement {
  const b = el('button', `btn btn--sm ${variant}`, label);
  b.type = 'button';
  b.addEventListener('click', onClick);
  return b;
}

// --- rendering ------------------------------------------------------------

let state: FullState | null = null;

let shownSignature: string | null = null;
/** A rebuild was wanted while a picker was open, and still owes the user. */
let mediaStale = false;

function renderMedia(): void {
  const list = need<HTMLUListElement>('media-list');

  const signature = mediaSignature(state);
  if (signature === shownSignature) return;

  // Rebuilding under an open picker would take the list of qualities away
  // mid-selection, which the two-second poll made a certainty. Whatever
  // arrived can wait until the user has closed it.
  if (list.querySelector('.picker:not([hidden])')) {
    mediaStale = true;
    return;
  }

  const emptyNote = need<HTMLParagraphElement>('media-empty');
  const ffmpegNote = need<HTMLDivElement>('ffmpeg-note');

  shownSignature = signature;
  mediaStale = false;
  list.replaceChildren();

  const items = state?.items ?? [];

  // The ffmpeg warning is only worth showing when a stream is actually on
  // offer; it is irrelevant to a direct file download.
  const hasStream = items.some((i) => i.kind === 'stream');
  ffmpegNote.hidden = !hasStream || state?.companion?.hasFFmpeg !== false;

  if (items.length === 0) {
    emptyNote.hidden = false;
    const seen = state?.observations?.length ?? 0;
    emptyNote.textContent =
      seen > 0
        ? `Nothing offered, though ${seen} media responses were seen. Open Scan to see why each was skipped.`
        : 'No media detected yet. Start playback, then scan the page again.';
    return;
  }
  emptyNote.hidden = true;

  for (const item of items) {
    if (item.kind === 'stream') {
      list.appendChild(streamRow(item));
      continue;
    }
    const start = button(
      'Download',
      () => void startDownload(item, start),
      'btn--primary',
    );
    list.appendChild(
      row(
        item.kind === 'audio' ? 'aud' : 'vid',
        item.title || item.filename,
        [bytes(item.size), item.mime || null, item.source === 'dom' ? 'in page' : null],
        [start],
      ),
    );
  }
}

/** Qualities already fetched, so reopening a picker is instant and does not
 * re-probe the manifest. */
const probeCache = new Map<string, StreamProbe>();

/**
 * A stream row starts collapsed with a single button. Probing a master
 * playlist costs one request per quality, so it happens only when the user
 * asks to see the qualities.
 */
function streamRow(item: MediaItem): HTMLLIElement {
  const li = row('str', item.title || item.filename, ['HLS or DASH stream'], []);
  const actions = li.querySelector('.item__actions') as HTMLElement;

  const panel = el('div', 'picker');
  panel.hidden = true;
  li.appendChild(panel);

  const show = button(
    'Qualities',
    () => void openPicker(),
    'btn--primary',
  );
  actions.appendChild(show);

  async function openPicker(): Promise<void> {
    if (!panel.hidden) {
      closePicker();
      return;
    }
    show.disabled = true;
    show.textContent = 'Reading';
    try {
      let probe = probeCache.get(item.id);
      if (!probe) {
        probe = await send<StreamProbe>({ kind: 'probeStream', itemId: item.id });
        probeCache.set(item.id, probe);
      }
      renderPicker(panel, item, probe);
      panel.hidden = false;
      show.textContent = 'Hide';
    } catch (e) {
      const message = e instanceof Error ? e.message : String(e);
      panel.replaceChildren(el('p', 'picker__error', message));
      panel.hidden = false;
      show.textContent = 'Qualities';
    } finally {
      show.disabled = false;
    }
  }

  function closePicker(): void {
    panel.hidden = true;
    show.textContent = 'Qualities';
    // Anything the poll found while this was open was held back.
    if (mediaStale) renderMedia();
  }

  li.addEventListener('idm:picker-done', () => closePicker());

  return li;
}

function renderPicker(panel: HTMLElement, item: MediaItem, probe: StreamProbe): void {
  panel.replaceChildren();

  if (probe.renditions.length === 0) {
    panel.appendChild(el('p', 'picker__error', 'This stream offers nothing downloadable.'));
    return;
  }

  const select = el('select', 'picker__select');
  for (const r of probe.renditions) {
    const option = el('option');
    option.value = r.id;
    option.textContent = renditionLabel(r);
    select.appendChild(option);
  }
  // The list arrives highest quality first, so the default is the best.
  select.selectedIndex = 0;
  panel.appendChild(select);

  // Muxing a separate audio track needs ffmpeg. Saying so before the download
  // starts is better than failing after the user has waited.
  const needsMux = probe.renditions.some((r) => r.audioId);
  if (!probe.hasFFmpeg) {
    panel.appendChild(
      el(
        'p',
        'picker__warn',
        needsMux
          ? 'ffmpeg was not found. This stream keeps video and audio apart, so it cannot be combined. Install ffmpeg and reopen this.'
          : 'ffmpeg was not found, so the download will be saved as raw segments rather than MP4.',
      ),
    );
  }

  const go = el('button', 'btn btn--sm btn--primary');
  go.type = 'button';
  go.textContent = 'Download';
  go.disabled = !probe.hasFFmpeg && needsMux;
  go.addEventListener('click', () => {
    void (async () => {
      go.disabled = true;
      go.textContent = 'Starting';
      try {
        await send<DownloadSnapshot>({
          kind: 'startStream',
          itemId: item.id,
          renditionId: select.value,
        });
        panel.dispatchEvent(
          new CustomEvent('idm:picker-done', { bubbles: true }),
        );
        switchView('queue');
        await refresh();
      } catch (e) {
        go.disabled = false;
        go.textContent = 'Download';
        panel.appendChild(
          el('p', 'picker__error', e instanceof Error ? e.message : String(e)),
        );
      }
    })();
  });
  panel.appendChild(go);
}

function renditionLabel(r: Rendition): string {
  const parts = [r.label];
  if (r.estimatedBytes > 0) parts.push(`~${bytes(r.estimatedBytes)}`);
  if (r.duration > 0) parts.push(duration(r.duration));
  return parts.join(' \u00b7 ');
}

function duration(seconds: number): string {
  const total = Math.round(seconds);
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  const sec = total % 60;
  if (h > 0) return `${h}:${String(m).padStart(2, '0')}:${String(sec).padStart(2, '0')}`;
  return `${m}:${String(sec).padStart(2, '0')}`;
}

async function startDownload(item: MediaItem, btn: HTMLButtonElement): Promise<void> {
  btn.disabled = true;
  btn.textContent = 'Starting';
  try {
    await send<DownloadSnapshot>({ kind: 'start', itemId: item.id });
    switchView('queue');
    await refresh();
  } catch (e) {
    btn.disabled = false;
    btn.textContent = 'Retry';
    const message = e instanceof Error ? e.message : String(e);
    const warn = need<HTMLDivElement>('companion-warning');
    need('companion-warning-text').textContent = message;
    warn.hidden = false;
  }
}

function renderQueue(): void {
  const list = need<HTMLUListElement>('queue-list');
  const emptyNote = need<HTMLParagraphElement>('queue-empty');
  list.replaceChildren();

  const downloads = state?.downloads ?? [];
  const active = downloads.filter(
    (d) => d.state === 'running' || d.state === 'queued',
  ).length;

  const badge = need<HTMLSpanElement>('queue-count');
  badge.hidden = active === 0;
  badge.textContent = String(active);

  if (downloads.length === 0) {
    emptyNote.hidden = false;
    return;
  }
  emptyNote.hidden = true;

  for (const d of downloads) {
    list.appendChild(downloadRow(d));
  }
}

function downloadRow(d: DownloadSnapshot): HTMLLIElement {
  const actions: HTMLElement[] = [];
  const reload = () => void refresh();

  switch (d.state) {
    case 'running':
    case 'queued':
      actions.push(
        button('Pause', () => void act({ kind: 'pause', downloadId: d.id }, reload)),
        button('Cancel', () => void act({ kind: 'cancel', downloadId: d.id }, reload), 'btn--danger'),
      );
      break;
    case 'paused':
      actions.push(
        button('Resume', () => void act({ kind: 'resume', downloadId: d.id }, reload), 'btn--primary'),
        button('Cancel', () => void act({ kind: 'cancel', downloadId: d.id }, reload), 'btn--danger'),
      );
      break;
    case 'error':
      actions.push(
        button('Retry', () => void act({ kind: 'retry', downloadId: d.id }, reload), 'btn--primary'),
        button('Dismiss', () => void act({ kind: 'remove', downloadId: d.id }, reload)),
      );
      break;
    case 'completed':
      actions.push(
        button('Show', () => void act({ kind: 'reveal', path: d.dest }, () => {})),
        button('Clear', () => void act({ kind: 'remove', downloadId: d.id }, reload)),
      );
      break;
    case 'canceled':
      actions.push(button('Clear', () => void act({ kind: 'remove', downloadId: d.id }, reload)));
      break;
  }

  const meta: (string | null)[] = [];
  const isStream = (d.segmentsTotal ?? 0) > 0;

  switch (d.state) {
    case 'running':
      if (d.assembling) {
        // The last byte has arrived; ffmpeg is joining the segments. On a long
        // video this takes a visible moment and would otherwise look stalled.
        meta.push('Joining segments', bytes(d.received));
      } else if (isStream) {
        meta.push(
          `segment ${d.segmentsDone} of ${d.segmentsTotal}`,
          bytes(d.received),
          rate(d.speed) || null,
        );
      } else {
        meta.push(
          d.total > 0 ? `${bytes(d.received)} of ${bytes(d.total)}` : bytes(d.received),
          rate(d.speed) || null,
          eta(d.etaSeconds) || null,
          d.segmented ? `${d.connections} connections` : 'single connection',
        );
      }
      break;
    case 'paused':
      if (isStream) {
        meta.push(`Paused at segment ${d.segmentsDone} of ${d.segmentsTotal}`);
      } else {
        meta.push(`Paused at ${bytes(d.received)}`, d.total > 0 ? `of ${bytes(d.total)}` : null);
      }
      break;
    case 'completed':
      meta.push(bytes(d.received), d.segmented ? `${d.connections} connections` : 'single connection');
      break;
    case 'error':
      meta.push(d.error ?? 'failed');
      break;
    case 'canceled':
      meta.push('Canceled');
      break;
    default:
      meta.push('Preparing');
  }
  if (d.note && d.state !== 'error') meta.push(d.note);

  const li = row(
    d.state === 'completed' ? 'ok' : d.state === 'error' ? '!' : isStream ? 'str' : 'dl',
    d.filename,
    meta,
    actions,
    `state-${d.state}`,
  );

  if (d.state === 'running' || d.state === 'paused' || d.state === 'queued') {
    const track = el('div', 'progress');
    const fill = el('div', 'progress__fill');
    if (d.assembling) {
      track.classList.add('progress--indeterminate');
    } else if (d.percent >= 0) {
      fill.style.width = `${Math.min(100, Math.max(0, d.percent)).toFixed(1)}%`;
    } else {
      // Unknown total: show motion rather than a bar frozen at zero.
      track.classList.add('progress--indeterminate');
    }
    track.appendChild(fill);
    li.appendChild(track);
  }
  return li;
}

async function act(msg: UiMessage, after: () => void): Promise<void> {
  try {
    await send(msg);
    after();
  } catch (e) {
    const warn = need<HTMLDivElement>('companion-warning');
    need('companion-warning-text').textContent =
      e instanceof Error ? e.message : String(e);
    warn.hidden = false;
  }
}

function renderPrefs(): void {
  const prefs = state?.prefs;
  const saveDir = need<HTMLInputElement>('pref-savedir');
  const verbose = need<HTMLInputElement>('debug-verbose');
  verbose.addEventListener('change', () => {
    void (async () => {
      const wanted = verbose.checked;
      verbose.disabled = true;
      try {
        const result = await send<{ verbose: boolean }>({
          kind: 'setVerbose',
          on: wanted,
        });
        // Trust the worker's answer rather than the local guess: if the write
        // did not take, the checkbox should show that rather than lie.
        verbose.checked = result.verbose;
        if (state) state.verbose = result.verbose;
      } catch (e) {
        verbose.checked = !wanted;
        const health = need<HTMLDivElement>('debug-health');
        health.classList.add('is-bad');
        health.replaceChildren(
          el('div', 'health__verdict', 'Could not change that setting'),
          el('p', 'health__detail', e instanceof Error ? e.message : String(e)),
        );
      } finally {
        verbose.disabled = false;
      }
      await refresh();
      renderDebug();
    })();
  });

  const conns = need<HTMLInputElement>('pref-conns');
  const connsOut = need<HTMLOutputElement>('pref-conns-out');
  const forward = need<HTMLInputElement>('pref-forward');

  const max = state?.companion?.maxConnections ?? 16;
  conns.max = String(max);

  if (!prefs) {
    saveDir.disabled = conns.disabled = forward.disabled = true;
    connsOut.textContent = '\u2014';
    return;
  }
  saveDir.disabled = conns.disabled = forward.disabled = false;

  // Only overwrite a field the user is not currently editing.
  if (document.activeElement !== saveDir) saveDir.value = prefs.saveDir;
  if (document.activeElement !== conns) conns.value = String(prefs.connections);
  connsOut.textContent = conns.value === '1' ? 'off' : conns.value;
  forward.checked = prefs.forwardCreds;
}

async function renderHistory(): Promise<void> {
  const list = need<HTMLUListElement>('history-list');
  const emptyNote = need<HTMLParagraphElement>('history-empty');
  list.replaceChildren();

  let entries: HistoryEntry[] = [];
  try {
    entries = (await send<{ history: HistoryEntry[] }>({ kind: 'getHistory' })).history ?? [];
  } catch {
    emptyNote.hidden = false;
    emptyNote.textContent = 'History is unavailable while the companion is not running.';
    return;
  }

  if (entries.length === 0) {
    emptyNote.hidden = false;
    emptyNote.textContent = 'No completed downloads yet.';
    return;
  }
  emptyNote.hidden = true;

  for (const entry of entries.slice(0, 60)) {
    const li = el('li', `history-row${entry.state === 'completed' ? '' : ' is-failed'}`);
    const left = el('div');
    const name = el('div', 'history-row__name', entry.filename);
    name.title = entry.dest || entry.url;
    left.appendChild(name);
    left.appendChild(
      el(
        'div',
        'history-row__meta',
        [
          entry.state === 'completed' ? bytes(entry.size) : entry.state,
          when(entry.finishedAt),
        ]
          .filter(Boolean)
          .join(' \u00b7 '),
      ),
    );
    li.appendChild(left);
    if (entry.state === 'completed' && entry.dest) {
      li.appendChild(button('Show', () => void act({ kind: 'reveal', path: entry.dest }, () => {})));
    }
    list.appendChild(li);
  }
}

/**
 * Lists what the detector saw. The point is to make an empty media list
 * explainable: a page can show nothing because no media was requested, or
 * because everything was filtered, and only this tells them apart.
 */
function renderDebug(): void {
  const list = need<HTMLUListElement>('debug-list');
  const emptyNote = need<HTMLParagraphElement>('debug-empty');
  const health = need<HTMLDivElement>('debug-health');
  list.replaceChildren();
  health.replaceChildren();
  health.className = 'health';

  const stats = state?.stats;
  const observations = state?.observations ?? [];
  const elsewhere = state?.otherTabObservations ?? [];

  const verboseBox = need<HTMLInputElement>('debug-verbose');
  // The 2s poll must not fight the user: only adopt the stored value when the
  // checkbox is not the thing being clicked.
  if (document.activeElement !== verboseBox) {
    verboseBox.checked = state?.verbose ?? false;
  }

  // The health panel answers the only question that matters first: are the
  // listeners seeing anything at all?
  const access = state?.hostAccess;
  if (access && !access.granted) {
    health.classList.add('is-bad');
    health.appendChild(
      el('div', 'health__verdict', `No access to ${access.origin}`),
    );
    health.appendChild(
      el(
        'p',
        'health__detail',
        'Chrome is withholding this extension\u2019s access to this site, so it ' +
          'cannot see any of the page\u2019s network requests. Right-click the ' +
          'extension icon, open "This can read and change site data", and choose ' +
          '"On all sites". Then reload the page.',
      ),
    );
    return;
  }

  if (stats?.storageError) {
    health.classList.add('is-bad');
    health.appendChild(
      el('div', 'health__verdict', 'Detections are not being saved'),
    );
    health.appendChild(el('p', 'health__detail', stats.storageError));
    health.appendChild(
      el(
        'p',
        'health__detail',
        'Anything found is lost when the extension worker restarts, which is ' +
          'why this view can look empty while the page is playing.',
      ),
    );
    return;
  }

  if (!stats) {
    health.appendChild(el('div', 'health__verdict', 'No data from the extension worker.'));
  } else if (stats.listenerError) {
    health.classList.add('is-bad');
    health.appendChild(el('div', 'health__verdict', 'Network watching is not working'));
    health.appendChild(el('p', 'health__detail', stats.listenerError));
  } else if (stats.responses === 0) {
    health.classList.add('is-bad');
    health.appendChild(
      el('div', 'health__verdict', 'The extension is seeing no network traffic at all'),
    );
    health.appendChild(
      el(
        'p',
        'health__detail',
        'Not one response has reached the detector since the worker started. ' +
          'This is not a filtering problem: the requests are not arriving. ' +
          'Reload the page with the popup closed, play the video, then reopen this. ' +
          'If it stays at zero, the extension lacks access to the site.',
      ),
    );
  } else {
    const offered = observations.filter((o) => o.listed).length;
    if (offered === 0) {
      health.classList.add('is-warn');
      health.appendChild(
        el('div', 'health__verdict', `${stats.responses} responses seen, none offered`),
      );
      health.appendChild(
        el(
          'p',
          'health__detail',
          stats.notMedia === stats.responses
            ? 'Every response was classified as not media. Turn on "Log every request" below, reload the page and play the video: the media URL is in that list, classified as something else.'
            : 'Responses were seen and filtered. The list below says why each was skipped.',
        ),
      );
    } else {
      health.appendChild(
        el('div', 'health__verdict', `${stats.responses} responses seen, ${offered} offered`),
      );
    }
  }

  if (stats) {
    const types = Object.entries(stats.byType)
      .map(([name, count]) => [name, Number(count)] as const)
      .sort((a, b) => b[1] - a[1])
      .map(([name, count]) => `${name}=${count}`)
      .join('  ');
    const parts = [types || 'no responses'];
    if (stats.fromWorkers > 0) parts.push(`from workers: ${stats.fromWorkers}`);
    if (stats.notMedia > 0) parts.push(`not media: ${stats.notMedia}`);
    if (stats.lastEventAt > 0) {
      parts.push(`last ${Math.round((Date.now() - stats.lastEventAt) / 1000)}s ago`);
    }
    health.appendChild(el('div', 'health__counts', parts.join('  \u00b7  ')));
  }

  // A request attributed to a different tab would otherwise look like no
  // request at all, so it is surfaced rather than hidden.
  if (observations.length === 0 && elsewhere.length > 0) {
    emptyNote.hidden = true;
    list.appendChild(
      el(
        'p',
        'hint',
        `Nothing recorded for this tab, but ${elsewhere.length} responses were ` +
          'recorded against another tab. They are shown below.',
      ),
    );
    for (const o of elsewhere.slice(0, 100)) list.appendChild(observationRow(o));
    return;
  }

  if (observations.length === 0) {
    emptyNote.hidden = false;
    emptyNote.textContent =
      stats && stats.responses > 0
        ? 'Responses were seen but none were media-shaped. Turn on "Log every request" above.'
        : 'Nothing recorded yet.';
    return;
  }
  emptyNote.hidden = true;

  for (const o of observations.slice(0, 200)) list.appendChild(observationRow(o));
}

function observationRow(o: Observation & { tabId?: number }): HTMLLIElement {
  const li = el('li', `obs${o.listed ? ' is-listed' : ''}`);
  li.appendChild(el('span', 'obs__dot'));

  const body = el('div');
  const url = el('div', 'obs__url', shortUrl(o.url));
  url.title = o.url;
  body.appendChild(url);

  const meta = el('div', 'obs__meta');
  meta.appendChild(
    document.createTextNode(
      [o.listed ? 'offered' : `skipped: ${o.reason}`, o.mime || 'no type', bytes(o.size)]
        .filter(Boolean)
        .join(' \u00b7 '),
    ),
  );
  if (o.fromWorker) meta.appendChild(el('span', 'obs__tag', 'worker'));
  meta.appendChild(el('span', 'obs__tag', o.type));
  body.appendChild(meta);

  li.appendChild(body);
  return li;
}

/** Trims a URL to something readable in a 400px popup without losing the part
 * that identifies it. */
function shortUrl(raw: string): string {
  try {
    const u = new URL(raw);
    const tail = u.pathname.length > 60 ? '\u2026' + u.pathname.slice(-58) : u.pathname;
    const query = u.search.length > 30 ? u.search.slice(0, 28) + '\u2026' : u.search;
    return u.host + tail + query;
  } catch {
    return raw.slice(0, 100);
  }
}

/**
 * Checks a pasted URL and shows what the companion made of it.
 *
 * The verdict is rendered whether or not the URL can be downloaded: being told
 * plainly that a stream is encrypted, or that a server refused the request, is
 * the point of the feature, not a failure of it.
 */
async function checkPastedUrl(url: string): Promise<void> {
  const card = need<HTMLDivElement>('add-url-result');
  const go = need<HTMLButtonElement>('add-url-go');

  card.hidden = false;
  card.className = 'checkcard is-busy';
  card.replaceChildren(el('div', 'checkcard__verdict', 'Checking\u2026'));
  go.disabled = true;

  let result: CheckResult;
  try {
    result = await send<CheckResult>({ kind: 'checkUrl', url });
  } catch (e) {
    card.className = 'checkcard is-bad';
    card.replaceChildren(
      el('div', 'checkcard__verdict', 'Could not check that URL'),
      el('p', 'checkcard__detail', e instanceof Error ? e.message : String(e)),
    );
    return;
  } finally {
    go.disabled = false;
  }

  renderCheckResult(card, result);
}

function renderCheckResult(card: HTMLDivElement, result: CheckResult): void {
  card.className = `checkcard${result.downloadable ? '' : ' is-bad'}`;
  card.replaceChildren();

  card.appendChild(el('div', 'checkcard__verdict', result.summary));
  if (result.detail) {
    card.appendChild(el('p', 'checkcard__detail', result.detail));
  }

  if (result.kind === 'file' && result.downloadable) {
    const name = el('div', 'checkcard__name', result.filename);
    name.title = result.finalUrl || result.url;
    card.appendChild(name);

    const go = el('button', 'btn btn--sm btn--primary');
    go.type = 'button';
    go.textContent = 'Download';
    go.addEventListener('click', () => {
      void startChecked(go, { kind: 'startUrl', url: result.url, filename: result.filename });
    });
    card.appendChild(go);
    return;
  }

  if (result.kind === 'stream' && result.downloadable && result.renditions?.length) {
    const row = el('div', 'checkcard__row');
    const select = el('select', 'picker__select');
    for (const r of result.renditions) {
      const option = el('option');
      option.value = r.id;
      option.textContent = renditionLabel(r);
      select.appendChild(option);
    }
    select.selectedIndex = 0;
    row.appendChild(select);

    const go = el('button', 'btn btn--sm btn--primary');
    go.type = 'button';
    go.textContent = 'Download';
    go.addEventListener('click', () => {
      void startChecked(go, {
        kind: 'startStreamUrl',
        url: result.url,
        renditionId: select.value,
        filename: result.filename,
      });
    });
    row.appendChild(go);
    card.appendChild(row);
  }
}

/** Shared start-and-report path for both kinds of checked URL. */
async function startChecked(button: HTMLButtonElement, msg: UiMessage): Promise<void> {
  button.disabled = true;
  button.textContent = 'Starting';
  try {
    await send<DownloadSnapshot>(msg);
    need<HTMLDivElement>('add-url-result').hidden = true;
    need<HTMLInputElement>('add-url-input').value = '';
    switchView('queue');
    await refresh();
  } catch (e) {
    button.disabled = false;
    button.textContent = 'Download';
    const card = need<HTMLDivElement>('add-url-result');
    card.classList.add('is-bad');
    card.appendChild(
      el('p', 'checkcard__detail', e instanceof Error ? e.message : String(e)),
    );
  }
}

function renderCompanion(): void {
  const warn = need<HTMLDivElement>('companion-warning');
  if (state?.companion) {
    warn.hidden = true;
    return;
  }
  warn.hidden = false;
  need('companion-warning-text').textContent =
    state?.companionError ?? 'The companion is not responding.';
}

function renderAll(): void {
  renderCompanion();
  renderMedia();
  renderQueue();
  renderPrefs();
  // Only redrawn while visible: it is a long list and the poll is frequent.
  if (document.getElementById('view-debug')?.classList.contains('is-active')) {
    renderDebug();
  }
}

// --- views ----------------------------------------------------------------

function switchView(view: string): void {
  for (const tab of document.querySelectorAll<HTMLButtonElement>('.tab')) {
    const active = tab.dataset['view'] === view;
    tab.classList.toggle('is-active', active);
    tab.setAttribute('aria-selected', String(active));
  }
  for (const section of document.querySelectorAll<HTMLElement>('.view')) {
    section.classList.toggle('is-active', section.id === `view-${view}`);
  }
  if (view === 'settings') void renderHistory();
  if (view === 'debug') renderDebug();
}

// --- lifecycle ------------------------------------------------------------

let refreshing = false;

async function refresh(): Promise<void> {
  if (refreshing) return;
  refreshing = true;
  try {
    state = await send<FullState>({ kind: 'getState' });
    renderAll();
  } catch (e) {
    const warn = need<HTMLDivElement>('companion-warning');
    need('companion-warning-text').textContent =
      e instanceof Error ? e.message : String(e);
    warn.hidden = false;
  } finally {
    refreshing = false;
  }
}

function wireUp(): void {
  for (const tab of document.querySelectorAll<HTMLButtonElement>('.tab')) {
    tab.addEventListener('click', () => switchView(tab.dataset['view'] ?? 'media'));
  }

  need<HTMLFormElement>('add-url-form').addEventListener('submit', (ev) => {
    ev.preventDefault();
    const input = need<HTMLInputElement>('add-url-input');
    const url = input.value.trim();
    if (!url) return;
    void checkPastedUrl(url);
  });

  // Hide a stale verdict as soon as the URL is edited, so the card never
  // describes something other than what is in the box.
  need<HTMLInputElement>('add-url-input').addEventListener('input', () => {
    need<HTMLDivElement>('add-url-result').hidden = true;
  });

  const rescan = need<HTMLButtonElement>('rescan');
  rescan.addEventListener('click', () => {
    void (async () => {
      rescan.classList.add('is-busy');
      rescan.disabled = true;
      try {
        const [tab] = await chrome.tabs.query({ active: true, currentWindow: true });
        if (tab?.id !== undefined) await send({ kind: 'rescan', tabId: tab.id });
        // The content script reports asynchronously; give it the debounce
        // window before reading the registry back.
        await new Promise((r) => setTimeout(r, 800));
        await refresh();
      } finally {
        rescan.classList.remove('is-busy');
        rescan.disabled = false;
      }
    })();
  });

  const verbose = need<HTMLInputElement>('debug-verbose');
  verbose.addEventListener('change', () => {
    void (async () => {
      const wanted = verbose.checked;
      verbose.disabled = true;
      try {
        const result = await send<{ verbose: boolean }>({
          kind: 'setVerbose',
          on: wanted,
        });
        // Trust the worker's answer rather than the local guess: if the write
        // did not take, the checkbox should show that rather than lie.
        verbose.checked = result.verbose;
        if (state) state.verbose = result.verbose;
      } catch (e) {
        verbose.checked = !wanted;
        const health = need<HTMLDivElement>('debug-health');
        health.classList.add('is-bad');
        health.replaceChildren(
          el('div', 'health__verdict', 'Could not change that setting'),
          el('p', 'health__detail', e instanceof Error ? e.message : String(e)),
        );
      } finally {
        verbose.disabled = false;
      }
      await refresh();
      renderDebug();
    })();
  });

  const conns = need<HTMLInputElement>('pref-conns');
  conns.addEventListener('input', () => {
    need<HTMLOutputElement>('pref-conns-out').textContent =
      conns.value === '1' ? 'off' : conns.value;
  });

  need<HTMLFormElement>('prefs-form').addEventListener('submit', (ev) => {
    ev.preventDefault();
    void (async () => {
      const status = need<HTMLSpanElement>('prefs-status');
      status.className = 'status';
      status.textContent = 'Saving';
      try {
        const updated = await send<Prefs>({
          kind: 'setPrefs',
          prefs: {
            saveDir: need<HTMLInputElement>('pref-savedir').value.trim(),
            connections: Number(need<HTMLInputElement>('pref-conns').value),
            forwardCreds: need<HTMLInputElement>('pref-forward').checked,
          },
        });
        if (state) state.prefs = updated;
        status.textContent = 'Saved';
        setTimeout(() => (status.textContent = ''), 2000);
      } catch (e) {
        status.className = 'status status--error';
        status.textContent = e instanceof Error ? e.message : String(e);
      }
    })();
  });

  need<HTMLButtonElement>('clear-history').addEventListener('click', () => {
    void (async () => {
      await act({ kind: 'clearHistory' }, () => {});
      await renderHistory();
    })();
  });

  // Progress pushed by the service worker while the popup is open.
  chrome.runtime.onMessage.addListener((msg: { kind?: string; download?: DownloadSnapshot }) => {
    if (msg?.kind !== 'downloadUpdated' || !msg.download || !state) return;
    const at = state.downloads.findIndex((d) => d.id === msg.download!.id);
    if (at >= 0) state.downloads[at] = msg.download;
    else state.downloads.unshift(msg.download);
    renderQueue();
  });
}

wireUp();
void refresh();

// A slow poll covers the case where the service worker was asleep and missed
// pushing an update; the push above handles the common path.
const poll = setInterval(() => void refresh(), 2000);
window.addEventListener('unload', () => clearInterval(poll));
