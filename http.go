package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"
	"golang.org/x/sync/errgroup"
)

// ===== infra helpers =====

type MiddlewareFunc func(http.Handler) http.Handler

func chainMiddleware(h http.Handler, middlewares ...MiddlewareFunc) http.Handler {
	for _, mw := range middlewares {
		h = mw(h)
	}
	return h
}

func newAuthMiddleware(tokens []string) MiddlewareFunc {
	tokenSet := make(map[string]struct{}, len(tokens))
	for _, token := range tokens {
		tokenSet[token] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// allow internal re-entry from the facade
			if r.Header.Get("X-Proxy-Internal") == "1" {
				next.ServeHTTP(w, r)
				return
			}
			if len(tokens) != 0 {
				token := r.Header.Get("Authorization")
				token = strings.TrimSpace(strings.TrimPrefix(token, "Bearer "))
				if token == "" {
					http.Error(w, "Unauthorized", http.StatusUnauthorized)
					return
				}
				if _, ok := tokenSet[token]; !ok {
					http.Error(w, "Unauthorized", http.StatusUnauthorized)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

func loggerMiddleware(prefix string) MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.Printf("<%s> %s %s", prefix, r.Method, r.URL.Path)
			next.ServeHTTP(w, r)
		})
	}
}

func recoverMiddleware(prefix string) MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if err := recover(); err != nil {
					log.Printf("<%s> panic: %v", prefix, err)
					http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// build a clean route like "/base/name/" with trailing slash
func routeFor(basePath, name string) string {
	route := path.Join(basePath, name)
	if !strings.HasPrefix(route, "/") {
		route = "/" + route
	}
	if !strings.HasSuffix(route, "/") {
		route += "/"
	}
	return route
}

// capture-and-defer writer for internal mux re-entry
type responseRecorder struct {
	HeaderMap  http.Header
	Body       bytes.Buffer
	StatusCode int
}

func newResponseRecorder() *responseRecorder {
	return &responseRecorder{
		HeaderMap:  make(http.Header),
		StatusCode: http.StatusOK,
	}
}

func (rr *responseRecorder) Header() http.Header         { return rr.HeaderMap }
func (rr *responseRecorder) WriteHeader(statusCode int)  { rr.StatusCode = statusCode }
func (rr *responseRecorder) Write(b []byte) (int, error) { return rr.Body.Write(b) }
func (rr *responseRecorder) FlushTo(w http.ResponseWriter) {
	for k, vv := range rr.HeaderMap {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(rr.StatusCode)
	_, _ = w.Write(rr.Body.Bytes())
}

type readinessSnapshot struct {
	ReadyAt     time.Time
	ServerCount int
}

var readyState atomic.Pointer[readinessSnapshot]

// ===== SSE facade =====

func emitReadinessEvent(w http.ResponseWriter, flusher http.Flusher) bool {
	snapshot := readyState.Load()
	if snapshot == nil {
		return false
	}
	payload := map[string]any{
		"state":       "ready",
		"readyAt":     snapshot.ReadyAt.Format(time.RFC3339Nano),
		"serverCount": snapshot.ServerCount,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		log.Printf("<facade> failed to marshal readiness payload: %v", err)
		return false
	}
	fmt.Fprintf(w, "event: ready\ndata: %s\n\n", data)
	flusher.Flush()
	return true
}

func handleSSE(w http.ResponseWriter, r *http.Request, endpoint string, catalog *toolCatalog) {
	view := catalog.current.Load()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}

	// initial tick to open proxies
	_, _ = io.WriteString(w, ":\n\n")
	flusher.Flush()

	if endpoint != "" {
		if parsed, err := url.Parse(endpoint); err == nil {
			mountPath := parsed.Path
			if mountPath == "" {
				mountPath = "/mcp"
			}
			session := parsed.Query().Get("sessionId")
			if session == "" {
				session = parsed.Query().Get("session_id")
			}
			if session != "" {
				sessionHex := strings.ReplaceAll(session, "-", "")
				if mountPath == "" || mountPath[0] != '/' {
					mountPath = "/" + mountPath
				}
				endpointPath := fmt.Sprintf("%s?session_id=%s", mountPath, sessionHex)
				fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", endpointPath)
				flusher.Flush()
				goto endpointDone
			}
		}
		fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", endpoint)
		flusher.Flush()
	}

endpointDone:

	readyAnnounced := emitReadinessEvent(w, flusher)

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	var (
		readyTicker *time.Ticker
		readyChan   <-chan time.Time
	)
	if !readyAnnounced {
		readyTicker = time.NewTicker(1 * time.Second)
		readyChan = readyTicker.C
	}

	notify := r.Context().Done()
	for {
		select {
		case <-view.changed:
			view = catalog.current.Load()
			if _, err := io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-notify:
			if readyTicker != nil {
				readyTicker.Stop()
			}
			return
		case <-ticker.C:
			_, _ = io.WriteString(w, ":\n\n")
			flusher.Flush()
			if !readyAnnounced {
				if emitReadinessEvent(w, flusher) {
					readyAnnounced = true
					if readyTicker != nil {
						readyTicker.Stop()
						readyTicker = nil
						readyChan = nil
					}
				}
			}
		case <-readyChan:
			if emitReadinessEvent(w, flusher) {
				readyAnnounced = true
				if readyTicker != nil {
					readyTicker.Stop()
					readyTicker = nil
				}
				readyChan = nil
			}
		}
	}
}

// ===== JSON-RPC helpers =====

type jsonrpcRequest struct {
	JSONRPC   string          `json:"jsonrpc"`
	ID        any             `json:"id"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
}

type jsonrpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type jsonrpcResponse struct {
	JSONRPC string        `json:"jsonrpc"`
	ID      any           `json:"id"`
	Result  any           `json:"result,omitempty"`
	Error   *jsonrpcError `json:"error,omitempty"`
}

func rpcError(id any, code int, msg string) jsonrpcResponse {
	return jsonrpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &jsonrpcError{Code: code, Message: msg},
	}
}

func rpcOK(id any, result any) jsonrpcResponse {
	return jsonrpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	}
}

func buildManifestDocument(
	manifestCfg *ManifestConfig,
	baseURL *url.URL,
	r *http.Request,
	tools []map[string]any,
	prompts []mcp.Prompt,
	resources []mcp.Resource,
	templates []mcp.ResourceTemplate,
) map[string]any {
	if manifestCfg == nil {
		manifestCfg = &ManifestConfig{}
	}
	if baseURL == nil {
		baseURL = &url.URL{}
	}

	endpointPath := path.Join(baseURL.Path, "mcp")
	if !strings.HasPrefix(endpointPath, "/") {
		endpointPath = "/" + endpointPath
	}

	requestScheme := "https"
	if r != nil {
		if r.TLS == nil {
			requestScheme = "http"
			if baseURL.Scheme != "" {
				requestScheme = baseURL.Scheme
			}
		}
	} else if baseURL.Scheme != "" {
		requestScheme = baseURL.Scheme
	}

	requestHost := baseURL.Host
	if r != nil && r.Host != "" {
		requestHost = r.Host
	}

	endpointURL := (&url.URL{Scheme: requestScheme, Host: requestHost, Path: endpointPath}).String()

	resourceEntries := make([]any, 0, len(manifestCfg.Resources)+len(resources))
	for _, res := range manifestCfg.Resources {
		resourceEntries = append(resourceEntries, res)
	}
	for _, res := range resources {
		resourceEntries = append(resourceEntries, res)
	}

	payload := map[string]any{
		"protocolVersion": facadeProtocolVersion,
		"name":            manifestCfg.Name,
		"version":         manifestCfg.Version,
		"description":     manifestCfg.Description,
		"tools":           tools,
		"prompts":         prompts,
		"resources":       resourceEntries,
		"endpoint":        endpointPath,
		"endpointURL":     endpointURL,
	}
	if len(templates) > 0 {
		payload["resourceTemplates"] = templates
	}
	return payload
}

func manifestServerEntries(
	config *Config,
	manifestCfg *ManifestConfig,
	doc map[string]any,
) []map[string]any {
	name := resolveManifestServerName(config, manifestCfg)
	transport := resolveManifestTransport(config)
	endpointURL := resolveManifestEndpointURL(doc)
	version := resolveManifestVersion(config, manifestCfg, doc)
	return []map[string]any{
		{
			"name":      name,
			"transport": transport,
			"url":       endpointURL,
			"version":   version,
		},
	}
}

func resolveManifestServerName(config *Config, manifestCfg *ManifestConfig) string {
	if manifestCfg != nil {
		if name := strings.TrimSpace(manifestCfg.ServerName); name != "" {
			return name
		}
	}
	if config != nil && config.McpProxy != nil {
		if name := strings.TrimSpace(config.McpProxy.Name); name != "" {
			return name
		}
	}
	return "proxy"
}

func resolveManifestTransport(config *Config) string {
	if config != nil && config.McpProxy != nil && config.McpProxy.Type != "" {
		return string(config.McpProxy.Type)
	}
	return string(MCPServerTypeStreamable)
}

func resolveManifestEndpointURL(doc map[string]any) string {
	if doc != nil {
		if endpoint, ok := doc["endpointURL"].(string); ok && endpoint != "" {
			return endpoint
		}
	}
	return ""
}

func resolveManifestVersion(config *Config, manifestCfg *ManifestConfig, doc map[string]any) string {
	if manifestCfg != nil && strings.TrimSpace(manifestCfg.Version) != "" {
		return strings.TrimSpace(manifestCfg.Version)
	}
	if config != nil && config.McpProxy != nil && strings.TrimSpace(config.McpProxy.Version) != "" {
		return strings.TrimSpace(config.McpProxy.Version)
	}
	if doc != nil {
		if version, ok := doc["version"].(string); ok && strings.TrimSpace(version) != "" {
			return strings.TrimSpace(version)
		}
	}
	return ""
}

func toolsListHTTPHandler(catalog *toolCatalog) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"tools": catalog.current.Load().tools})
	}
}

func streamAliasHandler(mux *http.ServeMux, targetPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r2 := r.Clone(r.Context())
		r2.URL = &url.URL{Path: targetPath, RawQuery: r.URL.RawQuery}
		r2.RequestURI = ""
		mux.ServeHTTP(w, r2)
	}
}

func generatedAtValue(snapshot map[string]any) string {
	if snapshot == nil {
		return ""
	}
	if ts, ok := snapshot["generatedAt"].(string); ok {
		return ts
	}
	return ""
}

func toolCount(snapshot map[string]any) int {
	if snapshot == nil {
		return 0
	}
	tools := parseToolSlice(snapshot["tools"])
	return len(tools)
}

func handleNotification(w http.ResponseWriter, req *jsonrpcRequest) bool {
	if req == nil || req.ID != nil {
		return false
	}
	w.WriteHeader(http.StatusNoContent)
	return true
}

// ===== main HTTP server =====

func startHTTPServer(config *Config) error {
	baseURL, uErr := url.Parse(config.McpProxy.BaseURL)
	if uErr != nil {
		return uErr
	}

	stateDir, err := requireHomePath(stateHome(), stateHome())
	if err != nil {
		return fmt.Errorf("invalid STELAE_STATE_HOME: %w", err)
	}
	useIntendedCatalog := envEnabled("STELAE_USE_INTENDED_CATALOG")
	emitLiveCatalog := envEnabled("STELAE_EMIT_LIVE_CATALOG")
	liveHistoryCount := envInt("STELAE_LIVE_HISTORY_COUNT", 5)
	if liveHistoryCount < 0 {
		liveHistoryCount = 0
	}
	descriptorHistoryCount := envInt("STELAE_DESCRIPTOR_HISTORY_COUNT", 3)
	if descriptorHistoryCount < 0 {
		descriptorHistoryCount = 0
	}

	var (
		intendedCatalog *catalogFile
		liveState       liveSnapshotState
		diagMu          sync.RWMutex
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var eg errgroup.Group
	httpMux := http.NewServeMux()
	mcpPath := path.Join(baseURL.Path, "mcp")
	if !strings.HasPrefix(mcpPath, "/") {
		mcpPath = "/" + mcpPath
	}

	// all connected servers
	servers := make(map[string]*Server)
	var toolOverrides *ToolOverrideSet

	// catalog indexes (name/uri -> serverName) + readiness state
	var (
		indexMu       sync.RWMutex
		toolIndex     = make(map[string]string)
		promptIndex   = make(map[string]string)
		resourceIndex = make(map[string]string)
	)
	liveServers := func() map[string]*Server {
		indexMu.RLock()
		defer indexMu.RUnlock()
		return maps.Clone(servers)
	}

	// ---- manifest handler (single public endpoint) ----
	manifestCfg := config.Manifest
	if manifestCfg == nil {
		manifestCfg = &ManifestConfig{
			Name:        config.McpProxy.Name,
			Version:     config.McpProxy.Version,
			Description: "",
		}
	}
	if manifestCfg.ToolOverridesPath != "" {
		if guarded, err := resolveGuardedPath(manifestCfg.ToolOverridesPath); err != nil {
			log.Printf("<manifest> rejecting toolOverridesPath outside config/state home: %v", err)
			manifestCfg.ToolOverridesPath = ""
		} else {
			manifestCfg.ToolOverridesPath = guarded
		}
	}
	if manifestCfg.ToolSchemaStatusPath != "" {
		if guarded, err := resolveGuardedPath(manifestCfg.ToolSchemaStatusPath); err != nil {
			log.Printf("<manifest> rejecting toolSchemaStatusPath outside config/state home: %v", err)
			manifestCfg.ToolSchemaStatusPath = ""
		} else {
			manifestCfg.ToolSchemaStatusPath = guarded
		}
	}
	if len(manifestCfg.ToolOverrides) > 0 {
		toolOverrides = &ToolOverrideSet{
			ToolOverrides: copyToolOverrideMap(manifestCfg.ToolOverrides),
			Servers:       make(map[string]*toolOverrideFragment),
			Aliases:       make(map[string]string),
			Renamed:       make(map[string]string),
		}
		sanitizeToolOverrideSet(toolOverrides)
	}
	if manifestCfg.ToolOverridesPath != "" {
		if fileOverrides, err := loadToolOverridesFromPath(manifestCfg.ToolOverridesPath); err != nil {
			log.Printf("<manifest> failed to load tool overrides from %s: %v", manifestCfg.ToolOverridesPath, err)
		} else {
			toolOverrides = mergeOverrideSets(toolOverrides, fileOverrides)
		}
	}
	if toolOverrides != nil {
		for _, msg := range toolOverrides.Warnings {
			log.Printf("<manifest> %s", msg)
		}
	}
	if useIntendedCatalog {
		intendedPath, pathErr := requireHomePath(stateDir, filepath.Join(stateDir, "intended_catalog.json"))
		if pathErr != nil {
			log.Printf("<catalog> STELAE_USE_INTENDED_CATALOG=1 rejected intended catalog path: %v", pathErr)
		} else if loaded, loadErr := loadCatalogFile(intendedPath); loadErr != nil {
			log.Printf("<catalog> STELAE_USE_INTENDED_CATALOG=1 but failed to load %s: %v", intendedPath, loadErr)
		} else {
			intendedCatalog = loaded
			log.Printf("<catalog> using intended catalog %s (tools=%d)", intendedPath, len(loaded.ToolsByName))
		}
		if intendedCatalog == nil {
			log.Printf("<catalog> STELAE_USE_INTENDED_CATALOG=1 but intended catalog unavailable, using runtime overrides")
		}
	}

	catalog := openToolCatalog(stateDir, config, toolOverrides, intendedCatalog)
	httpMux.HandleFunc("/.well-known/mcp/manifest.json", func(w http.ResponseWriter, r *http.Request) {
		allPrompts := make([]mcp.Prompt, 0)
		allResources := make([]mcp.Resource, 0)
		allResourceTemplates := make([]mcp.ResourceTemplate, 0)

		for name, srv := range liveServers() {
			if !serverEnabled(toolOverrides, name) {
				continue
			}
			allPrompts = append(allPrompts, srv.prompts...)
			allResources = append(allResources, srv.resources...)
			allResourceTemplates = append(allResourceTemplates, srv.resourceTemplates...)
		}

		doc := buildManifestDocument(manifestCfg, baseURL, r, catalog.current.Load().tools, allPrompts, allResources, allResourceTemplates)
		doc["servers"] = manifestServerEntries(config, manifestCfg, doc)

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(doc)
	})

	toolsPath := path.Join(baseURL.Path, "tools/list")
	if !strings.HasPrefix(toolsPath, "/") {
		toolsPath = "/" + toolsPath
	}
	httpMux.HandleFunc(toolsPath, toolsListHTTPHandler(catalog))

	streamPath := path.Join(baseURL.Path, "stream")
	if !strings.HasPrefix(streamPath, "/") {
		streamPath = "/" + streamPath
	}
	httpMux.HandleFunc(streamPath, streamAliasHandler(httpMux, mcpPath))
	if emitLiveCatalog {
		diagPath := path.Join(baseURL.Path, "mcp", "diagnostics", "catalog")
		if !strings.HasPrefix(diagPath, "/") {
			diagPath = "/" + diagPath
		}
		httpMux.HandleFunc(diagPath, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
				return
			}
			diagMu.RLock()
			resp := map[string]any{
				"stateHome":              stateDir,
				"liveHistoryCount":       liveHistoryCount,
				"descriptorHistoryCount": descriptorHistoryCount,
				"emitLiveCatalog":        emitLiveCatalog,
				"useIntendedCatalog":     useIntendedCatalog,
			}
			if intendedCatalog != nil {
				entry := map[string]any{
					"path":      intendedCatalog.Path,
					"toolCount": len(intendedCatalog.ToolsByName),
				}
				if !intendedCatalog.GeneratedAt.IsZero() {
					entry["generatedAt"] = intendedCatalog.GeneratedAt.Format(time.RFC3339Nano)
				}
				resp["intendedCatalog"] = entry
			}
			if liveState.liveCatalog != nil {
				resp["liveCatalog"] = map[string]any{
					"path":        liveState.liveCatalogPath,
					"generatedAt": generatedAtValue(liveState.liveCatalog),
					"toolCount":   toolCount(liveState.liveCatalog),
				}
			}
			if liveState.liveDescriptors != nil {
				resp["liveDescriptors"] = map[string]any{
					"path":        liveState.liveDescriptorsPath,
					"generatedAt": generatedAtValue(liveState.liveDescriptors),
					"toolCount":   toolCount(liveState.liveDescriptors),
				}
			}
			status := http.StatusOK
			if liveState.liveCatalog == nil && liveState.liveDescriptors == nil {
				status = http.StatusAccepted
			}
			diagMu.RUnlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(resp)
		})
	}

	// ---- build servers and mount per-server handlers ----
	info := mcp.Implementation{Name: config.McpProxy.Name}

	for name, clientConfig := range config.McpServers {
		connect := func() error {
			log.Printf("<%s> Connecting", name)
			server, err := newMCPServer(name, config.McpProxy, clientConfig)
			if err != nil {
				return err
			}
			processCtx, cancelProcess := context.WithCancel(ctx)
			mcpClient, err := newMCPClient(processCtx, name, clientConfig)
			if err != nil {
				cancelProcess()
				return err
			}
			if toolOverrides != nil {
				if fragment := toolOverrides.Servers[name]; fragment != nil {
					mcpClient.promptOverrides = fragment.Prompts
				}
			}
			// SSE keeps the context passed to Start; cancel only on an actual timeout.
			startupTimer := time.AfterFunc(5*time.Second, cancelProcess)
			err = mcpClient.addToMCPServer(processCtx, info, server)
			if !startupTimer.Stop() {
				err = context.DeadlineExceeded
			}
			if err != nil {
				cancelProcess()
				go closeDownstream(name, mcpClient)
				return err
			}
			go func() {
				<-processCtx.Done()
				cancelProcess()
				closeDownstream(name, mcpClient)
			}()
			if mcpClient.needPing {
				go mcpClient.startPingTask(processCtx)
			}
			log.Printf("<%s> Connected", name)

			// add route for this server
			mws := []MiddlewareFunc{recoverMiddleware(name)}
			if clientConfig.Options.LogEnabled.OrElse(false) {
				mws = append(mws, loggerMiddleware(name))
			}
			if len(clientConfig.Options.AuthTokens) > 0 {
				mws = append(mws, newAuthMiddleware(clientConfig.Options.AuthTokens))
			}
			mcpRoute := routeFor(baseURL.Path, name)
			log.Printf("<%s> Handling requests at %s", name, mcpRoute)
			httpMux.Handle(mcpRoute, chainMiddleware(server.handler, mws...))

			// index catalog entries for this server
			indexMu.Lock()
			servers[name] = server
			toolIndex = indexLiveTools(servers, toolOverrides)
			for _, p := range server.prompts {
				promptIndex[p.Name] = name
			}
			for _, res := range server.resources {
				resourceIndex[res.URI] = name
			}
			indexMu.Unlock()
			catalog.register(name, server.tools)
			mcpClient.watchToolChanges(processCtx, func(tools []mcp.Tool) {
				next := *server
				mcpClient.setTools(&next, tools)
				indexMu.Lock()
				servers[name] = &next
				toolIndex = indexLiveTools(servers, toolOverrides)
				indexMu.Unlock()
				catalog.register(name, tools)
			})
			return nil
		}
		eg.Go(func() error {
			if err := connect(); err != nil {
				log.Printf("<%s> Failed to add client to server: %v", name, err)
				if clientConfig.Options.PanicIfInvalid.OrElse(false) {
					return err
				}
				go retryDownstream(ctx, name, connect)
			}
			return nil
		})
	}

	// mark ready once all client goroutines return (success or tolerated failure)
	go func() {
		if err := eg.Wait(); err != nil {
			log.Fatalf("Failed to initialize clients: %v", err)
		}
		log.Printf("All initial downstream attempts settled")
		snapshot := &readinessSnapshot{
			ReadyAt:     time.Now().UTC(),
			ServerCount: len(liveServers()),
		}
		readyState.Store(snapshot)
		log.Printf("<facade> Ready: downstream servers=%d readyAt=%s", snapshot.ServerCount, snapshot.ReadyAt.Format(time.RFC3339Nano))

		if emitLiveCatalog {
			servers := liveServers()
			now := time.Now().UTC()
			liveCatalogSnapshot := buildLiveCatalogSnapshot(config, servers, catalog.current.Load(), now)
			if path, err := writeSnapshotWithHistory(stateDir, filepath.Join(stateDir, "live_catalog.json"), liveCatalogSnapshot, liveHistoryCount, now); err != nil {
				log.Printf("<catalog> failed to write live catalog snapshot: %v", err)
			} else {
				diagMu.Lock()
				liveState.liveCatalog = liveCatalogSnapshot
				liveState.liveCatalogPath = path
				diagMu.Unlock()
				log.Printf("<catalog> wrote live catalog snapshot to %s", path)
			}

			descriptorSnapshot := buildLiveDescriptorSnapshot(servers, now)
			if path, err := writeSnapshotWithHistory(stateDir, filepath.Join(stateDir, "live_descriptors.json"), descriptorSnapshot, descriptorHistoryCount, now); err != nil {
				log.Printf("<catalog> failed to write live descriptors snapshot: %v", err)
			} else {
				diagMu.Lock()
				liveState.liveDescriptors = descriptorSnapshot
				liveState.liveDescriptorsPath = path
				diagMu.Unlock()
				log.Printf("<catalog> wrote live descriptors snapshot to %s", path)
			}
		}
	}()

	// helper: try multiple internal POST targets for a server and return the first 2xx
	tryDispatch := func(serverName string, body []byte, r *http.Request, rr *responseRecorder) (chosen string, status int) {
		base := routeFor(baseURL.Path, serverName)
		paths := []string{
			path.Join(base, "mcp"),
			base,                          // "/<name>/"
			strings.TrimSuffix(base, "/"), // "/<name>"
			path.Join(base, "message"),
			path.Join(base, "messages"),
			path.Join(base, "send"),
			path.Join(base, "rpc"),
			path.Join(base, "jsonrpc"),
		}
		for _, p := range paths {
			ctxTimeout, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer cancel()
			r2 := r.Clone(ctxTimeout)
			r2.Method = http.MethodPost
			r2.URL = &url.URL{Path: p}
			r2.RequestURI = ""
			r2.Body = io.NopCloser(bytes.NewReader(body))
			r2.Header = r.Header.Clone()
			r2.Header.Set("X-Proxy-Internal", "1") // <— add this line
			if r2.Header.Get("Content-Type") == "" {
				r2.Header.Set("Content-Type", "application/json")
			}

			tmp := newResponseRecorder()
			httpMux.ServeHTTP(tmp, r2)
			if tmp.StatusCode >= 200 && tmp.StatusCode <= 204 {
				*rr = *tmp
				return p, tmp.StatusCode
			}
		}
		// none matched; surface the best info from the last attempt
		last := paths[len(paths)-1]
		return last, http.StatusNotFound
	}

	// ---- /mcp facade ----
	httpMux.HandleFunc(mcpPath, func(w http.ResponseWriter, r *http.Request) {
		log.Printf("<facade> %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Connection", "keep-alive")
			w.Header().Set("X-Accel-Buffering", "no")
			w.Header().Set("mcp-session-id", uuid.New().String())
			w.WriteHeader(http.StatusOK)
			log.Printf("<facade> %s %s?%s -> %d", r.Method, r.URL.Path, r.URL.RawQuery, http.StatusOK)
			return

		case http.MethodGet:
			publicEndpoint := baseURL.ResolveReference(&url.URL{Path: path.Join(baseURL.Path, "mcp")})
			sessionID := uuid.New().String()
			messageEndpoint := fmt.Sprintf("%s?sessionId=%s", publicEndpoint.String(), sessionID)
			w.Header().Set("mcp-session-id", sessionID)
			log.Printf("<facade> SSE session=%s endpoint=%s", sessionID, messageEndpoint)
			handleSSE(w, r, messageEndpoint, catalog)
			log.Printf("<facade> %s %s?%s -> %d", r.Method, r.URL.Path, r.URL.RawQuery, http.StatusOK)
			return

		case http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if len(body) == 0 {
				body = []byte(`{}`)
			}

			// if batch, politely decline (facade can add later)
			if len(body) > 0 && (body[0] == '[') {
				var batch []jsonrpcRequest
				if err := json.Unmarshal(body, &batch); err != nil {
					http.Error(w, "Bad Request", http.StatusBadRequest)
					log.Printf("<facade> %s %s?%s invalid batch: %v", r.Method, r.URL.Path, r.URL.RawQuery, err)
					return
				}
				out := make([]jsonrpcResponse, 0, len(batch))
				for _, req := range batch {
					out = append(out, rpcError(req.ID, -32601, "Batch not supported by facade"))
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(out)
				log.Printf("<facade> %s %s?%s batch -> %d", r.Method, r.URL.Path, r.URL.RawQuery, http.StatusOK)
				return
			}

			var req jsonrpcRequest
			if err := json.Unmarshal(body, &req); err != nil {
				http.Error(w, "Bad Request", http.StatusBadRequest)
				log.Printf("<facade> %s %s?%s invalid json: %v", r.Method, r.URL.Path, r.URL.RawQuery, err)
				return
			}

			if handleNotification(w, &req) {
				log.Printf("<facade> notification %s", req.Method)
				return
			}

			switch req.Method {
			case "events/list", "events/subscribe", "events/unsubscribe":
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-store")
				_ = json.NewEncoder(w).Encode(runEventsCommand(r.Context(), config.McpProxy.EventsCommand, req))
				return

			case "initialize":
				result := initializeResult(config, liveServers(), catalog.current.Load().tools)
				if config.McpProxy.EventsCommand != nil {
					if caps, ok := result["capabilities"].(map[string]any); ok {
						caps["events"] = map[string]any{}
					}
					var init struct {
						ProtocolVersion string `json:"protocolVersion"`
					}
					if json.Unmarshal(req.Params, &init) == nil {
						switch init.ProtocolVersion {
						case "2025-03-26", "2025-06-18", "2025-11-25":
							result["protocolVersion"] = init.ProtocolVersion
						}
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(rpcOK(req.ID, result))
				return

			case "tools/list":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(rpcOK(req.ID, map[string]any{"tools": catalog.current.Load().tools}))
				return

			case "prompts/list":
				items := collectPrompts(liveServers())
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(rpcOK(req.ID, map[string]any{"prompts": items}))
				return

			case "prompts/get":
				var p struct {
					Name      string         `json:"name"`
					Arguments map[string]any `json:"arguments,omitempty"`
				}
				if len(req.Params) > 0 {
					_ = json.Unmarshal(req.Params, &p)
				}
				if p.Name == "" {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(rpcError(req.ID, -32602, "Missing prompt name"))
					return
				}
				indexMu.RLock()
				serverName, ok := promptIndex[p.Name]
				indexMu.RUnlock()
				if !ok {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(rpcError(req.ID, -32601, "Unknown prompt: "+p.Name))
					log.Printf("<facade> prompts/get unknown prompt=%s", p.Name)
					return
				}
				rr := newResponseRecorder()
				chosen, status := tryDispatch(serverName, body, r, rr)
				w.Header().Set("X-Proxy-Dispatched-Server", serverName)
				w.Header().Set("X-Proxy-Internal-Path", chosen)
				w.Header().Set("X-Proxy-Internal-Status", http.StatusText(status))
				if status >= 200 && status <= 204 {
					rr.FlushTo(w)
					log.Printf("<facade> prompts/get prompt=%s server=%s path=%s status=%d", p.Name, serverName, chosen, status)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(rpcError(req.ID, -32004, "Upstream rejected all candidate endpoints for server "+serverName))
				log.Printf("<facade> prompts/get failed prompt=%s server=%s path=%s status=%d", p.Name, serverName, chosen, status)
				return

			case "resources/list":
				items := collectResources(liveServers())
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(rpcOK(req.ID, map[string]any{"resources": items}))
				return

			case "resources/read":
				var p struct {
					URI string `json:"uri"`
				}
				if len(req.Params) > 0 {
					_ = json.Unmarshal(req.Params, &p)
				}
				if p.URI == "" {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(rpcError(req.ID, -32602, "Missing resource uri"))
					return
				}
				indexMu.RLock()
				serverName, ok := resourceIndex[p.URI]
				indexMu.RUnlock()
				if !ok {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(rpcError(req.ID, -32601, "Unknown resource: "+p.URI))
					log.Printf("<facade> resources/read unknown uri=%s", p.URI)
					return
				}
				rr := newResponseRecorder()
				chosen, status := tryDispatch(serverName, body, r, rr)
				w.Header().Set("X-Proxy-Dispatched-Server", serverName)
				w.Header().Set("X-Proxy-Internal-Path", chosen)
				w.Header().Set("X-Proxy-Internal-Status", http.StatusText(status))
				if status >= 200 && status <= 204 {
					rr.FlushTo(w)
					log.Printf("<facade> resources/read uri=%s server=%s path=%s status=%d", p.URI, serverName, chosen, status)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(rpcError(req.ID, -32004, "Upstream rejected all candidate endpoints for server "+serverName))
				log.Printf("<facade> resources/read failed uri=%s server=%s path=%s status=%d", p.URI, serverName, chosen, status)
				return

			case "resources/templates/list":
				items := collectResourceTemplates(liveServers())
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(rpcOK(req.ID, map[string]any{"resourceTemplates": items}))
				return

			case "ping":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(rpcOK(req.ID, map[string]any{}))
				return

			case "tools/call":
				var p struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
					Stream    bool            `json:"stream,omitempty"`
				}
				if len(req.Params) > 0 {
					_ = json.Unmarshal(req.Params, &p)
				}
				if p.Name == "" {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(rpcError(req.ID, -32602, "Missing tool name"))
					return
				}

				incomingName := p.Name
				if toolOverrides != nil {
					if original, ok := toolOverrides.OriginalForAlias(p.Name); ok {
						p.Name = original
					}
				}

				if p.Name == facadeFetchToolName {
					var fetchArgs struct {
						ID string `json:"id"`
					}
					if len(p.Arguments) > 0 {
						_ = json.Unmarshal(p.Arguments, &fetchArgs)
					}
					if fetchArgs.ID == "" {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(rpcError(req.ID, -32602, "Missing fetch id"))
						return
					}
					if payload, ok := buildFacadeFetchPayload(fetchArgs.ID); ok {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(rpcOK(req.ID, payload))
						log.Printf("<facade> tools/call fetch (static) id=%q", fetchArgs.ID)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(rpcError(req.ID, -32005, "Unknown fetch id"))
					log.Printf("<facade> tools/call fetch unknown id=%s", fetchArgs.ID)
					return
				}

				indexMu.RLock()
				serverName, ok := toolIndex[p.Name]
				indexMu.RUnlock()
				if !ok {
					w.Header().Set("Content-Type", "application/json")
					if _, cached := catalog.current.Load().names[incomingName]; cached {
						_ = json.NewEncoder(w).Encode(rpcError(req.ID, -32004, "Tool backend unavailable: "+incomingName))
					} else {
						_ = json.NewEncoder(w).Encode(rpcError(req.ID, -32601, "Unknown tool: "+incomingName))
					}
					return
				}

				// forward to the server using adaptive path candidates
				rr := newResponseRecorder()
				chosen, status := tryDispatch(serverName, body, r, rr)

				w.Header().Set("X-Proxy-Dispatched-Server", serverName)
				w.Header().Set("X-Proxy-Internal-Path", chosen)
				w.Header().Set("X-Proxy-Internal-Status", http.StatusText(status))

				if status >= 200 && status <= 204 {
					// Adapt call result if needed
					var payload map[string]any
					if err := json.Unmarshal(rr.Body.Bytes(), &payload); err == nil {
						if _, ok := payload["result"].(map[string]any); ok {
							if modified, used, schema, err := adaptCallResult(serverName, incomingName, toolOverrides, manifestCfg, payload); err == nil {
								if modified {
									// persist overrides when schema chosen differs
									_ = writeServerToolOutputSchema(manifestCfg.ToolOverridesPath, serverName, incomingName, schema)
								}
								// write adapted response
								w.Header().Set("Content-Type", "application/json")
								_ = json.NewEncoder(w).Encode(payload)
								log.Printf("<facade> tools/call tool=%s server=%s path=%s status=%d adapter=%s", incomingName, serverName, chosen, status, used)
								return
							}
						}
					}
					// Fallback: flush upstream as-is
					rr.FlushTo(w)
					log.Printf("<facade> tools/call tool=%s server=%s path=%s status=%d", incomingName, serverName, chosen, status)
					return
				}

				// none succeeded: protocol-level error rather than transport 404
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(rpcError(req.ID, -32004, "Upstream rejected all candidate endpoints for server "+serverName))
				log.Printf("<facade> tools/call failed tool=%s server=%s path=%s status=%d", p.Name, serverName, chosen, status)
				return

			default:
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(rpcError(req.ID, -32601, "Method not found"))
				log.Printf("<facade> unsupported method=%s", req.Method)
				return
			}

		case http.MethodOptions:
			w.Header().Set("Allow", "GET, HEAD, POST, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return

		default:
			w.Header().Set("Allow", "GET, HEAD, POST, OPTIONS")
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			log.Printf("<facade> %s %s?%s -> %d", r.Method, r.URL.Path, r.URL.RawQuery, http.StatusMethodNotAllowed)
			return
		}
	})

	// ---- start & shutdown ----
	httpServer := &http.Server{
		Addr:    config.McpProxy.Addr,
		Handler: httpMux,
	}

	go func() {
		log.Printf("Starting %s server", config.McpProxy.Type)
		log.Printf("%s server listening on %s", config.McpProxy.Type, config.McpProxy.Addr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("ListenAndServe: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Println("Shutdown signal received")

	shutdownCtx, cancelShutdown := context.WithTimeout(ctx, 5*time.Second)
	defer cancelShutdown()
	if err := httpServer.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
