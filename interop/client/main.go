// Command client drives a finemcp client against another SDK's server over
// Streamable HTTP at MCP 2026-07-28. Used by interop/run.sh with the Python SDK.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/finemcp/finemcp"
	"github.com/finemcp/finemcp/client"
	"github.com/finemcp/finemcp/client/transport/streamable"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	c, err := client.New(streamable.New(streamable.Config{URL: os.Args[1]}), client.Options{
		ProtocolVersion: "2026-07-28",
		// The server asks for confirmation by returning input_required.
		ElicitationHandler: func(_ context.Context, p finemcp.ElicitationParams) (*finemcp.ElicitationResult, error) {
			if p.Message != "Proceed?" {
				return nil, fmt.Errorf("unexpected elicitation %q", p.Message)
			}
			return &finemcp.ElicitationResult{Action: finemcp.ElicitActionAccept, Content: map[string]any{"proceed": true}}, nil
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	init, err := c.Initialize(ctx)
	if err != nil {
		log.Fatalf("initialize: %v", err)
	}
	if init.ProtocolVersion != "2026-07-28" {
		log.Fatalf("negotiated %q, want 2026-07-28 (fell back to the handshake?)", init.ProtocolVersion)
	}
	fmt.Println("server:", init.ServerInfo.Name, init.ProtocolVersion)

	tools, err := c.ListTools(ctx, finemcp.ListParams{})
	if err != nil {
		log.Fatalf("tools/list: %v", err)
	}
	if len(tools.Tools) != 2 {
		log.Fatalf("unexpected tools: %+v", tools.Tools)
	}
	for _, region := range []string{"eu-west", "ünïcode", " padded "} {
		args, _ := json.Marshal(map[string]any{"text": "hi", "region": region})
		res, err := c.CallTool(ctx, finemcp.CallToolParams{Name: "echo", Arguments: args})
		if err != nil {
			log.Fatalf("echo(%q): %v", region, err)
		}
		got := fmt.Sprint(res.Content[0])
		if res.IsError || !strings.Contains(got, region+":hi") {
			log.Fatalf("echo(%q) = %+v", region, res)
		}
		fmt.Printf("echo(%q) ok\n", region)
	}
	res, err := c.CallTool(ctx, finemcp.CallToolParams{Name: "confirm"})
	if err != nil {
		log.Fatalf("confirm: %v", err)
	}
	if res.IsError || !strings.Contains(fmt.Sprint(res.Content[0]), "confirmed") {
		log.Fatalf("confirm = %+v", res)
	}
	fmt.Println("confirm ok")

	sub, err := c.Listen(ctx, finemcp.SubscriptionFilter{ToolsListChanged: true})
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	if !sub.Agreed.ToolsListChanged {
		log.Fatalf("listen: server did not agree to toolsListChanged: %+v", sub.Agreed)
	}
	if err := sub.Close(); err != nil {
		log.Fatalf("listen close: %v", err)
	}
	fmt.Println("listen ok")
	fmt.Println("OK")
}
