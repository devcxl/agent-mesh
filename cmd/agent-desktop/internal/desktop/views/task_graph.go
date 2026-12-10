package views

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/kanban"
)

// detailGraph renders the dependency DAG, subtask tree, review controls and
// start-blocked override panel inside the task drawer (issue #22).
func (s *Shell) detailGraph(c *ui.Context, st app.State, board app.BoardState, card *kanban.Card, readOnly bool) {
	graph := st.TaskGraph
	if graph.TaskID != "" && graph.TaskID != card.ID {
		return
	}
	if s.graphTaskID != card.ID {
		s.graphTaskID = card.ID
		s.reviewNote = graph.ReviewNote
		s.overrideNote = graph.OverrideNote
		s.decomposeOpen = false
		s.decomposeText = ""
	}
	t := c.Theme()
	ui.Divider(c)
	ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
		ui.Text(c, "依赖图").FontSize(10).TextColor(t.TextMuted).Bold()
		if graph.Graph.TaskID != "" {
			if graph.Graph.Blocked() {
				ui.Text(c, "受依赖阻塞").FontSize(9).TextColor(t.Warning)
			} else {
				ui.Text(c, "可启动").FontSize(9).TextColor(t.Success)
			}
		}
		ui.Box(c).Grow(1)
		ui.Button(c, "刷新图").OnClick(func() {
			if s.Actions != nil {
				s.Actions.RefreshTaskGraph(card.ID)
			}
		})
	})
	if graph.Loading {
		ui.Row(c).Gap(6).Children(func() {
			ui.Spinner(c)
			ui.Text(c, "加载依赖图…").FontSize(10).TextColor(t.TextMuted)
		})
	}
	if graph.Err != "" {
		ui.Text(c, graph.Err).FontSize(10).TextColor(t.Danger).Wrap()
	}
	if graph.Notice != "" {
		ui.Text(c, graph.Notice).FontSize(10).TextColor(noticeColor(graph.Notice, t)).Wrap()
	}
	if graph.Graph.TaskID == "" && !graph.Loading {
		ui.Text(c, "依赖信息不可用。").FontSize(10).TextColor(t.TextMuted)
		return
	}
	g := graph.Graph
	s.detailDependencies(c, board, g, card, readOnly)
	s.detailDependents(c, g)
	s.detailSubtasks(c, g, card, readOnly)
	if g.Blocked() {
		s.detailBlockedStart(c, g, card, readOnly)
	}
	s.detailReview(c, card, readOnly)
}

func (s *Shell) detailDependencies(c *ui.Context, board app.BoardState, g hubclient.TaskGraph, card *kanban.Card, readOnly bool) {
	t := c.Theme()
	ui.Text(c, fmt.Sprintf("依赖（%d）", len(g.Dependencies))).FontSize(10).TextColor(t.TextMuted)
	if len(g.Dependencies) == 0 {
		ui.Text(c, "无前置依赖。").FontSize(10).TextColor(t.TextMuted)
	}
	for _, dep := range g.Dependencies {
		id := dep.TaskID
		label := dep.Title
		if label == "" {
			label = shortID(id)
		}
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "· "+label).FontSize(11).TextColor(t.Accent).Grow(1).OnClick(func() {
				if s.Actions != nil {
					s.Actions.SelectTask(id)
				}
			})
			if dep.Archived {
				ui.Text(c, "已归档").FontSize(9).TextColor(t.Warning)
			}
			ui.Button(c, "移除依赖「"+label+"」").Disabled(readOnly).OnClick(func() {
				if s.Actions != nil {
					s.Actions.RemoveDependency(card.ID, id)
				}
			})
		})
	}
	if readOnly {
		return
	}
	candidates := dependencyCandidates(board, g, card.ID)
	if len(candidates) == 0 {
		return
	}
	ui.Text(c, "添加依赖").FontSize(10).TextColor(t.TextMuted)
	ui.Row(c).Gap(4).Wrap().Children(func() {
		for _, candidate := range candidates {
			id := candidate.ID
			label := candidate.Title
			if label == "" {
				label = shortID(id)
			}
			ui.Button(c, "＋ "+label).OnClick(func() {
				if s.Actions != nil {
					s.Actions.AddDependency(card.ID, id)
				}
			})
		}
	})
}

func (s *Shell) detailDependents(c *ui.Context, g hubclient.TaskGraph) {
	if len(g.Dependents) == 0 {
		return
	}
	t := c.Theme()
	ui.Text(c, fmt.Sprintf("被依赖（%d）", len(g.Dependents))).FontSize(10).TextColor(t.TextMuted)
	for _, dep := range g.Dependents {
		id := dep.TaskID
		label := dep.Title
		if label == "" {
			label = shortID(id)
		}
		ui.Text(c, "· "+label).FontSize(11).TextColor(t.Accent).OnClick(func() {
			if s.Actions != nil {
				s.Actions.SelectTask(id)
			}
		})
	}
}

// dependencyCandidates lists cards that could become prerequisites: no self,
// no existing/target edges, capped to keep the drawer manageable.
func dependencyCandidates(board app.BoardState, g hubclient.TaskGraph, taskID string) []*kanban.Card {
	excluded := map[string]bool{taskID: true}
	for _, ref := range g.Dependencies {
		excluded[ref.TaskID] = true
	}
	for _, ref := range g.Dependents {
		excluded[ref.TaskID] = true
	}
	if g.Parent.TaskID != "" {
		excluded[g.Parent.TaskID] = true
	}
	var out []*kanban.Card
	for _, col := range board.Kanban.Columns() {
		for _, card := range board.Kanban.CardsIn(col.ID) {
			if excluded[card.ID] {
				continue
			}
			out = append(out, card)
			if len(out) >= 10 {
				return out
			}
		}
	}
	return out
}

