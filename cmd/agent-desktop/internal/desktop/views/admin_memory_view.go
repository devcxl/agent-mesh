package views

import (
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// adminMemory renders the Phase B1 memory console: filters, a paginated list
// and the hybrid search results. Content is plain text. Mutation controls are
// hidden for read-only roles, but the Hub re-checks every verify/delete.
func (s *Shell) adminMemory(c *ui.Context, st app.State) {
	t := c.Theme()
	ui.Column(c).Gap(2).Children(func() {
		ui.Text(c, i18n.T("admin.memory.title")).FontSize(12).Bold()
		ui.Text(c, i18n.T("admin.memory.help")).FontSize(9).TextColor(t.TextMuted).Wrap()
	})
	canManage := st.SystemAdmin() || st.AdminWorkspaceAdmin()
	if !canManage {
		ui.Box(c).FillWidth().Padding(8, 10).Radius(8).Background(t.Surface).
			Border(1, t.Border).Children(func() {
			ui.Text(c, i18n.T("admin.memory.readOnly")).FontSize(10).TextColor(t.TextMuted).Wrap()
		})
	}
	s.adminMemoryFilters(c, st)
	if canManage {
		s.adminMemoryReembed(c, st)
	}
	if st.Admin.MemoryScope != hubclient.MemoryScopeGlobal {
		s.adminMemorySearchBox(c, st)
	}
	if st.Admin.MemorySearchActive {
		s.adminMemorySearchResults(c, st, canManage)
		return
	}
	s.adminMemoryListSection(c, st, canManage)
}

func (s *Shell) adminMemoryFilters(c *ui.Context, st app.State) {
	t := c.Theme()
	systemAdmin := st.SystemAdmin()
	ui.Row(c).Gap(10).Wrap().AlignItems(ui.End).Children(func() {
		ui.Column(c).Gap(4).Children(func() {
			ui.Text(c, i18n.T("admin.memory.scope")).FontSize(9).TextColor(t.TextMuted)
			if systemAdmin {
				scopeIdx := 0
				if st.Admin.MemoryScope == hubclient.MemoryScopeGlobal {
					scopeIdx = 1
				}
				ui.Segmented(c, &scopeIdx,
					i18n.T("admin.memory.scope.workspace"), i18n.T("admin.memory.scope.global")).
					Width(220).OnChange(func() {
					scope := hubclient.MemoryScopeWorkspace
					if scopeIdx == 1 {
						scope = hubclient.MemoryScopeGlobal
					}
					if s.Actions != nil {
						s.Actions.SetAdminMemoryScope(scope)
					}
				})
			} else {
				ui.Badge(c, i18n.T("admin.memory.scope.workspace")).FontSize(9)
			}
		})

		typeValues := []string{
			hubclient.MemoryFilterAll, hubclient.MemoryTypeFact, hubclient.MemoryTypePreference,
			hubclient.MemoryTypeEpisodic, hubclient.MemoryTypeProcedural,
		}
		typeLabels := []string{
			i18n.T("admin.memory.type.all"), i18n.T("admin.memory.type.fact"),
			i18n.T("admin.memory.type.preference"), i18n.T("admin.memory.type.episodic"),
			i18n.T("admin.memory.type.procedural"),
		}
		ui.Field(c, i18n.T("admin.memory.type"), func() {
			label := typeLabels[adminMemoryTypeIndex(st.Admin.MemoryType)]
			ui.Select(c, &label, typeLabels).Width(160).OnChange(func() {
				if s.Actions != nil {
					idx := adminLabelIndex(typeLabels, label)
					s.Actions.SetAdminMemoryFilter(typeValues[idx], st.Admin.MemoryTrust,
						st.Admin.MemoryIncludeSuperseded)
				}
			})
		})

		trustValues := []string{
			hubclient.MemoryFilterAll, hubclient.MemoryTrustVerified,
			hubclient.MemoryTrustAgentInferred, hubclient.MemoryTrustUnverified,
		}
		trustLabels := []string{
			i18n.T("admin.memory.trust.all"), i18n.T("admin.memory.trust.verified"),
			i18n.T("admin.memory.trust.agentInferred"), i18n.T("admin.memory.trust.unverified"),
		}
		ui.Field(c, i18n.T("admin.memory.trust"), func() {
			label := trustLabels[adminMemoryTrustIndex(st.Admin.MemoryTrust)]
			ui.Select(c, &label, trustLabels).Width(160).OnChange(func() {
				if s.Actions != nil {
					idx := adminLabelIndex(trustLabels, label)
					s.Actions.SetAdminMemoryFilter(st.Admin.MemoryType, trustValues[idx],
						st.Admin.MemoryIncludeSuperseded)
				}
			})
		})

		include := st.Admin.MemoryIncludeSuperseded
		ui.Toggle(c, &include, i18n.T("admin.memory.includeSuperseded")).OnChange(func() {
			if s.Actions != nil {
				s.Actions.SetAdminMemoryFilter(st.Admin.MemoryType, st.Admin.MemoryTrust, include)
			}
		})
	})

	ui.Row(c).Gap(10).Wrap().AlignItems(ui.End).Children(func() {
		ui.Field(c, i18n.T("admin.memory.query"), func() {
			ui.TextInput(c, &s.adminMemoryQuery).Width(280)
		})
		ui.Button(c, i18n.T("admin.memory.apply")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.SetAdminMemoryQuery(strings.TrimSpace(s.adminMemoryQuery))
			}
		})
	})
}

