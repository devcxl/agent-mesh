package hubclient

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

// ListMessages directions accepted by the desktop history loader.
const (
	MessagesBackward = "backward"
	MessagesForward  = "forward"
)

// ListMessagesInput selects one page of a session's active branch. Backward
// paging is the desktop history loader: BeforeMessageID is an exclusive cursor
// or PageToken is the cursor returned by a previous page.
type ListMessagesInput struct {
	SessionID       string
	WorkspaceID     string
	BeforeMessageID string
	PageToken       string
	Limit           int32
	Direction       string
}

// MessagePage is one page in chronological order plus the cursor for the next
// (older, for backward) page.
type MessagePage struct {
	Messages      []SessionMessage
	NextPageToken string
}

// ListMessages returns one page of the active session branch with blocks. It
// is the history path for messages older than the live snapshot.
func (c *Client) ListMessages(ctx context.Context, in ListMessagesInput) (MessagePage, error) {
	if strings.TrimSpace(in.SessionID) == "" {
		return MessagePage{}, fmt.Errorf("%w: session id is required", ErrInvalidAttachment)
	}
	if in.Limit < 0 {
		return MessagePage{}, fmt.Errorf("%w: limit must be non-negative", ErrInvalidAttachment)
	}
	direction, err := listMessagesDirection(in.Direction)
	if err != nil {
		return MessagePage{}, err
	}
	req := &hubv1.ListMessagesRequest{
		SessionId:       in.SessionID,
		BeforeMessageId: strings.TrimSpace(in.BeforeMessageID),
		PageToken:       strings.TrimSpace(in.PageToken),
		Limit:           in.Limit,
		Direction:       direction,
		WorkspaceId:     strings.TrimSpace(in.WorkspaceID),
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.ListMessagesResponse], error) {
		return c.hub.ListMessages(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return MessagePage{}, wrapAuthError(err)
	}
	page := MessagePage{NextPageToken: resp.GetNextPageToken()}
	for _, message := range resp.GetMessages() {
		page.Messages = append(page.Messages, sessionMessageFromProto(message))
	}
	return page, nil
}

func listMessagesDirection(direction string) (hubv1.ListMessagesDirection, error) {
	switch strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.ToUpper(direction), "LIST_MESSAGES_DIRECTION_"))) {
	case "", MessagesBackward:
		return hubv1.ListMessagesDirection_LIST_MESSAGES_DIRECTION_BACKWARD, nil
	case MessagesForward:
		return hubv1.ListMessagesDirection_LIST_MESSAGES_DIRECTION_FORWARD, nil
	default:
		return hubv1.ListMessagesDirection_LIST_MESSAGES_DIRECTION_UNSPECIFIED, fmt.Errorf("%w: unknown message direction %q", ErrInvalidAttachment, direction)
	}
}

func sessionMessageFromProto(message *hubv1.SessionMessage) SessionMessage {
	if message == nil {
		return SessionMessage{}
	}
	out := SessionMessage{
		ID:       message.GetId(),
		ParentID: message.GetParentId(),
		DeviceID: message.GetDeviceId(),
		ModelID:  message.GetModelId(),
		Role:     normalizeProtoEnum(message.GetRole().String(), "MESSAGE_ROLE_"),
		Status:   normalizeProtoEnum(message.GetStatus().String(), "MESSAGE_STATUS_"),
		CostUSD:  message.GetCostUsd(),
	}
	for _, block := range message.GetBlocks() {
		out.Blocks = append(out.Blocks, SessionBlock{
			ID:           block.GetId(),
			SeqIndex:     block.GetSeqIndex(),
			BlockType:    NormalizeBlockType(block.GetBlockType().String()),
			Content:      block.GetContent(),
			PayloadJSON:  block.GetPayloadJson(),
			ToolID:       block.GetToolId(),
			ToolCallID:   block.GetToolCallId(),
			AttachmentID: block.GetAttachmentId(),
		})
	}
	return out
}
