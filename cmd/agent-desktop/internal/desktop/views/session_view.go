package views

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/markdown"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/sessions"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

type diffEntry struct {
	key   string
	state *editor.DiffState
}

func (s *Shell) sessionListState() *ui.ListState {
	if s.sessionList == nil {
		s.sessionList = &ui.ListState{}
	}
	return s.sessionList
}

func (s *Shell) thinkingState(key string) *bool {
	if s.thinkingOpen == nil {
		s.thinkingOpen = map[string]*bool{}
	}
	open := s.thinkingOpen[key]
	if open == nil {
		open = new(bool)
		s.thinkingOpen[key] = open
	}
	return open
}

func (s *Shell) diffState(block sessions.Block) *editor.DiffState {
	if block.Diff == nil {
		return nil
	}
	oldText, newText := block.Diff.Pair()
	key := block.MessageID + ":" + fmt.Sprint(block.SeqIndex) + "\x00" + oldText + "\x00" + newText
	if s.diffs == nil {
		s.diffs = map[string]*diffEntry{}
	}
	id := block.MessageID + ":" + fmt.Sprint(block.SeqIndex)
	if entry := s.diffs[id]; entry != nil && entry.key == key {
		return entry.state
	}
	state := &editor.DiffState{
		Old:          editor.NewBuffer(oldText),
		New:          editor.NewBuffer(newText),
		Layout:       editor.DiffUnified,
		ContextLines: 3,
		HunkActions:  true,
	}
	s.diffs[id] = &diffEntry{key: key, state: state}
	return state
}

func (s *Shell) sessionView(c *ui.Context, st app.State) {
	session := s.currentSession(st)
	if session.SessionID == "" {
		emptyPanel(c, i18n.T("session.empty"))
		return
	}
	if s.sessionDraft != session.Composer.Draft {
		// A send, rollback or session switch changed the draft in app state;
		// adopt it so the bound TextArea shows the authoritative text.
		s.sessionDraft = session.Composer.Draft
	}
	ui.Column(c).Grow(1).FillHeight().Gap(8).Children(func() {
		s.sessionHeader(c, st, session)
		if session.Restore != nil {
			s.restoreDialog(c, st, session)
		}
		if session.Err != "" {
			ui.Box(c).FillWidth().Padding(6, 10).Radius(6).Background(c.Theme().Surface).Children(func() {
				ui.Text(c, session.Err).FontSize(10).TextColor(c.Theme().Danger).Wrap()
			})
		}
		if session.RestoreStatus != nil {
			s.restoreStatus(c, st, session)
		}
		s.sessionBlocks(c, st, session)
		s.sessionComposer(c, st, session)
	})
}

func (s *Shell) sessionHeader(c *ui.Context, st app.State, session app.SessionState) {
	t := c.Theme()
	pending := pendingApprovalsFor(st, session.SessionID)
	ui.Column(c).FillWidth().Gap(6).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, i18n.T("session.header", session.SessionID)).FontSize(14).Bold()
			ui.Badge(c, sessionStatusLabel(session.Status)).FontSize(10)
			if session.Streaming {
				ui.Badge(c, i18n.T("session.streaming")).FontSize(10).TextColor(t.Success)
			}
			if session.Unread {
				ui.Badge(c, i18n.T("session.unread")).FontSize(10).TextColor(t.Warning)
			}
			if session.Reconnecting {
				ui.Badge(c, i18n.T("session.reconnecting", session.RetryAttempts)).FontSize(10).TextColor(t.Warning)
			}
			ui.Box(c).Grow(1)
			ui.Text(c, sourceLabel(session.Source)).FontSize(11).TextColor(t.TextMuted)
			if session.Source == app.SourceCache && !session.LoadedAt.IsZero() {
				ui.Text(c, i18n.T("common.cachedAt", i18n.FormatTimeOfDay(session.LoadedAt))).FontSize(11).TextColor(t.TextMuted)
			}
			ui.Text(c, "Last-Event-ID "+cursorLabel(session.LastEventID)).FontSize(11).TextColor(t.TextMuted)
		})
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
			follow := i18n.T("session.follow.pause")
			if !session.FollowEnd {
				follow = i18n.T("session.follow.resume")
			}
			ui.Button(c, follow).OnClick(func() {
				if s.Actions != nil {
					if session.FollowEnd {
						s.Actions.SetFollowEnd(false)
					} else {
						s.Actions.ScrollSessionToEnd()
					}
				}
			})
			ui.Button(c, i18n.T("session.refresh")).OnClick(func() {
				if s.Actions != nil {
					s.Actions.RefreshSession()
				}
			})
			if session.Reconnecting {
				ui.PrimaryButton(c, i18n.T("session.reconnect")).OnClick(func() {
					if s.Actions != nil {
						s.Actions.ReconnectSession()
					}
				})
			}
			if len(pending) > 0 {
				first := pending[0].ID
				ui.PrimaryButton(c, i18n.T("session.pendingApprovals", len(pending))).OnClick(func() {
					if s.Actions != nil {
						s.Actions.SelectApproval(first)
					}
				})
			}
			if session.HeadMessageID != "" {
				ui.Text(c, "head "+shortID(session.HeadMessageID)).FontSize(10).TextColor(t.TextMuted)
			}
			if session.Summary != "" {
				ui.Text(c, i18n.T("session.summary", session.Summary)).FontSize(10).TextColor(t.TextMuted).Wrap()
			}
			if label := budgetLabel(session); label != "" {
				ui.Text(c, label).FontSize(10).TextColor(t.TextMuted)
			}
		})
		s.checkpointBar(c, st, session)
	})
}

