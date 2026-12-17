package views

import (
	"encoding/json"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/approvals"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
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
			ui.Text(c, i18n.T("approval.inbox")).FontSize(14).Bold()
			ui.Badge(c, i18n.T("approval.pendingCount", i18n.FormatNumber(int64(len(inbox.Items))))).FontSize(10)
			if inbox.Filter.SessionID != "" {
				ui.Badge(c, i18n.T("approval.currentSessionOnly")).FontSize(10)
			}
			ui.Box(c).Grow(1)
			ui.Text(c, sourceLabel(inbox.Source)).FontSize(11).TextColor(t.TextMuted)
			if inbox.Source == app.SourceCache && !inbox.LoadedAt.IsZero() {
				ui.Text(c, i18n.T("common.cachedAt", i18n.FormatTimeOfDay(inbox.LoadedAt))).FontSize(11).TextColor(t.TextMuted)
			}
			ui.Button(c, i18n.T("approval.refresh")).OnClick(func() {
				if s.Actions != nil {
					s.Actions.RefreshApprovals()
				}
			})
		})
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			filterLabel := i18n.T("approval.currentSessionOnly")
			if inbox.Filter.SessionID != "" {
				filterLabel = i18n.T("approval.showAllSessions")
			}
			ui.Button(c, filterLabel).OnClick(func() {
				if s.Actions != nil {
					s.Actions.ToggleApprovalSessionFilter()
				}
			})
			if !inbox.Filter.Empty() {
				ui.Button(c, i18n.T("approval.clearFilter")).OnClick(func() {
					if s.Actions != nil {
						s.Actions.ClearApprovalFilter()
					}
				})
			}
			ui.Text(c, i18n.T("approval.visibleCount", i18n.FormatNumber(int64(len(visible))))).FontSize(10).TextColor(t.TextMuted)
			if st.ApprovalReadOnly() {
				ui.Text(c, i18n.T("approval.offline")).FontSize(10).TextColor(t.Warning)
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
			emptyPanel(c, i18n.T("approval.empty"))
			return
		}
		if len(visible) == 0 {
			emptyPanel(c, i18n.T("approval.emptyFiltered"))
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
					ui.Badge(c, i18n.T("approval.risk")).FontSize(9).TextColor(t.Danger)
				}
				ui.Box(c).Grow(1)
				if !item.ExpiresAt.IsZero() {
					ui.Text(c, i18n.T("approval.expires", i18n.FormatShortDateTime(item.ExpiresAt.Local()))).FontSize(9).TextColor(t.TextMuted)
				}
				if !item.CreatedAt.IsZero() {
					ui.Text(c, i18n.FormatShortDateTime(item.CreatedAt.Local())).FontSize(9).TextColor(t.TextMuted)
				}
			})
			if item.RiskReason != "" {
				ui.Text(c, item.RiskReason).FontSize(11).TextColor(t.Warning).Wrap()
			}
			ui.Row(c).Gap(8).Wrap().Children(func() {
				ui.Text(c, i18n.T("approval.session", shortID(item.SessionID))).FontSize(10).TextColor(t.TextMuted).OnClick(func() {
					if s.Actions != nil {
						s.Actions.OpenSession(item.SessionID)
					}
				})
				if task, ok := taskForSession(st, item.SessionID); ok {
					taskID := task.ID
					ui.Text(c, i18n.T("approval.task", task.Title)).FontSize(10).TextColor(t.Accent).OnClick(func() {
						if s.Actions != nil {
							s.Actions.SelectTab(app.TabBoard)
							s.Actions.SelectTask(taskID)
						}
					})
				}
				if item.CheckpointID != "" {
					ui.Text(c, i18n.T("approval.checkpoint", shortID(item.CheckpointID))).FontSize(10).TextColor(t.TextMuted)
				}
				if item.ApprovalBatchID != "" {
					ui.Text(c, i18n.T("approval.batch", shortID(item.ApprovalBatchID))).FontSize(9).TextColor(t.TextMuted)
				}
			})
			s.approvalArguments(c, item)
			if item.DecisionNote != "" {
				ui.Text(c, i18n.T("approval.note", item.DecisionNote)).FontSize(10).TextColor(t.TextMuted).Wrap()
			}
			if !st.ApprovalReadOnly() {
				s.approvalButtons(c, item)
			} else {
				ui.Text(c, i18n.T("approval.readOnly")).FontSize(10).TextColor(t.TextMuted)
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
	label := i18n.T("approval.arguments")
	if len(findings) > 0 {
		label = i18n.T("approval.argumentsRedacted", len(findings))
	}
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Box(c).Grow(1).Children(func() {
			ui.Collapsible(c, label, s.thinkingState("approval:"+item.ID), func() {
				ui.Box(c).FillWidth().Padding(6, 8).Radius(6).Background(c.Theme().Background).Children(func() {
					ui.Text(c, string(redacted)).FontSize(10).Wrap()
				})
			})
		})
		ui.Button(c, i18n.T("approval.copyArgs")).OnClick(func() {
			c.WriteClipboard(string(redacted))
		})
	})
}

