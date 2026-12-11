package views

import (
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

func (s *Shell) filesListState() *ui.ListState {
	if s.filesList == nil {
		s.filesList = &ui.ListState{}
	}
	return s.filesList
}

// filesView is the workspace file browser: quota, upload/refresh toolbar,
// filters and the attachment table with per-row actions.
func (s *Shell) filesView(c *ui.Context, st app.State) {
	if st.CurrentWorkspace == "" {
		emptyPanel(c, i18n.T("sessions.emptyWorkspace"))
		return
	}
	t := c.Theme()
	files := st.Files
	ui.Column(c).Grow(1).FillHeight().Gap(10).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Gap(1).Children(func() {
				ui.Text(c, i18n.T("files.title")).FontSize(14).Bold()
				ui.Text(c, i18n.T("files.subtitle")).FontSize(10).TextColor(t.TextMuted)
			})
			ui.Box(c).Grow(1)
			upload := ui.PrimaryButton(c, i18n.T("files.upload")).Disabled(files.Uploading)
			upload.Label(i18n.T("files.upload"))
			upload.OnClick(func() {
				if s.Actions != nil {
					s.Actions.UploadFile()
				}
			})
			ui.Button(c, i18n.T("common.refresh")).Disabled(files.Loading).OnClick(func() {
				if s.Actions != nil {
					s.Actions.RefreshFiles()
				}
			})
		})
		s.filesUsage(c, files)
		s.filesToolbar(c, files)
		if files.Uploading {
			ui.Row(c).Gap(7).AlignItems(ui.Center).Children(func() {
				ui.Spinner(c)
				ui.Text(c, i18n.T("files.uploading", files.UploadName)).FontSize(10).TextColor(t.TextMuted)
			})
		}
		if files.Err != "" {
			ui.Text(c, files.Err).FontSize(10).TextColor(t.Danger).Wrap()
		}
		if files.Notice != "" {
			ui.Text(c, files.Notice).FontSize(10).TextColor(t.Success).Wrap()
		}
		visible := files.Visible()
		switch {
		case len(visible) == 0 && files.Loading:
			ui.Row(c).Gap(7).AlignItems(ui.Center).Children(func() {
				ui.Spinner(c)
				ui.Text(c, i18n.T("files.loading")).FontSize(11).TextColor(t.TextMuted)
			})
		case len(visible) == 0 && files.Filter != "" && files.Filter != app.FileFilterAll:
			emptyPanel(c, i18n.T("files.emptyFiltered"))
		case len(visible) == 0:
			emptyPanel(c, i18n.T("files.empty"))
		default:
			s.filesRows(c, st, visible)
		}
	})
}

// filesUsage renders the quota bar. A zero quota is unlimited; over-quota is
// called out without hiding the byte counts.
func (s *Shell) filesUsage(c *ui.Context, files app.FilesState) {
	t := c.Theme()
	ui.Box(c).FillWidth().Padding(10, 12).Radius(8).Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Center).Children(func() {
			ui.Text(c, i18n.T("files.usage")).FontSize(10).TextColor(t.TextMuted)
			if !files.UsageLoaded {
				ui.Text(c, i18n.T("files.usage.unknown")).FontSize(11).Bold().TextColor(t.TextMuted)
				ui.Box(c).Grow(1)
				return
			}
			label := i18n.T("files.usage.unlimited", i18n.FormatBytes(files.Usage.TotalBytes))
			if files.Usage.HasQuota() {
				label = i18n.T("files.usage.quota", i18n.FormatBytes(files.Usage.TotalBytes), i18n.FormatBytes(files.Usage.QuotaBytes))
			}
			ui.Text(c, label).FontSize(11).Bold()
			if files.Usage.HasQuota() {
				s.quotaBar(c, files.Usage)
			}
			ui.Text(c, i18n.T("files.usage.counts", files.Usage.VerifiedCount, files.Usage.PendingCount)).
				FontSize(9).TextColor(t.TextMuted)
			ui.Box(c).Grow(1)
			if files.Usage.OverQuota {
				ui.Badge(c, i18n.T("files.usage.over")).FontSize(9).TextColor(t.Danger)
			}
		})
	})
}