func (s *Shell) checkpointBar(c *ui.Context, st app.State, session app.SessionState) {
	t := c.Theme()
	readOnly := st.SessionReadOnly()
	ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Text(c, i18n.T("session.checkpoints")).FontSize(10).TextColor(t.TextMuted)
		ui.PrimaryButton(c, i18n.T("session.checkpoint.pick")).Disabled(readOnly).OnClick(func() {
			if s.Actions != nil {
				s.Actions.OpenCheckpointPicker()
			}
		})
		ui.TextInput(c, &s.checkpointInput).Placeholder(i18n.T("session.checkpoint.inputPlaceholder")).Width(300).Disabled(readOnly)
		ui.Button(c, i18n.T("session.checkpoint.restoreByID")).Disabled(readOnly).OnClick(func() {
			if s.Actions != nil {
				s.Actions.RequestRestoreCheckpoint(s.checkpointInput)
			}
		})
		for _, ref := range session.Checkpoints {
			ref := ref
			label := ref.Label
			if label == "" {
				label = shortID(ref.ID)
			}
			ui.Button(c, i18n.T("session.checkpoint.restoreChip", label)).Disabled(readOnly).OnClick(func() {
				if s.Actions != nil {
					s.Actions.SelectCheckpointForRestore(ref)
				}
			})
		}
	})
	ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Field(c, i18n.T("session.checkpoint.label"), func() {
			ui.TextInput(c, &s.checkpointLabel).Placeholder(i18n.T("session.checkpoint.labelPlaceholder")).Width(240).Disabled(readOnly)
		})
		canCreate := !readOnly && session.HeadMessageID != "" && !session.CheckpointCreating
		create := ui.Button(c, i18n.T("session.checkpoint.create")).Disabled(!canCreate)
		create.OnClick(func() {
			if s.Actions != nil {
				s.Actions.CreateCheckpoint(s.checkpointLabel)
				s.checkpointLabel = ""
			}
		})
		if session.CheckpointCreating {
			ui.Spinner(c)
		}
		filesNote := i18n.T("session.checkpoint.filesNote")
		if !app.DestructiveRestoreEnabled() {
			filesNote = i18n.T("session.checkpoint.filesNoteConversationOnly")
		}
		ui.Text(c, filesNote).FontSize(9).TextColor(t.TextMuted).Wrap()
	})
}

func (s *Shell) restoreDialog(c *ui.Context, st app.State, session app.SessionState) {
	dialog := session.Restore
	if dialog.Step == app.RestoreStepPick {
		s.checkpointPicker(c, st, session)
		return
	}
	t := c.Theme()
	conversationOnly := !app.DestructiveRestoreEnabled() ||
		(dialog.Selected.MetadataLoaded && strings.TrimSpace(dialog.Selected.GitTreeSHA) == "")
	title := i18n.T("session.restore.warnTitle")
	body := i18n.T("session.restore.warnBody", checkpointDisplayName(dialog))
	if conversationOnly {
		title = i18n.T("session.restore.warnTitleConversationOnly")
		body = i18n.T("session.restore.warnBodyConversationOnly", checkpointDisplayName(dialog))
	}
	button := i18n.T("session.restore.continue")
	if dialog.Step >= app.RestoreStepConfirm {
		title = i18n.T("session.restore.confirmTitle")
		body = i18n.T("session.restore.confirmBody", shortID(session.SessionID), checkpointDisplayName(dialog))
		if conversationOnly {
			title = i18n.T("session.restore.confirmTitleConversationOnly")
			body = i18n.T("session.restore.confirmBodyConversationOnly", shortID(session.SessionID), checkpointDisplayName(dialog))
		}
		button = i18n.T("session.restore.confirm")
	}
	if meta := checkpointMetaLine(dialog.Selected); meta != "" {
		body += " " + meta
	}
	if dialog.FencingToken > 0 {
		body += i18n.T("session.restore.fencing", dialog.FencingToken)
	} else {
		body += i18n.T("session.restore.activeEpochNote")
	}
	if dialog.SafetySnapshot && !conversationOnly {
		body += i18n.T("session.restore.safety")
	}
	ui.Box(c).FillWidth().Padding(10, 12).Radius(8).Background(t.Surface).Border(1, t.Danger).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			ui.Text(c, title).FontSize(12).Bold().TextColor(t.Danger)
			ui.Text(c, body).FontSize(11).Wrap()
			if dialog.Error != "" {
				ui.Text(c, dialog.Error).FontSize(10).TextColor(t.Danger).Wrap()
			}
			ui.Row(c).Gap(8).Children(func() {
				ui.PrimaryButton(c, button).Disabled(st.SessionRestoreBlocked()).OnClick(func() {
					if s.Actions != nil {
						s.Actions.ConfirmRestoreCheckpoint()
					}
				})
				ui.Button(c, i18n.T("common.cancel")).OnClick(func() {
					if s.Actions != nil {
						s.Actions.CancelRestoreCheckpoint()
					}
				})
			})
		})
	})
}