func (s *Shell) detailSubtasks(c *ui.Context, g hubclient.TaskGraph, card *kanban.Card, readOnly bool) {
	t := c.Theme()
	ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
		ui.Text(c, fmt.Sprintf("子任务（%d）", len(g.Subtasks))).FontSize(10).TextColor(t.TextMuted)
		ui.Box(c).Grow(1)
		if !readOnly {
			ui.Button(c, "拆分任务").OnClick(func() { s.decomposeOpen = !s.decomposeOpen })
		}
	})
	for _, sub := range g.Subtasks {
		id := sub.TaskID
		label := sub.Title
		if label == "" {
			label = shortID(id)
		}
		ui.Text(c, "· "+label).FontSize(11).TextColor(t.Accent).OnClick(func() {
			if s.Actions != nil {
				s.Actions.SelectTask(id)
			}
		})
	}
	if s.decomposeOpen && !readOnly {
		s.decomposeForm(c, card)
	}
}

func (s *Shell) decomposeForm(c *ui.Context, card *kanban.Card) {
	t := c.Theme()
	ui.Box(c).FillWidth().Padding(8).Radius(6).Background(t.Background).Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			ui.Text(c, "拆分子任务").FontSize(11).Bold()
			ui.Text(c, "每行一个子任务，格式：标题 | 依赖序号（如 1,2，指前面的行）").FontSize(9).TextColor(t.TextMuted).Wrap()
			ui.TextArea(c, &s.decomposeText).Height(90).FillWidth()
			ui.Row(c).Gap(8).Children(func() {
				create := ui.PrimaryButton(c, "创建子任务").Disabled(strings.TrimSpace(s.decomposeText) == "")
				create.OnClick(func() {
					if s.Actions == nil {
						return
					}
					specs := parseDecompose(s.decomposeText)
					if len(specs) == 0 {
						return
					}
					s.Actions.DecomposeTask(card.ID, specs)
					s.decomposeOpen = false
					s.decomposeText = ""
				})
				ui.Button(c, "取消").OnClick(func() {
					s.decomposeOpen = false
					s.decomposeText = ""
				})
			})
		})
	})
}

func (s *Shell) detailBlockedStart(c *ui.Context, g hubclient.TaskGraph, card *kanban.Card, readOnly bool) {
	t := c.Theme()
	ui.Box(c).FillWidth().Padding(8).Radius(6).Background(t.Surface).Border(1, t.Warning).Children(func() {
		ui.Column(c).Gap(4).Children(func() {
			ui.Text(c, "启动被阻塞").FontSize(11).Bold().TextColor(t.Warning)
			if g.StartReason != "" {
				ui.Text(c, g.StartReason).FontSize(10).TextColor(t.TextMuted).Wrap()
			}
			for _, dep := range g.Unfinished {
				label := dep.Title
				if label == "" {
					label = shortID(dep.TaskID)
				}
				ui.Text(c, "未完成：· "+label).FontSize(10).TextColor(t.Warning)
			}
			ui.Text(c, "覆盖原因（可选，会写入审计）").FontSize(9).TextColor(t.TextMuted)
			ui.TextInput(c, &s.overrideNote).Placeholder("已知风险，仍要启动").Width(300)
			override := ui.PrimaryButton(c, "忽略依赖并启动").Disabled(readOnly)
			override.OnClick(func() {
				if s.Actions != nil {
					s.Actions.RequestStartOverride(card.ID, s.overrideNote)
				}
			})
		})
	})
}

func (s *Shell) detailReview(c *ui.Context, card *kanban.Card, readOnly bool) {
	t := c.Theme()
	ui.Text(c, "审核").FontSize(10).TextColor(t.TextMuted).Bold()
	if card.ReviewNote != "" {
		ui.Text(c, "当前审阅备注："+card.ReviewNote).FontSize(10).TextColor(t.Warning).Wrap()
	}
	ui.Text(c, "拒绝原因（会写回任务并注入下次会话）").FontSize(9).TextColor(t.TextMuted)
	ui.TextArea(c, &s.reviewNote).Height(60).FillWidth()
	ui.Row(c).Gap(6).Children(func() {
		reject := ui.Button(c, "拒绝审核").Disabled(readOnly || strings.TrimSpace(s.reviewNote) == "")
		reject.OnClick(func() {
			if s.Actions != nil {
				s.Actions.RejectReview(card.ID, s.reviewNote)
			}
		})
		ui.Button(c, "重新提交审核").Disabled(readOnly).OnClick(func() {
			if s.Actions != nil {
				s.Actions.ResubmitReview(card.ID)
			}
		})
	})
}

// parseDecompose turns the textarea draft into subtask specs. A line may append
// "| 1,2" to depend on earlier (1-based) lines.
func parseDecompose(text string) []hubclient.SubtaskInput {
	var out []hubclient.SubtaskInput
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		spec := hubclient.SubtaskInput{}
		if idx := strings.LastIndex(line, "|"); idx >= 0 {
			spec.Title = strings.TrimSpace(line[:idx])
			for _, raw := range strings.Split(line[idx+1:], ",") {
				raw = strings.TrimSpace(raw)
				if raw == "" {
					continue
				}
				var n int32
				if _, err := fmt.Sscanf(raw, "%d", &n); err != nil {
					continue
				}
				if n >= 1 && int(n) <= len(out) {
					spec.DependsOnIndexes = append(spec.DependsOnIndexes, n-1)
				}
			}
		} else {
			spec.Title = line
		}
		if spec.Title == "" {
			continue
		}
		out = append(out, spec)
	}
	return out
}
