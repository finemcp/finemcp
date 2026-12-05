---
url: "/docs/features/subscriptions/"
title: "Subscriptions"
description: "Receive list-changed and resource-updated notifications with subscriptions/listen (MCP 2026-07-28)"
weight: 11
---

From MCP 2026-07-28 a client no longer gets list-changed notifications just by being connected. It opens a `subscriptions/listen` stream and says which notifications it wants. The server sends only those, on that stream.

```go
c, _ := client.New(transport, client.Options{
    ProtocolVersion:    "2026-07-28",
    OnToolsListChanged: func() { refreshTools() },
    OnResourceUpdated:  func(uri string) { reread(uri) },
})
c.Initialize(ctx)

sub, err := c.Listen(ctx, finemcp.SubscriptionFilter{
    ToolsListChanged:      true,
    ResourceSubscriptions: []string{"file:///project/config.yaml"},
})
// sub.Agreed is what the server honours; the callbacks above fire as it changes.
defer sub.Close()
```

| Filter field | Notification |
|--------------|--------------|
| `ToolsListChanged` | `notifications/tools/list_changed` |
| `PromptsListChanged` | `notifications/prompts/list_changed` |
| `ResourcesListChanged` | `notifications/resources/list_changed` |
| `ResourceSubscriptions` | `notifications/resources/updated` for those URIs (needs `WithResourceSubscriptions` on the server) |

The server acknowledges first with `notifications/subscriptions/acknowledged`, listing what it agreed to, and tags every notification with `io.modelcontextprotocol/subscriptionId`. When the server closes the stream (for example at shutdown) it answers the request with an empty result; `sub.Done()` is closed either way.

## Transports

| Transport | Behaviour |
|-----------|-----------|
| Streamable HTTP | The listen request's response is an SSE stream. Closing the subscription drops it |
| stdio | The server runs the stream next to other requests. `Close` sends `notifications/cancelled`, and closing stdin ends every stream gracefully |
| WebSocket, SSE | Not supported: `subscriptions/listen` is rejected |

On a connection that has made a 2026-07-28 request the server stops broadcasting list-changed notifications; connections speaking earlier protocol versions keep receiving them as before.