// restoreStatus renders the durable/partial result of a combined worktree +
// conversation restore. A partial state (disk restored, Hub pending) is never
// shown as full success and offers an idempotent retry.
func (s *Shell) restoreStatus(c *ui.Context, st app.State, session app.SessionState) {
	status := session.RestoreStatus
	if status == nil {
		return
	}
	t := c.Theme()
	checkpoint := status.CheckpointID
	if status.Selected.Label != "" {
		checkpoint = status.Selected.Label
	}
	body := ""
	accent := t.Accent
	switch {
	case status.InProgress:
		if app.DestructiveRestoreEnabled() {
			body = i18n.T("session.restore.statusProgress", checkpointDisplay(status.CheckpointID, status.Selected), status.Stage)
		} else {
			body = i18n.T("session.restore.statusProgressConversationOnly", checkpointDisplay(status.CheckpointID, status.Selected))
		}
	case status.CompletionPending:
		body = i18n.T("session.restore.statusCompletionPending", status.Error)
		accent = t.Warning
	case status.Partial:
		body = i18n.T("session.restore.statusPartial", checkpoint, status.Error)
		accent = t.Warning
	case status.Complete:
		if app.DestructiveRestoreEnabled() && status.DiskRestored {
			body = i18n.T("session.restore.statusDone", checkpoint)
		} else {
			body = i18n.T("session.restore.statusDoneConversationOnly", checkpoint)
		}
		accent = t.Success
	case status.Error != "":
		body = i18n.T("session.restore.statusFailed", status.Error)
		accent = t.Danger
	default:
		return
	}
	ui.Box(c).FillWidth().Padding(8, 10).Radius(6).Background(t.Surface).Border(1, accent).Children(func() {
		ui.Column(c).Gap(4).Children(func() {
			ui.Text(c, i18n.T("session.restore.statusTitle")).FontSize(11).Bold().TextColor(accent)
			ui.Text(c, body).FontSize(10).Wrap()
			if status.Partial && status.SafetyRef != "" {
				ui.Text(c, i18n.T("session.checkpoint.safetyBadge")+": "+status.SafetyRef).FontSize(9).TextColor(t.TextMuted).Wrap()
			}
			if status.Retryable && !status.InProgress && !st.SessionRestoreBlocked() {
				ui.PrimaryButton(c, i18n.T("session.restore.retry")).OnClick(func() {
					if s.Actions != nil {
						s.Actions.RetryRestoreCheckpoint()
					}
				})
			}
		})
	})
}

func checkpointDisplay(id string, ref app.CheckpointRef) string {
	if ref.Label != "" {
		return ref.Label + " (" + shortID(id) + ")"
	}
	return shortID(id)
}

