package hubclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
)

type worktreeListStub struct {
	hubv1connect.UnimplementedHubControlServiceHandler

	mu          sync.Mutex
	req         *hubv1.ListWorktreesRequest
	workspaceID string
}

func (s *worktreeListStub) ListWorktrees(_ context.Context, req *connect.Request[hubv1.ListWorktreesRequest]) (*connect.Response[hubv1.ListWorktreesResponse], error) {
	s.mu.Lock()
	s.req = req.Msg
	s.workspaceID = req.Header().Get("X-Workspace-Id")
	s.mu.Unlock()
	return connect.NewResponse(&hubv1.ListWorktreesResponse{Worktrees: []*hubv1.Worktree{{
		Id:            "wt-1",
		WorkspaceId:   "ws-1",
		DeviceId:      "dev-local",
		Name:          "agent-mesh",
		LocalPath:     "/home/me/agent-mesh",
		BranchName:    "main",
		BaseBranch:    "main",
		BaseCommitSha: "abc1234",
		IsMain:        true,
		Status:        "active",
	}}}), nil
}

func TestListWorktreesSendsScopeAndMapsRows(t *testing.T) {
	stub := &worktreeListStub{}
	mux := http.NewServeMux()
	path, handler := hubv1connect.NewHubControlServiceHandler(stub)
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.SaveTokens(ctx, Tokens{AccessToken: "access-1"}); err != nil {
		t.Fatal(err)
	}

	rows, err := c.ListWorktrees(ctx, "ws-1", "dev-local")
	if err != nil {
		t.Fatal(err)
	}
	if stub.req.GetDeviceId() != "dev-local" || stub.workspaceID != "ws-1" {
		t.Fatalf("request device=%q header workspace=%q", stub.req.GetDeviceId(), stub.workspaceID)
	}
	if len(rows) != 1 || rows[0].ID != "wt-1" || rows[0].LocalPath != "/home/me/agent-mesh" || !rows[0].IsMain {
		t.Fatalf("rows = %+v", rows)
	}
}
