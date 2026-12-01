package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func TestPromptOverrideFiltersRegistrationPerServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tool_overrides.json")
	if err := os.WriteFile(path, []byte(`{"servers":{"sh":{"prompts":{"examples":{"enabled":false}}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadToolOverridesFromPath(path)
	if err != nil {
		t.Fatal(err)
	}
	overrides := mergeOverrideSets(&ToolOverrideSet{}, loaded)

	for _, tc := range []struct {
		server string
		count  int
	}{
		{"sh", 1},
		{"docs", 2},
	} {
		t.Run(tc.server, func(t *testing.T) {
			ctx := t.Context()
			upstream := server.NewMCPServer("upstream", "1")
			upstream.AddTool(mcp.NewTool("examples"), func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("tool stays available"), nil
			})
			for _, name := range []string{"examples", "help"} {
				upstream.AddPrompt(mcp.NewPrompt(name), func(_ context.Context, _ mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
					return mcp.NewGetPromptResult("", []mcp.PromptMessage{
						mcp.NewPromptMessage(mcp.RoleUser, mcp.NewTextContent(name)),
					}), nil
				})
			}
			downstream, err := client.NewInProcessClient(upstream)
			if err != nil {
				t.Fatal(err)
			}
			proxied := &Server{mcpServer: server.NewMCPServer("proxy", "1")}
			bridge := &Client{name: tc.server, client: downstream}
			if fragment := overrides.Servers[tc.server]; fragment != nil {
				bridge.promptOverrides = fragment.Prompts
			}
			if err := bridge.addToMCPServer(ctx, mcp.Implementation{Name: "probe"}, proxied); err != nil {
				t.Fatal(err)
			}
			if got := len(collectPrompts(map[string]*Server{tc.server: proxied})); got != tc.count {
				t.Fatalf("facade prompt count = %d, want %d", got, tc.count)
			}

			probe, err := client.NewInProcessClient(proxied.mcpServer)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := probe.Initialize(ctx, mcp.InitializeRequest{}); err != nil {
				t.Fatal(err)
			}
			tools, err := probe.ListTools(ctx, mcp.ListToolsRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if len(tools.Tools) != 1 || tools.Tools[0].Name != "examples" {
				t.Fatalf("same-named tool was not preserved: %v", tools.Tools)
			}
			for _, name := range []string{"examples", "help"} {
				var request mcp.GetPromptRequest
				request.Params.Name = name
				_, err := probe.GetPrompt(ctx, request)
				blocked := tc.server == "sh" && name == "examples"
				if blocked != (err != nil) {
					t.Fatalf("prompts/get %q: blocked = %t, error = %v", name, blocked, err)
				}
			}
		})
	}
}
