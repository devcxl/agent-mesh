package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

const (
	// maxUploadFileBytes is a client-side safety cap. The Hub remains the
	// authority on quota; this only avoids reading an unbounded file into memory.
	maxUploadFileBytes int64 = 50 << 20
	// maxDownloadPreviewBytes caps an inline preview download.
	maxDownloadPreviewBytes int64 = 32 << 20
	// attachmentPageSize is the Files list page size (the server caps at 200).
	attachmentPageSize int32 = 200
	// historyPageSize is the number of messages fetched per "Load older" page.
	historyPageSize int32 = 50
)

// allowedUploadMIMETypes is the set of document/image types the desktop uploads
// and previews. Anything else is rejected before quota is reserved.
var allowedUploadMIMETypes = map[string]bool{
	"image/png":        true,
	"image/jpeg":       true,
	"image/gif":        true,
	"image/webp":       true,
	"application/pdf":  true,
	"text/plain":       true,
	"text/markdown":    true,
	"text/csv":         true,
	"text/yaml":        true,
	"application/json": true,
	"application/xml":  true,
	"text/xml":         true,
	"application/zip":  true,
}

var extraMimeByExtension = map[string]string{
	".md":       "text/markdown",
	".markdown": "text/markdown",
	".yaml":     "text/yaml",
	".yml":      "text/yaml",
}

// RefreshFiles loads the attachment list and quota for the active workspace.
func (a *App) RefreshFiles(ctx context.Context) error {
	a.mu.Lock()
	workspaceID := a.state.CurrentWorkspace
	a.filesEpoch++
	epoch := a.filesEpoch
	a.mu.Unlock()
	if workspaceID == "" {
		return errors.New("app: no workspace selected")
	}
	return a.refreshFiles(ctx, workspaceID, epoch)
}

// RefreshFilesAsync is the tab entry point. It clears stale state, then reloads
// the list and quota in the background.
func (a *App) RefreshFilesAsync() {
	a.mu.Lock()
	workspaceID := a.state.CurrentWorkspace
	if a.files == nil || workspaceID == "" {
		a.mu.Unlock()
		return
	}
	if a.state.Offline {
		a.mu.Unlock()
		a.update(func(s *State) {
			s.Files.Loading = false
			s.Files.Err = i18n.T("files.error.offline")
		})
		return
	}
	a.filesEpoch++
	epoch := a.filesEpoch
	a.state.Files.Loading = true
	a.state.Files.Err = ""
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
	go func() {
		ctx, cancel := a.actionContext(30 * time.Second)
		defer cancel()
		if err := a.refreshFiles(ctx, workspaceID, epoch); err != nil {
			a.logger.Warn("refresh files failed", "workspace", workspaceID, "err", err)
		}
	}()
}

// refreshFiles is the async loader; it drops a result whose epoch was
// superseded by a newer refresh or delete.
func (a *App) refreshFiles(ctx context.Context, workspaceID string, epoch uint64) error {
	a.mu.Lock()
	api := a.files
	a.mu.Unlock()
	if api == nil {
		a.update(func(s *State) {
			s.Files.Loading = false
			s.Files.Err = i18n.T("files.error.service")
		})
		return errors.New("app: files service is not configured")
	}
	page, err := api.ListAttachments(ctx, hubclient.ListAttachmentsInput{
		WorkspaceID: workspaceID,
		PageSize:    attachmentPageSize,
	})
	if !a.filesContextCurrent(workspaceID, epoch) {
		return nil
	}
	if err != nil {
		a.update(func(s *State) {
			s.Files.Loading = false
			s.Files.Err = i18n.T("files.error.load", hubclient.DescribeError(err))
		})
		return err
	}
	usage, usageErr := api.GetStorageUsage(ctx, workspaceID)
	if !a.filesContextCurrent(workspaceID, epoch) {
		return nil
	}
	a.update(func(s *State) {
		s.Files.Loading = false
		s.Files.Err = ""
		s.Files.Items = page.Attachments
		s.Files.Total = page.Total
		s.Files.Source = SourceLive
		s.Files.LoadedAt = a.now()
		if usageErr == nil {
			s.Files.Usage = usage
			s.Files.UsageLoaded = true
		} else {
			s.Files.UsageLoaded = false
		}
		s.Files.DeleteConfirm = ""
	})
	return nil
}

// SetFilesFilter changes the client-side Files filter (all/images/documents).
func (a *App) SetFilesFilter(filter string) {
	filter = normalizeFileFilter(filter)
	a.update(func(s *State) { s.Files.Filter = filter })
}

