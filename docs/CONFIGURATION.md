# Configuration

This project supports a v2 JSON configuration. v1 configs are automatically migrated at load time.

- Online converter (build Claude config from your proxy): https://tbxark.github.io/mcp-proxy

## Full Example

```jsonc
{
  "mcpProxy": {
    "baseURL": "https://mcp.example.com",
    "addr": ":9090",
    "name": "MCP Proxy",
    "version": "1.0.0",
    "type": "streamable-http", // or "sse" (default)
    "options": {
      "panicIfInvalid": false,
      "logEnabled": true,
      "authTokens": ["DefaultToken"]
    }
  },
  "mcpServers": {
    "github": {
      // stdio client
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-github"],
      "env": { "GITHUB_PERSONAL_ACCESS_TOKEN": "<YOUR_TOKEN>" },
      "options": {
        "toolFilter": {
          "mode": "block",
          "list": ["create_or_update_file"]
        }
      }
    },
    "fetch": {
      // stdio client
      "command": "uvx",
      "args": ["mcp-server-fetch"],
      "options": {
        "panicIfInvalid": true,
        "logEnabled": false,
        "authTokens": ["SpecificToken"]
      }
    },
    "amap": {
      // SSE client
      "url": "https://mcp.amap.com/sse?key=<YOUR_TOKEN>"
    }
  }
}
```

## mcpProxy

- `baseURL`: Public URL base used to build client endpoints.
- `addr`: Bind address (e.g. `:9090`).
- `name`, `version`: Server identity for MCP handshake.
- `type`: `sse` (default) or `streamable-http`.
- `options`: Defaults inherited by `mcpServers.*.options` (can be overridden per server).

## mcpServers

Each entry defines a downstream MCP server. Supported client types:

- `stdio` (implicit when `command` is set): run a subprocess via stdio.
- `sse` (implicit when `url` is set and `transportType` ≠ `streamable-http`): connect via Server‑Sent Events.
- `streamable-http` (requires `transportType: "streamable-http"`): connect via HTTP streaming.

Common fields:

- `command`, `args`, `env` — for `stdio` clients.
- `url`, `headers` — for `sse` and `streamable-http` clients.
- `timeout` — request timeout for `streamable-http`.
- `options` — per‑server overrides and filters (see below).

## options

- `panicIfInvalid` (bool): If true, startup fails when a client cannot initialize.
- `logEnabled` (bool): Log requests and events for this client.
- `authTokens` ([]string): Valid bearer tokens; requests must include `Authorization: <token>`.
- `toolFilter` (object): Selectively expose tools to the proxy:
  - `mode`: `allow` or `block`.
  - `list`: List of tool names.

Notes:

- `mcpProxy.options.authTokens` serves as the default token set if a server omits `options.authTokens`.
- To discover tool names for filtering, start without a filter and check logs for lines like `<server> Adding tool <name>`.

## Tool overrides

Expose consistent tool metadata (names, descriptions, annotations, schemas) even when downstream servers disagree.

- Define overrides inline via `manifest.toolOverrides` or point to a JSON file with `manifest.toolOverridesPath`.
- Override scopes:
  - `master.tools` — applies to every tool (`"*"` entry) or specific names; cannot rename tools but can rewrite descriptions/annotations/schemas.
  - `servers.<name>.tools` — restrict overrides to a single downstream server.
  - `tools` — top-level, applies globally by tool name.
- Supported fields per tool:
  - `name` (alias), `description`, `enabled`
  - `annotations.title`, `annotations.readOnlyHint`, `annotations.destructiveHint`, `annotations.idempotentHint`, `annotations.openWorldHint`
  - `inputSchema`, `outputSchema` — supply full JSON Schema objects; the proxy advertises these in both `tools/list` and the manifest. When paired with a shim that rewrites the output, clients get exactly what the schema describes.

Example override file:

```jsonc
{
  "toolOverrides": {
    "search": {
      "description": "Workspace-aware search",
      "annotations": {"readOnlyHint": true}
    }
  },
  "servers": {
    "scrapling": {
      "tools": {
        "s_fetch_page": {
          "outputSchema": {
            "type": "object",
            "properties": {
              "metadata": {"type": "object"},
              "content": {"type": "string"}
            },
            "required": ["metadata", "content"]
          }
        }
      }
    }
  }
}
```

At startup the proxy logs any warnings (e.g., invalid master renames) and applies overrides consistently across manifests, `initialize`, `tools/list`, and `tools/call` responses.

## Prompt overrides

In the JSON file selected by `manifest.toolOverridesPath`, set
`servers.<name>.prompts.<prompt>.enabled` to `false` to block an exact prompt
name for that downstream server:

```json
{
  "servers": {
    "sh": {
      "prompts": {
        "examples": { "enabled": false }
      }
    }
  }
}
```

Restart the proxy after editing the file. The blocked prompt is neither listed
nor available through `prompts/get`, on either the shared endpoint or the
server-specific endpoint. Prompts from other servers and all tools are
unaffected. Prompt rules are not supported in inline `manifest.toolOverrides`.

## Catalog readiness

The origin manifest, HTTP `/tools/list`, and MCP `tools/list` share an
effective catalog. The proxy can seed it from `tool_catalog_cache.json`
in the configured state home and replaces each server's descriptors when it
registers or reports a tool-list change. An unavailable server may still have
cached descriptors, but the proxy will not dispatch those tools before the
server registers. Startup attempts are bounded; servers not marked fatal by
`panicIfInvalid` retry with backoff.

## Optional Events and dispatch controls

- `mcpProxy.eventsCommand` may name an absolute executable with `args` and
  `env`. The facade passes a bounded JSON-RPC request on standard input for
  `events/list`, `events/subscribe`, and `events/unsubscribe`. Omit it to leave
  Events disabled. Use an owner-controlled command and configuration.
- `mcpServers.<name>.options.dispatchTimeoutSeconds` sets one deadline across
  all internal route attempts for that server. It accepts 0–120 seconds;
  `0` or omission retains the 30-second default.
