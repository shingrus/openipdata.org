# MCP directory listings

Checked on 2026-12-06 against each directory's own live pages. The listing text for every field is below.

Status 2026-12-06: registry 1.0.1 (with icons) is the latest; Glama shows Healthy (Cloudflare Bot Fight Mode had blocked its test, now off); awesome-remote-mcp-servers PR https://github.com/punkpeye/awesome-remote-mcp-servers/pull/7372 is open; mcp.so skipped (paid).

Official MCP Registry: `org.openipdata/openipdata` is live (status active, version 1.0.0, remote `https://mcp.openipdata.org/mcp`). The endpoint answers `initialize` and `tools/list` without a key, and both favicon-192.png URLs return 200.

## Summary

| Directory | Lists us now? | Needs a submission? |
|---|---|---|
| Glama | Yes, as a connector (auto-imported from the registry), unclaimed, health shows "Unhealthy" | No submission. Claim it and re-test. |
| PulseMCP | No | No. Submissions are paused; it will pick up the registry entry when it reopens. |
| mcp.so | No | Skip: the submission is paid (owner 2026-12-06: never pay for a listing). |
| Smithery | Not found | No public submission path exists now. |
| awesome-mcp-servers | No | Not eligible (remote-only). Use awesome-remote-mcp-servers instead. |
| awesome-remote-mcp-servers | No | Yes, a pull request (needs a link on our site first). |

## Shared text

- Name: `openipdata.org`
- Description (100 chars): `Free IP geolocation, ASN and IP risk lookups. No key, CC0 data, rebuilt twice a day.`
- Endpoint: `https://mcp.openipdata.org/mcp` (Streamable HTTP, no auth)
- Homepage / docs: `https://openipdata.org/mcp`
- Repository: `https://github.com/shingrus/openipdata.org` (code MIT, data CC0)
- Icon: `https://openipdata.org/favicon-192.png`
- Claude Code: `claude mcp add --transport http openipdata https://mcp.openipdata.org/mcp`
- JSON: `{"mcpServers": {"openipdata": {"url": "https://mcp.openipdata.org/mcp"}}}`

## 1. Glama (glama.ai)

- Already listed as a connector: https://glama.ai/mcp/connectors/org.openipdata/openipdata. Glama says it re-publishes everything in the official registry, which explains it. The page shows our description, endpoint, repository and categories (Location Services, Networking & Infrastructure, Security). The badge URL already returns 200.
- Problem: the page showed "Unhealthy" (last two checks failed, 0% uptime in 24 h, last test 2026-12-06 10:36). Our endpoint answered `initialize` and `tools/list` correctly at 11:20 UTC, so this is probably a first-check or stale result. Glama's health check only starts a session and lists tools. The page hints at a missing test credential, which does not apply (no auth).
- Do this: sign in, open the page, use "claim ownership", then press "Test Connection". Leave the test profile empty (no credentials needed). If it stays unhealthy after a re-test, send the page URL to Glama support or Discord.
- If Glama asks for a `glama.json` in the repo root, it lists maintainer GitHub usernames. The owner adds it under their own name. Not added here.
- The separate "servers" section of Glama is for repos that Glama builds and runs. Not needed for us.

## 2. PulseMCP (pulsemcp.com)

- Not listed (search for "openipdata" returns 0 servers).
- https://www.pulsemcp.com/submit says new servers and listing changes are paused with no date. It recommends publishing to the official registry and says it will pick the server up automatically when it reopens. We are already in the registry, so nothing to do. Re-check the page in a few weeks.

## 3. mcp.so

- SKIPPED (owner 2026-12-06): the form turned out to be paid; we never pay for a listing.

- Not listed (search returns "No servers match"). It does not import from the registry (nothing on the site says so).
- Path: https://mcp.so/submit. Pick the "Remote Server" tab. Pages say a remote server is "a hosted endpoint URL".
- Visible form fields (the Remote tab is rendered by script, so its extra fields may differ; check on screen):
  - Repository URL (required): `https://github.com/shingrus/openipdata.org`
  - Name: `openipdata.org`
  - If a URL, description or config field appears, use the endpoint, the 100-char description and the JSON from "Shared text". No field limits are published.
