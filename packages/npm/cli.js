#!/usr/bin/env node
import { parseArgs } from 'node:util';
import { download, lookup } from './index.js';

const usage = `usage:
  openipdata download [--dir D] [--geo] [--asn] [--force]   (default: both files)
  openipdata lookup <ip> [--dir D]`;

async function main() {
  const { values, positionals } = parseArgs({
    allowPositionals: true,
    options: {
      dir: { type: 'string' },
      geo: { type: 'boolean' },
      asn: { type: 'boolean' },
      force: { type: 'boolean' },
      help: { type: 'boolean', short: 'h' },
    },
  });
  const [command, ip, ...rest] = positionals;
  if (values.help) return console.log(usage);
  if (command === 'download' && ip === undefined) {
    const which = ['geo', 'asn'].filter((kind) => values[kind]);
    const result = await download({
      dir: values.dir,
      which: which.length ? which : undefined,
      force: values.force,
      onWarning: (message) => console.error(`warning: ${message}`),
    });
    for (const { path, updated, verified } of Object.values(result)) {
      const state = updated
        ? (verified ? 'downloaded, sha256 verified' : 'downloaded, not verified')
        : (verified ? 'up to date' : 'kept, not verified');
      console.log(`${path}: ${state}`);
    }
  } else if (command === 'lookup' && ip !== undefined && rest.length === 0) {
    console.log(JSON.stringify(await lookup(ip, { dir: values.dir }), null, 2));
  } else {
    console.error(usage);
    process.exitCode = 2;
  }
}

main().catch((err) => {
  console.error(`openipdata: ${err.message}`);
  process.exitCode = 1;
});
