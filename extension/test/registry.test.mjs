// Tests the detection registry's persistence.
//
// These cover the failure that made the Scan view look empty while a video
// played: the whole registry, request cookies included, was written to one
// session-storage key, and when that overflowed the quota every write failed
// silently, so nothing survived a worker restart.
import { strict as assert } from 'node:assert';
import test, { beforeEach } from 'node:test';

/** A chrome.storage stand-in with a settable byte budget. */
function installChrome({ sessionQuota = Infinity } = {}) {
  const session = new Map();
  const local = new Map();

  const size = (map) =>
    [...map.entries()].reduce((n, [k, v]) => n + k.length + JSON.stringify(v).length, 0);

  globalThis.chrome = {
    storage: {
      session: {
        async get(keys) {
          const out = {};
          for (const k of [].concat(keys)) if (session.has(k)) out[k] = session.get(k);
          return out;
        },
        async set(obj) {
          const next = new Map(session);
          for (const [k, v] of Object.entries(obj)) next.set(k, v);
          if (size(next) > sessionQuota) {
            throw new Error('QUOTA_BYTES quota exceeded');
          }
          for (const [k, v] of Object.entries(obj)) session.set(k, v);
        },
      },
      local: {
        async get(keys) {
          const out = {};
          for (const k of [].concat(keys)) if (local.has(k)) out[k] = local.get(k);
          return out;
        },
        async set(obj) {
          for (const [k, v] of Object.entries(obj)) local.set(k, v);
        },
      },
    },
  };
  return { session, local };
}

let MediaRegistry;
beforeEach(async () => {
  installChrome();
  ({ MediaRegistry } = await import('../dist/detect.js'));
});

const headerList = (obj) =>
  Object.entries(obj).map(([name, value]) => ({ name, value }));

test('verbose survives a worker restart', async () => {
  installChrome();
  const a = new MediaRegistry();
  await a.hydrate();
  assert.equal(a.verbose, false);
  await a.setVerbose(true);
  assert.equal(a.verbose, true);

  // A new registry stands in for the worker being terminated and restarted.
  const b = new MediaRegistry();
  await b.hydrate();
  assert.equal(b.verbose, true, 'the verbose flag must outlive the worker');
});

test('verbose does not depend on session storage succeeding', async () => {
  // The original bug: verbose rode along in the session blob, so a quota
  // failure silently reset it and the checkbox flipped itself back off.
  installChrome({ sessionQuota: 1 });
  const a = new MediaRegistry();
  await a.hydrate();
  await a.setVerbose(true);

  const b = new MediaRegistry();
  await b.hydrate();
  assert.equal(b.verbose, true, 'verbose must not be lost when session storage is full');
});

test('a failed write is reported rather than swallowed', async () => {
  installChrome({ sessionQuota: 1 });
  const r = new MediaRegistry();
  await r.hydrate();
  r.observe(1, {
    url: 'https://x.test/a.mp4', mime: 'video/mp4', size: 1e6,
    type: 'media', fromWorker: false, listed: true, reason: 'listed', at: Date.now(),
  });
  await r.flush();
  assert.match(r.stats().storageError, /full|save/i);
});

test('a successful write clears a previous failure', async () => {
  installChrome({ sessionQuota: 1 });
  const r = new MediaRegistry();
  await r.hydrate();
  r.observe(1, {
    url: 'https://x.test/a.mp4', mime: 'video/mp4', size: 1e6,
    type: 'media', fromWorker: false, listed: true, reason: 'listed', at: Date.now(),
  });
  await r.flush();
  assert.notEqual(r.stats().storageError, '');

  installChrome();
  const r2 = new MediaRegistry();
  await r2.hydrate();
  r2.observe(1, {
    url: 'https://x.test/a.mp4', mime: 'video/mp4', size: 1e6,
    type: 'media', fromWorker: false, listed: true, reason: 'listed', at: Date.now(),
  });
  await r2.flush();
  assert.equal(r2.stats().storageError, '');
});

test('observations are shed to recover from a full store', async () => {
  // Generous enough for a short log, far too small for a long one.
  installChrome({ sessionQuota: 4000 });
  const r = new MediaRegistry();
  await r.hydrate();
  for (let i = 0; i < 200; i++) {
    r.observe(1, {
      url: `https://x.test/segment-${i}-with-a-fairly-long-path-component.ts`,
      mime: 'video/mp2t', size: 500000, type: 'xmlhttprequest',
      fromWorker: false, listed: false, reason: 'looks like one segment of a stream',
      at: Date.now(),
    });
  }
  await r.flush();
  // The retry after trimming must have got the data in.
  assert.equal(r.stats().storageError, '', 'trimming should have rescued the write');
  const kept = r.forTab(1).observations ?? [];
  assert.ok(kept.length <= 20, `expected a trimmed log, got ${kept.length}`);
});

test('observations survive a worker restart', async () => {
  const { session } = installChrome();
  const a = new MediaRegistry();
  await a.hydrate();
  a.observe(7, {
    url: 'https://x.test/master.m3u8', mime: 'application/vnd.apple.mpegurl',
    size: null, type: 'xmlhttprequest', fromWorker: true, listed: true,
    reason: 'stream manifest', at: Date.now(),
  });
  await a.flush();
  assert.ok(session.size > 0, 'something should have been written');

  const b = new MediaRegistry();
  await b.hydrate();
  const kept = b.forTab(7).observations ?? [];
  assert.equal(kept.length, 1);
  assert.equal(kept[0].url, 'https://x.test/master.m3u8');
  assert.equal(kept[0].fromWorker, true);
});

test('an oversized cookie is dropped instead of filling the store', async () => {
  installChrome();
  const r = new MediaRegistry();
  await r.hydrate();
  const huge = 'x'.repeat(20000);
  r.rememberHeaders('https://x.test/v.mp4', headerList({
    Cookie: huge, Referer: 'https://x.test/page',
  }));
  const kept = r.headersFor('https://x.test/v.mp4');
  assert.equal(kept['Cookie'], undefined, 'the oversized cookie should be dropped');
  assert.equal(kept['Referer'], 'https://x.test/page', 'other headers should remain');
});

test('a normal cookie is kept, since gated media needs it', async () => {
  installChrome();
  const r = new MediaRegistry();
  await r.hydrate();
  r.rememberHeaders('https://x.test/v.mp4', headerList({
    Cookie: 'session=abc123', Referer: 'https://x.test/page',
  }));
  assert.equal(r.headersFor('https://x.test/v.mp4')['Cookie'], 'session=abc123');
});

test('header memory is bounded', async () => {
  installChrome();
  const r = new MediaRegistry();
  await r.hydrate();
  for (let i = 0; i < 500; i++) {
    r.rememberHeaders(`https://x.test/f${i}.mp4`, headerList({ Cookie: `s=${i}` }));
  }
  // The oldest must have been evicted, the newest kept.
  assert.equal(r.headersFor('https://x.test/f0.mp4')['Cookie'], undefined);
  assert.equal(r.headersFor('https://x.test/f499.mp4')['Cookie'], 's=499');
});

test('counters separate "nothing arrived" from "everything filtered"', async () => {
  installChrome();
  const r = new MediaRegistry();
  await r.hydrate();
  assert.equal(r.stats().responses, 0);

  r.countResponse('xmlhttprequest', true);
  r.countResponse('media', false);
  r.countNotMedia();

  const st = r.stats();
  assert.equal(st.responses, 2);
  assert.equal(st.fromWorkers, 1);
  assert.equal(st.notMedia, 1);
  assert.equal(st.byType['xmlhttprequest'], 1);
  assert.ok(st.lastEventAt > 0);
});