- Free submission goes to a review queue. "Pay and submit automatically" costs $39 once (no review, verified badge). Not needed.
- Sign-in: the page has a "Sign In" link. It does not say whether the form needs it. Expect to sign in.
- An older blog says mcp.so took a pull request to `chatmcp/mcpso`. That repo is now only the site code. The web form is the path.

## 4. Smithery (smithery.ai)

- Not found in a search (the search page returned no match; its results load by script, so confirm by eye at https://smithery.ai/servers).
- Smithery is now part of Arcade. Its proxy, API, CLI, accounts and publish flow were shut down on 31 Oct 2026. The old docs pages (`/docs/build/publish`) now return 404. smithery.ai stays only as a public directory; https://smithery.ai/future and the home page show no publish, add or submit link, and nothing about registry import.
- No submission possible. Do not follow older guides (`smithery mcp publish`, `smithery.yaml`, `smithery.ai/new`): all dead. The only contact on /future is a support address for connection-management users, not for listings. Re-check later.

## 5. awesome-mcp-servers (punkpeye)

Rules read from CONTRIBUTING.md and README.md (main branch):

- Scope: "servers with a public GitHub repository, something you install and run yourself". A remote-only server (a hosted URL, no installable package) belongs in awesome-remote-mcp-servers. We are remote-only, so we are not eligible here. Do not submit; a PR would be closed.
- Also required: a backlink to our Glama server listing (glama.ai/mcp/servers), and a PR from a fork editing README.md.
- If the owner wants to try anyway: section "Location Services" (`### 🗺️ Location Services`). Legend: 🏎️ Go, ☁️ cloud service. Alphabetical, case-insensitive by repo name, one line per server. It goes after `SecretiveShell/MCP-timeserver` and before `stadiamaps/stadiamaps-mcp-server-ts`:

```
- [shingrus/openipdata.org](https://github.com/shingrus/openipdata.org) 🏎️ ☁️ - Free IP geolocation, ASN and IP risk lookups. No key, CC0 data, rebuilt twice a day.
```

(The list adds the Glama score badge between the link and the emoji once the Glama server listing exists. We have none, only a connector.)

## 6. awesome-remote-mcp-servers (punkpeye) — the right list

Rules from its CONTRIBUTING.md:

- Needs: public endpoint that answers `initialize` (CI checks); anyone can use it; Streamable HTTP or SSE; a Glama connector listing (exists, see 1) with its badge.
- The account opening the PR must have starred the repo.
- Backlink rule: our website must link to our Glama connector page. Put the URL of that page on our site in the PR description. A README link or the Glama page itself does not count. Today https://openipdata.org/mcp has no Glama link. Blocking item: add `https://glama.ai/mcp/connectors/org.openipdata/openipdata` as a link on the /mcp page first (a site change; not done here).
- Entry: three lines, marker 🔓 (no authentication), then " - ", one sentence ending in a period, at most 120 characters. Name links to homepage or docs, not to the GitHub repo.
- Section: `### 🔒 Security` (IP99 and IP Judge are there too). Alphabetical, case-insensitive: after `Onchain Diary`, before `Orbylon`.

```
- [openipdata.org](https://openipdata.org/mcp) `https://mcp.openipdata.org/mcp`
  [![openipdata.org MCP connector](https://glama.ai/mcp/connectors/org.openipdata/openipdata/badges/score.svg)](https://glama.ai/mcp/connectors/org.openipdata/openipdata)
  🔓 - IP geolocation, ASN and IP risk lookups of up to 1000 addresses; free, no key, CC0 data.
```

(The description line is 88 characters. The two-sentence registry description would break the one-sentence rule.)

PR title: `Add openipdata.org`. PR body: `Free remote MCP server for IP geolocation, ASN and IP risk lookups. No auth. Glama connector: https://glama.ai/mcp/connectors/org.openipdata/openipdata. Backlink on our site: https://openipdata.org/mcp`

Do the Glama health fix (1) first, so the badge shows a good state.
