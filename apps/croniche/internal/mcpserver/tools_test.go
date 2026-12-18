package mcpserver

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

// A call that reaches a tool without a verified token of enough scope is
// refused by the handler itself (no service is set up: it must not be used).
func TestToolChecksScope(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "1"}, nil)
	addTools(srv, "write", &deps{})
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(t.Context(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "1"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for name, args := range map[string]any{"list_jobs": nil, "enable_job": map[string]any{"id": 1}, "run_job_now": map[string]any{"id": 1}} {
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || !res.IsError || res.Content[0].(*mcp.TextContent).Text != "insufficient scope" {
			t.Errorf("%s: %+v %v", name, res, err)
		}
	}
}

// The agent is told how to recover when its proposal was built on an old read.
func TestShownStaleBase(t *testing.T) {
	if err := shown(context.Background(), "update_job", service.ErrBaseStale); err != service.ErrBaseStale {
		t.Fatalf("shown = %v", err)
	}
}
