package real_e2e

import (
	"context"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/gen/proto/task/v1/taskv1connect"
)

type rpcClients struct {
	board taskv1connect.TaskBoardServiceClient
	hub   hubv1connect.HubControlServiceClient
}

type bearerHeaders struct {
	token       string
	workspaceID string
}

func (a bearerHeaders) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		req.Header().Set("Authorization", "Bearer "+a.token)
		req.Header().Set("X-Workspace-Id", a.workspaceID)
		return next(ctx, req)
	}
}

func (a bearerHeaders) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		conn.RequestHeader().Set("Authorization", "Bearer "+a.token)
		conn.RequestHeader().Set("X-Workspace-Id", a.workspaceID)
		return conn
	}
}

func (a bearerHeaders) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

func newClients(hubURL, token, workspaceID string) rpcClients {
	httpClient := &http.Client{Timeout: 60 * time.Second}
	opts := []connect.ClientOption{connect.WithInterceptors(bearerHeaders{token: token, workspaceID: workspaceID})}
	return rpcClients{
		board: taskv1connect.NewTaskBoardServiceClient(httpClient, hubURL, opts...),
		hub:   hubv1connect.NewHubControlServiceClient(httpClient, hubURL, opts...),
	}
}

func firstColumnID(t *testing.T, clients rpcClients, workspaceID string) string {
	t.Helper()
	resp, err := clients.board.GetBoard(context.Background(), connect.NewRequest(&taskv1.GetBoardRequest{WorkspaceId: workspaceID}))
	if err != nil {
		t.Fatalf("GetBoard: %v", err)
	}
	columns := resp.Msg.GetColumns()
	if len(columns) == 0 {
		t.Fatal("default board has no columns")
	}
	return columns[0].GetId()
}

func pushUserPrompt(t *testing.T, client hubv1connect.HubControlServiceClient, sessionID string) {
	t.Helper()
	resp, err := client.PushMessageBlocks(context.Background(), connect.NewRequest(&hubv1.PushMessageBlocksRequest{
		SessionId:      sessionID,
		IdempotencyKey: "real-e2e-user-" + uuid.NewString(),
		Blocks: []*hubv1.MessageBlockInput{{
			MessageId:     uuid.NewString(),
			SeqIndex:      0,
			BlockType:     hubv1.BlockType_BLOCK_TYPE_TEXT,
			Content:       realE2EPrompt,
			IsFinal:       true,
			MessageRole:   hubv1.MessageRole_MESSAGE_ROLE_USER,
			MessageStatus: hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
		}},
	}))
	if err != nil {
		t.Fatalf("PushMessageBlocks(user prompt): %v", err)
	}
	if resp.Msg.GetAcceptedCount() == 0 {
		t.Fatal("PushMessageBlocks(user prompt) accepted no blocks")
	}
}
