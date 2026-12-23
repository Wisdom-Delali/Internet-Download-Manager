import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mediaSignature } from '../dist/mediaview.js';

function item(over = {}) {
  return {
    id: 'i1',
    url: 'https://x.test/a.mp4',
    kind: 'video',
    mime: 'video/mp4',
    size: 1000,
    title: 'A clip',
    filename: 'a.mp4',
    source: 'network',
    pageUrl: 'https://x.test/',
    tabId: 1,
    detectedAt: 0,
    ...over,
  };
}

const view = (over = {}) => ({
  items: [item()],
  observations: [],
  companion: { hasFFmpeg: true },
  ...over,
});

test('an unchanged list gives an unchanged signature', () => {
  assert.equal(mediaSignature(view()), mediaSignature(view()));
});

test('fields that are not drawn do not force a rebuild', () => {
  // Re-detection moves these, and rebuilding on them would take the picker
  // away for no visible gain.
  const moved = view({ items: [item({ detectedAt: 999, url: 'https://x.test/a.mp4?t=2' })] });
  assert.equal(mediaSignature(view()), mediaSignature(moved));
});

test('every drawn field forces a rebuild when it changes', () => {
  const base = mediaSignature(view());
  const changes = {
    id: 'i2',
    kind: 'audio',
    title: 'Another clip',
    size: 2000,
    mime: 'video/webm',
    source: 'dom',
  };
  for (const [field, value] of Object.entries(changes)) {
    const next = mediaSignature(view({ items: [item({ [field]: value })] }));
    assert.notEqual(next, base, `a changed ${field} must rebuild the list`);
  }
});

test('the title falling back to the filename is still compared', () => {
  const a = mediaSignature(view({ items: [item({ title: '', filename: 'one.mp4' })] }));
  const b = mediaSignature(view({ items: [item({ title: '', filename: 'two.mp4' })] }));
  assert.notEqual(a, b);
});

test('an unknown size is distinct from a zero size', () => {
  const unknown = mediaSignature(view({ items: [item({ size: null })] }));
  const zero = mediaSignature(view({ items: [item({ size: 0 })] }));
  assert.notEqual(unknown, zero);
});

test('adding, removing and reordering items all rebuild', () => {
  const one = mediaSignature(view());
  const two = mediaSignature(view({ items: [item(), item({ id: 'i2' })] }));
  const swapped = mediaSignature(view({ items: [item({ id: 'i2' }), item()] }));
  const none = mediaSignature(view({ items: [] }));
  assert.notEqual(one, two);
  assert.notEqual(two, swapped);
  assert.notEqual(one, none);
});

test('the skipped-response count is compared, since the empty note shows it', () => {
  const a = mediaSignature(view({ items: [], observations: [] }));
  const b = mediaSignature(view({ items: [], observations: [{}, {}] }));
  assert.notEqual(a, b, 'the empty note names this count and must follow it');
});

test('losing ffmpeg rebuilds, since the warning depends on it', () => {
  const withIt = mediaSignature(view({ companion: { hasFFmpeg: true } }));
  const without = mediaSignature(view({ companion: { hasFFmpeg: false } }));
  const unknown = mediaSignature(view({ companion: null }));
  assert.notEqual(withIt, without);
  assert.notEqual(without, unknown, 'absent is not the same as known-missing');
});

test('no state at all is handled', () => {
  assert.equal(typeof mediaSignature(null), 'string');
  assert.notEqual(mediaSignature(null), mediaSignature(view()));
});

test('field values cannot be confused across a boundary', () => {
  // Joining on delimiters invites "a" + "b" colliding with "ab".
  const a = mediaSignature(view({ items: [item({ title: 'x', filename: 'y' })] }));
  const b = mediaSignature(view({ items: [item({ title: 'xy', filename: '' })] }));
  assert.notEqual(a, b);
});
