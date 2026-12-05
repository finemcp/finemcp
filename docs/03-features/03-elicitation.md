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
