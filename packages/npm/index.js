// openipdata: download the openipdata.org MMDB files, read them, or call the JSON API.

import { createHash, randomBytes } from 'node:crypto';
import { createReadStream } from 'node:fs';
import { access, mkdir, open as openFile, rename, rm, stat } from 'node:fs/promises';
import { createRequire } from 'node:module';
import { isIP } from 'node:net';
import { homedir } from 'node:os';
import { join } from 'node:path';
import maxmind from 'maxmind';

const { version } = createRequire(import.meta.url)('./package.json');

const FILES = {
  geo: 'openipdata-org-ip2geo.mmdb',
  asn: 'openipdata-org-ip2asn.mmdb',
};
const RELEASE_URL = 'https://github.com/shingrus/openipdata.org/releases/download/latest/';
const RELEASE_API = 'https://api.github.com/repos/shingrus/openipdata.org/releases/tags/latest';
const SITE_URL = 'https://openipdata.org';
const USER_AGENT = `openipdata-npm/${version}`;
const MAX_BYTES = 500 * 1024 * 1024;
const BULK_MAX = 1000;
const API_MAX_BYTES = 64 * 1024 * 1024;
// Every MMDB file has this marker near its end.
const MMDB_MARKER = Buffer.from('\xab\xcd\xefMaxMind.com', 'latin1');

export class OpenIPDataError extends Error {
  constructor(message, options = {}) {
    super(message, options);
    this.name = 'OpenIPDataError';
    this.status = options.status;
    /** On a partly failed download(): the files that succeeded. */
    this.result = options.result;
  }
}

export function defaultDir() {
  if (process.env.OPENIPDATA_DIR) return process.env.OPENIPDATA_DIR;
  if (process.platform === 'win32' && process.env.LOCALAPPDATA) {
    return join(process.env.LOCALAPPDATA, 'openipdata');
  }
  const cache = process.env.XDG_CACHE_HOME || join(homedir(), '.cache');
  return join(cache, 'openipdata');
}

// An OpenIPDataError stays as it is; anything else is wrapped with its cause.
function wrap(err, what) {
  if (err instanceof OpenIPDataError) return err;
  const detail = err.name === 'TimeoutError' ? 'timed out' : (err.cause?.message || err.message);
  return new OpenIPDataError(`${what}: ${detail}`, { cause: err });
}

const isLocal = (u) => ['localhost', '127.0.0.1', '[::1]'].includes(u.hostname);

// HTTPS only. Plain HTTP is accepted for this machine, and only in a URL the caller
// passed: never on a redirect hop.
function checkUrl(url, redirected) {
  let u;
  try {
    u = new URL(url);
  } catch (err) {
    throw wrap(err, 'bad URL');
  }
  if (u.protocol !== 'https:' && !(u.protocol === 'http:' && isLocal(u) && !redirected)) {
    throw new OpenIPDataError(`refusing a non-HTTPS URL: ${u.protocol}//${u.host}`);
  }
}

// fetch with every redirect hop checked. `token` goes to the first URL only.
async function request(url, { headers = {}, token, ...init } = {}) {
  for (let hop = 0; hop <= 5; hop++) {
    checkUrl(url, hop > 0);
    let res;
    try {
      res = await fetch(url, {
        ...init,
        redirect: 'manual',
        headers: {
          'user-agent': USER_AGENT,
          ...headers,
          ...(token && hop === 0 && { authorization: `Bearer ${token}` }),
        },
      });
    } catch (err) {
      throw wrap(err, 'request failed');
    }
    const location = res.headers.get('location');
    if (res.status < 300 || res.status >= 400 || !location) return res;
    await res.body?.cancel();
    if (init.method === 'POST') throw new OpenIPDataError('unexpected redirect', { status: res.status });
    url = new URL(location, url).href;
  }
  throw new OpenIPDataError('too many redirects');
}

// The body as text, at most API_MAX_BYTES.
async function readText(res) {
  const chunks = [];
  let size = 0;
  try {
    for await (const chunk of res.body ?? []) {
      size += chunk.length;
      if (size > API_MAX_BYTES) throw new OpenIPDataError(`answer is larger than ${API_MAX_BYTES} bytes`);
      chunks.push(chunk);
    }
  } catch (err) {
    throw wrap(err, 'reading the answer failed');
  }
  return Buffer.concat(chunks).toString('utf8');
}

// GITHUB_TOKEN is for api.github.com (and a local stand-in in tests), nothing else.
// A value that cannot be a token is dropped: fetch would quote it in its error.
function githubToken(apiUrl) {
  const token = process.env.GITHUB_TOKEN?.trim();
  if (!token || !/^[\x21-\x7e]+$/.test(token)) return undefined;
  const u = new URL(apiUrl);
  return u.hostname === 'api.github.com' || isLocal(u) ? token : undefined;
}