func (s *Shell) quotaBar(c *ui.Context, usage hubclient.StorageUsage) {
	t := c.Theme()
	const width float32 = 180
	ratio := float32(0)
	if usage.QuotaBytes > 0 {
		ratio = float32(usage.TotalBytes) / float32(usage.QuotaBytes)
	}
	if ratio > 1 {
		ratio = 1
	}
	if ratio < 0 {
		ratio = 0
	}
	color := t.Accent
	if usage.OverQuota {
		color = t.Danger
	}
	ui.Box(c).Width(width).Height(6).Radius(999).Background(t.SurfacePressed).Children(func() {
		if ratio > 0 {
			ui.Box(c).Width(width * ratio).Height(6).Radius(999).Background(color)
		}
	})
}

func (s *Shell) filesToolbar(c *ui.Context, files app.FilesState) {
	t := c.Theme()
	ui.Row(c).FillWidth().Gap(4).Wrap().AlignItems(ui.Center).Children(func() {
		for _, filter := range []string{app.FileFilterAll, app.FileFilterImages, app.FileFilterDocuments} {
			filter := filter
			selected := files.Filter == filter || (files.Filter == "" && filter == app.FileFilterAll)
			chip := ui.Box(c).Key("files-filter-"+filter).Padding(2, 9).Radius(999).
				Background(t.SurfaceHover).Border(1, t.Border).Role(ui.RoleButton).Label(fileFilterLabel(filter)).
				OnClick(func() {
					if s.Actions != nil {
						s.Actions.SetFilesFilter(filter)
					}
				})
			if selected {
				chip.Background(t.Accent).Border(1, t.Accent)
			}
			chip.Children(func() {
				color := t.TextMuted
				if selected {
					color = t.AccentText
				}
				ui.Text(c, fileFilterLabel(filter)).FontSize(10).TextColor(color)
			})
		}
		ui.Box(c).Grow(1)
		ui.Text(c, i18n.T("sessions.total", i18n.FormatNumber(files.Total))).FontSize(10).TextColor(t.TextMuted)
	})
}

func fileFilterLabel(filter string) string {
	switch filter {
	case app.FileFilterImages:
		return i18n.T("files.filter.images")
	case app.FileFilterDocuments:
		return i18n.T("files.filter.documents")
	default:
		return i18n.T("files.filter.all")
	}
}

func (s *Shell) filesRows(c *ui.Context, st app.State, items []hubclient.Attachment) {
	t := c.Theme()
	list := s.filesListState()
	list.Key = func(i int) any {
		if i >= 0 && i < len(items) {
			return items[i].ID
		}
		return i
	}
	now := time.Now()
	ui.List(c, list, len(items), func(i int) {
		item := items[i]
		confirming := st.Files.DeleteConfirm == item.ID
		row := ui.Box(c).Key("file-"+item.ID).FillWidth().Padding(8, 10).Radius(8).
			Background(t.Surface).Border(1, t.Border)
		row.Children(func() {
			ui.Column(c).Gap(5).Children(func() {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Column(c).Gap(2).Grow(1).Children(func() {
						ui.Text(c, item.Filename).FontSize(11).Bold().SingleLine()
						ui.Text(c, fileMetaLine(item, now)).FontSize(9).TextColor(t.TextMuted).SingleLine()
					})
					ui.Badge(c, fileStatusLabel(item.UploadStatus)).FontSize(9).TextColor(fileStatusColor(item.UploadStatus, t))
					if session := fileSessionLabel(st, item); session != "" {
						ui.Text(c, session).FontSize(9).TextColor(t.TextMuted)
					}
					if !confirming {
						s.fileRowActions(c, st, item)
					}
				})
				if confirming {
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
						ui.Text(c, i18n.T("files.delete.confirm", item.Filename)).FontSize(10).TextColor(t.Danger).Wrap()
						ui.Box(c).Grow(1)
						ui.Button(c, i18n.T("files.delete.confirmAction")).Label(i18n.T("files.delete.confirmAction") + " " + item.Filename).
							OnClick(func() {
								if s.Actions != nil {
									s.Actions.ConfirmDeleteAttachment()
								}
							})
						ui.Button(c, i18n.T("common.cancel")).OnClick(func() {
							if s.Actions != nil {
								s.Actions.CancelDeleteAttachment()
							}
						})
					})
				}
			})
		})
	}).Grow(1).FillWidth().Padding(2)
}

