package hubclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

// Message block types accepted by AppendUserMessage. The Hub forces the
// message role to user and the status to completed; only these block types are
// allowed in a follow-up turn.
const (
	MessageBlockText       = "text"
	MessageBlockAttachment = "attachment"
)

// Session follow-up error classes. The Hub answers FailedPrecondition for busy
// or terminal sessions and ResourceExhausted for an exhausted budget; mapping
// them into sentinels lets the UI show a localized, actionable message instead
// of a raw Connect code.
var (
	ErrSessionBusy       = errors.New("hubclient: session is not idle")
	ErrSessionTerminal   = errors.New("hubclient: session is terminal")
	ErrSessionBudget     = errors.New("hubclient: session budget exhausted")
	ErrSessionAttachment = errors.New("hubclient: attachment rejected")
)

// Session error kinds returned by SessionErrorKind.
const (
	SessionErrorBusy       = "busy"
	SessionErrorTerminal   = "terminal"
	SessionErrorBudget     = "budget"
	SessionErrorAttachment = "attachment"
	SessionErrorUnknown    = "unknown"
)

// SessionErrorKind classifies an AppendUserMessage or CloseSession failure so
// the application can pick a localized message. It never inspects secrets.
func SessionErrorKind(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrSessionBudget):
		return SessionErrorBudget
	case errors.Is(err, ErrSessionAttachment):
		return SessionErrorAttachment
	case errors.Is(err, ErrSessionTerminal):
		return SessionErrorTerminal
	case errors.Is(err, ErrSessionBusy):
		return SessionErrorBusy
	}
	// Also classify a raw Connect error: callers that talk to a stub or a
	// gateway without the typed wrapper still get a localized message.
	msg := strings.ToLower(err.Error())
	switch connect.CodeOf(err) {
	case connect.CodeResourceExhausted:
		return SessionErrorBudget
	case connect.CodeInvalidArgument, connect.CodeNotFound:
		if strings.Contains(msg, "attachment") {
			return SessionErrorAttachment
		}
	case connect.CodeFailedPrecondition:
		if strings.Contains(msg, "attachment") {
			return SessionErrorAttachment
		}
		if strings.Contains(msg, "terminal") {
			return SessionErrorTerminal
		}
		return SessionErrorBusy
	}
	return SessionErrorUnknown
}

func mapSessionActionError(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.ToLower(err.Error())
	switch connect.CodeOf(err) {
	case connect.CodeResourceExhausted:
		return fmt.Errorf("%w: %v", ErrSessionBudget, err)
	case connect.CodeInvalidArgument, connect.CodeNotFound:
		if strings.Contains(msg, "attachment") {
			return fmt.Errorf("%w: %v", ErrSessionAttachment, err)
		}
	case connect.CodeFailedPrecondition:
		if strings.Contains(msg, "attachment") {
			return fmt.Errorf("%w: %v", ErrSessionAttachment, err)
		}
		if strings.Contains(msg, "terminal") {
			return fmt.Errorf("%w: %v", ErrSessionTerminal, err)
		}
		return fmt.Errorf("%w: %v", ErrSessionBusy, err)
	}
	return err
}

// MessageBlock is one block of a user follow-up turn. SeqIndex is ignored: the
// Hub numbers blocks by their position in Blocks.
type MessageBlock struct {
	Type         string
	Content      string
	AttachmentID string
}

// AppendUserMessageInput is one follow-up turn. IdempotencyKey is required and
// makes retries safe; the Hub generates the message id.
type AppendUserMessageInput struct {
	WorkspaceID    string
	SessionID      string
	IdempotencyKey string
	Blocks         []MessageBlock
}

// AppendUserMessageResult is the Hub's persisted follow-up message.
type AppendUserMessageResult struct {
	MessageID     string
	HeadMessageID string
	Deduplicated  bool
	Status        string
	PendingTurnAt time.Time
	PersistedAt   time.Time
}

// AppendUserMessage appends one user follow-up turn to an idle waiting_input
// session. It is the public-plane RPC: no fencing token is involved, and the
// Hub validates status, budget and attachments.
func (c *Client) AppendUserMessage(ctx context.Context, in AppendUserMessageInput) (AppendUserMessageResult, error) {
	if strings.TrimSpace(in.WorkspaceID) == "" || strings.TrimSpace(in.SessionID) == "" {
		return AppendUserMessageResult{}, errors.New("hubclient: workspace and session ids are required")
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return AppendUserMessageResult{}, errors.New("hubclient: idempotency key is required")
	}
	if len(in.Blocks) == 0 {
		return AppendUserMessageResult{}, errors.New("hubclient: at least one block is required")
	}
	blocks := make([]*hubv1.MessageBlockInput, 0, len(in.Blocks))
	for i, block := range in.Blocks {
		mapped, err := messageBlockTypeProto(block.Type)
		if err != nil {
			return AppendUserMessageResult{}, err
		}
		blocks = append(blocks, &hubv1.MessageBlockInput{
			SeqIndex:     int32(i),
			BlockType:    mapped,
			Content:      block.Content,
			AttachmentId: strings.TrimSpace(block.AttachmentID),
		})
	}
	if err := c.ensureFresh(ctx, false); err != nil {
		return AppendUserMessageResult{}, err
	}
	req := &hubv1.AppendUserMessageRequest{
		WorkspaceId:    in.WorkspaceID,
		SessionId:      in.SessionID,
		IdempotencyKey: in.IdempotencyKey,
		Blocks:         blocks,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.AppendUserMessageResponse], error) {
		return c.hub.AppendUserMessage(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return AppendUserMessageResult{}, mapSessionActionError(wrapAuthError(err))
	}
	out := AppendUserMessageResult{
		MessageID:     resp.GetMessageId(),
		HeadMessageID: resp.GetHeadMessageId(),
		Deduplicated:  resp.GetDeduplicated(),
		Status:        resp.GetStatus().String(),
	}
	if out.MessageID == "" {
		return AppendUserMessageResult{}, errors.New("hubclient: append response has no message id")
	}
	if resp.GetPendingTurnAt() != nil {
		out.PendingTurnAt = resp.GetPendingTurnAt().AsTime()
	}
	if resp.GetPersistedAt() != nil {
		out.PersistedAt = resp.GetPersistedAt().AsTime()
	}
	return out, nil
}

