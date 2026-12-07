---
url: "/docs/deployment/"
title: "Deployment"
description: "Deploying MCP servers and embedding in existing applications"
weight: 6
---

Guides for deploying finemcp servers in production.

{{< cards >}}
  {{< card link="embedding" title="Embedding" subtitle="Mount MCP alongside existing HTTP routes" >}}
{{< /cards >}}

## Running several instances

On MCP 2026-07-28 a request carries everything the server needs, so any instance behind a load balancer can answer any request: no sticky sessions and no shared session store. Two things must match across instances:

- `WithRequestStateKey(key)`: the secret that protects `requestState` in multi-round requests. Without a shared key, a retry that lands on another instance is rejected.
- The `TaskStore`, if you use the tasks extension: `tasks/get` must reach the instance that holds the task, or a store they share.

Connections that still use the `initialize` handshake keep their session on one instance, so they need sticky routing on `Mcp-Session-Id`. See the [migration guide](/docs/migration/stateless-protocol/).