func (s *Shell) fileRowActions(c *ui.Context, st app.State, item hubclient.Attachment) {
	t := c.Theme()
	busy := st.Files.DeletingID == item.ID || st.Files.DownloadingID == item.ID || st.Files.PreviewingID == item.ID
	if item.IsImage() {
		ui.Button(c, i18n.T("files.action.preview")).Label(i18n.T("files.action.preview") + " " + item.Filename).
			Disabled(busy).OnClick(func() {
			if s.Actions != nil {
				s.Actions.PreviewAttachment(item.ID)
			}
		})
	}
	ui.Button(c, i18n.T("files.action.download")).Label(i18n.T("files.action.download") + " " + item.Filename).
		Disabled(busy).OnClick(func() {
		if s.Actions != nil {
			s.Actions.DownloadAttachment(item.ID)
		}
	})
	ui.Button(c, i18n.T("files.action.delete")).Label(i18n.T("files.action.delete") + " " + item.Filename).
		Disabled(busy).TextColor(t.Danger).OnClick(func() {
		if s.Actions != nil {
			s.Actions.RequestDeleteAttachment(item.ID)
		}
	})
}

func fileMetaLine(item hubclient.Attachment, now time.Time) string {
	parts := make([]string, 0, 3)
	mimeType := strings.TrimSpace(item.MimeType)
	if mimeType == "" {
		mimeType = i18n.T("common.unknown")
	}
	parts = append(parts, mimeType)
	parts = append(parts, i18n.FormatBytes(item.SizeBytes))
	if !item.CreatedAt.IsZero() {
		parts = append(parts, i18n.FormatRelative(item.CreatedAt, now))
	}
	return strings.Join(parts, " · ")
}

func fileStatusLabel(status string) string {
	switch strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(status)), "UPLOAD_STATUS_") {
	case "PENDING":
		return i18n.T("files.status.pending")
	case "UPLOADED":
		return i18n.T("files.status.uploaded")
	case "VERIFIED":
		return i18n.T("files.status.verified")
	case "FAILED":
		return i18n.T("files.status.failed")
	default:
		return i18n.T("common.unknown")
	}
}

func fileStatusColor(status string, t *ui.Theme) ui.Color {
	switch strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(status)), "UPLOAD_STATUS_") {
	case "VERIFIED":
		return t.Success
	case "FAILED":
		return t.Danger
	case "PENDING", "UPLOADED":
		return t.Warning
	default:
		return t.TextMuted
	}
}

// fileSessionLabel resolves the attachment's session and, when the session
// browser knows it, its task. It never invents an association.
func fileSessionLabel(st app.State, item hubclient.Attachment) string {
	if item.SessionID == "" {
		return ""
	}
	for _, session := range st.Sessions.Items {
		if session.ID != item.SessionID {
			continue
		}
		label := sessionTitle(session)
		if session.TaskID != "" {
			label += " · " + shortID(session.TaskID)
		}
		return label
	}
	return shortID(item.SessionID)
}

// attachmentPreview is the shared modal for Files and session attachment
// blocks. Images render inline; other types offer a download.
func (s *Shell) attachmentPreview(c *ui.Context, st app.State) {
	if st.Preview == nil {
		s.previewOpen = false
		return
	}
	t := c.Theme()
	preview := st.Preview
	s.previewOpen = true
	ui.Modal(c, &s.previewOpen, func() {
		ui.Text(c, preview.Attachment.Filename).FontSize(15).Bold().SingleLine()
		ui.Text(c, i18n.T("files.preview.meta", preview.Attachment.MimeType, i18n.FormatBytes(preview.Attachment.SizeBytes))).
			FontSize(10).TextColor(t.TextMuted)
		if preview.Err != "" {
			ui.Text(c, preview.Err).FontSize(11).TextColor(t.Danger).Wrap()
		} else if preview.Image {
			if src, err := ui.DecodeImage(preview.Data); err == nil {
				w, h := ui.ImageSize(src)
				width, height := float32(520), float32(360)
				if w > 0 && h > 0 {
					scale := width / w
					if height/h < scale {
						scale = height / h
					}
					width, height = w*scale, h*scale
				}
				ui.Image(c, src).Width(width).Height(height)
			} else {
				ui.Text(c, i18n.T("files.preview.decodeFailed")).FontSize(11).TextColor(t.Danger).Wrap()
			}
		} else {
			ui.Text(c, i18n.T("files.preview.notImage")).FontSize(11).TextColor(t.TextMuted).Wrap()
		}
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Box(c).Grow(1)
			ui.Button(c, i18n.T("files.preview.download")).OnClick(func() {
				if s.Actions != nil {
					s.Actions.DownloadAttachment(preview.Attachment.ID)
				}
			})
			ui.PrimaryButton(c, i18n.T("common.close")).OnClick(func() {
				s.previewOpen = false
				if s.Actions != nil {
					s.Actions.ClosePreview()
				}
			})
		})
	})
	if !s.previewOpen && s.Actions != nil {
		s.Actions.ClosePreview()
	}
}
