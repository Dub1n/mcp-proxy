package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	nethttp "net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/TBXark/optional-go"
	"github.com/go-sphere/confstore"
	"github.com/go-sphere/confstore/codec"
	"github.com/go-sphere/confstore/provider"
	"github.com/go-sphere/confstore/provider/file"
	"github.com/go-sphere/confstore/provider/http"
)

type StdioMCPClientConfig struct {
	Command string            `json:"command"`
	Env     map[string]string `json:"env"`
	Args    []string          `json:"args"`
}

type SSEMCPClientConfig struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
}

type StreamableMCPClientConfig struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Timeout time.Duration     `json:"timeout"`
}

type MCPClientType string

const (
	MCPClientTypeStdio      MCPClientType = "stdio"
	MCPClientTypeSSE        MCPClientType = "sse"
	MCPClientTypeStreamable MCPClientType = "streamable-http"
)

type MCPServerType string

const (
	MCPServerTypeSSE        MCPServerType = "sse"
	MCPServerTypeStreamable MCPServerType = "streamable-http"
)

// ---- V2 ----

type ToolFilterMode string

const (
	ToolFilterModeAllow ToolFilterMode = "allow"
	ToolFilterModeBlock ToolFilterMode = "block"
)

type ToolFilterConfig struct {
	Mode ToolFilterMode `json:"mode,omitempty"`
	List []string       `json:"list,omitempty"`
}

type OptionsV2 struct {
	PanicIfInvalid         optional.Field[bool] `json:"panicIfInvalid,omitempty"`
	LogEnabled             optional.Field[bool] `json:"logEnabled,omitempty"`
	AuthTokens             []string             `json:"authTokens,omitempty"`
	ToolFilter             *ToolFilterConfig    `json:"toolFilter,omitempty"`
	DispatchTimeoutSeconds int                  `json:"dispatchTimeoutSeconds,omitempty"`
}

type ManifestConfig struct {
	Name              string                         `json:"name"`
	Version           string                         `json:"version"`
	Description       string                         `json:"description,omitempty"`
	PublicBaseURL     string                         `json:"publicBaseURL,omitempty"`
	LocalBaseURL      string                         `json:"localBaseURL,omitempty"`
	SSEEndpoint       string                         `json:"sseEndpoint"`
	ServerName        string                         `json:"serverName,omitempty"`
	Resources         []interface{}                  `json:"resources,omitempty"`
	ToolOverrides     map[string]*ToolOverrideConfig `json:"toolOverrides,omitempty"`
	ToolOverridesPath string                         `json:"toolOverridesPath,omitempty"`
	ToolSchemaStatusPath string                      `json:"toolSchemaStatusPath,omitempty"`
}

type ToolOverrideConfig struct {
	Annotations  *AnnotationOverrideConfig `json:"annotations,omitempty"`
	Description  *string                   `json:"description,omitempty"`
	Name         *string                   `json:"name,omitempty"`
	Enabled      *bool                     `json:"enabled,omitempty"`
	InputSchema  map[string]any            `json:"inputSchema,omitempty"`
	OutputSchema map[string]any            `json:"outputSchema,omitempty"`
}

type AnnotationOverrideConfig struct {
	Title           *string `json:"title,omitempty"`
	ReadOnlyHint    *bool   `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool   `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool   `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool   `json:"openWorldHint,omitempty"`
}

type MCPProxyConfigV2 struct {
	BaseURL       string                `json:"baseURL"`
	Addr          string                `json:"addr"`
	Name          string                `json:"name"`
	Version       string                `json:"version"`
	Type          MCPServerType         `json:"type,omitempty"`
	Options       *OptionsV2            `json:"options,omitempty"`
	EventsCommand *StdioMCPClientConfig `json:"eventsCommand,omitempty"`
}

type MCPClientConfigV2 struct {
	TransportType MCPClientType `json:"transportType,omitempty"`

	// Stdio
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`

	// SSE or Streamable HTTP
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Timeout time.Duration     `json:"timeout,omitempty"`

	Options *OptionsV2 `json:"options,omitempty"`
}

func parseMCPClientConfigV2(conf *MCPClientConfigV2) (any, error) {
	if conf.Command != "" || conf.TransportType == MCPClientTypeStdio {
		if conf.Command == "" {
			return nil, errors.New("command is required for stdio transport")
		}
		return &StdioMCPClientConfig{
			Command: conf.Command,
			Env:     conf.Env,
			Args:    conf.Args,
		}, nil
	}
	if conf.URL != "" {
		if conf.TransportType == MCPClientTypeStreamable {
			return &StreamableMCPClientConfig{
				URL:     conf.URL,
				Headers: conf.Headers,
				Timeout: conf.Timeout,
			}, nil
		} else {
			return &SSEMCPClientConfig{
				URL:     conf.URL,
				Headers: conf.Headers,
			}, nil
		}
	}
	return nil, errors.New("invalid server type")
}

