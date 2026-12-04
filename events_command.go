package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"time"
)

func runEventsCommand(ctx context.Context, config *StdioMCPClientConfig, request jsonrpcRequest) jsonrpcResponse {
	if config == nil {
		return rpcError(request.ID, -32601, "Method not found")
	}
	if request.ID == nil || request.JSONRPC != "2.0" || len(request.Params) > 8192 {
		return rpcError(request.ID, -32600, "Invalid request")
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return rpcError(request.ID, -32600, "Invalid request")
	}
	callContext, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(callContext, config.Command, config.Args...)
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Env = cmd.Environ()
	for key, value := range config.Env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	output, err := cmd.Output()
	if err != nil || len(output) > 16384 {
		return rpcError(request.ID, -32603, "Event service unavailable")
	}
	var response struct {
		Result json.RawMessage `json:"result"`
		Error  *jsonrpcError   `json:"error"`
	}
	if err := json.Unmarshal(output, &response); err != nil {
		return rpcError(request.ID, -32603, "Event service unavailable")
	}
	if response.Error != nil {
		return jsonrpcResponse{JSONRPC: "2.0", ID: request.ID, Error: response.Error}
	}
	if len(response.Result) == 0 {
		return rpcError(request.ID, -32603, "Event service unavailable")
	}
	return rpcOK(request.ID, response.Result)
}
