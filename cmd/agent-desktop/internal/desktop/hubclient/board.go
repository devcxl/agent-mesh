package hubclient

import (
	"context"

	"connectrpc.com/connect"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

// FetchBoard reads the current board and its tasks over ConnectRPC. It is the
// fallback when the SSE snapshot is not connected yet; the SSE stream remains
// the source of truth once open. Unlike the gateway snapshot JSON, this path
// carries positions, tags, parent links and review notes.
func (c *Client) FetchBoard(ctx context.Context, workspaceID string) (BoardSnapshot, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return BoardSnapshot{}, err
	}
	boardResp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.GetBoardResponse], error) {
		return c.task.GetBoard(ctx, c.withAuth(connect.NewRequest(&taskv1.GetBoardRequest{WorkspaceId: workspaceID})))
	})
	if err != nil {
		return BoardSnapshot{}, err
	}
	snap := BoardSnapshot{
		WorkspaceID: workspaceID,
		BoardID:     boardResp.GetBoard().GetId(),
		BoardName:   boardResp.GetBoard().GetName(),
	}
	for _, col := range boardResp.GetColumns() {
		snap.Columns = append(snap.Columns, boardColumnFromProto(col))
	}
	for _, tag := range boardResp.GetTags() {
		snap.Tags = append(snap.Tags, TaskTag{
			ID:    tag.GetId(),
			Name:  tag.GetName(),
			Color: tag.GetColor(),
		})
	}
	pageToken := ""
	for {
		resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[taskv1.ListTasksResponse], error) {
			return c.task.ListTasks(ctx, c.withAuth(connect.NewRequest(&taskv1.ListTasksRequest{
				WorkspaceId: workspaceID,
				PageSize:    200,
				PageToken:   pageToken,
			})))
		})
		if err != nil {
			return BoardSnapshot{}, err
		}
		for _, task := range resp.GetTasks() {
			snap.Tasks = append(snap.Tasks, BoardTaskFromProto(task))
		}
		pageToken = resp.GetNextPageToken()
		if pageToken == "" {
			break
		}
	}
	for i := range snap.Columns {
		snap.Columns[i].WIPCount = countTasksInColumn(snap.Tasks, snap.Columns[i].ID)
	}
	return snap, nil
}

func countTasksInColumn(tasks []BoardTask, columnID string) int {
	n := 0
	for _, t := range tasks {
		if t.ColumnID == columnID {
			n++
		}
	}
	return n
}
