---
url: "/docs/migration/stateless-protocol/"
title: "MCP 2026-07-28"
description: "What changes when you move from the initialize handshake to the stateless protocol"
weight: 1
---

MCP 2026-07-28 removes the `initialize` handshake. Every request carries what the server used to remember about the connection, so a server needs no session and any instance can answer any request. finemcp keeps `2025-11-25` (and the older versions) working side by side, so you can upgrade at your own pace.

## Supported versions

| Version | Style | Status in finemcp |
|---------|-------|-------------------|
| 2026-07-28 | Stateless: per-request `_meta`, `server/discover` | Default and preferred |
| 2025-11-25 | Handshake (`initialize`) | Supported; `finemcp.HandshakeProtocolVersion`, the newest handshake version |
| 2025-06-18, 2025-03-26, 2024-11-05 | Handshake | Still accepted |

A client that speaks 2026-07-28 and finds a server that does not falls back to the handshake automatically. A stateless request to a server that does not support the version gets `-32022` with the versions it does support.

## What the default means

A new server accepts every version in `finemcp.DefaultSupportedVersions()`, newest first, and `finemcp.ProtocolVersion` is `2026-07-28`. An old client that sends `initialize` keeps working: the server answers with the newest handshake version it shares (`finemcp.HandshakeProtocolVersion`, 2025-11-25 or older). `initialize` never negotiates 2026-07-28, because that version has no handshake.

To serve handshake clients only, pass a list without it:

```go
s := finemcp.NewServer("my-server", "1.0.0",
    finemcp.WithSupportedVersions(finemcp.HandshakeProtocolVersion),
)
```

## What changed on the wire

| 2025-11-25 | 2026-07-28 |
|------------|------------|
| `initialize` request, `Mcp-Session-Id` header | Removed. Each request carries `_meta` |
| Capabilities negotiated once | `io.modelcontextprotocol/clientCapabilities` in every request's `_meta` |
| `serverInfo` and capabilities in the `initialize` result | `server/discover`; `serverInfo` also in every result's `_meta` |
| Log level set with `logging/setLevel` | `io.modelcontextprotocol/logLevel` in `_meta` |
| Results have no type | `resultType`: `complete`, `input_required` or `task` |
| No caching hints | `ttlMs` and `cacheScope` on list and read results (`WithCacheTTL`) |
| Server-initiated requests mid-call | Multi Round-Trip Requests: the call returns `input_required` and the client retries |
| `notifications/*/list_changed` pushed to every connection | Sent only on a `subscriptions/listen` stream |
| Long-running work with `tasks/*` per spec 2025-11-25 | The tasks extension: the server decides, `tasks/get`, `tasks/update`, `tasks/cancel` |
| Plain HTTP POST | Adds `Mcp-Method`, `Mcp-Name` and `Mcp-Protocol-Version` headers, checked against the body (`-32020` on mismatch) |

Errors that are new: `-32020` header mismatch, `-32021` missing required client capability (with `data.requiredCapabilities`), `-32022` unsupported protocol version (with `data.supported` and `data.requested`).

## Server code

Most handlers need no change. These do:

### Asking the user for input

The old way sent a request to the client in the middle of the call:

```go
// 2025-11-25 only: needs a live connection back to the client.
res, err := s.ElicitUser(ctx, params)
```

The stateless way returns `input_required` and runs the handler again when the answer arrives. Write the handler once; finemcp uses MRTR for 2026-07-28 and server-initiated requests for older clients:

```go
func(ctx context.Context, _ []byte) ([]byte, error) {
    answer, ok, err := finemcp.InputResponseFor[finemcp.ElicitationResult](ctx, "confirm")
    if err != nil {
        return nil, err
    }
    if !ok {
        return nil, finemcp.NeedInput(map[string]finemcp.InputRequest{
            "confirm": finemcp.ElicitInput(finemcp.ElicitationParams{
                Message: "Delete everything?",
                RequestedSchema: confirmSchema,
            }),
        })
    }
    if !answer.Accepted() {
        return []byte("cancelled"), nil
    }
    return []byte("deleted"), nil
}
```

The handler runs from the start on every retry, so do side effects only after the answers are in. Carry state between rounds with `NeedInputWithState` and read it back with `RequestState(ctx)`. The state is encrypted and tied to the caller; set a stable key with `WithRequestStateKey` when you run more than one instance. See [Elicitation](/docs/features/elicitation/).

### Elicitation wire format

Elicitation now follows the spec: `message`, `requestedSchema`, and a result with `action` (`accept`, `decline`, `cancel`) and `content`. Earlier finemcp versions used `prompt` and `value`, which no other SDK understands. If you decoded results by hand, update the field names.

### Long-running tools