// adminMemoryReembed renders the bounded re-embed batch control. It is
// workspace-scoped and only visible to workspace/system admins; the Hub
// re-checks the same rule and fails closed when no embedder is configured.
func (s *Shell) adminMemoryReembed(c *ui.Context, st app.State) {
	t := c.Theme()
	limits := []int32{50, 100}
	limitLabels := []string{
		i18n.T("admin.memory.reembed.limit50"),
		i18n.T("admin.memory.reembed.limit100"),
	}
	limit := st.Admin.MemoryReembedLimit
	if limit != 50 && limit != 100 {
		limit = 50
	}
	ui.Box(c).FillWidth().Padding(8, 10).Radius(8).Background(t.Surface).
		Border(1, t.Border).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			ui.Row(c).Gap(10).Wrap().AlignItems(ui.End).Children(func() {
				ui.Column(c).Gap(2).Grow(1).Children(func() {
					ui.Text(c, i18n.T("admin.memory.reembed.title")).FontSize(11).Bold()
					ui.Text(c, i18n.T("admin.memory.reembed.help")).FontSize(9).TextColor(t.TextMuted).Wrap()
				})
				selected := limitLabels[0]
				if limit == 100 {
					selected = limitLabels[1]
				}
				ui.Field(c, i18n.T("admin.memory.reembed.batch"), func() {
					ui.Select(c, &selected, limitLabels).Width(150).OnChange(func() {
						if s.Actions == nil {
							return
						}
						idx := adminLabelIndex(limitLabels, selected)
						if idx >= 0 && idx < len(limits) {
							s.Actions.SetAdminMemoryReembedLimit(limits[idx])
						}
					})
				})
				ui.Button(c, i18n.T("admin.memory.reembed.action")).OnClick(func() {
					if s.Actions != nil {
						s.Actions.RequestReembedMemories(limit)
					}
				}).AccessDisabled(st.Admin.MemoryReembedLoading)
			})
			if st.Admin.MemoryReembedResult != nil {
				result := st.Admin.MemoryReembedResult
				ui.Text(c, i18n.T("admin.memory.reembed.result",
					result.Processed, result.Ready, result.Failed, result.Skipped)).
					FontSize(9).TextColor(t.TextMuted).Wrap()
			}
			if st.Admin.MemoryReembedLoading {
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Spinner(c)
					ui.Text(c, i18n.T("admin.memory.reembed.running")).FontSize(9).TextColor(t.TextMuted)
				})
			}
		})
	})
}

func (s *Shell) adminMemorySearchBox(c *ui.Context, st app.State) {
	ui.Row(c).Gap(10).Wrap().AlignItems(ui.End).Children(func() {
		ui.Field(c, i18n.T("admin.memory.search"), func() {
			ui.TextInput(c, &s.adminMemorySearch).Width(340)
		})
		ui.Button(c, i18n.T("admin.memory.searchAction")).OnClick(func() {
			if s.Actions != nil {
				s.Actions.SearchAdminMemories(strings.TrimSpace(s.adminMemorySearch))
			}
		})
		if st.Admin.MemorySearchActive {
			ui.Button(c, i18n.T("admin.memory.searchClear")).OnClick(func() {
				if s.Actions != nil {
					s.Actions.ClearAdminMemorySearch()
				}
			})
		}
	})
	if st.Admin.MemorySearchErr != "" {
		ui.Text(c, st.Admin.MemorySearchErr).FontSize(10).TextColor(c.Theme().Danger).Wrap()
	}
}

