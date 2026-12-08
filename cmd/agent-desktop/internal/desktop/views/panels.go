package views

import (
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
)

func emptyPanel(c *ui.Context, msg string) {
	t := c.Theme()
	ui.Box(c).Padding(16).Radius(8).Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Text(c, msg).FontSize(12).TextColor(t.TextMuted).Wrap()
	})
}

func sourceLabel(source app.Source) string {
	switch source {
	case app.SourceLive:
		return "实时"
	case app.SourceCache:
		return "缓存"
	default:
		return "无数据"
	}
}

func approvalStatusLabel(s string) string {
	s = strings.TrimPrefix(s, "APPROVAL_STATUS_")
	switch s {
	case "":
		return "未知"
	case "PENDING":
		return "待处理"
	case "APPROVED":
		return "已批准"
	case "MODIFIED_APPROVED":
		return "修改后批准"
	case "REJECTED":
		return "已拒绝"
	case "EXPIRED":
		return "已过期"
	case "CANCELLED":
		return "已取消"
	default:
		return s
	}
}

func sessionStatusLabel(s string) string {
	s = strings.TrimPrefix(s, "SESSION_STATUS_")
	switch s {
	case "":
		return "未知"
	case "QUEUED":
		return "排队"
	case "ACTIVE":
		return "运行中"
	case "WAITING_APPROVAL":
		return "等待审批"
	case "PAUSED":
		return "已暂停"
	case "COMPLETED":
		return "已完成"
	case "FAILED":
		return "失败"
	case "ABORTED":
		return "已中止"
	case "ARCHIVED":
		return "已归档"
	default:
		return s
	}
}