async function releaseDigests(apiUrl, timeoutMs, token, onRejected) {
  checkUrl(apiUrl);
  const ask = (auth) =>
    request(apiUrl, {
      headers: { accept: 'application/vnd.github+json' },
      token: auth,
      signal: AbortSignal.timeout(timeoutMs),
    });
  let res = await ask(token);
  if (res.status === 401 && token) {
    // A stale token must not cost the check: the release is public.
    await res.body?.cancel();
    onRejected();
    res = await ask(undefined);
  }
  if (!res.ok) {
    await res.body?.cancel();
    throw new OpenIPDataError(`HTTP ${res.status}`, { status: res.status });
  }
  const release = JSON.parse(await readText(res));
  if (!Array.isArray(release?.assets)) throw new OpenIPDataError('unexpected release answer');
  const digests = new Map();
  for (const asset of release.assets) {
    const m = /^sha256:([0-9a-f]{64})$/i.exec(asset?.digest ?? '');
    if (m && typeof asset.name === 'string') digests.set(asset.name, m[1].toLowerCase());
  }
  return digests;
}

async function fileSha256(path) {
  const hash = createHash('sha256');
  try {
    for await (const chunk of createReadStream(path)) hash.update(chunk);
  } catch (err) {
    throw wrap(err, `cannot read ${path}`);
  }
  return hash.digest('hex');
}

// Whether the file is there; anything else in its place is an error.
async function fileExists(path) {
  let info;
  try {
    info = await stat(path);
  } catch (err) {
    if (err.code === 'ENOENT') return false;
    throw wrap(err, `cannot read ${path}`);
  }
  if (!info.isFile()) throw new OpenIPDataError(`not a file: ${path}`);
  return true;
}

// `retry` marks the two errors a release being replaced can cause.
const retryable = (err) => Object.assign(err, { retry: true });

async function fetchFile(url, path, digest, { maxBytes, timeoutMs }) {
  const res = await request(url, {
    headers: { 'accept-encoding': 'identity' },
    signal: AbortSignal.timeout(timeoutMs),
  });
  if (!res.ok) {
    await res.body?.cancel();
    const err = new OpenIPDataError(`download failed: HTTP ${res.status} for ${url}`, { status: res.status });
    throw res.status === 404 ? retryable(err) : err;
  }
  const length = res.headers.get('content-length');
  const tooBig = () => new OpenIPDataError(`download is larger than ${maxBytes} bytes: ${url}`);
  if (length !== null && (!/^\d+$/.test(length) || Number(length) > maxBytes)) {
    await res.body?.cancel();
    throw /^\d+$/.test(length) ? tooBig() : new OpenIPDataError(`bad Content-Length: ${url}`);
  }
  const expected = length !== null && !res.headers.get('content-encoding') ? Number(length) : null;
  const tmp = `${path}.${randomBytes(4).toString('hex')}.tmp`;
  const hash = createHash('sha256');
  let size = 0;
  const incomplete = (cause) =>
    new OpenIPDataError(`download is incomplete (${size} of ${expected} bytes): ${url}`, { cause });
  try {
    const file = await openFile(tmp, 'wx');
    let tail = Buffer.alloc(0);
    try {
      for await (const chunk of res.body) {
        size += chunk.length;
        if (size > maxBytes) throw tooBig();
        hash.update(chunk);
        if (!digest) tail = Buffer.concat([tail, chunk]).subarray(-128 * 1024);
        await file.writeFile(chunk);
      }
    } catch (err) {
      // fetch reports a cut connection as a read error.
      const cut = !(err instanceof OpenIPDataError) && err.name !== 'TimeoutError';
      throw cut && expected !== null && size < expected ? incomplete(err) : err;
    } finally {
      await file.close();
    }
    if (expected !== null && size !== expected) throw incomplete();
    if (digest) {
      const got = hash.digest('hex');
      if (got !== digest) {
        throw retryable(new OpenIPDataError(`sha256 mismatch for ${url}: expected ${digest}, got ${got}`));
      }
    } else if (!tail.includes(MMDB_MARKER)) {
      throw new OpenIPDataError(`not an MMDB file: ${url}`);
    }
    await rename(tmp, path);
  } catch (err) {
    throw wrap(err, `download of ${url} failed`);
  } finally {
    await rm(tmp, { force: true }).catch(() => {});
  }
}

