---
url: "/docs/features/tasks/"
title: "Tasks"
description: "Long-running tool calls that clients poll (MCP 2026-07-28 tasks extension)"
weight: 10
---

A task lets a server answer a `tools/call` with a handle instead of the result. The client polls the handle until the work is done. This is the **tasks extension** (`io.modelcontextprotocol/tasks`) of MCP 2026-07-28. It is useful for slow tools, batch jobs and anything that maps onto an external job API.

## Server

Give the server a task store and mark the tools that should run as tasks:

```go
s := finemcp.NewServer("jobs", "1.0.0",
    finemcp.WithSupportedVersions("2026-07-28", finemcp.ProtocolVersion),
    finemcp.WithTaskStore(finemcp.NewTaskStore()),
)

tool, _ := finemcp.NewTool("render", renderHandler,
    finemcp.WithTask(finemcp.TaskPrefer))
s.RegisterTool(tool)
```

| Mode | Behaviour |
|------|-----------|
| `TaskNever` (default) | The call is always answered directly |
| `TaskPrefer` | Clients that declared the extension get a task; others get the result directly |
| `TaskRequire` | Clients that declared the extension get a task; others get error `-32021` naming the extension |

The server decides per request; the client never asks for a task. A task is only ever created for a client that declared the extension in its `clientCapabilities`.

The tool handler is the same function either way. It may also ask the client for input with `NeedInput` (see [Elicitation](../03-elicitation/#multi-round-trip-requests-mcp-2026-07-28)). Inside a task the task moves to `input_required`, and the handler runs again once the client answers.

### Task lifecycle

```
working ──► input_required ──► working ──► completed | failed | cancelled
```

- `completed`: the tool returned. A tool-level error (`isError`) is still `completed`; only a JSON-RPC error fails a task.
- `failed`: a JSON-RPC error ended the task. It is reported in `error`.
- `cancelled`: the client asked to stop, or the run timed out.

Tasks expire after one hour (`ttlMs`) and are dropped. A task can hold a goroutine for up to five minutes, so give a server that is open to untrusted clients a bounded store: `NewTaskStore(finemcp.WithMaxTasks(n))`. A full store refuses new tasks. A task can only be reached by the caller that created it (by authenticated subject and tenant); other callers get the same "not found" as for an unknown id.

### Methods

| Method | Purpose |
|--------|---------|
| `tasks/get` | Current state, with `result`, `error` or `inputRequests` depending on the status |
| `tasks/update` | Answer `inputRequests` with `inputResponses`; answers to unknown keys are ignored |
| `tasks/cancel` | Ask the server to stop. Cooperative: the server acknowledges, the work may still finish |

`tasks/result` and `tasks/list` do not exist in this version (they remain for 2025-11-25 clients). On Streamable HTTP the `Mcp-Name` header carries the task id for these three methods.

Task status notifications over `subscriptions/listen` (`notifications/tasks`) are not implemented yet; clients poll.

## Client

```go
c, _ := client.New(transport, client.Options{
    ProtocolVersion:    "2026-07-28",
    Tasks:              true,                // declare the extension
    ElicitationHandler: askUser,             // answers input a task needs
})
c.Initialize(ctx)

// CallTool follows the task to its result.
res, err := c.CallTool(ctx, finemcp.CallToolParams{Name: "render"})

// Or manage it yourself.
res, task, err := c.CallToolAsync(ctx, params) // exactly one of res and task is set
state, err := c.PollTask(ctx, task.TaskID)
err = c.StopTask(ctx, task.TaskID)
res, err = c.WaitForTask(ctx, task)
```

Polling honours the server's `pollIntervalMs` (clamped to 10 ms–30 s); `Options.TaskPollInterval` overrides it. A failed task returns the JSON-RPC error as a `*client.ResponseError`; a cancelled one returns `client.ErrTaskCancelled`.

The 2025-11-25 task API (`GetTask`, `CancelTask`, `WithTaskStore` with a `task` field on `tools/call`) is unchanged for clients on that version.
