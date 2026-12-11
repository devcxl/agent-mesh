package views

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/markdown"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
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
		emptyPanel(c, "从看板卡片或深链接 agentmesh://workspace/<id>/session/<id> 打开会话。")
		return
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
		s.sessionBlocks(c, st, session)
	})
}

func (s *Shell) sessionHeader(c *ui.Context, st app.State, session app.SessionState) {
	t := c.Theme()
	pending := pendingApprovalsFor(st, session.SessionID)
	ui.Column(c).FillWidth().Gap(6).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "会话 "+session.SessionID).FontSize(14).Bold()
			ui.Badge(c, sessionStatusLabel(session.Status)).FontSize(10)
			if session.Streaming {
				ui.Badge(c, "流式").FontSize(10).TextColor(t.Success)
			}
			if session.Unread {
				ui.Badge(c, "未读").FontSize(10).TextColor(t.Warning)
			}
			if session.Reconnecting {
				ui.Badge(c, fmt.Sprintf("重连中（第 %d 次）", session.RetryAttempts)).FontSize(10).TextColor(t.Warning)
			}
			ui.Box(c).Grow(1)
			ui.Text(c, sourceLabel(session.Source)).FontSize(11).TextColor(t.TextMuted)
			if session.Source == app.SourceCache && !session.LoadedAt.IsZero() {
				ui.Text(c, "· 缓存于 "+session.LoadedAt.Format("15:04:05")).FontSize(11).TextColor(t.TextMuted)
			}
			ui.Text(c, "Last-Event-ID "+cursorLabel(session.LastEventID)).FontSize(11).TextColor(t.TextMuted)
		})
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
			follow := "暂停跟随"
			if !session.FollowEnd {
				follow = "跟随末尾"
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
			ui.Button(c, "刷新会话").OnClick(func() {
				if s.Actions != nil {
					s.Actions.RefreshSession()
				}
			})
			if session.Reconnecting {
				ui.PrimaryButton(c, "重新连接").OnClick(func() {
					if s.Actions != nil {
						s.Actions.ReconnectSession()
					}
				})
			}
			if len(pending) > 0 {
				first := pending[0].ID
				ui.PrimaryButton(c, fmt.Sprintf("查看审批 (%d)", len(pending))).OnClick(func() {
					if s.Actions != nil {
						s.Actions.SelectApproval(first)
					}
				})
			}
			if session.HeadMessageID != "" {
				ui.Text(c, "head "+shortID(session.HeadMessageID)).FontSize(10).TextColor(t.TextMuted)
			}
			if session.Summary != "" {
				ui.Text(c, "摘要："+session.Summary).FontSize(10).TextColor(t.TextMuted).Wrap()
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
		ui.Text(c, "检查点").FontSize(10).TextColor(t.TextMuted)
		ui.PrimaryButton(c, "选择检查点").Disabled(readOnly).OnClick(func() {
			if s.Actions != nil {
				s.Actions.OpenCheckpointPicker()
			}
		})
		ui.TextInput(c, &s.checkpointInput).Placeholder("或输入 checkpoint ID").Width(300).Disabled(readOnly)
		ui.Button(c, "按 ID 恢复").Disabled(readOnly).OnClick(func() {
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
			ui.Button(c, "↺ "+label).Disabled(readOnly).OnClick(func() {
				if s.Actions != nil {
					s.Actions.SelectCheckpointForRestore(ref)
				}
			})
		}
	})
}