// ---- Config ----

type Config struct {
	McpProxy   *MCPProxyConfigV2             `json:"mcpProxy"`
	Manifest   *ManifestConfig               `json:"manifest"`
	McpServers map[string]*MCPClientConfigV2 `json:"mcpServers"`
}

type FullConfig struct {
	DeprecatedServerV1  *MCPProxyConfigV1             `json:"server"`
	DeprecatedClientsV1 map[string]*MCPClientConfigV1 `json:"clients"`

	McpProxy   *MCPProxyConfigV2             `json:"mcpProxy"`
	Manifest   *ManifestConfig               `json:"manifest"`
	McpServers map[string]*MCPClientConfigV2 `json:"mcpServers"`
}

func newConfProvider(path string, insecure, expandEnv bool, httpHeaders string, httpTimeout int) (provider.Provider, error) {
	if http.IsRemoteURL(path) {
		var opts []http.Option
		httpClient := nethttp.DefaultClient
		if insecure {
			transport := nethttp.DefaultTransport.(*nethttp.Transport).Clone()
			transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
			httpClient = &nethttp.Client{Transport: transport}
		}
		if httpTimeout > 0 {
			httpClient.Timeout = time.Duration(httpTimeout) * time.Second
		}
		opts = append(opts, http.WithClient(httpClient))
		if httpHeaders != "" {
			// format: 'Key1:Value1;Key2:Value2'
			headers := make(nethttp.Header)
			for _, kv := range strings.Split(httpHeaders, ";") {
				parts := strings.SplitN(kv, ":", 2)
				if len(parts) == 2 {
					key := strings.TrimSpace(parts[0])
					value := strings.TrimSpace(parts[1])
					if key != "" && value != "" {
						headers.Add(key, value)
					}
				}
			}
		}
		pro := http.New(path, opts...)
		if expandEnv {
			return provider.NewExpandEnv(pro), nil
		} else {
			return pro, nil
		}
	}
	if file.IsLocalPath(path) {
		if expandEnv {
			return provider.NewExpandEnv(file.New(path, file.WithExpandEnv())), nil
		} else {
			return file.New(path), nil
		}
	}
	return nil, errors.New("unsupported config path")
}

func load(path string, insecure, expandEnv bool, httpHeaders string, httpTimeout int) (*Config, error) {
	pro, err := newConfProvider(path, insecure, expandEnv, httpHeaders, httpTimeout)
	if err != nil {
		return nil, err
	}
	conf, err := confstore.Load[FullConfig](pro, codec.JsonCodec())
	if err != nil {
		return nil, err
	}
	adaptMCPClientConfigV1ToV2(conf)

	if conf.McpProxy == nil {
		return nil, errors.New("mcpProxy is required")
	}
	if events := conf.McpProxy.EventsCommand; events != nil && !filepath.IsAbs(events.Command) {
		return nil, errors.New("eventsCommand requires an absolute executable path")
	}
	if conf.McpProxy.Options == nil {
		conf.McpProxy.Options = &OptionsV2{}
	}
	for name, clientConfig := range conf.McpServers {
		if clientConfig.Options == nil {
			clientConfig.Options = &OptionsV2{}
		}
		if seconds := clientConfig.Options.DispatchTimeoutSeconds; seconds < 0 || seconds > 120 {
			return nil, fmt.Errorf("invalid dispatchTimeoutSeconds for %s: expected 0 to 120", name)
		}
		if clientConfig.Options.AuthTokens == nil {
			clientConfig.Options.AuthTokens = conf.McpProxy.Options.AuthTokens
		}
		if !clientConfig.Options.PanicIfInvalid.Present() {
			clientConfig.Options.PanicIfInvalid = conf.McpProxy.Options.PanicIfInvalid
		}
		if !clientConfig.Options.LogEnabled.Present() {
			clientConfig.Options.LogEnabled = conf.McpProxy.Options.LogEnabled
		}
	}

	if conf.McpProxy.Type == "" {
		conf.McpProxy.Type = MCPServerTypeSSE // default to SSE
	}

	if conf.Manifest == nil {
		log.Printf("<manifest> no manifest configuration found in config file")
	}

	return &Config{
		McpProxy:   conf.McpProxy,
		Manifest:   conf.Manifest,
		McpServers: conf.McpServers,
	}, nil
}
