package app

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/sessions"
)

// composerMIMETypes is the provider-supported subset AppendUserMessage accepts.
// Files allows a wider set; a follow-up turn only carries what the model can
// consume.
var composerMIMETypes = map[string]bool{
	"image/png":       true,
	"image/jpeg":      true,
	"image/gif":       true,
	"image/webp":      true,
	"application/pdf": true,
}

// SetSessionDraft records the follow-up text as the user types.
func (a *App) SetSessionDraft(text string) {
	a.update(func(s *State) {
		if s.Session.SessionID == "" {
			return
		}
		s.Session.Composer.Draft = text
		s.Session.Composer.Err = ""
	})
}

// AddSessionAttachment opens the native picker and stages the chosen file.
func (a *App) AddSessionAttachment() {
	a.mu.Lock()
	dialogs := a.dialogs
	a.mu.Unlock()
	if dialogs == nil {
		a.update(func(s *State) { s.Session.Composer.Err = i18n.T("files.error.noDialog") })
		return
	}
	go func() {
		path, err := dialogs.PickUploadFile()
		if err != nil {
			a.update(func(s *State) {
				s.Session.Composer.Err = i18n.T("session.composer.error.upload", hubclient.DescribeError(err))
			})
			return
		}
		if strings.TrimSpace(path) == "" {
			return
		}
		if err := a.uploadSessionAttachment(path); err != nil {
			a.logger.Warn("session attachment upload failed", "err", err)
		}
	}()
}

// AddSessionAttachmentFromPath stages a file without a native dialog. It is the
// test/deep-link hook; the UI uses AddSessionAttachment.
func (a *App) AddSessionAttachmentFromPath(path string) {
	go func() {
		if err := a.uploadSessionAttachment(path); err != nil {
			a.logger.Warn("session attachment upload failed", "err", err)
		}
	}()
}

func (a *App) uploadSessionAttachment(path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("app: empty attachment path")
	}
	a.mu.Lock()
	workspaceID := a.state.CurrentWorkspace
	sessionID := a.state.Session.SessionID
	api := a.files
	offline := a.state.Offline
	canCompose := a.state.SessionCanCompose()
	reasonKey := a.state.SessionComposerUnavailableReason()
	existing := append([]ComposerAttachment(nil), a.state.Session.Composer.Attachments...)
	a.mu.Unlock()

	if api == nil {
		a.setComposerError(i18n.T("files.error.service"))
		return errors.New("app: files service is not configured")
	}
	if offline {
		a.setComposerError(i18n.T("session.composer.status.offline"))
		return errors.New("app: offline")
	}
	if sessionID == "" {
		a.setComposerError(i18n.T("session.composer.status.noSession"))
		return errors.New("app: no session")
	}
	if !canCompose {
		a.setComposerError(i18n.T(reasonKey))
		return errors.New("app: composer is not idle")
	}

	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		a.setComposerError(i18n.T("files.error.read", filepath.Base(path)))
		return fmt.Errorf("app: read attachment: %w", err)
	}
	if info.Size() <= 0 {
		a.setComposerError(i18n.T("files.error.empty"))
		return errors.New("app: empty file")
	}
	if info.Size() > SessionAttachmentMaxBytes {
		a.setComposerError(i18n.T("session.composer.error.tooLarge", filepath.Base(path), i18n.FormatBytes(SessionAttachmentMaxBytes)))
		return fmt.Errorf("app: attachment exceeds %d bytes", SessionAttachmentMaxBytes)
	}
	var total int64
	for _, att := range existing {
		total += att.SizeBytes
	}
	if total+info.Size() > SessionTurnMaxBytes {
		a.setComposerError(i18n.T("session.composer.error.turnTooLarge", i18n.FormatBytes(SessionTurnMaxBytes)))
		return fmt.Errorf("app: turn attachments exceed %d bytes", SessionTurnMaxBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		a.setComposerError(i18n.T("files.error.read", filepath.Base(path)))
		return err
	}
	if int64(len(data)) != info.Size() {
		a.setComposerError(i18n.T("files.error.changed"))
		return errors.New("app: file changed while reading")
	}
	filename := filepath.Base(path)
	mimeType, ok := detectUploadMIME(filename, data)
	if !ok || !composerMIMETypes[mimeType] {
		a.setComposerError(i18n.T("session.composer.error.unsupported", filename))
		return errors.New("app: unsupported attachment type")
	}

	a.update(func(s *State) {
		if s.Session.SessionID != sessionID {
			return
		}
		s.Session.Composer.Uploading = true
		s.Session.Composer.UploadName = filename
		s.Session.Composer.Err = ""
		s.Session.Composer.Notice = ""
	})
	sum := sha256.Sum256(data)
	ctx, cancel := a.actionContext(2 * time.Minute)
	defer cancel()
	att, err := api.UploadAttachment(ctx, hubclient.AttachmentUploadInput{
		WorkspaceID:    workspaceID,
		SessionID:      sessionID,
		Filename:       filename,
		MimeType:       mimeType,
		SizeBytes:      int64(len(data)),
		SHA256:         hex.EncodeToString(sum[:]),
		Data:           data,
		IdempotencyKey: newIdempotencyKey(),
	})
	if err != nil {
		a.update(func(s *State) {
			if s.Session.SessionID != sessionID {
				return
			}
			s.Session.Composer.Uploading = false
			s.Session.Composer.UploadName = ""
			s.Session.Composer.Err = i18n.T("session.composer.error.upload", hubclient.DescribeError(err))
		})
		return err
	}
	a.update(func(s *State) {
		if s.Session.SessionID != sessionID {
			return
		}
		s.Session.Composer.Uploading = false
		s.Session.Composer.UploadName = ""
		s.Session.Composer.Attachments = append(s.Session.Composer.Attachments, ComposerAttachment{
			ID:        att.ID,
			Filename:  firstNonEmpty(att.Filename, filename),
			MimeType:  firstNonEmpty(att.MimeType, mimeType),
			SizeBytes: att.SizeBytes,
		})
		if s.Session.Attachments == nil {
			s.Session.Attachments = map[string]hubclient.Attachment{}
		}
		s.Session.Attachments[att.ID] = att
		s.Session.Composer.Err = ""
	})
	return nil
}

