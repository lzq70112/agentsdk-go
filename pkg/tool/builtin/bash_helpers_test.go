package toolbuiltin

import (
	"context"
	"os"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/middleware"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

func TestBashSessionIDFromContext(t *testing.T) {
	t.Parallel()

	st := &middleware.State{Values: map[string]any{"session_id": "sess"}}
	ctx := context.WithValue(context.Background(), model.MiddlewareStateKey, st)
	if got := bashSessionID(ctx); got != "sess" {
		t.Fatalf("unexpected session id %q", got)
	}

	ctx = context.WithValue(context.Background(), middleware.TraceSessionIDContextKey, "trace")
	if got := bashSessionID(ctx); got != "trace" {
		t.Fatalf("unexpected trace session id %q", got)
	}
}

func TestBashOutputSpoolFinalize(t *testing.T) {
	t.Parallel()

	spool := newBashOutputSpool(1, t.TempDir())
	if spool.initErr != nil {
		t.Fatalf("init: %v", spool.initErr)
	}
	if err := spool.Append("hello", false); err != nil {
		t.Fatalf("append stdout: %v", err)
	}
	if err := spool.Append("oops", true); err != nil {
		t.Fatalf("append stderr: %v", err)
	}
	output, path, err := spool.Finalize()
	if err != nil {
		t.Fatalf("finalize failed: %v", err)
	}
	if output == "" {
		t.Fatalf("expected output")
	}
	if path == "" {
		t.Fatalf("expected output file path")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected output file to exist: %v", err)
	}
}

func TestBashOutputSpoolFinalizeBranches(t *testing.T) {
	if out, path, err := (*bashOutputSpool)(nil).Finalize(); err != nil || out != "" || path != "" {
		t.Fatalf("expected nil spool to return empty outputs")
	}
}
