package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

type facadeDispatcher struct {
	basePath string
	clients  map[string]*MCPClientConfigV2
	handler  http.Handler
}

func (d facadeDispatcher) dispatch(serverName string, body []byte, request *http.Request, receipt *responseRecorder) (string, int) {
	timeout := 30 * time.Second
	if client := d.clients[serverName]; client != nil && client.Options != nil && client.Options.DispatchTimeoutSeconds > 0 {
		timeout = time.Duration(client.Options.DispatchTimeoutSeconds) * time.Second
	}
	ctx, cancel := context.WithTimeout(request.Context(), timeout)
	defer cancel()

	base := routeFor(d.basePath, serverName)
	paths := []string{
		path.Join(base, "mcp"), base, strings.TrimSuffix(base, "/"),
		path.Join(base, "message"), path.Join(base, "messages"),
		path.Join(base, "send"), path.Join(base, "rpc"), path.Join(base, "jsonrpc"),
	}
	for _, candidate := range paths {
		internal := request.Clone(ctx)
		internal.Method = http.MethodPost
		internal.URL = &url.URL{Path: candidate}
		internal.RequestURI = ""
		internal.Body = io.NopCloser(bytes.NewReader(body))
		internal.Header.Set("X-Proxy-Internal", "1")
		if internal.Header.Get("Content-Type") == "" {
			internal.Header.Set("Content-Type", "application/json")
		}
		response := newResponseRecorder()
		d.handler.ServeHTTP(response, internal)
		if ctx.Err() != nil {
			return candidate, http.StatusGatewayTimeout
		}
		if response.StatusCode >= http.StatusOK && response.StatusCode <= http.StatusNoContent {
			*receipt = *response
			return candidate, response.StatusCode
		}
	}
	return paths[len(paths)-1], http.StatusNotFound
}