// RemoveSessionAttachment unstages one attachment from the draft. The uploaded
// object stays in the workspace (the Files view owns deletion).
func (a *App) RemoveSessionAttachment(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	a.update(func(s *State) {
		out := s.Session.Composer.Attachments[:0]
		for _, att := range s.Session.Composer.Attachments {
			if att.ID != id {
				out = append(out, att)
			}
		}
		s.Session.Composer.Attachments = out
	})
}

// SendSessionMessage appends the draft as a user follow-up turn. It inserts the
// message optimistically, then reconciles with the Hub response (or an SSE
// delta that arrives first) by message id. A failed send restores the draft.
func (a *App) SendSessionMessage() {
	a.mu.Lock()
	workspaceID := a.state.CurrentWorkspace
	sessionID := a.state.Session.SessionID
	api := a.composer
	offline := a.state.Offline
	canSend := a.state.SessionCanSend()
	reason := a.state.SessionComposerUnavailableReason()
	draft := a.state.Session.Composer.Draft
	attachments := append([]ComposerAttachment(nil), a.state.Session.Composer.Attachments...)
	a.composerEpoch++
	epoch := a.composerEpoch
	a.mu.Unlock()

	if api == nil {
		a.setComposerError(i18n.T("session.composer.error.service"))
		return
	}
	if offline || !canSend {
		if strings.TrimSpace(draft) == "" && len(attachments) == 0 {
			a.setComposerError(i18n.T("session.composer.error.empty"))
		} else if reason != "" {
			a.setComposerError(i18n.T(reason))
		}
		return
	}

	blocks := make([]sessions.UserBlock, 0, len(attachments)+1)
	hubBlocks := make([]hubclient.MessageBlock, 0, len(attachments)+1)
	if text := strings.TrimSpace(draft); text != "" {
		blocks = append(blocks, sessions.UserBlock{Type: sessions.BlockText, Content: draft})
		hubBlocks = append(hubBlocks, hubclient.MessageBlock{Type: hubclient.MessageBlockText, Content: draft})
	}
	for _, att := range attachments {
		blocks = append(blocks, sessions.UserBlock{Type: sessions.BlockAttachment, Content: att.Filename, AttachmentID: att.ID})
		hubBlocks = append(hubBlocks, hubclient.MessageBlock{Type: hubclient.MessageBlockAttachment, AttachmentID: att.ID})
	}
	if len(hubBlocks) == 0 {
		a.setComposerError(i18n.T("session.composer.error.empty"))
		return
	}
	localID := "local-" + newIdempotencyKey()
	idempotencyKey := newIdempotencyKey()

	a.mu.Lock()
	if a.state.Session.SessionID != sessionID || a.composerEpoch != epoch {
		a.mu.Unlock()
		return
	}
	if a.session == nil {
		a.session = &sessions.Store{}
	}
	a.session.InsertUserMessage(localID, blocks)
	prev := a.state.Session
	a.state.Session = sessionStateFrom(a.session.Snapshot(), prev)
	a.state.Session.SessionID = sessionID
	a.state.Session.Source = SourceLive
	a.state.Session.Composer = SessionComposer{
		Pending: &PendingFollowUp{
			LocalID:     localID,
			Text:        draft,
			Attachments: attachments,
			SentAt:      a.now(),
		},
		Sending: true,
	}
	a.state.Session.FollowEnd = true
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()

	go func() {
		ctx, cancel := a.actionContext(45 * time.Second)
		defer cancel()
		res, err := api.AppendUserMessage(ctx, hubclient.AppendUserMessageInput{
			WorkspaceID:    workspaceID,
			SessionID:      sessionID,
			IdempotencyKey: idempotencyKey,
			Blocks:         hubBlocks,
		})
		if err != nil {
			a.rollbackFollowUp(sessionID, epoch, localID, draft, attachments, err)
			return
		}
		a.reconcileFollowUp(sessionID, epoch, localID, draft, attachments, res)
	}()
}

