package views

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/approvals"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// approvalDraft is the in-flow modified-approve or reject dialog.
type approvalDraft struct {
	Mode   string
	ID     string
	Args   string
	Reason string
	Err    string
}

func (s *Shell) approvalsView(c *ui.Context, st app.State) {
	t := c.Theme()
	inbox := s.currentApprovals(st)
	visible := visibleApprovals(inbox)
	ui.Column(c).Grow(1).FillHeight().Gap(8).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "审批收件箱").FontSize(14).Bold()
			ui.Badge(c, fmt.Sprintf("%d 待处理", len(inbox.Items))).FontSize(10)
			if inbox.Filter.SessionID != "" {
				ui.Badge(c, "仅当前会话").FontSize(10)
			}
			ui.Box(c).Grow(1)
			ui.Text(c, sourceLabel(inbox.Source)).FontSize(11).TextColor(t.TextMuted)
			if inbox.Source == app.SourceCache && !inbox.LoadedAt.IsZero() {
				ui.Text(c, "· 缓存于 "+inbox.LoadedAt.Format("15:04:05")).FontSize(11).TextColor(t.TextMuted)
			}
			ui.Button(c, "刷新审批").OnClick(func() {
				if s.Actions != nil {
					s.Actions.RefreshApprovals()
				}
			})
		})
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			filterLabel := "仅当前会话"
			if inbox.Filter.SessionID != "" {
				filterLabel = "显示全部会话"
			}
			ui.Button(c, filterLabel).OnClick(func() {
				if s.Actions != nil {
					s.Actions.ToggleApprovalSessionFilter()
				}
			})
			if !inbox.Filter.Empty() {
				ui.Button(c, "清除筛选").OnClick(func() {
					if s.Actions != nil {
						s.Actions.ClearApprovalFilter()
					}
				})
			}
			ui.Text(c, fmt.Sprintf("可见 %d 条", len(visible))).FontSize(10).TextColor(t.TextMuted)
			if st.ApprovalReadOnly() {
				ui.Text(c, "离线只读：审批动作已禁用").FontSize(10).TextColor(t.Warning)
			}
		})
		if inbox.Notice != "" {
			ui.Box(c).FillWidth().Padding(6, 10).Radius(6).Background(t.Surface).Children(func() {
				ui.Text(c, inbox.Notice).FontSize(11).TextColor(noticeColor(inbox.Notice, t)).Wrap()
			})
		}
		if inbox.Err != "" {
			ui.Text(c, inbox.Err).FontSize(10).TextColor(t.Danger).Wrap()
		}
		if s.approvalDraft != nil {
			s.approvalDraftView(c, st)
		}
		if len(inbox.Items) == 0 {
			emptyPanel(c, "没有待审批的操作。")
			return
		}
		if len(visible) == 0 {
			emptyPanel(c, "当前筛选下没有待审批项。")
			return
		}
		if s.approvalList == nil {
			s.approvalList = &ui.ListState{}
		}
		list := s.approvalList
		list.Key = func(i int) any {
			if i >= 0 && i < len(visible) {
				return visible[i].ID
			}
			return i
		}
		ui.List(c, list, len(visible), func(i int) {
			s.approvalCard(c, st, inbox, visible[i])
		}).Grow(1).FillWidth().Padding(2)
	})
}

func (s *Shell) approvalCard(c *ui.Context, st app.State, inbox app.ApprovalsState, item hubclient.Approval) {
	t := c.Theme()
	selected := item.ID == inbox.Selected
	borderWidth := float32(1)
	borderColor := t.Border
	if selected {
		borderWidth = 2
		borderColor = t.Accent
	}
	box := ui.Box(c).Key("approval-"+item.ID).FillWidth().Padding(10).Radius(6).
		Background(t.Surface).Border(borderWidth, borderColor)
	box.OnClick(func() {
		if s.Actions != nil {
			s.Actions.SelectApproval(item.ID)
		}
	})
	box.Children(func() {
		ui.Column(c).Gap(5).Children(func() {
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Text(c, item.ToolName).FontSize(12).Bold()
				ui.Badge(c, approvalStatusLabel(item.Status)).FontSize(10)
				if item.RiskReason != "" {
					ui.Badge(c, "风险").FontSize(9).TextColor(t.Danger)
				}
				ui.Box(c).Grow(1)
				if !item.ExpiresAt.IsZero() {
					ui.Text(c, "截止 "+item.ExpiresAt.Local().Format("01-02 15:04")).FontSize(9).TextColor(t.TextMuted)
				}
				if !item.CreatedAt.IsZero() {
					ui.Text(c, item.CreatedAt.Local().Format("01-02 15:04")).FontSize(9).TextColor(t.TextMuted)
				}
			})
			if item.RiskReason != "" {
				ui.Text(c, item.RiskReason).FontSize(11).TextColor(t.Warning).Wrap()
			}
			ui.Row(c).Gap(8).Wrap().Children(func() {
				ui.Text(c, "会话 "+shortID(item.SessionID)).FontSize(10).TextColor(t.TextMuted).OnClick(func() {
					if s.Actions != nil {
						s.Actions.OpenSession(item.SessionID)
					}
				})
				if task, ok := taskForSession(st, item.SessionID); ok {
					taskID := task.ID
					ui.Text(c, "· 任务 "+task.Title).FontSize(10).TextColor(t.Accent).OnClick(func() {
						if s.Actions != nil {
							s.Actions.SelectTab(app.TabBoard)
							s.Actions.SelectTask(taskID)
						}
					})
				}
				if item.CheckpointID != "" {
					ui.Text(c, "· 检查点 "+shortID(item.CheckpointID)).FontSize(10).TextColor(t.TextMuted)
				}
				if item.ApprovalBatchID != "" {
					ui.Text(c, "· 批次 "+shortID(item.ApprovalBatchID)).FontSize(9).TextColor(t.TextMuted)
				}
			})
			s.approvalArguments(c, item)
			if item.DecisionNote != "" {
				ui.Text(c, "备注："+item.DecisionNote).FontSize(10).TextColor(t.TextMuted).Wrap()
			}
			if !st.ApprovalReadOnly() {
				s.approvalButtons(c, item)
			} else {
				ui.Text(c, "只读：无法批准或拒绝").FontSize(10).TextColor(t.TextMuted)
			}
		})
	})
}

