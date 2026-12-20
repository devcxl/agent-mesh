package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/local"
)

type adapterFakeSandbox struct {
	res *sandbox.Result
}

func (f adapterFakeSandbox) Run(_ context.Context, _ sandbox.Config, _ sandbox.CommandSpec) (*sandbox.Result, error) {
	return f.res, nil
}

func TestToolExecutorAdapterPreservesLocalMetadata(t *testing.T) {
	wt := t.TempDir()
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := local.NewRegistry(local.ExecEnv{
		WorktreeDir: wt,
		Sandbox: adapterFakeSandbox{res: &sandbox.Result{
			ExitCode: 3,
			Stdout:   []byte("out\n"),
			TimedOut: true,
			Killed:   true,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	adapter := &toolExecutorAdapter{local: reg}

	globRes, err := adapter.Execute(context.Background(), runtime.ToolCall{
		ToolName:      "glob",
		ArgumentsJSON: `{"pattern":"**/*"}`,
	})
	if err != nil {
		t.Fatalf("glob execute failed: %v", err)
	}
	if globRes.Metadata["count"] != 1 {
		t.Fatalf("glob metadata = %#v, want count=1", globRes.Metadata)
	}

	bashRes, err := adapter.Execute(context.Background(), runtime.ToolCall{
		ToolName:      "bash",
		ArgumentsJSON: `{"command":"echo out"}`,
		Approved:      true,
	})
	if err != nil {
		t.Fatalf("bash execute failed: %v", err)
	}
	if bashRes.Metadata["exit_code"] != 3 ||
		bashRes.Metadata["timed_out"] != true ||
		bashRes.Metadata["killed"] != true {
		t.Fatalf("bash metadata = %#v", bashRes.Metadata)
	}
}
