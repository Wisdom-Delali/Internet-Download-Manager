/**
 * Scans the page for media the network listener may have missed, and for the
 * human-readable titles only the DOM has. Network detection sees every byte but
 * knows nothing about what the page calls a video; the DOM knows the label but
 * not the size. The two are merged in the service worker.
 *
 * Runs in all frames, so an embedded player in an iframe is covered.
 *
 * This file is a classic content script, not a module: it must not emit any
 * import or export, so the shared types are re-declared locally rather than
 * imported. Keep them in step with protocol.ts.
 */

type ScanKind = 'video' | 'audio';

interface ScanReport {
  url: string;
  kind: ScanKind;
  title: string;
  duration: number | null;
}

const REPORT_DEBOUNCE_MS = 600;

/** Marker on the frame's window, so a second injection does not attach a
 * duplicate observer and report everything twice. */
const INSTALLED_FLAG = '__idmMediaScannerInstalled';

let pending: number | null = null;

function kindOf(el: HTMLMediaElement): ScanKind {
  return el.tagName.toLowerCase() === 'audio' ? 'audio' : 'video';
}

/** Best effort at what a person would call this item. */
function titleFor(el: HTMLMediaElement): string {
  const candidates = [
    el.getAttribute('title'),
    el.getAttribute('aria-label'),
    el.getAttribute('data-title'),
    el.closest('[aria-label]')?.getAttribute('aria-label'),
    document.querySelector('meta[property="og:title"]')?.getAttribute('content'),
    document.title,
  ];
  for (const c of candidates) {
    const trimmed = c?.trim();
    if (trimmed) return trimmed;
  }
  return '';
}

/**
 * Collects the usable source URLs for one element: its own src plus any
 * <source> children, which is how pages offer multiple formats.
 *
 * blob: and data: URLs are skipped. They name an object assembled in the
 * page's memory, usually by a streaming player, so there is nothing a separate
 * process could fetch. Offering them would produce an item that always fails.
 */
function sourcesOf(el: HTMLMediaElement): string[] {
  const out: string[] = [];
  const push = (raw: string | null): void => {
    if (!raw) return;
    if (raw.startsWith('blob:') || raw.startsWith('data:')) return;
    try {
      const abs = new URL(raw, document.baseURI).href;
      if (abs.startsWith('http://') || abs.startsWith('https://')) out.push(abs);
    } catch {
      // Unparseable src attribute; nothing to report.
    }
  };

  push(el.getAttribute('src'));
  if (el.currentSrc) push(el.currentSrc);
  for (const source of Array.prototype.slice.call(
    el.querySelectorAll('source'),
  ) as HTMLSourceElement[]) {
    push(source.getAttribute('src'));
  }
  return Array.from(new Set(out));
}

function scan(): ScanReport[] {
  const elements = Array.prototype.slice.call(
    document.querySelectorAll('video, audio'),
  ) as HTMLMediaElement[];

  const reports: ScanReport[] = [];
  const seen = new Set<string>();

  for (const el of elements) {
    const title = titleFor(el);
    const duration =
      Number.isFinite(el.duration) && el.duration > 0 ? el.duration : null;
    for (const url of sourcesOf(el)) {
      if (seen.has(url)) continue;
      seen.add(url);
      reports.push({ url, kind: kindOf(el), title, duration });
    }
  }
  return reports;
}

function report(): void {
  const items = scan();
  if (items.length === 0) return;
  // The worker may be asleep; the send wakes it. A rejection means the
  // extension was reloaded, which is not actionable here.
  void chrome.runtime.sendMessage({ kind: 'domMedia', items }).catch(() => {});
}

function scheduleReport(): void {
  if (pending !== null) clearTimeout(pending);
  pending = setTimeout(() => {
    pending = null;
    report();
  }, REPORT_DEBOUNCE_MS) as unknown as number;
}

function install(): void {
  scheduleReport();

  // Players attach their source after load, and single-page apps swap it on
  // navigation, so one scan at document_idle is not enough.
  const observer = new MutationObserver((records) => {
    for (const r of records) {
      if (r.type === 'attributes' || r.addedNodes.length > 0) {
        scheduleReport();
        return;
      }
    }
  });

  observer.observe(document.documentElement, {
    childList: true,
    subtree: true,
    attributes: true,
    attributeFilter: ['src'],
  });

  // loadedmetadata is the first moment currentSrc and duration are trustworthy.
  document.addEventListener('loadedmetadata', scheduleReport, {
    capture: true,
    passive: true,
  });
  document.addEventListener('canplay', scheduleReport, {
    capture: true,
    passive: true,
  });

  // Raised by a later injection that found the scanner already present.
  window.addEventListener('idm:rescan', scheduleReport);
}

// Entry point. Runs last so every declaration above is initialised.
{
  const w = window as unknown as Record<string, unknown>;
  if (w[INSTALLED_FLAG]) {
    window.dispatchEvent(new CustomEvent('idm:rescan'));
  } else {
    w[INSTALLED_FLAG] = true;
    install();
  }
}