func (s *Shell) adminMemoryListSection(c *ui.Context, st app.State, canManage bool) {
	t := c.Theme()
	ui.Text(c, i18n.T("admin.memory.list")).FontSize(11).Bold()
	if st.Admin.MemoryLoading && len(st.Admin.Memories) == 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if st.Admin.MemoryErr != "" {
		ui.Text(c, st.Admin.MemoryErr).FontSize(10).TextColor(t.Danger).Wrap()
		return
	}
	if len(st.Admin.Memories) == 0 {
		ui.Text(c, i18n.T("admin.memory.empty")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	memories := st.Admin.Memories
	list := s.adminListFor(&s.adminMemoryList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(memories) {
			return memories[i].ID
		}
		return i
	}
	ui.List(c, list, len(memories), func(i int) {
		s.adminMemoryRow(c, st, memories[i], canManage, 0)
	}).FillWidth().Padding(2)
	s.adminPager(c, "memory", st.Admin.MemoryOffset, st.Admin.MemoryTotal, adminMemoryPageSize,
		func(delta int) {
			if s.Actions != nil {
				s.Actions.SetAdminMemoryPage(delta)
			}
		})
}

func (s *Shell) adminMemorySearchResults(c *ui.Context, st app.State, canManage bool) {
	t := c.Theme()
	hits := st.Admin.MemorySearchResults
	ui.Row(c).Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Text(c, i18n.T("admin.memory.searchResults", len(hits))).FontSize(11).Bold()
		if st.Admin.MemorySearchMode != "" {
			ui.Badge(c, adminMemorySearchModeLabel(st.Admin.MemorySearchMode)).FontSize(9)
		}
	})
	if st.Admin.MemorySearchDegraded != "" {
		ui.Text(c, i18n.T("admin.memory.searchDegraded", st.Admin.MemorySearchDegraded)).
			FontSize(9).TextColor(t.Warning).Wrap()
	}
	if st.Admin.MemorySearchLoading {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, i18n.T("admin.loading")).FontSize(10).TextColor(t.TextMuted)
		})
		return
	}
	if len(hits) == 0 {
		ui.Text(c, i18n.T("admin.memory.searchEmpty")).FontSize(10).TextColor(t.TextMuted)
		return
	}
	list := s.adminListFor(&s.adminMemorySearchList)
	list.Key = func(i int) any {
		if i >= 0 && i < len(hits) {
			return hits[i].Memory.ID
		}
		return i
	}
	ui.List(c, list, len(hits), func(i int) {
		s.adminMemoryRow(c, st, hits[i].Memory, canManage, hits[i].Score)
	}).FillWidth().Padding(2)
}

func (s *Shell) adminMemoryRow(c *ui.Context, st app.State, memory hubclient.Memory, canManage bool, score float64) {
	t := c.Theme()
	global := memory.IsGlobal()
	canManageRow := canManage
	if global {
		// Global memory mutation is system owner/admin only.
		canManageRow = st.SystemAdmin()
	}
	ui.Box(c).Key("admin-memory-"+memory.ID).FillWidth().Padding(8, 10).Radius(8).
		Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Gap(3).Grow(1).Children(func() {
				ui.Row(c).Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
					ui.Badge(c, adminMemoryTypeLabel(memory.MemoryType)).FontSize(9)
					ui.Badge(c, adminTrustLabel(memory.TrustLevel)).FontSize(9)
					if global {
						ui.Badge(c, i18n.T("admin.memory.globalBadge")).FontSize(9)
					}
					if memory.SupersededBy != "" {
						ui.Badge(c, i18n.T("admin.memory.superseded")).FontSize(9)
					}
					if score > 0 {
						ui.Badge(c, i18n.T("admin.memory.score", score)).FontSize(9)
					}
				})
				ui.Text(c, memory.Content).FontSize(10).Wrap()
				meta := []string{
					i18n.T("admin.memory.importance", memory.Importance),
					i18n.T("admin.memory.confidence", memory.Confidence),
				}
				meta = append(meta, adminMemoryEmbeddingLabel(memory))
				if !memory.EmbeddingAttemptedAt.IsZero() {
					meta = append(meta, i18n.T("admin.memory.embeddingAttempted",
						i18n.FormatShortDateTime(memory.EmbeddingAttemptedAt)))
				}
				if memory.EmbeddingModelCode != "" {
					meta = append(meta, i18n.T("admin.memory.embeddingModel", memory.EmbeddingModelCode))
				}
				if !memory.UpdatedAt.IsZero() {
					meta = append(meta, i18n.T("admin.memory.updated", i18n.FormatShortDateTime(memory.UpdatedAt)))
				}
				if !memory.ExpiresAt.IsZero() {
					meta = append(meta, i18n.T("admin.memory.expires", i18n.FormatShortDateTime(memory.ExpiresAt)))
				}
				ui.Text(c, strings.Join(meta, " · ")).FontSize(9).TextColor(t.TextMuted).Wrap()
				if memory.EmbeddingErrorRedacted != "" {
					ui.Text(c, i18n.T("admin.memory.embeddingError", memory.EmbeddingErrorRedacted)).
						FontSize(9).TextColor(t.Danger).Wrap()
				}
			})
			if canManageRow {
				ui.Row(c).Gap(6).Wrap().Children(func() {
					if memory.EffectiveTrust() == hubclient.MemoryTrustVerified {
						ui.Button(c, i18n.T("admin.memory.unverify")).OnClick(func() {
							if s.Actions != nil {
								s.Actions.VerifyMemory(memory.ID, hubclient.MemoryTrustUnverified, global)
							}
						}).Label(i18n.T("admin.memory.unverifyLabel", adminMemoryTitle(memory)))
					} else {
						ui.Button(c, i18n.T("admin.memory.verify")).OnClick(func() {
							if s.Actions != nil {
								s.Actions.VerifyMemory(memory.ID, hubclient.MemoryTrustVerified, global)
							}
						}).Label(i18n.T("admin.memory.verifyLabel", adminMemoryTitle(memory)))
					}
					ui.Button(c, i18n.T("admin.memory.delete")).OnClick(func() {
						if s.Actions != nil {
							s.Actions.RequestDeleteMemory(memory.ID, global)
						}
					}).Label(i18n.T("admin.memory.deleteLabel", adminMemoryTitle(memory)))
				})
			}
		})
	})
}