func (a *App) reconcileFollowUp(sessionID string, epoch uint64, localID, draft string, attachments []ComposerAttachment, res hubclient.AppendUserMessageResult) {
	a.mu.Lock()
	if a.state.Session.SessionID != sessionID || a.composerEpoch != epoch {
		a.mu.Unlock()
		return
	}
	if a.session != nil {
		a.session.RenameMessage(localID, res.MessageID)
	} else {
		a.session = &sessions.Store{}
	}
	prev := a.state.Session
	a.state.Session = sessionStateFrom(a.session.Snapshot(), prev)
	a.state.Session.SessionID = sessionID
	a.state.Session.HeadMessageID = firstNonEmpty(res.HeadMessageID, res.MessageID)
	a.state.Session.Status = firstNonEmpty(res.Status, a.state.Session.Status)
	a.state.Session.Source = SourceLive
	a.state.Session.FollowEnd = true
	composer := SessionComposer{}
	if a.state.SessionStatusName() == "waiting_input" {
		composer.Pending = &PendingFollowUp{
			LocalID:     localID,
			MessageID:   res.MessageID,
			Text:        draft,
			Attachments: attachments,
			SentAt:      a.now(),
		}
	}
	a.state.Session.Composer = composer
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
	a.RefreshSessionAttachmentsAsync(sessionID)
}

func (a *App) rollbackFollowUp(sessionID string, epoch uint64, localID, draft string, attachments []ComposerAttachment, cause error) {
	kind := hubclient.SessionErrorKind(cause)
	a.mu.Lock()
	if a.state.Session.SessionID != sessionID || a.composerEpoch != epoch {
		a.mu.Unlock()
		return
	}
	if a.session != nil {
		a.session.RemoveMessage(localID)
	} else {
		a.session = &sessions.Store{}
	}
	prev := a.state.Session
	a.state.Session = sessionStateFrom(a.session.Snapshot(), prev)
	a.state.Session.SessionID = sessionID
	a.state.Session.Composer = SessionComposer{
		Draft:       draft,
		Attachments: attachments,
		Err:         followUpErrorText(kind, cause),
	}
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
	a.logger.Warn("append user message failed", "session", sessionID, "kind", kind, "err", cause)
}

// followUpErrorText localizes the Hub's busy/terminal/budget/attachment
// rejection. Unknown failures fall back to the Connect description.
func followUpErrorText(kind string, err error) string {
	switch kind {
	case hubclient.SessionErrorBusy:
		return i18n.T("session.composer.error.busy")
	case hubclient.SessionErrorTerminal:
		return i18n.T("session.composer.error.terminal")
	case hubclient.SessionErrorBudget:
		return i18n.T("session.composer.error.budget")
	case hubclient.SessionErrorAttachment:
		return i18n.T("session.composer.error.attachment", hubclient.DescribeError(err))
	default:
		return i18n.T("session.composer.error.send", hubclient.DescribeError(err))
	}
}

// RequestCloseSession opens the terminal-close confirmation.
func (a *App) RequestCloseSession() {
	a.update(func(s *State) {
		if !s.SessionCanClose() {
			reason := s.SessionComposerUnavailableReason()
			if reason == "" {
				reason = "session.composer.error.closeUnavailable"
			}
			s.Session.Composer.Err = i18n.T(reason)
			return
		}
		s.Session.Composer.CloseConfirm = true
		s.Session.Composer.Err = ""
	})
}

// CancelCloseSession dismisses the close confirmation.
func (a *App) CancelCloseSession() {
	a.update(func(s *State) { s.Session.Composer.CloseConfirm = false })
}