export async function download({
  dir = defaultDir(),
  which = ['geo', 'asn'],
  force = false,
  baseUrl = RELEASE_URL,
  apiUrl = RELEASE_API,
  maxBytes = MAX_BYTES,
  timeoutMs = 10 * 60 * 1000,
  onWarning = (message) => process.emitWarning(message, 'OpenIPDataWarning'),
} = {}) {
  for (const kind of which) {
    if (!Object.hasOwn(FILES, kind)) throw new OpenIPDataError(`unknown database: ${kind}`);
  }
  try {
    await mkdir(dir, { recursive: true });
  } catch (err) {
    throw wrap(err, `cannot create ${dir}`);
  }

  let digests = new Map();
  let reason;
  let tokenRejected = false;
  const rejected = () => {
    tokenRejected = true;
    onWarning('the GitHub API rejected GITHUB_TOKEN (HTTP 401), asked again without it');
  };
  // False when the API could not be asked; the old digests are then kept.
  const refresh = async () => {
    try {
      const token = tokenRejected ? undefined : githubToken(apiUrl);
      digests = await releaseDigests(apiUrl, Math.min(timeoutMs, 30_000), token, rejected);
      reason = 'the release lists no digest';
      return true;
    } catch (err) {
      reason = `the GitHub API is not available: ${err.message}`;
      return false;
    }
  };

  async function one(name) {
    const path = join(dir, name);
    const url = new URL(name, baseUrl).href;
    let retried = false;
    for (;;) {
      const digest = digests.get(name);
      const exists = await fileExists(path);
      if (exists && !force) {
        if (!digest) {
          onWarning(`sha256 check skipped, kept the existing file ${name} (${reason})`);
          return { path, updated: false, verified: false };
        }
        if ((await fileSha256(path)) === digest) return { path, updated: false, verified: true };
      }
      if (!digest) onWarning(`sha256 check skipped for ${name} (${reason})`);
      try {
        await fetchFile(url, path, digest, { maxBytes, timeoutMs });
      } catch (err) {
        // Once more with fresh digests. Never trade a checked download for an unchecked one.
        if (!err.retry || retried || !(await refresh()) || (digest && !digests.get(name))) throw err;
        retried = true;
        continue;
      }
      reload();
      return { path, updated: true, verified: Boolean(digest) };
    }
  }

  checkUrl(baseUrl);
  await refresh();
  const result = {};
  const failed = [];
  for (const kind of which) {
    try {
      result[kind] = await one(FILES[kind]);
    } catch (err) {
      failed.push({ name: FILES[kind], error: wrap(err, 'download failed') });
    }
  }
  if (failed.length) {
    throw new OpenIPDataError(failed.map(({ name, error }) => `${name}: ${error.message}`).join('; '), {
      cause: failed[0].error,
      status: failed[0].error.status,
      result,
    });
  }
  return result;
}

const readers = new Map(); // dir -> Promise of {geo, asn}

export function reload() {
  readers.clear();
}

async function openReaders(dir) {
  const out = {};
  for (const [kind, name] of Object.entries(FILES)) {
    const path = join(dir, name);
    try {
      await access(path);
    } catch {
      continue;
    }
    try {
      out[kind] = await maxmind.open(path);
    } catch (err) {
      throw wrap(err, `cannot open ${path}`);
    }
  }
  if (!out.geo && !out.asn) {
    throw new OpenIPDataError(`no database files in ${dir}; run: openipdata download`);
  }
  return out;
}

function checkIp(ip) {
  // A zone id ("fe80::1%eth0") passes isIP, but is not an address to look up.
  if (typeof ip !== 'string' || ip.includes('%') || !isIP(ip)) {
    throw new OpenIPDataError(`not an IP address: ${String(ip).slice(0, 64)}`);
  }
  return ip;
}

export async function lookup(ip, { dir = defaultDir() } = {}) {
  checkIp(ip);
  let opening = readers.get(dir);
  if (!opening) {
    opening = openReaders(dir);
    readers.set(dir, opening);
    opening.catch(() => readers.delete(dir));
  }
  const { geo, asn } = await opening;
  const place = geo?.get(ip) ?? null;
  const network = asn?.get(ip) ?? null;
  if (!place && !network) return null;
  return { ...place, ...(network && { asn: network }) };
}

async function apiRequest(url, init, timeoutMs) {
  const res = await request(url, { ...init, signal: AbortSignal.timeout(timeoutMs) });
  const text = await readText(res);
  let body;
  let cause;
  try {
    body = JSON.parse(text);
  } catch (err) {
    cause = err;
  }
  if (!res.ok || body === undefined) {
    throw new OpenIPDataError(`API error: HTTP ${res.status}${body?.error ? `: ${body.error}` : ''}`, {
      status: res.status,
      cause,
    });
  }
  return body;
}

export async function api(ip, { baseUrl = SITE_URL, timeoutMs = 30_000 } = {}) {
  const url = `${baseUrl}/json/${checkIp(ip)}`;
  checkUrl(url);
  return apiRequest(url, {}, timeoutMs);
}

export async function apiBulk(ips, { baseUrl = SITE_URL, timeoutMs = 30_000 } = {}) {
  if (!Array.isArray(ips)) throw new OpenIPDataError('apiBulk takes an array of addresses');
  if (ips.length > BULK_MAX) throw new OpenIPDataError(`at most ${BULK_MAX} addresses in one call`);
  if (ips.length === 0) return [];
  const body = ips.map(checkIp).join('\n');
  return apiRequest(`${baseUrl}/json`, { method: 'POST', headers: { 'content-type': 'text/plain' }, body }, timeoutMs);
}