func normalizeFileFilter(filter string) string {
	switch strings.ToLower(strings.TrimSpace(filter)) {
	case FileFilterImages:
		return FileFilterImages
	case FileFilterDocuments:
		return FileFilterDocuments
	default:
		return FileFilterAll
	}
}

// PickAndUploadFile opens the native picker and uploads the chosen file. It is
// the UI button path; UploadFileFromPath is the dialog-free equivalent used by
// tests and deep flows.
func (a *App) PickAndUploadFile() {
	a.mu.Lock()
	dialogs := a.dialogs
	a.mu.Unlock()
	if dialogs == nil {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.noDialog") })
		return
	}
	go func() {
		path, err := dialogs.PickUploadFile()
		if err != nil {
			a.update(func(s *State) { s.Files.Err = i18n.T("files.error.pick", hubclient.DescribeError(err)) })
			return
		}
		if strings.TrimSpace(path) == "" {
			return
		}
		_ = a.UploadFile(path)
	}()
}

// UploadFileFromPath uploads a file without opening the native picker.
func (a *App) UploadFileFromPath(path string) {
	go func() {
		if err := a.UploadFile(path); err != nil {
			a.logger.Warn("upload file failed", "err", err)
		}
	}()
}

// UploadFile reads, hashes and uploads one file to the real storage backend.
// The file size, MIME type and SHA-256 are validated before quota is reserved.
func (a *App) UploadFile(path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("app: empty upload path")
	}
	a.mu.Lock()
	workspaceID := a.state.CurrentWorkspace
	api := a.files
	offline := a.state.Offline
	a.mu.Unlock()
	if api == nil {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.service") })
		return errors.New("app: files service is not configured")
	}
	if offline {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.offline") })
		return errors.New("app: offline")
	}
	if workspaceID == "" {
		return errors.New("app: no workspace selected")
	}
	info, err := os.Stat(path)
	if err != nil {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.read", filepath.Base(path)) })
		return err
	}
	if !info.Mode().IsRegular() {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.notFile") })
		return errors.New("app: not a regular file")
	}
	if info.Size() == 0 {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.empty") })
		return errors.New("app: empty file")
	}
	if info.Size() > maxUploadFileBytes {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.tooLarge", i18n.FormatBytes(maxUploadFileBytes)) })
		return fmt.Errorf("app: file exceeds %d bytes", maxUploadFileBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.read", filepath.Base(path)) })
		return err
	}
	if int64(len(data)) != info.Size() {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.changed") })
		return errors.New("app: file changed while reading")
	}
	filename := filepath.Base(path)
	mimeType, ok := detectUploadMIME(filename, data)
	if !ok {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.unsupportedType", filename) })
		return errors.New("app: unsupported file type")
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])

	a.update(func(s *State) {
		s.Files.Uploading = true
		s.Files.UploadName = filename
		s.Files.Err = ""
		s.Files.Notice = ""
	})
	fail := func(err error) error {
		a.update(func(s *State) {
			s.Files.Uploading = false
			s.Files.UploadName = ""
			s.Files.Err = i18n.T("files.error.upload", hubclient.DescribeError(err))
		})
		return err
	}

	ctx, cancel := a.actionContext(2 * time.Minute)
	defer cancel()
	ticket, err := api.CreateUploadURL(ctx, hubclient.CreateUploadInput{
		WorkspaceID:    workspaceID,
		Filename:       filename,
		MimeType:       mimeType,
		SizeBytes:      int64(len(data)),
		SHA256:         sha,
		Kind:           hubclient.AttachmentKindUserUpload,
		IdempotencyKey: newIdempotencyKey(),
	})
	if err != nil {
		return fail(err)
	}
	if !ticket.AlreadyVerified {
		if err := api.PutObject(ctx, ticket.URL, ticket.Headers, data); err != nil {
			return fail(err)
		}
	}
	if _, err := api.ConfirmUpload(ctx, workspaceID, ticket.AttachmentID, newIdempotencyKey()); err != nil {
		return fail(err)
	}
	if err := a.RefreshFiles(ctx); err != nil {
		return fail(err)
	}
	a.update(func(s *State) {
		s.Files.Uploading = false
		s.Files.UploadName = ""
		s.Files.Err = ""
		s.Files.Notice = i18n.T("files.notice.uploaded", filename)
	})
	return nil
}