// checkpointPicker renders the selectable checkpoint list with a refresh
// action and a manual-id fallback. Selecting an entry advances to the first
// destructive confirmation.
func (s *Shell) checkpointPicker(c *ui.Context, st app.State, session app.SessionState) {
	t := c.Theme()
	dialog := session.Restore
	readOnly := st.SessionReadOnly()
	refs := session.Checkpoints
	if s.checkpointList == nil {
		s.checkpointList = &ui.ListState{}
	}
	list := s.checkpointList
	list.Key = func(i int) any {
		if i >= 0 && i < len(refs) {
			return refs[i].ID
		}
		return i
	}

	ui.Box(c).FillWidth().Padding(10, 12).Radius(8).Background(t.Surface).Border(1, t.Accent).Children(func() {
		ui.Column(c).Gap(8).Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, i18n.T("session.checkpoint.pick")).FontSize(12).Bold()
				ui.Button(c, i18n.T("session.checkpoint.refresh")).Disabled(readOnly || session.CheckpointsLoading).OnClick(func() {
					if s.Actions != nil {
						s.Actions.RefreshCheckpoints()
					}
				})
				if session.CheckpointsLoading {
					ui.Badge(c, i18n.T("session.checkpoint.loading")).FontSize(10).TextColor(t.TextMuted)
				} else if !session.CheckpointsLoadedAt.IsZero() {
					ui.Text(c, i18n.T("session.checkpoint.loaded", i18n.FormatTimeOfDay(session.CheckpointsLoadedAt))).FontSize(10).TextColor(t.TextMuted)
				}
				ui.Box(c).Grow(1)
				ui.Button(c, i18n.T("common.close")).OnClick(func() {
					if s.Actions != nil {
						s.Actions.CancelRestoreCheckpoint()
					}
				})
			})
			if session.CheckpointsErr != "" {
				ui.Text(c, session.CheckpointsErr).FontSize(10).TextColor(t.Danger).Wrap()
			}
			if dialog.Error != "" {
				ui.Text(c, dialog.Error).FontSize(10).TextColor(t.Danger).Wrap()
			}
			if len(refs) == 0 {
				ui.Text(c, i18n.T("session.checkpoint.empty")).FontSize(10).TextColor(t.TextMuted).Wrap()
			} else {
				ui.Box(c).FillWidth().Height(200).Radius(6).Border(1, t.Border).Children(func() {
					ui.List(c, list, len(refs), func(i int) {
						s.checkpointRow(c, st, refs[i])
					}).Grow(1).FillWidth().Padding(2)
				})
			}
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Text(c, i18n.T("session.checkpoint.manual")).FontSize(10).TextColor(t.TextMuted)
				ui.TextInput(c, &s.checkpointInput).Placeholder(i18n.T("session.checkpoint.idPlaceholder")).Width(320).Disabled(readOnly)
				ui.Button(c, i18n.T("session.checkpoint.useID")).Disabled(readOnly).OnClick(func() {
					if s.Actions != nil {
						s.Actions.RequestRestoreCheckpoint(s.checkpointInput)
					}
				})
			})
		})
	})
}

func (s *Shell) checkpointRow(c *ui.Context, st app.State, ref app.CheckpointRef) {
	t := c.Theme()
	readOnly := st.SessionReadOnly()
	label := ref.Label
	if label == "" {
		label = i18n.T("session.checkpoint.fallback", shortID(ref.ID))
	}
	box := ui.Box(c).Key("checkpoint-"+ref.ID).FillWidth().Padding(8).Radius(6).
		Background(t.Background).Border(1, t.Border)
	if !readOnly {
		box.OnClick(func() {
			if s.Actions != nil {
				s.Actions.SelectCheckpointForRestore(ref)
			}
		})
	}
	box.Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
			ui.Text(c, label).FontSize(11).Bold()
			if ref.IsSafetySnapshot {
				ui.Badge(c, i18n.T("session.checkpoint.safetyBadge")).FontSize(9).TextColor(t.Warning)
			}
			if ref.FromApproval {
				ui.Badge(c, i18n.T("session.checkpoint.fromApproval")).FontSize(9).TextColor(t.Accent)
			}
			if ref.GitBranchName != "" {
				ui.Badge(c, ref.GitBranchName).FontSize(9)
			}
			if ref.GitTreeSHA != "" {
				ui.Text(c, i18n.T("session.checkpoint.tree", shortID(ref.GitTreeSHA))).FontSize(9).TextColor(t.TextMuted)
			}
			ui.Box(c).Grow(1)
			if !ref.CreatedAt.IsZero() {
				ui.Text(c, i18n.FormatShortDateTimeSeconds(ref.CreatedAt.Local())).FontSize(9).TextColor(t.TextMuted)
			}
			if !readOnly {
				ui.Button(c, i18n.T("session.checkpoint.restore")).OnClick(func() {
					if s.Actions != nil {
						s.Actions.SelectCheckpointForRestore(ref)
					}
				})
			}
		})
	})
}

// checkpointDisplayName prefers the selected checkpoint's label over its raw id.
func checkpointDisplayName(dialog *app.RestoreDialog) string {
	if dialog.Selected.Label != "" && dialog.Selected.ID == dialog.CheckpointID {
		return dialog.Selected.Label
	}
	return shortID(dialog.CheckpointID)
}

