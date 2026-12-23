/**
 * What the media list shows, reduced to a string.
 *
 * The popup polls every two seconds, and rebuilding the list destroys the
 * rows along with any quality picker the user has open. Comparing this
 * against the last rendered value keeps the rebuild to the occasions that
 * genuinely need one.
 *
 * Every field the list draws has to appear here. One left out means the list
 * goes on showing the old value, which is the failure this function invites,
 * so it is covered by tests.
 */
import type { MediaItem } from './protocol.js';

/** Only the part of the popup's state the media list draws from. */
export interface MediaView {
  items: MediaItem[];
  observations?: { length: number };
  companion?: { hasFFmpeg?: boolean } | null;
}

const FIELD = '\u0000';
const ROW = '\u0001';

export function mediaSignature(state: MediaView | null): string {
  const rows = (state?.items ?? []).map((i) =>
    [i.id, i.kind, i.title || i.filename, i.size ?? '', i.mime, i.source].join(FIELD),
  );
  // Not items, but drawn by the same render: the empty note counts the
  // responses that were skipped, and the ffmpeg warning asks the companion.
  rows.push(String(state?.observations?.length ?? 0));
  rows.push(String(state?.companion?.hasFFmpeg));
  return rows.join(ROW);
}
