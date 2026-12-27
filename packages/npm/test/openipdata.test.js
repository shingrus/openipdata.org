import { test, before, after, beforeEach } from 'node:test';
import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { createHash } from 'node:crypto';
import { copyFile, mkdir, mkdtemp, readFile, readdir, rm, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';
import { api, apiBulk, download, lookup, reload, OpenIPDataError } from '../index.js';

const fixtures = fileURLToPath(new URL('./fixtures/', import.meta.url));
const geo = await readFile(join(fixtures, 'lookup-geo.mmdb'));
const asn = await readFile(join(fixtures, 'lookup-asn.mmdb'));
const sha = (b) => 'sha256:' + createHash('sha256').update(b).digest('hex');
const GEO = 'openipdata-org-ip2geo.mmdb';
const ASN = 'openipdata-org-ip2asn.mmdb';

// lookup() reads the published names, so the fixtures are copied under them.
const published = await mkdtemp(join(tmpdir(), 'openipdata-fx-'));
await copyFile(join(fixtures, 'lookup-geo.mmdb'), join(published, GEO));
await copyFile(join(fixtures, 'lookup-asn.mmdb'), join(published, ASN));
after(() => rm(published, { recursive: true, force: true }));

delete process.env.GITHUB_TOKEN;

let server, origin, dir, requests, release;

before(async () => {
  server = createServer((req, res) => {
    let body = '';
    req.on('data', (c) => (body += c));
    req.on('end', () => {
      requests.push({ url: req.url, body, agent: req.headers['user-agent'], auth: req.headers.authorization });
      const count = (url) => requests.filter((r) => r.url === url).length;
      if (req.url === '/api') {
        const stale = release.staleToken && req.headers.authorization;
        res.writeHead(stale ? 401 : release.apiStatus, { 'content-type': 'application/json' });
        const geoDigest = count('/api') === 1 ? release.firstDigest ?? release.geoDigest : release.geoDigest;
        return res.end(release.apiBody ?? JSON.stringify({ assets: [
          { name: GEO, digest: geoDigest },
          { name: ASN, digest: release.asnDigest },
        ] }));
      }
      if (req.url.startsWith('/dl/')) {
        if (release.redirect) {
          res.writeHead(302, { location: release.redirect + req.url.slice(4) });
          return res.end();
        }
        if (release.missOnce && count(req.url) === 1) {
          res.writeHead(404);
          return res.end();
        }
        const data = req.url.endsWith(GEO) ? release.geo : asn;
        if (release.truncate) {
          res.writeHead(200, { 'content-length': data.length + 100 });
          return res.write(data, () => res.socket.end());
        }
        if (release.length) {
          res.writeHead(200, { 'content-length': release.length });
          return res.end(data);
        }
        res.writeHead(200, release.chunked ? {} : { 'content-length': data.length });
        const step = Math.ceil(data.length / release.pieces);
        const send = (at) => {
          if (at >= data.length) return res.end();
          res.write(data.subarray(at, at + step), () => setImmediate(send, at + step));
        };
        if (release.chunked) {
          res.write(data.subarray(0, 10));
          return res.end(data.subarray(10));
        }
        return send(0);
      }
      // Never answered: a timeout always wins. Closed with the server.
      if (req.url.startsWith('/silent/')) return;
      if (req.url === '/moved/json') {
        res.writeHead(307, { location: '/json' });
        return res.end();
      }
      if (req.url === '/huge/json/8.8.8.8') {
        res.on('error', () => {});
        const block = Buffer.alloc(1024 * 1024, ' ');
        let left = 65;
        const send = () => {
          if (res.destroyed) return;
          if (left-- === 0) return res.end('{}');
          res.write(block, () => setImmediate(send));
        };
        return send();
      }
      if (req.url === '/json/10.0.0.1') {
        res.writeHead(400);
        return res.end('{"ip":"10.0.0.1","error":"not a public address"}');
      }
      if (req.url.startsWith('/json/')) return res.end(`{"ip":"${req.url.slice(6)}","asn":64500}`);
      if (req.url === '/json') return res.end(JSON.stringify(body.split('\n').map((ip) => ({ ip }))));
      res.writeHead(404);
      res.end();
    });
  });
  await new Promise((done) => server.listen(0, '127.0.0.1', done));
  origin = `http://127.0.0.1:${server.address().port}`;
});

after(() => {
  server.closeAllConnections();
  server.close();
});

beforeEach(async (t) => {
  dir = await mkdtemp(join(tmpdir(), 'openipdata-'));
  requests = [];
  release = { apiStatus: 200, geo, geoDigest: sha(geo), asnDigest: sha(asn), chunked: false, pieces: 1 };
  reload();
  t.after(() => rm(dir, { recursive: true, force: true }));
});

const get = (extra = {}) => {
  const warnings = [];
  const options = { dir, baseUrl: `${origin}/dl/`, apiUrl: `${origin}/api`, onWarning: (w) => warnings.push(w), ...extra };
  return { warnings, done: download(options) };
};

test('download: digest match', async () => {
  const { warnings, done } = get();
  const result = await done;
  assert.deepEqual(result.geo, { path: join(dir, GEO), updated: true, verified: true });
  assert.equal(result.asn.verified, true);
  assert.deepEqual(await readFile(join(dir, GEO)), geo);
  assert.deepEqual((await readdir(dir)).sort(), [ASN, GEO]);
  assert.deepEqual(warnings, []);
  assert.match(requests[0].agent, /^openipdata-npm\/\d/);
});

test('download: digest mismatch is an error and leaves no file', async () => {
  release.geoDigest = 'sha256:' + '0'.repeat(64);
  await assert.rejects(get({ which: ['geo'] }).done, /sha256 mismatch/);
  assert.deepEqual(await readdir(dir), []);
});

test('download: unchanged file is skipped', async () => {
  await get().done;
  requests = [];
  const result = await get().done;
  assert.equal(result.geo.updated, false);
  assert.deepEqual(requests.map((r) => r.url), ['/api']);
});

test('download: API unreachable warns and downloads a missing file', async () => {
  release.apiStatus = 403;
  const { warnings, done } = get({ which: ['asn'] });
  const result = await done;
  assert.equal(result.asn.verified, false);
  assert.equal(result.asn.updated, true);
  assert.equal(warnings.length, 1);
  assert.match(warnings[0], /sha256 check skipped.*HTTP 403/);
});

test('download: API down keeps an existing file, force replaces it', async () => {
  for (const broken of [{ apiStatus: 403 }, { apiBody: 'not json' }, { apiBody: '{"assets":5}' }, { apiBody: 'null' }]) {
    Object.assign(release, { apiStatus: 200, apiBody: undefined }, broken);
    await writeFile(join(dir, ASN), 'old');
    const { warnings, done } = get({ which: ['asn'] });
    assert.deepEqual((await done).asn, { path: join(dir, ASN), updated: false, verified: false });
    assert.match(warnings[0], /sha256 check skipped, kept the existing file/);
    assert.equal(await readFile(join(dir, ASN), 'utf8'), 'old');
  }
  const forced = await get({ which: ['asn'], force: true }).done;
  assert.deepEqual(forced.asn, { path: join(dir, ASN), updated: true, verified: false });
  assert.deepEqual(await readFile(join(dir, ASN)), asn);
});

test('download: malformed release JSON still downloads a missing file, unverified', async () => {
  release.apiBody = '{';
  assert.equal((await get({ which: ['asn'] }).done).asn.verified, false);
});

test('download: a good file stays after a mismatch and after a failed download', async () => {
  await writeFile(join(dir, GEO), 'old');
  for (const broken of [{ geoDigest: 'sha256:' + '0'.repeat(64) }, { truncate: true }, { redirect: 'https://127.0.0.1:1/' }]) {
    Object.assign(release, { geoDigest: sha(geo), truncate: false, redirect: undefined }, broken);
    await assert.rejects(get({ which: ['geo'] }).done, OpenIPDataError);
    assert.equal(await readFile(join(dir, GEO), 'utf8'), 'old');
    assert.deepEqual(await readdir(dir), [GEO]);
  }
});

test('download: truncated body is incomplete and leaves no file', async () => {
  release.truncate = true;
  await assert.rejects(get({ which: ['geo'] }).done, /incomplete/);
  assert.deepEqual(await readdir(dir), []);
});

test('download: bad Content-Length is an OpenIPDataError', async () => {
  release.length = 'abc';
  await assert.rejects(get({ which: ['geo'] }).done, OpenIPDataError);
  assert.deepEqual(await readdir(dir), []);
});

test('download: in several pieces', async () => {
  release.geo = Buffer.concat([Buffer.alloc(700_000, 7), geo]);
  release.geoDigest = sha(release.geo);
  release.pieces = 20;
  assert.equal((await get({ which: ['geo'] }).done).geo.verified, true);
  assert.deepEqual(await readFile(join(dir, GEO)), release.geo);
});

test('download: a mismatch or a 404 is retried once with fresh digests', async () => {
  release.firstDigest = 'sha256:' + '0'.repeat(64);
  assert.equal((await get({ which: ['geo'] }).done).geo.verified, true);
  assert.deepEqual(requests.map((r) => r.url), ['/api', `/dl/${GEO}`, '/api', `/dl/${GEO}`]);
  release.firstDigest = undefined;
  release.missOnce = true;
  requests = [];
  assert.equal((await get({ which: ['asn'] }).done).asn.verified, true);
  assert.deepEqual(requests.map((r) => r.url), ['/api', `/dl/${ASN}`, '/api', `/dl/${ASN}`]);
});

test('download: one failed file does not stop the other', async () => {
  release.geoDigest = 'sha256:' + '0'.repeat(64);
  await assert.rejects(get().done, (err) => {
    assert.ok(err.message.includes(GEO) && !err.message.includes(ASN));
    assert.deepEqual(err.result, { asn: { path: join(dir, ASN), updated: true, verified: true } });
    return true;
  });
  assert.equal(requests.filter((r) => r.url === `/dl/${GEO}`).length, 2);
  assert.deepEqual(await readdir(dir), [ASN]);
});

test('download and lookup: a directory in place of the file', async () => {
  await mkdir(join(dir, GEO));
  await assert.rejects(get().done, (err) => err instanceof OpenIPDataError && /not a file/.test(err.message));
  assert.deepEqual(await readFile(join(dir, ASN)), asn);
  await assert.rejects(lookup('203.0.113.5', { dir }), OpenIPDataError);
});

test('GITHUB_TOKEN goes to the API URL only', async (t) => {
  process.env.GITHUB_TOKEN = 'test-token';
  t.after(() => delete process.env.GITHUB_TOKEN);
  await get().done;
  await api('8.8.8.8', { baseUrl: origin });
  assert.deepEqual(requests.map((r) => r.auth), ['Bearer test-token', undefined, undefined, undefined]);
});

test('a rejected GITHUB_TOKEN is dropped with a warning', async (t) => {
  process.env.GITHUB_TOKEN = 'stale-token';
  t.after(() => delete process.env.GITHUB_TOKEN);
  release.staleToken = true;
  const { warnings, done } = get();
  assert.equal((await done).asn.verified, true);
  assert.equal(warnings.length, 1);
  assert.match(warnings[0], /rejected GITHUB_TOKEN/);
  assert.doesNotMatch(warnings[0], /stale-token/);
  assert.deepEqual(requests.filter((r) => r.url === '/api').map((r) => r.auth), ['Bearer stale-token', undefined]);
});

test('download: malformed release assets are skipped', async () => {
  release.apiBody = JSON.stringify({ assets: [null, 5, 'x', [], { name: 5, digest: sha(asn) }, { name: ASN, digest: sha(asn) }] });
  const { warnings, done } = get({ which: ['asn'] });
  assert.equal((await done).asn.verified, true);
  assert.deepEqual(warnings, []);
});

test('a token that cannot be a header is never quoted', async (t) => {
  process.env.GITHUB_TOKEN = 'bad\ntoken';
  t.after(() => delete process.env.GITHUB_TOKEN);
  const { warnings, done } = get();
  await done;
  assert.deepEqual(warnings, []);
  assert.equal(requests[0].auth, undefined);
});

test('network failures and timeouts are OpenIPDataError with a cause', async () => {
  const wrapped = (err) => err instanceof OpenIPDataError && err.cause !== undefined;
  await assert.rejects(api('8.8.8.8', { baseUrl: 'http://127.0.0.1:1' }), wrapped);
  await assert.rejects(api('8.8.8.8', { baseUrl: `${origin}/silent`, timeoutMs: 50 }), wrapped);
  await assert.rejects(get({ which: ['asn'], baseUrl: 'http://127.0.0.1:1/' }).done, wrapped);
});

test('a redirected POST is refused', async () => {
  await assert.rejects(apiBulk(['8.8.8.8'], { baseUrl: `${origin}/moved` }), /unexpected redirect/);
  assert.equal(requests.length, 1);
});

test('an API answer over 64 MB is refused', async () => {
  await assert.rejects(api('8.8.8.8', { baseUrl: `${origin}/huge` }), /larger than/);
});

test('download: unverified data that is not an MMDB is refused', async () => {
  release.apiStatus = 500;
  release.geo = Buffer.from('<html>sign in</html>');
  await assert.rejects(get({ which: ['geo'] }).done, /not an MMDB/);
  assert.deepEqual(await readdir(dir), []);
});

test('download: size cap, with and without content-length', async () => {
  for (const chunked of [false, true]) {
    release.chunked = chunked;
    await assert.rejects(get({ maxBytes: 100 }).done, /larger than 100 bytes/);
    assert.deepEqual(await readdir(dir), []);
  }
});

test('download: a redirect to plain HTTP is refused, to this machine too', async () => {
  for (const location of ['http://example.com/', `${origin}/dl/`, '/dl/']) {
    release.redirect = location;
    requests = [];
    await assert.rejects(get({ which: ['geo'] }).done, /non-HTTPS/);
    assert.equal(requests.length, 2);
  }
});

test('lookup', async () => {
  const hit = await lookup('203.0.113.5', { dir: published });
  assert.equal(hit.city.names.en, 'Lisbon');
  assert.equal(hit.country.iso_code, 'PT');
  assert.equal(hit.asn.autonomous_system_number, 64500);
  assert.equal(hit.asn.autonomous_system_organization, 'Example Net');
  const spain = await lookup('198.51.100.1', { dir: published });
  assert.equal(spain.country.iso_code, 'ES');
  assert.equal(spain.asn, undefined);
  assert.equal(await lookup('192.0.2.1', { dir: published }), null);
});

test('lookup: works with one file, and sees a later download', async () => {
  await assert.rejects(lookup('203.0.113.5', { dir }), /no database files/);
  await get({ which: ['asn'] }).done;
  assert.deepEqual(Object.keys(await lookup('203.0.113.5', { dir })), ['asn']);
  await get().done;
  assert.equal((await lookup('203.0.113.5', { dir })).city.names.en, 'Lisbon');
});

test('command line lookup', async () => {
  const cli = fileURLToPath(new URL('../cli.js', import.meta.url));
  const { stdout } = await promisify(execFile)(process.execPath, [cli, 'lookup', '203.0.113.5', '--dir', published]);
  assert.equal(JSON.parse(stdout).asn.autonomous_system_number, 64500);
});

test('api and apiBulk', async () => {
  assert.deepEqual(await api('2001:db8::1', { baseUrl: origin }), { ip: '2001:db8::1', asn: 64500 });
  assert.deepEqual(await apiBulk(['192.0.2.1', '192.0.2.2'], { baseUrl: origin }), [{ ip: '192.0.2.1' }, { ip: '192.0.2.2' }]);
  assert.equal(requests[1].body, '192.0.2.1\n192.0.2.2');
  await assert.rejects(api('10.0.0.1', { baseUrl: origin }), { status: 400, message: /not a public address/ });
});

test('bad IP is rejected before any request', async () => {
  for (const bad of ['', 'example.com', '1.2.3', '1.2.3.4/24', '../ip', '1.2.3.4?x=1', 'fe80::1%eth0', 5]) {
    await assert.rejects(api(bad, { baseUrl: origin }), OpenIPDataError);
    await assert.rejects(apiBulk(['8.8.8.8', bad], { baseUrl: origin }), OpenIPDataError);
    await assert.rejects(lookup(bad, { dir }), /not an IP address/);
  }
  assert.equal(requests.length, 0);
});

test('bulk over 1000 is rejected', async () => {
  await assert.rejects(apiBulk(Array(1001).fill('8.8.8.8'), { baseUrl: origin }), /at most 1000/);
  assert.equal(requests.length, 0);
  assert.equal((await apiBulk(Array(1000).fill('8.8.8.8'), { baseUrl: origin })).length, 1000);
});