func (s *Shell) approvalButtons(c *ui.Context, item hubclient.Approval) {
	id := item.ID
	ui.Row(c).Gap(6).Wrap().Children(func() {
		ui.PrimaryButton(c, i18n.T("approval.action.approve")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.ResolveApproval(id, string(approvals.Approved), "", "")
			}
		})
		ui.Button(c, i18n.T("approval.action.modifyApprove")).OnClick(func() {
			args := item.ModifiedArgumentsJSON
			if strings.TrimSpace(args) == "" {
				args = item.ArgumentsSnapshotJSON
			}
			s.approvalDraft = &approvalDraft{Mode: "modify", ID: id, Args: prettyJSON(args)}
		})
		ui.Button(c, i18n.T("approval.action.reject")).OnClick(func() {
			s.approvalDraft = &approvalDraft{Mode: "reject", ID: id}
		})
	})
}

func (s *Shell) approvalDraftView(c *ui.Context, st app.State) {
	draft := s.approvalDraft
	t := c.Theme()
	title := i18n.T("approval.draft.modifyTitle")
	if draft.Mode == "reject" {
		title = i18n.T("approval.draft.rejectTitle")
	}
	ui.Box(c).FillWidth().Padding(10, 12).Radius(8).Background(t.Surface).Border(1, t.Accent).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			ui.Text(c, title+" · "+shortID(draft.ID)).FontSize(12).Bold()
			if draft.Mode == "modify" {
				ui.Text(c, i18n.T("approval.draft.modifyHelp")).FontSize(10).TextColor(t.TextMuted).Wrap()
				ui.TextArea(c, &draft.Args).Height(180).FillWidth()
				_, err := approvals.ValidateModifiedArguments(draft.Args)
				if err != nil {
					ui.Text(c, i18n.T("approval.draft.invalid", err.Error())).FontSize(10).TextColor(t.Danger).Wrap()
				} else {
					ui.Text(c, i18n.T("approval.draft.valid")).FontSize(10).TextColor(t.Success)
				}
			} else {
				ui.Text(c, i18n.T("approval.draft.rejectHelp")).FontSize(10).TextColor(t.TextMuted).Wrap()
				ui.TextInput(c, &draft.Reason).Placeholder(i18n.T("approval.draft.reasonPlaceholder")).Width(420)
			}
			if draft.Err != "" {
				ui.Text(c, draft.Err).FontSize(10).TextColor(t.Danger).Wrap()
			}
			ui.Row(c).Gap(8).Children(func() {
				submitLabel := i18n.T("approval.draft.submitModify")
				if draft.Mode == "reject" {
					submitLabel = i18n.T("approval.draft.submitReject")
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
						draft.Err = i18n.T("approval.draft.reasonRequired")
						return
					}
					s.approvalDraft = nil
					s.Actions.ResolveApproval(id, string(approvals.Rejected), "", reason)
				})
				ui.Button(c, i18n.T("common.cancel")).OnClick(func() { s.approvalDraft = nil })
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
