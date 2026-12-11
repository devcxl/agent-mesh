package wgrelay

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/devcxl/agent-mesh/internal/db"
)

func writeFakeBinary(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-tool")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExecConntrackFlusherOnlyIgnoresZeroFlows(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("conntrack exec is linux-only")
	}
	ctx := context.Background()
	peer := netip.MustParseAddr("10.66.0.2")

	benign := &ExecConntrackFlusher{Binary: writeFakeBinary(t, `echo "conntrack v1.4.6: 0 flow entries have been deleted."; exit 1`)}
	if err := benign.FlushPeerFlows(ctx, peer); err != nil {
		t.Fatalf("zero flow entries must be benign: %v", err)
	}

	missing := &ExecConntrackFlusher{Binary: writeFakeBinary(t, `echo "conntrack: No such file or directory"; exit 1`)}
	err := missing.FlushPeerFlows(ctx, peer)
	if err == nil || !strings.Contains(err.Error(), "No such file or directory") {
		t.Fatalf("missing conntrack must surface, got %v", err)
	}
}

func TestUAPISyncPeersPropagatesListHandshakesError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("UAPI/wg CLI path is linux-only")
	}
	mgr := &UAPIWireGuardManager{
		InterfaceName: "wg0",
		SocketDir:     filepath.Join(t.TempDir(), "no-sockets"),
		WGBinary:      writeFakeBinary(t, `echo "cannot read interface"; exit 1`),
	}
	err := mgr.SyncPeers(context.Background(), []PeerSpec{{
		PublicKey: testWGPublicKey(t),
		AllowedIP: netip.MustParsePrefix("10.66.0.2/32"),
	}})
	if err == nil || !strings.Contains(err.Error(), "list peers before sync") {
		t.Fatalf("expected ListHandshakes error to propagate, got %v", err)
	}
}

func TestRefreshACLWithoutPoolFailsClosed(t *testing.T) {
	ctrl := NewController(nil, NewMemoryWireGuardManager(), &MemoryNFTablesApplier{}, &MemoryConntrackFlusher{}, &stubTokenIssuer{}, Config{})
	if err := ctrl.RefreshACL(context.Background()); !errors.Is(err, db.ErrNilPool) {
		t.Fatalf("expected ErrNilPool, got %v", err)
	}
}

func TestKernelSyncDisabledSkipsReconcileAndHandshakes(t *testing.T) {
	ctrl := NewController(nil, NewMemoryWireGuardManager(), &MemoryNFTablesApplier{}, &MemoryConntrackFlusher{}, &stubTokenIssuer{}, Config{
		DisableKernelSync: true,
	})
	ctx := context.Background()
	if err := ctrl.RefreshACL(ctx); err != nil {
		t.Fatalf("RefreshACL with kernel sync disabled: %v", err)
	}
	if err := ctrl.RefreshHandshakes(ctx); err != nil {
		t.Fatalf("RefreshHandshakes with kernel sync disabled: %v", err)
	}
}