// adminMemoryTitle is a short, human-recognizable label for accessible names
// and the delete confirmation. It never injects markup: the content is text.
func adminMemoryTitle(memory hubclient.Memory) string {
	content := strings.TrimSpace(memory.Content)
	if content == "" {
		return shortID(memory.ID)
	}
	runes := []rune(content)
	if len(runes) > 48 {
		return string(runes[:48]) + "…"
	}
	return content
}

func adminMemoryEmbeddingLabel(memory hubclient.Memory) string {
	status := strings.ToLower(strings.TrimSpace(memory.EmbeddingStatus))
	if status == "" {
		if memory.HasEmbedding {
			return i18n.T("admin.memory.embedding")
		}
		return i18n.T("admin.memory.noEmbedding")
	}
	statusLabel := adminMemoryEmbeddingStatusLabel(status)
	if memory.HasEmbedding {
		return i18n.T("admin.memory.embeddingStatus.embedded", statusLabel)
	}
	return i18n.T("admin.memory.embeddingStatus.value", statusLabel)
}

func adminMemoryEmbeddingStatusLabel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "ready":
		return i18n.T("admin.memory.embeddingStatus.ready")
	case "pending":
		return i18n.T("admin.memory.embeddingStatus.pending")
	case "failed":
		return i18n.T("admin.memory.embeddingStatus.failed")
	case "skipped":
		return i18n.T("admin.memory.embeddingStatus.skipped")
	case "stale":
		return i18n.T("admin.memory.embeddingStatus.stale")
	default:
		return status
	}
}

func adminMemorySearchModeLabel(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case hubclient.MemorySearchModeHybrid:
		return i18n.T("admin.memory.searchMode.hybrid")
	default:
		return i18n.T("admin.memory.searchMode.text")
	}
}

func adminMemoryTypeIndex(memoryType string) int {
	switch strings.ToLower(strings.TrimSpace(memoryType)) {
	case hubclient.MemoryTypeFact:
		return 1
	case hubclient.MemoryTypePreference:
		return 2
	case hubclient.MemoryTypeEpisodic:
		return 3
	case hubclient.MemoryTypeProcedural:
		return 4
	default:
		return 0
	}
}

func adminMemoryTrustIndex(trust string) int {
	switch strings.ToLower(strings.TrimSpace(trust)) {
	case hubclient.MemoryTrustVerified:
		return 1
	case hubclient.MemoryTrustAgentInferred:
		return 2
	case hubclient.MemoryTrustUnverified:
		return 3
	default:
		return 0
	}
}

func adminTrustLabel(trust string) string {
	switch strings.ToLower(strings.TrimSpace(trust)) {
	case hubclient.MemoryTrustVerified:
		return i18n.T("admin.memory.trust.verified")
	case hubclient.MemoryTrustAgentInferred:
		return i18n.T("admin.memory.trust.agentInferred")
	default:
		return i18n.T("admin.memory.trust.unverified")
	}
}

func adminMemoryTypeLabel(memoryType string) string {
	switch strings.ToLower(strings.TrimSpace(memoryType)) {
	case hubclient.MemoryTypeFact:
		return i18n.T("admin.memory.type.fact")
	case hubclient.MemoryTypePreference:
		return i18n.T("admin.memory.type.preference")
	case hubclient.MemoryTypeEpisodic:
		return i18n.T("admin.memory.type.episodic")
	case hubclient.MemoryTypeProcedural:
		return i18n.T("admin.memory.type.procedural")
	default:
		return memoryType
	}
}
