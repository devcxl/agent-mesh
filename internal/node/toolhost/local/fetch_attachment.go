package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

type fetchAttachmentTool struct{}

func (t *fetchAttachmentTool) Name() string { return "fetch_attachment" }
func (t *fetchAttachmentTool) Description() string {
	return "Fetch an attachment by ID and optionally save it inside the confined worktree root."
}
func (t *fetchAttachmentTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"attachment_id":{"type":"string"},"dest_path":{"type":"string"}},"required":["attachment_id"]}`)
}

func (t *fetchAttachmentTool) Execute(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (*ToolResult, error) {
	if env.AttachmentFetcher == nil {
		return nil, errors.New("attachment fetcher is not configured")
	}
	var args struct {
		AttachmentID string `json:"attachment_id"`
		DestPath     string `json:"dest_path"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("decode fetch_attachment args: %w", err)
	}
	if strings.TrimSpace(args.AttachmentID) == "" {
		return nil, errors.New("attachment_id is required")
	}

	data, contentType, err := env.AttachmentFetcher.FetchAttachment(ctx, args.AttachmentID)
	if err != nil {
		return nil, err
	}

	dest := strings.TrimSpace(args.DestPath)
	if dest != "" {
		if env.Root == nil {
			return nil, errors.New("root confiner is required to save dest_path")
		}
		if err := env.Root.WriteFile(dest, data, 0o644); err != nil {
			return nil, err
		}
	}

	var output string
	if utf8.Valid(data) {
		output = string(data)
	} else {
		output = fmt.Sprintf("fetched binary attachment %s (%d bytes, content_type=%s)", args.AttachmentID, len(data), contentType)
	}

	res := FinalizeOutput(output, env.Redactor, env.MaxOutputBytes)
	res.Metadata = map[string]any{
		"attachment_id": args.AttachmentID,
		"content_type":  contentType,
		"bytes":         len(data),
		"dest_path":     dest,
	}
	return res, nil
}
