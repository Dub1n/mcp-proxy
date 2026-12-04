package main

import (
	"context"
	"log"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

func closeDownstream(name string, downstream *Client) {
	if err := downstream.Close(); err != nil {
		log.Printf("<%s> Downstream close: %v", name, err)
	}
}

func (c *Client) watchToolChanges(ctx context.Context, publish func([]mcp.Tool)) {
	pending := make(chan struct{}, 1)
	c.client.OnNotification(func(notification mcp.JSONRPCNotification) {
		if notification.Method == mcp.MethodNotificationToolsListChanged {
			select {
			case pending <- struct{}{}:
			default:
			}
		}
	})
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-pending:
				call, cancel := context.WithTimeout(ctx, 5*time.Second)
				tools, err := c.listTools(call)
				cancel()
				if err != nil {
					log.Printf("<%s> Catalog refresh failed: %v", c.name, err)
					continue
				}
				publish(tools)
			}
		}
	}()
}

func retryDownstream(ctx context.Context, name string, connect func() error) {
	for delay := 5 * time.Second; ; delay = min(2*delay, time.Minute) {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if err := connect(); err != nil {
			log.Printf("<%s> Downstream retry failed: %v", name, err)
			continue
		}
		return
	}
}
