package app

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// ErrNotDeepLink reports a URL that is not an agentmesh:// deep link.
var ErrNotDeepLink = errors.New("app: not an agentmesh deep link")

// ErrInvalidDeepLink reports a malformed agentmesh:// deep link.
var ErrInvalidDeepLink = errors.New("app: invalid deep link")

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// DeepLink is a parsed agentmesh:// URL.
//
// Supported shapes:
//
//	agentmesh://workspace/<workspace-id>
//	agentmesh://workspace/<workspace-id>/task/<task-id>
//	agentmesh://workspace/<workspace-id>/session/<session-id>
//	agentmesh://task/<task-id>?workspace=<workspace-id>
//	agentmesh://session/<session-id>?workspace=<workspace-id>
//	agentmesh://approval/<approval-id>?workspace=<workspace-id>
//	agentmesh://workspace/<workspace-id>/approval/<approval-id>
type DeepLink struct {
	Raw         string
	WorkspaceID string
	TaskID      string
	SessionID   string
	ApprovalID  string
}

// Tab returns the panel the link focuses.
func (d DeepLink) Tab() Tab {
	if d.ApprovalID != "" {
		return TabApprovals
	}
	if d.SessionID != "" {
		return TabSessions
	}
	return TabBoard
}

// ParseDeepLink parses raw. It is independent of the window and is unit
// tested.
func ParseDeepLink(raw string) (DeepLink, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil {
		return DeepLink{}, fmt.Errorf("%w: %v", ErrInvalidDeepLink, err)
	}
	if !strings.EqualFold(u.Scheme, "agentmesh") {
		return DeepLink{}, ErrNotDeepLink
	}
	link := DeepLink{Raw: raw}
	if ws := strings.TrimSpace(u.Query().Get("workspace")); ws != "" {
		link.WorkspaceID = ws
	}
	if id := strings.TrimSpace(u.Query().Get("approval")); id != "" {
		link.ApprovalID = id
	}
	parts := splitPath(u.Path)
	if u.Host != "" {
		parts = append([]string{u.Host}, parts...)
	}
	if len(parts) == 0 {
		return DeepLink{}, fmt.Errorf("%w: empty path", ErrInvalidDeepLink)
	}
	switch parts[0] {
	case "workspace":
		if len(parts) < 2 {
			return DeepLink{}, fmt.Errorf("%w: workspace id missing", ErrInvalidDeepLink)
		}
		link.WorkspaceID = parts[1]
		if len(parts) >= 4 {
			switch parts[2] {
			case "task":
				link.TaskID = parts[3]
			case "session":
				link.SessionID = parts[3]
			case "approval":
				link.ApprovalID = parts[3]
			default:
				return DeepLink{}, fmt.Errorf("%w: unknown route %q", ErrInvalidDeepLink, parts[2])
			}
		}
	case "approval":
		if len(parts) < 2 {
			return DeepLink{}, fmt.Errorf("%w: approval id missing", ErrInvalidDeepLink)
		}
		link.ApprovalID = parts[1]
	case "task":
		if len(parts) < 2 {
			return DeepLink{}, fmt.Errorf("%w: task id missing", ErrInvalidDeepLink)
		}
		link.TaskID = parts[1]
	case "session":
		if len(parts) < 2 {
			return DeepLink{}, fmt.Errorf("%w: session id missing", ErrInvalidDeepLink)
		}
		link.SessionID = parts[1]
	default:
		return DeepLink{}, fmt.Errorf("%w: unknown host %q", ErrInvalidDeepLink, parts[0])
	}
	if link.WorkspaceID != "" && !validID(link.WorkspaceID) {
		return DeepLink{}, fmt.Errorf("%w: workspace id", ErrInvalidDeepLink)
	}
	if link.TaskID != "" && !validID(link.TaskID) {
		return DeepLink{}, fmt.Errorf("%w: task id", ErrInvalidDeepLink)
	}
	if link.SessionID != "" && !validID(link.SessionID) {
		return DeepLink{}, fmt.Errorf("%w: session id", ErrInvalidDeepLink)
	}
	if link.ApprovalID != "" && !validID(link.ApprovalID) {
		return DeepLink{}, fmt.Errorf("%w: approval id", ErrInvalidDeepLink)
	}
	return link, nil
}

func splitPath(p string) []string {
	var out []string
	for _, part := range strings.Split(strings.Trim(p, "/"), "/") {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func validID(id string) bool { return idPattern.MatchString(id) }
