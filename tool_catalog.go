package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// A cached descriptor is never a dispatch route. Only a successful live
// registration creates a route, including when a cache is present at startup.
type cachedToolServer struct {
	Identity string     `json:"identity"`
	Tools    []mcp.Tool `json:"tools"`
}

type toolCatalogView struct {
	tools   []map[string]any
	json    []byte
	names   map[string]struct{}
	changed chan struct{}
}

type toolCatalog struct {
	mu        sync.Mutex
	current   atomic.Pointer[toolCatalogView]
	file      string
	keys      map[string]string
	cached    map[string]cachedToolServer
	overrides *ToolOverrideSet
	intended  *catalogFile
}

func openToolCatalog(state string, config *Config, overrides *ToolOverrideSet, intended *catalogFile) *toolCatalog {
	c := &toolCatalog{
		file: filepath.Join(state, "tool_catalog_cache.json"),
		keys: make(map[string]string), cached: make(map[string]cachedToolServer),
		overrides: overrides, intended: intended,
	}
	var stored map[string]cachedToolServer
	if data, err := os.ReadFile(c.file); err == nil {
		if err := json.Unmarshal(data, &stored); err != nil {
			log.Printf("<catalog> ignoring invalid tool cache: %v", err)
			stored = nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		log.Printf("<catalog> could not read tool cache: %v", err)
	}
	for name, downstream := range config.McpServers {
		key := hashSchema(map[string]any{"downstream": downstream, "version": 1})
		c.keys[name] = key
		if entry, ok := stored[name]; ok && key != "" && entry.Identity == key {
			c.cached[name] = entry
		}
	}
	c.publish()
	return c
}

func (c *toolCatalog) publish() {
	servers := make(map[string]*Server, len(c.cached))
	for name, entry := range c.cached {
		servers[name] = &Server{tools: entry.Tools}
	}
	tools := collectTools(servers, c.overrides, c.intended)
	data, err := json.Marshal(tools)
	if err != nil {
		log.Printf("<catalog> cannot encode tool catalog: %v", err)
		return
	}
	old := c.current.Load()
	if old != nil && bytes.Equal(old.json, data) {
		return
	}
	names := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		if name, ok := tool["name"].(string); ok {
			names[name] = struct{}{}
		}
	}
	c.current.Store(&toolCatalogView{tools: tools, json: data, names: names, changed: make(chan struct{})})
	if old != nil {
		close(old.changed)
	}
}

func (c *toolCatalog) register(name string, tools []mcp.Tool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cached[name] = cachedToolServer{Identity: c.keys[name], Tools: tools}
	c.publish()
	if _, err := writeSnapshotWithHistory(filepath.Dir(c.file), c.file, c.cached, 0, time.Time{}); err != nil {
		log.Printf("<catalog> could not save tool cache: %v", err)
	}
}

func indexLiveTools(servers map[string]*Server, overrides *ToolOverrideSet) map[string]string {
	index := make(map[string]string)
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		for _, tool := range servers[name].tools {
			if _, exists := index[tool.Name]; exists {
				continue
			}
			index[tool.Name] = name
			if alias, ok := overrides.AliasForTool(tool.Name); ok {
				index[alias] = name
			}
		}
	}
	return index
}
