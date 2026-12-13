package main

import (
	"sync"
	"time"
)

// maxRetainedDaemonSessions bounds the finished-session history exposed by the
// daemon status service. Active sessions are never trimmed.
const maxRetainedDaemonSessions = 20

// DaemonSessionStatus is one per-session worker entry.
type DaemonSessionStatus struct {
	SessionID   string    `json:"session_id"`
	WorkspaceID string    `json:"workspace_id"`
	WorktreeID  string    `json:"worktree_id"`
	Kind        string    `json:"kind"`
	State       string    `json:"state"`
	StartedAt   time.Time `json:"started_at"`
	LastError   string    `json:"last_error,omitempty"`
}

// DaemonStatusSnapshot is the resident daemon /v1/status payload. It never
// contains secrets and deliberately shares the identity fields of the
// single-session snapshot so existing clients can read either shape.
type DaemonStatusSnapshot struct {
	NodeID          string                `json:"node_id,omitempty"`
	Version         string                `json:"version"`
	Protocol        string                `json:"protocol"`
	ProtocolVersion string                `json:"protocol_version"`
	State           string                `json:"state"`
	StartedAt       time.Time             `json:"started_at"`
	UptimeSeconds   int64                 `json:"uptime_seconds"`
	MaxSessions     int                   `json:"max_sessions"`
	ActiveSessions  int                   `json:"active_sessions"`
	Sessions        []DaemonSessionStatus `json:"sessions"`
	LastError       string                `json:"last_error,omitempty"`
}

// daemonStatusStore tracks aggregate discovery state and per-session workers.
type daemonStatusStore struct {
	mu     sync.Mutex
	s      DaemonStatusSnapshot
	now    func() time.Time
	active map[string]*DaemonSessionStatus
	order  []string
	recent []DaemonSessionStatus
}

func newDaemonStatusStore(nodeID, version, protocol string, maxSessions int, now func() time.Time) *daemonStatusStore {
	if now == nil {
		now = time.Now
	}
	s := DaemonStatusSnapshot{
		NodeID:          nodeID,
		Version:         version,
		Protocol:        protocol,
		ProtocolVersion: protocol,
		State:           "starting",
		StartedAt:       now().UTC(),
		MaxSessions:     maxSessions,
	}
	return &daemonStatusStore{
		s:      s,
		now:    now,
		active: make(map[string]*DaemonSessionStatus),
	}
}

// SetState records the aggregate daemon state (discovering, running, draining,
// stopped).
func (d *daemonStatusStore) SetState(state string) {
	d.mu.Lock()
	d.s.State = state
	d.mu.Unlock()
}

// SetError records the most recent aggregate error without clearing it.
func (d *daemonStatusStore) SetError(err error) {
	if err == nil {
		return
	}
	d.mu.Lock()
	d.s.LastError = err.Error()
	d.mu.Unlock()
}

// Begin registers an active worker. The worker lifecycle then moves the entry
// through Update and Finish.
func (d *daemonStatusStore) Begin(work sessionWork) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.active[work.SessionID]; ok {
		return
	}
	entry := DaemonSessionStatus{
		SessionID:   work.SessionID,
		WorkspaceID: work.WorkspaceID,
		WorktreeID:  work.WorktreeID,
		Kind:        string(work.Kind),
		State:       "starting",
		StartedAt:   d.now().UTC(),
	}
	d.active[work.SessionID] = &entry
	d.order = append(d.order, work.SessionID)
	d.s.ActiveSessions = len(d.active)
}

// Update changes the state (and optional error) of an active worker.
func (d *daemonStatusStore) Update(sessionID, state string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.active[sessionID]
	if !ok {
		return
	}
	entry.State = state
	if err != nil {
		entry.LastError = err.Error()
	}
}

// Finish removes a worker from the active set and retains it in the bounded
// recent history with its terminal local state (parked, failed, retry, aborted).
func (d *daemonStatusStore) Finish(sessionID, state string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.active[sessionID]
	if !ok {
		return
	}
	entry.State = state
	if err != nil {
		entry.LastError = err.Error()
	}
	delete(d.active, sessionID)
	for i, id := range d.order {
		if id == sessionID {
			d.order = append(d.order[:i], d.order[i+1:]...)
			break
		}
	}
	d.recent = append(d.recent, *entry)
	if len(d.recent) > maxRetainedDaemonSessions {
		d.recent = d.recent[len(d.recent)-maxRetainedDaemonSessions:]
	}
	d.s.ActiveSessions = len(d.active)
}

// Snapshot returns a copy safe for JSON encoding.
func (d *daemonStatusStore) Snapshot() DaemonStatusSnapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.s
	out.UptimeSeconds = int64(d.now().Sub(d.s.StartedAt).Seconds())
	if out.UptimeSeconds < 0 {
		out.UptimeSeconds = 0
	}
	out.Sessions = make([]DaemonSessionStatus, 0, len(d.active)+len(d.recent))
	for _, id := range d.order {
		if entry, ok := d.active[id]; ok {
			out.Sessions = append(out.Sessions, *entry)
		}
	}
	out.Sessions = append(out.Sessions, d.recent...)
	out.ActiveSessions = len(d.active)
	return out
}

// ActiveCount reports the number of currently executing sessions.
func (d *daemonStatusStore) ActiveCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.active)
}