// checkpointMetaLine summarizes the selected checkpoint's repo context.
func checkpointMetaLine(ref app.CheckpointRef) string {
	if ref.ID == "" {
		return ""
	}
	parts := make([]string, 0, 3)
	if ref.GitBranchName != "" {
		parts = append(parts, i18n.T("session.checkpoint.branch", ref.GitBranchName))
	}
	if ref.GitTreeSHA != "" {
		parts = append(parts, i18n.T("session.checkpoint.tree", shortID(ref.GitTreeSHA)))
	}
	if !ref.CreatedAt.IsZero() {
		parts = append(parts, i18n.T("session.checkpoint.createdAt", i18n.FormatDateTime(ref.CreatedAt.Local())))
	}
	if len(parts) == 0 {
		return ""
	}
	return i18n.JoinSentence(parts)
}

func (s *Shell) sessionBlocks(c *ui.Context, st app.State, session app.SessionState) {
	t := c.Theme()
	ui.Column(c).Grow(1).FillHeight().Gap(6).Children(func() {
		s.sessionHistoryBar(c, st, session)
		if len(session.Blocks) == 0 {
			emptyPanel(c, i18n.T("session.emptyMessages"))
			return
		}
		first := firstBlockPerMessage(session.Blocks)
		blocks := session.Blocks
		list := s.sessionListState()
		list.FollowEnd = session.FollowEnd
		list.FollowAnimation = &ui.Smooth
		list.Key = func(i int) any {
			if i < 0 || i >= len(blocks) {
				return i
			}
			return blocks[i].MessageID + ":" + fmt.Sprint(blocks[i].SeqIndex)
		}
		ui.Box(c).Grow(1).FillWidth().Radius(8).Border(1, t.Border).Children(func() {
			ui.List(c, list, len(blocks), func(i int) {
				s.sessionBlock(c, st, blocks[i], first[i])
			}).Grow(1).FillWidth().Padding(4)
		})
	})
}

// sessionHistoryBar is the backward ListMessages pager above the transcript.
func (s *Shell) sessionHistoryBar(c *ui.Context, st app.State, session app.SessionState) {
	t := c.Theme()
	readOnly := st.SessionReadOnly()
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Button(c, i18n.T("session.loadOlder")).
			Disabled(readOnly || session.HistoryLoading || session.HistoryExhausted).
			OnClick(func() {
				if s.Actions != nil {
					s.Actions.LoadOlderMessages()
				}
			})
		switch {
		case session.HistoryLoading:
			ui.Spinner(c)
			ui.Text(c, i18n.T("session.loadingOlder")).FontSize(10).TextColor(t.TextMuted)
		case session.HistoryExhausted:
			ui.Text(c, i18n.T("session.noOlder")).FontSize(10).TextColor(t.TextMuted)
		}
		if session.HistoryErr != "" {
			ui.Text(c, session.HistoryErr).FontSize(10).TextColor(t.Danger).Wrap()
		}
		if session.AttachmentsLoading {
			ui.Spinner(c)
		}
		if session.AttachmentsErr != "" {
			ui.Text(c, session.AttachmentsErr).FontSize(10).TextColor(t.Warning).Wrap()
		}
	})
}

func (s *Shell) sessionBlock(c *ui.Context, st app.State, block sessions.Block, first bool) {
	t := c.Theme()
	ui.Column(c).FillWidth().Gap(4).Padding(4, 6).Children(func() {
		if first {
			ui.Row(c).FillWidth().Gap(6).Children(func() {
				ui.Text(c, roleLabel(block.Role)).FontSize(10).Bold().TextColor(t.TextMuted)
				ui.Text(c, shortID(block.MessageID)).FontSize(9).TextColor(t.TextMuted)
				ui.Box(c).Grow(1)
			})
			ui.Divider(c)
		}
		switch block.Type {
		case sessions.BlockThinking:
			s.thinkingBlock(c, block)
		case sessions.BlockToolUse:
			s.toolUseBlock(c, st, block)
		case sessions.BlockToolResult:
			s.toolResultBlock(c, st, block)
		case sessions.BlockAttachment:
			s.attachmentBlock(c, st, block)
		default:
			if strings.TrimSpace(block.Content) == "" {
				ui.Text(c, "…").FontSize(11).TextColor(t.TextMuted)
			} else {
				ui.Box(c).FillWidth().Children(func() {
					markdown.Stream(c, block.Content, &markdown.Options{})
				})
			}
		}
	})
}

