package main

import (
	"bytes"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestToolCatalogReusesWarmToolsButHonorsCurrentConfig(t *testing.T) {
	state := t.TempDir()
	cfg := &Config{McpServers: map[string]*MCPClientConfigV2{
		"alpha": {Command: "alpha"},
		"beta":  {Command: "beta"},
	}}
	cold := openToolCatalog(state, cfg, nil, nil)
	initial := cold.current.Load()
	cold.register("alpha", []mcp.Tool{mcp.NewTool("echo"), mcp.NewTool("hidden")})
	cold.register("beta", []mcp.Tool{mcp.NewTool("removed")})
	select {
	case <-initial.changed:
	default:
		t.Fatal("initial subscribers did not observe registration")
	}

	disabled := false
	overrides := &ToolOverrideSet{Servers: map[string]*toolOverrideFragment{
		"alpha": {Tools: map[string]*ToolOverrideConfig{"hidden": {Enabled: &disabled}}},
	}}
	delete(cfg.McpServers, "beta")
	warm := openToolCatalog(state, cfg, overrides, nil)
	before := warm.current.Load()
	if _, ok := before.names["echo"]; !ok || len(before.names) != 2 {
		t.Fatalf("wanted cached echo and built-in fetch alone, got %s", before.json)
	}

	warm.register("alpha", []mcp.Tool{mcp.NewTool("replacement")})
	after := warm.current.Load()
	if bytes.Equal(before.json, after.json) || len(after.names) != 2 {
		t.Fatalf("live catalog did not replace the cached listing: %s", after.json)
	}
	if _, ok := after.names["replacement"]; !ok {
		t.Fatalf("replacement missing from catalog: %s", after.json)
	}
	warm.register("alpha", []mcp.Tool{mcp.NewTool("replacement")})
	select {
	case <-after.changed:
		t.Fatal("identical refresh notified subscribers")
	default:
	}
}
