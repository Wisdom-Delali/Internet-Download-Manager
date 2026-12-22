import {
  HOST_NAME,
  isHostEvent,
  type DownloadSnapshot,
  type HostEvent,
  type HostRequestType,
  type HostResponse,
} from './protocol.js';

/**
 * Connection to the Go companion.
 *
 * The port is deliberately long lived. An MV3 service worker is killed after
 * about 30 seconds of inactivity, which would abandon in-flight downloads were
 * they running in the worker. They are not: they run in the companion, and the
 * progress events it pushes over this port count as activity, so the worker
 * stays alive exactly as long as something is downloading and no longer.
 *
 * If the companion is not installed, connecting fails immediately. That is
 * reported as a first-class state rather than thrown away, because "install the
 * companion" is the single most likely thing a new user needs to be told.
 */
export class CompanionPort {
  private port: chrome.runtime.Port | null = null;
  private nextId = 1;
  private pending = new Map<
    string,
    { resolve: (v: unknown) => void; reject: (e: Error) => void; timer: number }
  >();
  private onEvent: (e: HostEvent) => void;
  private onStatusChange: (connected: boolean, error: string | null) => void;
  private lastError: string | null = null;

  constructor(
    onEvent: (e: HostEvent) => void,
    onStatusChange: (connected: boolean, error: string | null) => void,
  ) {
    this.onEvent = onEvent;
    this.onStatusChange = onStatusChange;
  }

  get connected(): boolean {
    return this.port !== null;
  }

  get error(): string | null {
    return this.lastError;
  }

  /** Opens the port if it is not already open. Safe to call repeatedly. */
  connect(): boolean {
    if (this.port) return true;
    try {
      const port = chrome.runtime.connectNative(HOST_NAME);
      port.onMessage.addListener((msg: unknown) => this.handleMessage(msg));
      port.onDisconnect.addListener(() => {
        const err = chrome.runtime.lastError?.message ?? null;
        this.port = null;
        this.lastError = err ? describeConnectError(err) : null;
        // Every outstanding request dies with the port; leaving them pending
        // would hang the popup forever.
        for (const [, p] of this.pending) {
          clearTimeout(p.timer);
          p.reject(new Error(this.lastError ?? 'the companion disconnected'));
        }
        this.pending.clear();
        this.onStatusChange(false, this.lastError);
      });
      this.port = port;
      this.lastError = null;
      return true;
    } catch (e) {
      this.port = null;
      this.lastError = describeConnectError(
        e instanceof Error ? e.message : String(e),
      );
      this.onStatusChange(false, this.lastError);
      return false;
    }
  }

  private handleMessage(msg: unknown): void {
    if (isHostEvent(msg)) {
      this.onEvent(msg);
      return;
    }
    const res = msg as HostResponse;
    if (!res || typeof res.id !== 'string') return;
    const waiting = this.pending.get(res.id);
    if (!waiting) return;
    this.pending.delete(res.id);
    clearTimeout(waiting.timer);
    if (res.ok) {
      waiting.resolve(res.result);
    } else {
      waiting.reject(new Error(res.error ?? 'the companion reported a failure'));
    }
  }

  /**
   * Sends a request and resolves with its result. Rejects if the companion is
   * missing, disconnects, or does not answer within the timeout.
   */
  request<T>(type: HostRequestType, payload?: unknown, timeoutMs = 70_000): Promise<T> {
    if (!this.connect() || !this.port) {
      return Promise.reject(
        new Error(this.lastError ?? 'the companion is not available'),
      );
    }
    const id = `r${this.nextId++}`;
    return new Promise<T>((resolve, reject) => {
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new Error(`the companion did not answer "${type}" in time`));
      }, timeoutMs) as unknown as number;

      this.pending.set(id, {
        resolve: resolve as (v: unknown) => void,
        reject,
        timer,
      });
      try {
        this.port!.postMessage({ id, type, payload: payload ?? {} });
      } catch (e) {
        this.pending.delete(id);
        clearTimeout(timer);
        reject(new Error(e instanceof Error ? e.message : String(e)));
      }
    });
  }

  /** Confirms the companion is reachable and reports what it supports. */
  async ping(): Promise<{
    version: string;
    defaultSaveDir: string;
    maxConnections: number;
    hasFFmpeg: boolean;
    ffmpegPath: string;
  }> {
    return this.request('ping', {}, 8_000);
  }

  list(): Promise<{ downloads: DownloadSnapshot[] }> {
    return this.request('list', {}, 8_000);
  }

  disconnect(): void {
    this.port?.disconnect();
    this.port = null;
  }
}

/**
 * Turns Chrome's terse native-messaging failures into something a user can act
 * on. "Specified native messaging host not found" in particular means the
 * registry entry is missing, which is exactly the install step.
 */
function describeConnectError(message: string): string {
  const m = message.toLowerCase();
  if (m.includes('not found')) {
    return 'The downloader companion is not installed. Run install/install.ps1 to set it up.';
  }
  if (m.includes('forbidden') || m.includes('not allowed')) {
    return 'The companion refused this extension. Re-run install/install.ps1 so it records this extension ID.';
  }
  if (m.includes('exited') || m.includes('crashed')) {
    return 'The companion started but stopped unexpectedly. Check that idmhost.exe runs on its own.';
  }
  return `Cannot reach the companion: ${message}`;
}