func (s *Shell) thinkingBlock(c *ui.Context, block sessions.Block) {
	text := block.Content
	if block.Thinking != nil && block.Thinking.Text != "" {
		text = block.Thinking.Text
	}
	key := block.MessageID + ":" + fmt.Sprint(block.SeqIndex)
	label := i18n.T("session.thinking")
	if block.Thinking != nil && block.Thinking.Signature != "" {
		label += i18n.T("session.thinking.signature")
	}
	ui.Collapsible(c, label, s.thinkingState(key), func() {
		ui.Box(c).Padding(6, 8).Radius(6).Background(c.Theme().Surface).Children(func() {
			ui.Text(c, text).FontSize(11).TextColor(c.Theme().TextMuted).Wrap()
		})
	})
}

func (s *Shell) toolUseBlock(c *ui.Context, st app.State, block sessions.Block) {
	t := c.Theme()
	ui.Box(c).FillWidth().Padding(6, 8).Radius(6).Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(4).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				label := i18n.T("session.toolUse")
				if block.ToolName != "" {
					label += " · " + block.ToolName
				}
				ui.Text(c, label).FontSize(11).Bold()
				if block.ToolCallID != "" {
					ui.Text(c, shortID(block.ToolCallID)).FontSize(9).TextColor(t.TextMuted)
				}
				ui.Box(c).Grow(1)
				s.blockStatus(c, block)
			})
			if strings.TrimSpace(block.ToolArguments) != "" {
				redacted, _ := protocol.RedactJSON([]byte(block.ToolArguments))
				ui.Text(c, truncate(string(redacted), 600)).FontSize(10).TextColor(t.TextMuted).Wrap()
			}
			if strings.TrimSpace(block.Content) != "" {
				ui.Text(c, truncate(block.Content, 1200)).FontSize(10).Wrap()
			}
			s.approvalJump(c, st, block)
		})
	})
}

func (s *Shell) toolResultBlock(c *ui.Context, st app.State, block sessions.Block) {
	t := c.Theme()
	ui.Box(c).FillWidth().Padding(6, 8).Radius(6).Background(t.Background).Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(4).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Text(c, i18n.T("session.toolResult")).FontSize(11).Bold()
				ui.Box(c).Grow(1)
				s.blockStatus(c, block)
			})
			if diff := s.diffState(block); diff != nil {
				ui.Text(c, i18n.T("session.diff")).FontSize(10).TextColor(t.TextMuted)
				ui.Box(c).FillWidth().Height(260).Radius(6).Border(1, t.Border).Children(func() {
					editor.DiffView(c, diff).Grow(1).FillWidth()
				})
			} else if strings.TrimSpace(block.Content) != "" {
				ui.Text(c, truncate(block.Content, 2000)).FontSize(10).Wrap()
			}
			s.approvalJump(c, st, block)
		})
	})
}

func (s *Shell) attachmentBlock(c *ui.Context, st app.State, block sessions.Block) {
	t := c.Theme()
	id := block.AttachmentID
	if id == "" {
		id = shortID(block.ID)
	}
	meta, ok := st.Session.Attachments[block.AttachmentID]
	if !ok || block.AttachmentID == "" {
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, i18n.T("session.attachment")).FontSize(11).Bold()
			ui.Text(c, i18n.T("session.attachment.missing", id)).FontSize(10).TextColor(t.TextMuted)
			if block.Content != "" {
				ui.Text(c, truncate(block.Content, 400)).FontSize(10).TextColor(t.TextMuted).Wrap()
			}
		})
		return
	}
	ui.Box(c).FillWidth().Padding(6, 8).Radius(6).Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(4).Children(func() {
			ui.Row(c).FillWidth().Gap(7).AlignItems(ui.Center).Children(func() {
				ui.Text(c, i18n.T("session.attachment")).FontSize(11).Bold()
				ui.Text(c, meta.Filename).FontSize(11).Bold().Grow(1).SingleLine()
				ui.Badge(c, fileStatusLabel(meta.UploadStatus)).FontSize(9).TextColor(fileStatusColor(meta.UploadStatus, t))
			})
			ui.Row(c).FillWidth().Gap(7).AlignItems(ui.Center).Wrap().Children(func() {
				mimeType := strings.TrimSpace(meta.MimeType)
				if mimeType == "" {
					mimeType = i18n.T("common.unknown")
				}
				ui.Text(c, i18n.T("session.attachment.size", mimeType, i18n.FormatBytes(meta.SizeBytes))).
					FontSize(9).TextColor(t.TextMuted)
				ui.Box(c).Grow(1)
				if meta.IsImage() {
					ui.Button(c, i18n.T("session.attachment.preview")).
						Label(i18n.T("session.attachment.preview") + " " + meta.Filename).
						OnClick(func() {
							if s.Actions != nil {
								s.Actions.PreviewAttachment(meta.ID)
							}
						})
				}
				ui.Button(c, i18n.T("session.attachment.download")).
					Label(i18n.T("session.attachment.download") + " " + meta.Filename).
					OnClick(func() {
						if s.Actions != nil {
							s.Actions.DownloadAttachment(meta.ID)
						}
					})
			})
		})
	})
}

