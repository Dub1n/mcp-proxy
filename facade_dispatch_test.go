package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDispatchHonorsDownstreamWaitBudget(t *testing.T) {
	config := map[string]*MCPClientConfigV2{
		"custom": {Options: &OptionsV2{DispatchTimeoutSeconds: 100}},
		"other":  {},
	}
	for _, tc := range []struct {
		server string
		want   int
	}{
		{"custom", http.StatusNoContent},
		{"other", http.StatusNotFound},
	} {
		t.Run(tc.server, func(t *testing.T) {
			dispatcher := facadeDispatcher{
				clients: config,
				handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					deadline, ok := r.Context().Deadline()
					if !ok || time.Until(deadline) <= 90*time.Second {
						http.NotFound(w, r)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				}),
			}
			_, status := dispatcher.dispatch(tc.server, []byte("{}"),
				httptest.NewRequest(http.MethodPost, "/mcp", nil), newResponseRecorder())
			if status != tc.want {
				t.Fatalf("status = %d, want %d", status, tc.want)
			}
		})
	}
}

func TestDispatchDoesNotReplayWhenInternalRequestLosesItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	calls := 0
	dispatcher := facadeDispatcher{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		cancel()
		w.WriteHeader(http.StatusNotFound)
	})}
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
	_, status := dispatcher.dispatch("custom", []byte("{}"), request, newResponseRecorder())
	if calls != 1 || status != http.StatusGatewayTimeout {
		t.Fatalf("dispatch tried %d routes with status %d; want 1, %d", calls, status, http.StatusGatewayTimeout)
	}
}