func messageBlockTypeProto(kind string) (hubv1.BlockType, error) {
	switch NormalizeBlockType(kind) {
	case MessageBlockText:
		return hubv1.BlockType_BLOCK_TYPE_TEXT, nil
	case MessageBlockAttachment:
		return hubv1.BlockType_BLOCK_TYPE_ATTACHMENT, nil
	default:
		return hubv1.BlockType_BLOCK_TYPE_UNSPECIFIED,
			fmt.Errorf("%w: only text and attachment blocks are accepted (%q)", ErrSessionAttachment, kind)
	}
}

// CloseSessionInput terminally closes an idle interactive session. Abort=true
// closes it as aborted instead of completed.
type CloseSessionInput struct {
	WorkspaceID    string
	SessionID      string
	Abort          bool
	Reason         string
	IdempotencyKey string
}

// CloseSessionResult is the Hub's terminal transition outcome.
type CloseSessionResult struct {
	Transitioned    bool
	Status          string
	AlreadyTerminal bool
	LeaseReleased   bool
	TaskReleased    bool
}

// CloseSession terminally closes an idle (waiting_input) session. Active,
// waiting_approval and paused sessions are rejected by the Hub.
func (c *Client) CloseSession(ctx context.Context, in CloseSessionInput) (CloseSessionResult, error) {
	if strings.TrimSpace(in.WorkspaceID) == "" || strings.TrimSpace(in.SessionID) == "" {
		return CloseSessionResult{}, errors.New("hubclient: workspace and session ids are required")
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return CloseSessionResult{}, errors.New("hubclient: idempotency key is required")
	}
	if err := c.ensureFresh(ctx, false); err != nil {
		return CloseSessionResult{}, err
	}
	req := &hubv1.CloseSessionRequest{
		WorkspaceId:    in.WorkspaceID,
		SessionId:      in.SessionID,
		Abort:          in.Abort,
		Reason:         strings.TrimSpace(in.Reason),
		IdempotencyKey: in.IdempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.CloseSessionResponse], error) {
		return c.hub.CloseSession(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return CloseSessionResult{}, mapSessionActionError(wrapAuthError(err))
	}
	return CloseSessionResult{
		Transitioned:    resp.GetTransitioned(),
		Status:          resp.GetStatus().String(),
		AlreadyTerminal: resp.GetAlreadyTerminal(),
		LeaseReleased:   resp.GetLeaseReleased(),
		TaskReleased:    resp.GetTaskReleased(),
	}, nil
}

// AttachmentUploadInput is a session-scoped user upload. The Hub records the
// session association so AppendUserMessage can validate it.
type AttachmentUploadInput struct {
	WorkspaceID    string
	SessionID      string
	Filename       string
	MimeType       string
	SizeBytes      int64
	SHA256         string
	Data           []byte
	IdempotencyKey string
}

// UploadAttachment runs the full session-aware upload dance: reserve a
// presigned URL (with SessionID), PUT the bytes to the foreign storage host
// without Hub credentials, then confirm and return the verified attachment.
func (c *Client) UploadAttachment(ctx context.Context, in AttachmentUploadInput) (Attachment, error) {
	if strings.TrimSpace(in.WorkspaceID) == "" {
		return Attachment{}, fmt.Errorf("%w: workspace id is required", ErrInvalidAttachment)
	}
	if strings.TrimSpace(in.SessionID) == "" {
		return Attachment{}, fmt.Errorf("%w: session id is required", ErrInvalidAttachment)
	}
	if len(in.Data) == 0 {
		return Attachment{}, fmt.Errorf("%w: file is empty", ErrInvalidAttachment)
	}
	if in.SizeBytes != 0 && int64(len(in.Data)) != in.SizeBytes {
		return Attachment{}, fmt.Errorf("%w: size does not match the bytes", ErrInvalidAttachment)
	}
	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		key = newUploadIdempotencyKey("create")
	}
	ticket, err := c.CreateUploadURL(ctx, CreateUploadInput{
		WorkspaceID:    in.WorkspaceID,
		SessionID:      in.SessionID,
		Filename:       in.Filename,
		MimeType:       in.MimeType,
		SizeBytes:      int64(len(in.Data)),
		SHA256:         in.SHA256,
		Kind:           AttachmentKindUserUpload,
		IdempotencyKey: key,
	})
	if err != nil {
		return Attachment{}, mapSessionActionError(err)
	}
	if !ticket.AlreadyVerified {
		if err := c.PutObject(ctx, ticket.URL, ticket.Headers, in.Data); err != nil {
			return Attachment{}, err
		}
	}
	confirmed, err := c.ConfirmUpload(ctx, in.WorkspaceID, ticket.AttachmentID, newUploadIdempotencyKey("confirm"))
	if err != nil {
		return Attachment{}, mapSessionActionError(err)
	}
	return confirmed, nil
}

// newUploadIdempotencyKey returns a unique key for one upload phase. Callers
// that retry a logical upload pass their own stable key instead.
func newUploadIdempotencyKey(prefix string) string {
	return prefix + "-" + uuid.NewString()
}