func (s *Shell) blockStatus(c *ui.Context, block sessions.Block) {
	label := i18n.T("session.block.streaming")
	color := c.Theme().Warning
	if block.Status == sessions.BlockCompleted {
		label = i18n.T("session.block.completed")
		color = c.Theme().Success
	}
	ui.Badge(c, label).FontSize(9).TextColor(color)
}

func (s *Shell) approvalJump(c *ui.Context, st app.State, block sessions.Block) {
	if block.ApprovalID == "" {
		return
	}
	id := block.ApprovalID
	ui.Row(c).Gap(6).Children(func() {
		ui.Text(c, i18n.T("session.approvalNeeded")).FontSize(10).TextColor(c.Theme().Warning)
		ui.Button(c, i18n.T("session.approvalButton", shortID(id))).OnClick(func() {
			if s.Actions != nil {
				s.Actions.SelectApproval(id)
			}
		})
	})
}

// sessionComposer is the follow-up message footer. Enter sends, Shift+Enter
// inserts a newline (MyGo's TextArea OnTextKey). Attachments upload through the
// app action with a session-scoped presigned URL.
func (s *Shell) sessionComposer(c *ui.Context, st app.State, session app.SessionState) {
	t := c.Theme()
	composer := session.Composer
	mode := st.SessionComposerMode()
	statusColor := t.TextMuted
	switch mode {
	case app.ComposerModeReady:
		statusColor = t.Success
	case app.ComposerModeWorking, app.ComposerModeWaiting:
		statusColor = t.Warning
	case app.ComposerModeTerminal:
		statusColor = t.TextMuted
	}
	ui.Box(c).FillWidth().Padding(8, 10).Radius(8).Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Text(c, composerStatusLabel(st)).FontSize(11).Bold().TextColor(statusColor)
				if composer.Pending != nil {
					ui.Badge(c, i18n.T("session.composer.pending")).FontSize(9).TextColor(t.Warning)
				}
				if composer.Sending {
					ui.Spinner(c)
					ui.Text(c, i18n.T("session.composer.sending")).FontSize(9).TextColor(t.TextMuted)
				}
				if composer.Uploading {
					ui.Spinner(c)
					ui.Text(c, i18n.T("session.composer.uploading", composer.UploadName)).FontSize(9).TextColor(t.TextMuted)
				}
				ui.Box(c).Grow(1)
				ui.Button(c, i18n.T("session.composer.close")).
					Label(i18n.T("session.composer.close")).
					Disabled(!st.SessionCanClose()).
					OnClick(func() {
						if s.Actions != nil {
							s.Actions.RequestCloseSession()
						}
					})
			})
			if composer.CloseConfirm {
				s.sessionCloseConfirm(c, st, session)
			}
			if composer.Err != "" {
				ui.Text(c, composer.Err).FontSize(10).TextColor(t.Danger).Wrap()
			}
			if composer.Notice != "" {
				ui.Text(c, composer.Notice).FontSize(10).TextColor(t.Success).Wrap()
			}
			if len(composer.Attachments) > 0 {
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
					for _, att := range composer.Attachments {
						att := att
						ui.Box(c).Padding(3, 6).Radius(5).Background(t.Background).Border(1, t.Border).Children(func() {
							ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
								ui.Text(c, i18n.T("session.composer.attachmentSize", att.Filename, i18n.FormatBytes(att.SizeBytes))).
									FontSize(9).TextColor(t.TextMuted).SingleLine()
								ui.Button(c, "✕").
									Label(i18n.T("session.composer.attachmentRemove", att.Filename)).
									OnClick(func() {
										if s.Actions != nil {
											s.Actions.RemoveSessionAttachment(att.ID)
										}
									})
							})
						})
					}
				})
			}
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.End).Children(func() {
				input := ui.TextArea(c, &s.sessionDraft).
					Label(i18n.T("session.composer.field")).
					Placeholder(i18n.T("session.composer.placeholder")).
					Disabled(!st.SessionCanCompose()).
					Height(64).Grow(1)
				input.OnChange(func() {
					if s.Actions != nil {
						s.Actions.SetSessionDraft(s.sessionDraft)
					}
				})
				input.OnTextKey(func(k ui.TextKey) bool {
					if k.Key != ui.KeyEnter || k.Mods != 0 {
						// Shift+Enter keeps the text area's newline.
						return false
					}
					if s.Actions == nil || !st.SessionCanSend() {
						return false
					}
					s.Actions.SetSessionDraft(k.Text())
					s.Actions.SendSessionMessage()
					k.SetText("")
					s.sessionDraft = ""
					return true
				})
				ui.Column(c).Gap(6).Children(func() {
					ui.PrimaryButton(c, i18n.T("session.composer.send")).
						Label(i18n.T("session.composer.send")).
						Disabled(!st.SessionCanSend()).
						OnClick(func() {
							if s.Actions != nil {
								s.Actions.SendSessionMessage()
							}
						})
					ui.Button(c, i18n.T("session.composer.attach")).
						Label(i18n.T("session.composer.attach")).
						Disabled(!st.SessionCanAttach()).
						OnClick(func() {
							if s.Actions != nil {
								s.Actions.AddSessionAttachment()
							}
						})
				})
			})
		})
	})
}