```go
tool, _ := finemcp.NewTool("report", handler, finemcp.WithTask(finemcp.TaskPrefer))
s := finemcp.NewServer("srv", "1.0", finemcp.WithTaskStore(finemcp.NewTaskStore()), ...)
```

`TaskPrefer` runs the tool as a task for clients that declared the extension and directly for the rest. `TaskRequire` answers other clients with `-32021`. See [Tasks](/docs/features/tasks/).

### List-changed notifications

Nothing to change in the server: `s.NotifyToolsListChanged()` and friends still work. On 2026-07-28 connections the notification reaches only clients that opened `subscriptions/listen`. See [Subscriptions](/docs/features/subscriptions/).

### Features that are deprecated

Sampling, roots and `logging/setLevel` still work for older clients. For 2026-07-28 sampling and roots are requested through `input_required` (`SampleInput`, `RootsInput`) instead of standing server-to-client requests, and the log level arrives in `_meta`. See [Sampling](/docs/features/sampling/), [Roots](/docs/features/roots/) and [Logging](/docs/features/logging/). The legacy SSE transport is also deprecated.

### Session-scoped tools

Session tools exist only on handshake connections. A stateless request has no session, so they are not visible to 2026-07-28 clients. If you need per-user tool sets, use [multi-tenancy](/docs/middleware/multitenant/) or RBAC, which work on both protocols.

## Client code

```go
c, _ := client.New(transport, client.Options{
    // ProtocolVersion defaults to 2026-07-28.
    ElicitationHandler: onElicit,
    RootsHandler:       onRoots,
    Tasks:              true,
})
_, _ = c.Initialize(ctx) // discovers the server; falls back to the handshake if needed
```

| Task | Call |
|------|------|
| Connect | `Initialize` (does `server/discover` on 2026-07-28) |
| See what the server supports | `Discover` |
| Call a tool | `CallTool` (answers `input_required` and follows tasks for you) |
| Follow a task yourself | `CallToolAsync`, `PollTask`, `UpdateTask`, `StopTask`, `WaitForTask` |
| Receive list-changed events and resource updates | `Listen` (`SubscribeResource` and `UnsubscribeResource` return `ErrSubscribeStateless` on a 2026-07-28 connection) |

Calls are retried with your handlers at most `MaxInputRounds` times. A client talks to an older server without any change: when `server/discover` is not answered, it falls back to `initialize` with the newest handshake version. Pin `ProtocolVersion: finemcp.HandshakeProtocolVersion` to skip discovery, for example to keep using `SubscribeResource` against a handshake server. A transport that cannot carry 2026-07-28 can implement `client.HandshakeOnlyTransport`; a client with no explicit `ProtocolVersion` then uses the handshake. The `clienttest` mock does this unless you queue a `server/discover` response. If discovery fails and the handshake fails too, the returned error contains both failures.

## Browser and proxy access to local servers

From `v0.2.0-rc.2`, `transport.StartStreamable` rejects requests whose `Origin` header names a non-loopback host when it listens on a loopback address (`localhost`, `127.0.0.1`, `::1`) or on all interfaces (`:8080`, `0.0.0.0:8080`). This blocks DNS-rebinding attacks from web pages. Clients that send no `Origin` header, such as CLIs and the official SDKs on Node and Python, are not affected. On a loopback bind a non-loopback `Host` header is rejected too.

You need to change something if:

| Situation | Change |
|-----------|--------|
| A web app or webview on another origin calls your server | List its origin in `WithStreamableCORS` |
| A web UI served from the same host as a deployed server calls it | List that origin in `WithStreamableCORS` |
| A reverse proxy or tunnel on the same machine forwards its public name as `Host` to a loopback server | `WithStreamableAllowedHosts("mcp.example.com")` |
| You mount `StreamableHandler` on your own `http.Server` and want the same protection | `WithStreamableLoopbackProtection()` |
| You want no origin checking at all | `WithStreamableOriginValidator(nil)` |

See [Transports](/docs/concepts/transports/#origin-checking) for the details.

## Testing both versions

`mcptest.RunVersions` runs one test body against both protocols. See [Testing](/docs/testing/).

## Checklist

1. Run your tests with `mcptest.RunVersions` to cover both protocols.
2. Replace mid-call `ElicitUser` and `CreateMessage` calls with `NeedInput`.
3. Set `WithRequestStateKey` if you run several instances.
4. Set `WithCacheTTL` so clients can cache lists.
5. Use `WithTask` for tools that take more than a few seconds.
6. Move clients to `Client.Listen` for list-changed events.
7. Update any code that read elicitation `prompt` or `value`.
8. If browsers, webviews or a same-machine proxy reach your HTTP server, check the [origin rules](#browser-and-proxy-access-to-local-servers).