func (s *Shell) restoreDialog(c *ui.Context, st app.State, session app.SessionState) {
	dialog := session.Restore
	if dialog.Step == app.RestoreStepPick {
		s.checkpointPicker(c, st, session)
		return
	}
	t := c.Theme()
	title := "恢复检查点？"
	body := fmt.Sprintf("将把会话的对话分支重置到检查点 %s。本地工作区文件不会被修改；工作树恢复尚未接线（见后续任务）。此操作不可撤销。", checkpointDisplayName(dialog))
	button := "继续"
	if dialog.Step >= app.RestoreStepConfirm {
		title = "最终确认：不可撤销"
		body = fmt.Sprintf("确认把会话 %s 的对话分支恢复到检查点 %s？本地工作区文件保持不变。", shortID(session.SessionID), checkpointDisplayName(dialog))
		button = "确认恢复"
	}
	if meta := checkpointMetaLine(dialog.Selected); meta != "" {
		body += " " + meta
	}
	if dialog.FencingToken > 0 {
		body += fmt.Sprintf(" fencing token：%d。", dialog.FencingToken)
	}
	if dialog.SafetySnapshot {
		body += " 恢复前会先创建安全快照。"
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
				ui.Button(c, "取消").OnClick(func() {
					if s.Actions != nil {
						s.Actions.CancelRestoreCheckpoint()
					}
				})
			})
		})
	})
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
				ui.Text(c, "选择检查点").FontSize(12).Bold()
				ui.Button(c, "刷新列表").Disabled(readOnly || session.CheckpointsLoading).OnClick(func() {
					if s.Actions != nil {
						s.Actions.RefreshCheckpoints()
					}
				})
				if session.CheckpointsLoading {
					ui.Badge(c, "加载中…").FontSize(10).TextColor(t.TextMuted)
				} else if !session.CheckpointsLoadedAt.IsZero() {
					ui.Text(c, "· 已加载 "+session.CheckpointsLoadedAt.Format("15:04:05")).FontSize(10).TextColor(t.TextMuted)
				}
				ui.Box(c).Grow(1)
				ui.Button(c, "关闭").OnClick(func() {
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
				ui.Text(c, "该会话暂无检查点。可在下方直接输入 checkpoint ID。").FontSize(10).TextColor(t.TextMuted).Wrap()
			} else {
				ui.Box(c).FillWidth().Height(200).Radius(6).Border(1, t.Border).Children(func() {
					ui.List(c, list, len(refs), func(i int) {
						s.checkpointRow(c, st, refs[i])
					}).Grow(1).FillWidth().Padding(2)
				})
			}
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Text(c, "或手动输入 ID").FontSize(10).TextColor(t.TextMuted)
				ui.TextInput(c, &s.checkpointInput).Placeholder("checkpoint ID").Width(320).Disabled(readOnly)
				ui.Button(c, "使用此 ID").Disabled(readOnly).OnClick(func() {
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
		label = "检查点 " + shortID(ref.ID)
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
				ui.Badge(c, "安全快照").FontSize(9).TextColor(t.Warning)
			}
			if ref.FromApproval {
				ui.Badge(c, "待审批").FontSize(9).TextColor(t.Accent)
			}
			if ref.GitBranchName != "" {
				ui.Badge(c, ref.GitBranchName).FontSize(9)
			}
			if ref.GitTreeSHA != "" {
				ui.Text(c, "tree "+shortID(ref.GitTreeSHA)).FontSize(9).TextColor(t.TextMuted)
			}
			ui.Box(c).Grow(1)
			if !ref.CreatedAt.IsZero() {
				ui.Text(c, ref.CreatedAt.Local().Format("01-02 15:04:05")).FontSize(9).TextColor(t.TextMuted)
			}
			if !readOnly {
				ui.Button(c, "恢复此检查点").OnClick(func() {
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
		parts = append(parts, "分支 "+ref.GitBranchName)
	}
	if ref.GitTreeSHA != "" {
		parts = append(parts, "tree "+shortID(ref.GitTreeSHA))
	}
	if !ref.CreatedAt.IsZero() {
		parts = append(parts, "创建于 "+ref.CreatedAt.Local().Format("2006-01-02 15:04:05"))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "，") + "。"
}

func (s *Shell) sessionBlocks(c *ui.Context, st app.State, session app.SessionState) {
	t := c.Theme()
	if len(session.Blocks) == 0 {
		emptyPanel(c, "暂无消息。等待 Hub 推送会话快照或流式块。")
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
			s.attachmentBlock(c, block)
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
	label := "思考过程"
	if block.Thinking != nil && block.Thinking.Signature != "" {
		label += " · 签名已保留"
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
				label := "工具调用"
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
				ui.Text(c, "工具结果").FontSize(11).Bold()
				ui.Box(c).Grow(1)
				s.blockStatus(c, block)
			})
			if diff := s.diffState(block); diff != nil {
				ui.Text(c, "变更 Diff").FontSize(10).TextColor(t.TextMuted)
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

func (s *Shell) attachmentBlock(c *ui.Context, block sessions.Block) {
	t := c.Theme()
	ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
		ui.Text(c, "📎 附件").FontSize(11).Bold()
		id := block.AttachmentID
		if id == "" {
			id = shortID(block.ID)
		}
		ui.Text(c, id).FontSize(10).TextColor(t.TextMuted)
		if block.Content != "" {
			ui.Text(c, truncate(block.Content, 400)).FontSize(10).TextColor(t.TextMuted).Wrap()
		}
	})
}

func (s *Shell) blockStatus(c *ui.Context, block sessions.Block) {
	label := "流式"
	color := c.Theme().Warning
	if block.Status == sessions.BlockCompleted {
		label = "完成"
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
		ui.Text(c, "需要审批").FontSize(10).TextColor(c.Theme().Warning)
		ui.Button(c, "审批 "+shortID(id)).OnClick(func() {
			if s.Actions != nil {
				s.Actions.SelectApproval(id)
			}
		})
	})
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
	label := "预算"
	if spent != "" {
		label += " 已用 $" + spent
	}
	if max != "" {
		label += " / $" + max
	}
	if reserved != "" {
		label += "（预留 $" + reserved + "）"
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
		return "用户"
	case "assistant":
		return "助手"
	case "tool":
		return "工具"
	case "system":
		return "系统"
	default:
		return role
	}
}

func cursorLabel(cursor string) string {
	if strings.TrimSpace(cursor) == "" {
		return "（无缓存游标）"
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