func (s *Shell) approvalArguments(c *ui.Context, item hubclient.Approval) {
	raw := item.ArgumentsSnapshotJSON
	if strings.TrimSpace(raw) == "" {
		return
	}
	redacted, findings := protocol.RedactJSON([]byte(raw))
	label := "参数（已脱敏）"
	if len(findings) > 0 {
		label = fmt.Sprintf("参数（已脱敏 %d 处）", len(findings))
	}
	ui.Collapsible(c, label, s.thinkingState("approval:"+item.ID), func() {
		ui.Box(c).FillWidth().Padding(6, 8).Radius(6).Background(c.Theme().Background).Children(func() {
			ui.Text(c, string(redacted)).FontSize(10).Wrap()
		})
	})
}

func (s *Shell) approvalButtons(c *ui.Context, item hubclient.Approval) {
	id := item.ID
	ui.Row(c).Gap(6).Wrap().Children(func() {
		ui.PrimaryButton(c, "批准").OnClick(func() {
			if s.Actions != nil {
				s.Actions.ResolveApproval(id, string(approvals.Approved), "", "")
			}
		})
		ui.Button(c, "修改后批准").OnClick(func() {
			args := item.ModifiedArgumentsJSON
			if strings.TrimSpace(args) == "" {
				args = item.ArgumentsSnapshotJSON
			}
			s.approvalDraft = &approvalDraft{Mode: "modify", ID: id, Args: prettyJSON(args)}
		})
		ui.Button(c, "拒绝").OnClick(func() {
			s.approvalDraft = &approvalDraft{Mode: "reject", ID: id}
		})
	})
}

func (s *Shell) approvalDraftView(c *ui.Context, st app.State) {
	draft := s.approvalDraft
	t := c.Theme()
	title := "修改后批准"
	if draft.Mode == "reject" {
		title = "拒绝审批"
	}
	ui.Box(c).FillWidth().Padding(10, 12).Radius(8).Background(t.Surface).Border(1, t.Accent).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			ui.Text(c, title+" · "+shortID(draft.ID)).FontSize(12).Bold()
			if draft.Mode == "modify" {
				ui.Text(c, "请提交一个合法的 JSON 对象；Hub 会按修改后的参数执行。").FontSize(10).TextColor(t.TextMuted).Wrap()
				ui.TextArea(c, &draft.Args).Height(180).FillWidth()
				_, err := approvals.ValidateModifiedArguments(draft.Args)
				if err != nil {
					ui.Text(c, "JSON 无效："+err.Error()).FontSize(10).TextColor(t.Danger).Wrap()
				} else {
					ui.Text(c, "JSON 对象有效").FontSize(10).TextColor(t.Success)
				}
			} else {
				ui.Text(c, "拒绝审批必须填写理由，会记录到审批备注。").FontSize(10).TextColor(t.TextMuted).Wrap()
				ui.TextInput(c, &draft.Reason).Placeholder("拒绝理由").Width(420)
			}
			if draft.Err != "" {
				ui.Text(c, draft.Err).FontSize(10).TextColor(t.Danger).Wrap()
			}
			ui.Row(c).Gap(8).Children(func() {
				submitLabel := "提交修改并批准"
				if draft.Mode == "reject" {
					submitLabel = "确认拒绝"
				}
				valid := true
				if draft.Mode == "modify" {
					_, err := approvals.ValidateModifiedArguments(draft.Args)
					valid = err == nil
				} else {
					valid = strings.TrimSpace(draft.Reason) != ""
				}
				submit := ui.PrimaryButton(c, submitLabel).Disabled(!valid || st.ApprovalReadOnly())
				submit.OnClick(func() {
					if s.Actions == nil {
						return
					}
					id := draft.ID
					if draft.Mode == "modify" {
						args, err := approvals.ValidateModifiedArguments(draft.Args)
						if err != nil {
							draft.Err = err.Error()
							return
						}
						s.approvalDraft = nil
						s.Actions.ResolveApproval(id, string(approvals.ModifiedApproved), args, "")
						return
					}
					reason := strings.TrimSpace(draft.Reason)
					if reason == "" {
						draft.Err = "请填写拒绝理由"
						return
					}
					s.approvalDraft = nil
					s.Actions.ResolveApproval(id, string(approvals.Rejected), "", reason)
				})
				ui.Button(c, "取消").OnClick(func() { s.approvalDraft = nil })
			})
		})
	})
}

func visibleApprovals(inbox app.ApprovalsState) []hubclient.Approval {
	out := make([]hubclient.Approval, 0, len(inbox.Items))
	for _, item := range inbox.Items {
		if inbox.Filter.Match(item) {
			out = append(out, item)
		}
	}
	return out
}

func taskForSession(st app.State, sessionID string) (hubclient.BoardTask, bool) {
	if sessionID == "" {
		return hubclient.BoardTask{}, false
	}
	for _, task := range st.Board.Snapshot.Tasks {
		if task.ActiveSessionID == sessionID {
			return task, true
		}
	}
	return hubclient.BoardTask{}, false
}

func prettyJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	var v any
	if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
		return raw
	}
	pretty, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return raw
	}
	return string(pretty)
}