// ConfirmCloseSession performs the close the user confirmed.
func (a *App) ConfirmCloseSession() {
	a.mu.Lock()
	open := a.state.Session.Composer.CloseConfirm
	a.mu.Unlock()
	if open {
		a.CloseSession()
	}
}

// CloseSession terminally closes the focused idle session (completed, not
// aborted). The Hub rejects active/approval/paused sessions.
func (a *App) CloseSession() {
	a.mu.Lock()
	workspaceID := a.state.CurrentWorkspace
	sessionID := a.state.Session.SessionID
	api := a.composer
	canClose := a.state.SessionCanClose()
	reason := a.state.SessionComposerUnavailableReason()
	a.composerEpoch++
	epoch := a.composerEpoch
	a.mu.Unlock()

	if api == nil {
		a.setComposerError(i18n.T("session.composer.error.service"))
		return
	}
	if sessionID == "" {
		a.setComposerError(i18n.T("session.composer.status.noSession"))
		return
	}
	if !canClose {
		if reason == "" {
			reason = "session.composer.error.closeUnavailable"
		}
		a.setComposerError(i18n.T(reason))
		return
	}
	a.update(func(s *State) {
		if s.Session.SessionID != sessionID {
			return
		}
		s.Session.Composer.Closing = true
		s.Session.Composer.CloseConfirm = false
		s.Session.Composer.Err = ""
		s.Session.Composer.Notice = ""
	})

	go func() {
		ctx, cancel := a.actionContext(60 * time.Second)
		defer cancel()
		res, err := api.CloseSession(ctx, hubclient.CloseSessionInput{
			WorkspaceID:    workspaceID,
			SessionID:      sessionID,
			IdempotencyKey: newIdempotencyKey(),
		})
		if err != nil {
			a.mu.Lock()
			if a.state.Session.SessionID == sessionID && a.composerEpoch == epoch {
				if a.session == nil {
					a.session = &sessions.Store{}
				}
				prev := a.state.Session
				a.state.Session = sessionStateFrom(a.session.Snapshot(), prev)
				a.state.Session.SessionID = sessionID
				a.state.Session.Composer = prev.Composer
				a.state.Session.Composer.Closing = false
				a.state.Session.Composer.Err = i18n.T("session.composer.error.closeFailed", closeErrorText(err))
				a.state.UpdatedAt = a.now()
			}
			a.mu.Unlock()
			a.publish()
			a.logger.Warn("close session failed", "session", sessionID, "err", err)
			return
		}
		status := firstNonEmpty(res.Status, "SESSION_STATUS_COMPLETED")
		a.mu.Lock()
		if a.state.Session.SessionID != sessionID || a.composerEpoch != epoch {
			a.mu.Unlock()
			return
		}
		if a.session != nil {
			a.session.ApplyStatus(hubclient.SessionStatusEvent{NewStatus: status}, "")
		} else {
			a.session = &sessions.Store{}
		}
		prev := a.state.Session
		a.state.Session = sessionStateFrom(a.session.Snapshot(), prev)
		a.state.Session.SessionID = sessionID
		a.state.Session.Status = status
		a.state.Session.Streaming = false
		a.state.Session.Source = SourceLive
		a.state.Session.Composer = SessionComposer{Notice: i18n.T("session.composer.closed")}
		a.state.UpdatedAt = a.now()
		a.mu.Unlock()
		a.publish()
		a.RefreshSessionsAsync()
	}()
}

func closeErrorText(err error) string {
	switch hubclient.SessionErrorKind(err) {
	case hubclient.SessionErrorBusy:
		return i18n.T("session.composer.error.busy")
	default:
		return hubclient.DescribeError(err)
	}
}

func (a *App) setComposerError(msg string) {
	a.update(func(s *State) { s.Session.Composer.Err = msg })
}

// pendingFollowUpBlocks rebuilds the optimistic blocks of a queued follow-up so
// the transcript can be repaired after a snapshot replaced it.
func pendingFollowUpBlocks(p *PendingFollowUp) []sessions.UserBlock {
	if p == nil {
		return nil
	}
	blocks := make([]sessions.UserBlock, 0, len(p.Attachments)+1)
	if strings.TrimSpace(p.Text) != "" {
		blocks = append(blocks, sessions.UserBlock{Type: sessions.BlockText, Content: p.Text})
	}
	for _, att := range p.Attachments {
		blocks = append(blocks, sessions.UserBlock{Type: sessions.BlockAttachment, Content: att.Filename, AttachmentID: att.ID})
	}
	return blocks
}
