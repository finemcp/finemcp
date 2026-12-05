---
url: "/docs/features/elicitation/"
title: "Elicitation"
description: "Server-initiated user prompts for confirmation or input"
weight: 3
---

Elicitation lets a server prompt the user for input through the client's UI. This is useful for confirmations, additional data collection, or interactive workflows.

## How It Works

```
Client → tools/call "delete-file" { path: "/tmp/test.txt" }
Server → elicitation/create { message, requestedSchema }    ← to client UI
Client → shows a form → user answers                        ← user interaction
Server → proceeds with deletion                             ← to client
```

## Usage

```go
s := finemcp.NewServer("elicitation-server", "1.0.0")

tool, _ := finemcp.NewTool("delete-file",
    func(ctx context.Context, input []byte) ([]byte, error) {
        var req struct {
            Path string `json:"path"`
        }
        json.Unmarshal(input, &req)

        result, err := s.ElicitUser(ctx, finemcp.ElicitationParams{
            Message: fmt.Sprintf("Delete %q?", req.Path),
            RequestedSchema: map[string]any{
                "type": "object",
                "properties": map[string]any{
                    "confirm": map[string]any{"type": "boolean", "title": "Confirm"},
                },
            },
        })
        if err != nil {
            return nil, fmt.Errorf("elicitation failed: %w", err)
        }

        if confirmed, _ := result.Content["confirm"].(bool); !result.Accepted() || !confirmed {
            return []byte("Deletion cancelled."), nil
        }
        return []byte(fmt.Sprintf("Deleted %s", req.Path)), nil
    },
    finemcp.WithDescription("Delete a file with confirmation"),
    finemcp.WithDestructive(),
)
```

## Multi round-trip requests (MCP 2026-07-28)

A stateless server cannot send a request to the client in the middle of a call.
Instead the handler asks for input by returning `finemcp.NeedInput`. The server
answers the call with an `input_required` result; the client collects the
input and **retries the same call** with the answers. The handler therefore runs
again from the start and reads the answers with `InputResponseFor`.

```go
tool, _ := finemcp.NewTool("delete-file",
    func(ctx context.Context, input []byte) ([]byte, error) {
        answer, ok, err := finemcp.InputResponseFor[finemcp.ElicitationResult](ctx, "confirm")
        if err != nil {
            return nil, err
        }
        if !ok { // first attempt: ask, and come back
            return nil, finemcp.NeedInput(map[string]finemcp.InputRequest{
                "confirm": finemcp.ElicitInput(finemcp.ElicitationParams{
                    Message: "Delete the file?",
                    RequestedSchema: map[string]any{
                        "type": "object",
                        "properties": map[string]any{"confirm": map[string]any{"type": "boolean"}},
                    },
                }),
            })
        }
        if !answer.Accepted() || answer.Content["confirm"] != true {
            return []byte("Deletion cancelled."), nil
        }
        return []byte("Deleted"), nil // do the side effect only now
    })
```

- `ElicitInput`, `SampleInput` and `RootsInput` build the requests. Keys are yours; the client answers under the same keys.
- Because the handler re-runs, do side effects only after every answer is present. To carry progress between rounds use `NeedInputWithState(state, requests)` and read it back with `RequestState(ctx)`.
- `requestState` is encrypted, authenticated, bound to the method, target and caller, and expires after 10 minutes, but it travels through the client: keep it small and re-validate anything security-relevant. Set `WithRequestStateKey` when several server instances serve the same client; otherwise each process uses its own random key.
- `tools/call`, `prompts/get` and `resources/read` support it.
- The request is rejected with `-32021` if the client did not declare the capability (`elicitation`, `sampling` or `roots`).
- **Older protocol versions**: the same handler works. The server fulfils the requests itself with server-initiated requests and re-runs the handler, so you write it once.

The Go client handles this automatically with its `ElicitationHandler`, `SamplingHandler` and `RootsHandler`, retrying up to `MaxInputRounds` (default 8) times. Without a handler for a request, the call fails with `client.ErrInputRequired`.

## ElicitationParams

The wire format follows the MCP schema.

| Field | Type | Description |
|-------|------|-------------|
| `Mode` | `string` | `"form"` (default) or `"url"` |
| `Message` | `string` | Text shown to the user |
| `RequestedSchema` | `map[string]any` | Form mode: a flat JSON Schema object (`type: object` with primitive `properties`) describing the answer |
| `URL` | `string` | URL mode: the page to open for sensitive, out-of-band interactions |

## ElicitationResult

| Field | Type | Description |
|-------|------|-------------|
| `Action` | `string` | `"accept"`, `"decline"` or `"cancel"` (`ElicitActionAccept` etc.) |
| `Content` | `map[string]any` | The submitted values; present only when the action is `accept` in form mode |

`result.Accepted()` is shorthand for `Action == "accept"`.

## Client Requirements

The client must declare elicitation support:

```json
{
  "capabilities": {
    "elicitation": {}
  }
}
```

{{< callout type="warning" >}}
Elicitation requires a client with a UI. Tools like curl cannot respond to elicitation requests.
{{< /callout >}}