// DownloadAttachment fetches one attachment and asks the user where to save it.
// No bytes are written unless the save dialog returns a destination.
func (a *App) DownloadAttachment(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("app: empty attachment id")
	}
	a.mu.Lock()
	workspaceID := a.state.CurrentWorkspace
	api := a.files
	dialogs := a.dialogs
	offline := a.state.Offline
	a.mu.Unlock()
	if api == nil {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.service") })
		return errors.New("app: files service is not configured")
	}
	if dialogs == nil {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.noDialog") })
		return errors.New("app: save dialog is not configured")
	}
	if offline {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.offline") })
		return errors.New("app: offline")
	}
	a.update(func(s *State) {
		s.Files.DownloadingID = id
		s.Files.Err = ""
		s.Files.Notice = ""
	})
	fail := func(err error) error {
		a.update(func(s *State) {
			s.Files.DownloadingID = ""
			s.Files.Err = i18n.T("files.error.download", hubclient.DescribeError(err))
		})
		return err
	}

	ctx, cancel := a.actionContext(2 * time.Minute)
	defer cancel()
	ticket, err := api.CreateDownloadURL(ctx, workspaceID, id)
	if err != nil {
		return fail(err)
	}
	limit := ticket.Attachment.SizeBytes + 1
	if limit <= 0 || limit > hubclient.MaxAttachmentDownloadBytes {
		limit = hubclient.MaxAttachmentDownloadBytes
	}
	data, err := api.GetObject(ctx, ticket.URL, limit)
	if err != nil {
		return fail(err)
	}
	if ticket.Attachment.SizeBytes > 0 && int64(len(data)) != ticket.Attachment.SizeBytes {
		return fail(fmt.Errorf("app: downloaded %d bytes, expected %d", len(data), ticket.Attachment.SizeBytes))
	}
	name := strings.TrimSpace(ticket.Attachment.Filename)
	if name == "" {
		name = id
	}
	dest, err := dialogs.SaveAttachment(name, data)
	if err != nil {
		return fail(err)
	}
	a.update(func(s *State) {
		s.Files.DownloadingID = ""
		s.Files.Err = ""
		if dest == "" {
			s.Files.Notice = i18n.T("files.notice.downloadCancelled", name)
			return
		}
		s.Files.Notice = i18n.T("files.notice.downloaded", filepath.Base(dest))
	})
	return nil
}

// DownloadAttachmentAsync runs DownloadAttachment in the background.
func (a *App) DownloadAttachmentAsync(id string) {
	go func() {
		if err := a.DownloadAttachment(id); err != nil {
			a.logger.Warn("download attachment failed", "attachment", id, "err", err)
		}
	}()
}

// PreviewAttachmentAsync runs PreviewAttachment in the background.
func (a *App) PreviewAttachmentAsync(id string) {
	go func() {
		if err := a.PreviewAttachment(id); err != nil {
			a.logger.Warn("preview attachment failed", "attachment", id, "err", err)
		}
	}()
}

// DeleteAttachment tombstones one attachment and reloads the list/usage.
func (a *App) DeleteAttachment(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("app: empty attachment id")
	}
	a.mu.Lock()
	workspaceID := a.state.CurrentWorkspace
	api := a.files
	offline := a.state.Offline
	a.mu.Unlock()
	if api == nil {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.service") })
		return errors.New("app: files service is not configured")
	}
	if offline {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.offline") })
		return errors.New("app: offline")
	}
	name := id
	a.mu.Lock()
	for _, item := range a.state.Files.Items {
		if item.ID == id {
			name = item.Filename
			break
		}
	}
	a.state.Files.DeletingID = id
	a.state.Files.DeleteConfirm = ""
	a.state.Files.Err = ""
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()

	ctx, cancel := a.actionContext(45 * time.Second)
	defer cancel()
	if _, err := api.DeleteAttachment(ctx, workspaceID, id, newIdempotencyKey()); err != nil {
		a.update(func(s *State) {
			s.Files.DeletingID = ""
			s.Files.Err = i18n.T("files.error.delete", hubclient.DescribeError(err))
		})
		return err
	}
	// Drop the row and any session attachment metadata immediately, then make
	// the Hub's list authoritative.
	a.update(func(s *State) {
		s.Files.DeletingID = ""
		filtered := s.Files.Items[:0]
		for _, item := range s.Files.Items {
			if item.ID != id {
				filtered = append(filtered, item)
			}
		}
		s.Files.Items = filtered
		if s.Files.Total > 0 {
			s.Files.Total--
		}
		delete(s.Session.Attachments, id)
		if s.Preview != nil && s.Preview.Attachment.ID == id {
			s.Preview = nil
		}
		s.Files.Notice = i18n.T("files.notice.deleted", name)
	})
	if err := a.RefreshFiles(ctx); err != nil {
		// The tombstone succeeded; the refresh failure is already surfaced in
		// Files.Err by refreshFiles.
		a.logger.Warn("refresh after delete failed", "attachment", id, "err", err)
	}
	return nil
}