func (s *Shell) sessionCloseConfirm(c *ui.Context, st app.State, session app.SessionState) {
	t := c.Theme()
	ui.Box(c).FillWidth().Padding(8, 10).Radius(6).Background(t.Background).Border(1, t.Danger).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			ui.Text(c, i18n.T("session.composer.closeTitle")).FontSize(11).Bold().TextColor(t.Danger)
			ui.Text(c, i18n.T("session.composer.closeBody", shortID(session.SessionID))).FontSize(10).Wrap()
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.PrimaryButton(c, i18n.T("session.composer.closeConfirm")).
					Label(i18n.T("session.composer.closeConfirm")).
					Disabled(!st.SessionCanClose()).
					OnClick(func() {
						if s.Actions != nil {
							s.Actions.ConfirmCloseSession()
						}
					})
				ui.Button(c, i18n.T("common.cancel")).OnClick(func() {
					if s.Actions != nil {
						s.Actions.CancelCloseSession()
					}
				})
				if session.Composer.Closing {
					ui.Spinner(c)
					ui.Text(c, i18n.T("session.composer.closing")).FontSize(9).TextColor(t.TextMuted)
				}
			})
		})
	})
}

func composerStatusLabel(st app.State) string {
	if st.Offline {
		return i18n.T("session.composer.status.offline")
	}
	switch st.SessionComposerMode() {
	case app.ComposerModeReady:
		return i18n.T("session.composer.status.ready")
	case app.ComposerModeWorking:
		return i18n.T("session.composer.status.working")
	case app.ComposerModeTerminal:
		return i18n.T("session.composer.status.terminal")
	case app.ComposerModeNone:
		return i18n.T("session.composer.status.noSession")
	default:
		return i18n.T("session.composer.status.waiting")
	}
}

// budgetLabel renders the session's spend against its budget. Empty when the
// Hub snapshot carried no budget fields yet.
func budgetLabel(session app.SessionState) string {
	spent := strings.TrimSpace(session.SpentUSD)
	max := strings.TrimSpace(session.MaxBudgetUSD)
	reserved := strings.TrimSpace(session.ReservedBudgetUSD)
	if spent == "" && max == "" && reserved == "" {
		return ""
	}
	label := i18n.T("session.budget")
	if spent != "" {
		label += i18n.T("session.budget.spent", spent)
	}
	if max != "" {
		label += i18n.T("session.budget.max", max)
	}
	if reserved != "" {
		label += i18n.T("session.budget.reserved", reserved)
	}
	return label
}

func pendingApprovalsFor(st app.State, sessionID string) []hubclient.Approval {
	out := make([]hubclient.Approval, 0, 2)
	for _, item := range st.Approvals.Items {
		if item.SessionID != sessionID {
			continue
		}
		status := strings.TrimPrefix(item.Status, "APPROVAL_STATUS_")
		if status == "" || status == "PENDING" {
			out = append(out, item)
		}
	}
	return out
}

func firstBlockPerMessage(blocks []sessions.Block) map[int]bool {
	seen := map[string]bool{}
	first := make(map[int]bool, len(blocks))
	for i, b := range blocks {
		if !seen[b.MessageID] {
			seen[b.MessageID] = true
			first[i] = true
		}
	}
	return first
}

func roleLabel(role string) string {
	switch strings.ToLower(strings.TrimPrefix(role, "MESSAGE_ROLE_")) {
	case "user":
		return i18n.T("session.role.user")
	case "assistant":
		return i18n.T("session.role.assistant")
	case "tool":
		return i18n.T("session.role.tool")
	case "system":
		return i18n.T("session.role.system")
	default:
		return role
	}
}

func cursorLabel(cursor string) string {
	if strings.TrimSpace(cursor) == "" {
		return i18n.T("session.noCursor")
	}
	return cursor
}

// truncate limits by runes, not bytes, so cutting a Chinese/emoji string never
// leaves an invalid UTF-8 tail.
func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}
