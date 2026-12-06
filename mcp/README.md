# MCP registry listing

`server.json` lists the remote MCP server (`https://mcp.openipdata.org/mcp`) in the
official MCP Registry (registry.modelcontextprotocol.io) as `org.openipdata/openipdata`.
The registry checks only that we own the domain, through a TXT record on `openipdata.org`.
Publishing is done by hand by the owner; nothing in the worker or the site reads this folder.

## One-time key and DNS record

macOS LibreSSL has no Ed25519, so use OpenSSL 3 (`brew install openssl@3 mcp-publisher`).
Keep `key.pem` outside the repo.

```sh
OSSL=/opt/homebrew/opt/openssl@3/bin/openssl
$OSSL genpkey -algorithm Ed25519 -out ~/mcp-registry-key.pem
echo "v=MCPv1; k=ed25519; p=$($OSSL pkey -in ~/mcp-registry-key.pem -pubout -outform DER | tail -c 32 | base64)"
```

Add the printed text in Cloudflare as a TXT record named `@` (the apex), then check it with
`dig TXT openipdata.org +short`.

## Publish (and after each change of server.json, with a higher version)

```sh
cd mcp
mcp-publisher login dns --domain openipdata.org --private-key "$($OSSL pkey -in ~/mcp-registry-key.pem -noout -text | grep -A3 'priv:' | tail -n +2 | tr -d ' :\n')"
mcp-publisher validate
mcp-publisher publish
curl -s "https://registry.modelcontextprotocol.io/v0.1/servers?search=org.openipdata/openipdata"
```

The description is at most 100 characters; `version` must be an exact version (no ranges). The `icons` are served by the site binary on the MCP host (`/favicon-192.png`, `/favicon.svg`); keep the two lists equal.