// RequestDeleteAttachment marks an attachment for inline confirmation.
func (a *App) RequestDeleteAttachment(id string) {
	a.update(func(s *State) { s.Files.DeleteConfirm = strings.TrimSpace(id) })
}

// CancelDeleteAttachment dismisses the inline delete confirmation.
func (a *App) CancelDeleteAttachment() {
	a.update(func(s *State) { s.Files.DeleteConfirm = "" })
}

// ConfirmDeleteAttachment deletes the row awaiting confirmation.
func (a *App) ConfirmDeleteAttachment() {
	a.mu.Lock()
	id := a.state.Files.DeleteConfirm
	a.mu.Unlock()
	if id == "" {
		return
	}
	go func() {
		if err := a.DeleteAttachment(id); err != nil {
			a.logger.Warn("delete attachment failed", "attachment", id, "err", err)
		}
	}()
}

// PreviewAttachment downloads one attachment for the shared preview modal.
// Images are decoded locally before display; other types offer a download.
func (a *App) PreviewAttachment(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("app: empty attachment id")
	}
	a.mu.Lock()
	workspaceID := a.state.CurrentWorkspace
	api := a.files
	offline := a.state.Offline
	a.mu.Unlock()
	if api == nil {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.service") })
		return errors.New("app: files service is not configured")
	}
	if offline {
		a.update(func(s *State) { s.Files.Err = i18n.T("files.error.offline") })
		return errors.New("app: offline")
	}
	a.update(func(s *State) {
		s.Files.PreviewingID = id
		s.Files.Err = ""
	})
	fail := func(err error) error {
		a.update(func(s *State) {
			s.Files.PreviewingID = ""
			s.Files.Err = i18n.T("files.error.preview", hubclient.DescribeError(err))
		})
		return err
	}

	ctx, cancel := a.actionContext(time.Minute)
	defer cancel()
	ticket, err := api.CreateDownloadURL(ctx, workspaceID, id)
	if err != nil {
		return fail(err)
	}
	preview := &AttachmentPreview{Attachment: ticket.Attachment}
	if ticket.Attachment.IsImage() {
		limit := maxDownloadPreviewBytes
		if ticket.Attachment.SizeBytes > 0 && ticket.Attachment.SizeBytes < limit {
			limit = ticket.Attachment.SizeBytes + 1
		}
		data, err := api.GetObject(ctx, ticket.URL, limit)
		if err != nil {
			return fail(err)
		}
		preview.Data = data
		if _, _, derr := image.DecodeConfig(bytes.NewReader(data)); derr != nil {
			preview.Err = i18n.T("files.preview.decodeFailed")
		} else {
			preview.Image = true
		}
	}
	a.update(func(s *State) {
		s.Files.PreviewingID = ""
		s.Preview = preview
	})
	return nil
}

// ClosePreview dismisses the attachment preview modal.
func (a *App) ClosePreview() {
	a.update(func(s *State) { s.Preview = nil })
}

func (a *App) filesContextCurrent(workspaceID string, epoch uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state.CurrentWorkspace == workspaceID && a.filesEpoch == epoch
}

// detectUploadMIME resolves a file's MIME type from its extension first and its
// bytes second, then checks it against the allowed set.
func detectUploadMIME(filename string, data []byte) (string, bool) {
	ext := strings.ToLower(filepath.Ext(filename))
	mimeType := extraMimeByExtension[ext]
	if mimeType == "" {
		mimeType = mime.TypeByExtension(ext)
	}
	if i := strings.IndexByte(mimeType, ';'); i >= 0 {
		mimeType = mimeType[:i]
	}
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	if mimeType == "" || mimeType == "application/octet-stream" {
		detected := http.DetectContentType(data)
		if i := strings.IndexByte(detected, ';'); i >= 0 {
			detected = detected[:i]
		}
		if detected != "application/octet-stream" {
			mimeType = strings.ToLower(detected)
		}
	}
	return mimeType, allowedUploadMIMETypes[mimeType]
}
