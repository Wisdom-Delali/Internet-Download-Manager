// Tests the detector's classification rules against the URL and content-type
// shapes real streaming sites actually use. These are the rules that decide
// whether anything appears in the popup at all, so they are worth pinning.
import { strict as assert } from 'node:assert';
import test from 'node:test';
import { classify, isHit, extensionOf, filenameOf } from '../dist/detect.js';

const hit = (url, mime = '', size = null) => {
  const v = classify(url, mime, size);
  assert.ok(isHit(v), `expected ${url} (${mime}) to be offered, got ${JSON.stringify(v)}`);
  return v;
};

const miss = (url, mime = '', size = null) => {
  const v = classify(url, mime, size);
  assert.ok(!isHit(v), `expected ${url} (${mime}) to be rejected, got ${JSON.stringify(v)}`);
  return v;
};

test('direct media files are offered', () => {
  assert.equal(hit('https://cdn.test/a/video.mp4', 'video/mp4', 5e6).kind, 'video');
  assert.equal(hit('https://cdn.test/a/song.mp3', 'audio/mpeg', 5e6).kind, 'audio');
  // A CDN serving everything as octet-stream is extremely common.
  assert.equal(hit('https://cdn.test/a/clip.webm', 'application/octet-stream', 5e6).kind, 'video');
  assert.equal(hit('https://cdn.test/a/clip.mkv', '', 5e6).kind, 'video');
});

test('manifests are recognised by extension or content type', () => {
  for (const [url, mime] of [
    ['https://cdn.test/v/master.m3u8', 'application/vnd.apple.mpegurl'],
    ['https://cdn.test/v/master.m3u8', ''],
    ['https://cdn.test/v/manifest.mpd', 'application/dash+xml'],
    ['https://cdn.test/v/x', 'application/x-mpegURL'],
  ]) {
    const v = hit(url, mime);
    assert.equal(v.kind, 'stream', url);
    assert.equal(v.manifest, true, url);
    assert.equal(v.confidence, 'confirmed', url);
  }
});

test('manifests served with an unhelpful content type are still found', () => {
  // This is the case that makes or breaks detection on a modern player: the
  // playlist comes back as JSON or plain text from a path with no extension.
  const cases = [
    ['https://site.test/api/playlist?id=123&format=hls', 'application/json'],
    ['https://site.test/v/manifest', 'text/plain'],
    ['https://site.test/hls/12345/index', 'application/octet-stream'],
    ['https://site.test/dash/abc/stream', 'text/plain'],
    ['https://site.test/media/manifest/video', ''],
  ];
  for (const [url, mime] of cases) {
    const v = hit(url, mime);
    assert.equal(v.kind, 'stream', url);
    assert.equal(v.manifest, true, url);
    assert.equal(v.confidence, 'probable', url);
  }
});

test('a .m3u8 path with a query string is still a confirmed manifest', () => {
  const v = hit('https://site.test/x/master.m3u8?token=abc', 'text/plain');
  assert.equal(v.manifest, true);
  assert.equal(v.confidence, 'confirmed');
});

test('stream segments are filtered out with a stated reason', () => {
  const cases = [
    'https://cdn.test/v/seg-00001.ts',
    'https://cdn.test/v/segment_12.m4s',
    'https://cdn.test/v/chunk-7.mp4',
    'https://cdn.test/v/720p/00042.ts',
    'https://cdn.test/v/init.m4s',
  ];
  for (const url of cases) {
    assert.equal(miss(url, 'video/mp4', 500_000).rejected, 'stream-segment', url);
  }
});

test('ordinary page assets are ignored entirely', () => {
  for (const [url, mime] of [
    ['https://site.test/app.js', 'application/javascript'],
    ['https://site.test/style.css', 'text/css'],
    ['https://site.test/logo.png', 'image/png'],
    ['https://site.test/api/user', 'application/json'],
    ['https://site.test/page', 'text/html'],
  ]) {
    assert.equal(miss(url, mime).rejected, 'not-media', url);
  }
});

test('non-http sources are rejected, since nothing can fetch them', () => {
  assert.equal(miss('blob:https://site.test/abc-123', 'video/mp4').rejected, 'not-http');
  assert.equal(miss('data:video/mp4;base64,AAAA', 'video/mp4').rejected, 'not-http');
});

test('a plain .ts file is only a segment when it is small', () => {
  // A standalone transport stream is a legitimate download; a 500 KB one
  // beside a playlist is a segment.
  assert.equal(miss('https://cdn.test/v/movie.ts', 'video/mp2t', 500_000).rejected, 'stream-segment');
  assert.equal(hit('https://cdn.test/v/movie.ts', 'video/mp2t', 50_000_000).kind, 'video');
});

test('query strings do not break extension detection', () => {
  assert.equal(extensionOf('/a/b/video.mp4'), 'mp4');
  assert.equal(filenameOf(new URL('https://x.test/a/My%20Video.mp4?t=1')), 'My Video.mp4');
  assert.equal(hit('https://cdn.test/a/video.mp4?token=xyz&e=123', 'video/mp4', 5e6).kind, 'video');
});

test('a stream\u2019s own sidecar files are not offered as video', () => {
  // Taken from a real page: the subtitle and thumbnail tracks sit on the same
  // /hls/ path as the segments and are served as octet-stream, so the manifest
  // hint matched them and every subtitle was offered as a video.
  const base = 'https://cdn.test/hls/3d24f5ad-4e9d-40bb-af78-f85f3b20525f';
  const cases = [
    `${base}/subtitle/eng-3/subs-0000.vtt?token=abc`,
    `${base}/thumbnails/thumbnails.vtt`,
    `${base}/storage/enc.key`,
    `${base}/poster.jpg`,
  ];
  for (const url of cases) {
    assert.equal(miss(url, 'application/octet-stream', 30_000).rejected, 'not-media', url);
  }
});

test('real playlists on the same path are still offered', () => {
  // The counterpart: the fix must not stop the actual manifests being found.
  const v = hit(
    'https://site.test/playlist/779794?cf=1&token=4423c12b',
    'application/vnd.apple.mpegurl',
    485,
  );
  assert.equal(v.manifest, true);
  assert.equal(v.confidence, 'confirmed');

  const hinted = hit('https://cdn.test/hls/abc/index?token=x', 'application/octet-stream');
  assert.equal(hinted.manifest, true);
  assert.equal(hinted.confidence, 'probable');
});
