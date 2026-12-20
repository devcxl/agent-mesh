package approval_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/approval"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
)

// ============================================================================
// In-Memory Test Harness (implements approval.Store, ChannelVault, Publisher)
// ============================================================================

type memSession struct {
	id           uuid.UUID
	workspaceID  uuid.UUID
	taskID       *uuid.UUID
	status       string
	fencingToken *int64
}

type memTool struct {
	id          uuid.UUID
	workspaceID *uuid.UUID
	name        string
	inputSchema []byte
	execConfig  []byte
}

type memApproval struct {
	proto       *hubv1.ToolApproval
	workspaceID uuid.UUID
	sessionID   uuid.UUID
	toolID      *uuid.UUID
	batchID     *uuid.UUID
	status      string
	expiresAt   time.Time
	createdAt   time.Time
}

type fakeApprovalMetrics struct {
	mu        sync.Mutex
	latencies []float64
	pending   []int64
}

func (m *fakeApprovalMetrics) RecordApprovalLatency(_ context.Context, _ string, seconds float64) {
	m.mu.Lock()
	m.latencies = append(m.latencies, seconds)
	m.mu.Unlock()
}

func (m *fakeApprovalMetrics) RecordApprovalPending(_ context.Context, pending int64) {
	m.mu.Lock()
	m.pending = append(m.pending, pending)
	m.mu.Unlock()
}

func (m *fakeApprovalMetrics) snapshot() (latencies []float64, pending []int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]float64(nil), m.latencies...), append([]int64(nil), m.pending...)
}

type memStore struct {
	mu          sync.Mutex
	now         func() time.Time
	sessions    map[uuid.UUID]*memSession
	toolsByID   map[uuid.UUID]*memTool
	approvals   map[uuid.UUID]*memApproval
	channels    map[uuid.UUID]approval.ChannelRecord
	idempotency map[string]any
	members     map[string]string // "<ws>:<user>" -> role
}

func newMemStore(now func() time.Time) *memStore {
	if now == nil {
		now = time.Now
	}
	return &memStore{
		now:         now,
		sessions:    make(map[uuid.UUID]*memSession),
		toolsByID:   make(map[uuid.UUID]*memTool),
		approvals:   make(map[uuid.UUID]*memApproval),
		channels:    make(map[uuid.UUID]approval.ChannelRecord),
		idempotency: make(map[string]any),
		members:     make(map[string]string),
	}
}

func (m *memStore) CreateApprovalBatch(_ context.Context, p approval.CreateBatchParams) (*approval.CreateBatchResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if p.IdempotencyKey != "" {
		k := p.WorkspaceID.String() + "|" + p.IdempotencyKey
		if cached, ok := m.idempotency[k]; ok {
			cr := cached.(*approval.CreateBatchResult)
			return &approval.CreateBatchResult{
				Response:      cr.Response,
				SessionTaskID: cr.SessionTaskID,
				Replayed:      true,
			}, nil
		}
	}

	sess, ok := m.sessions[p.SessionID]
	if !ok || sess.workspaceID != p.WorkspaceID {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("session not found"))
	}
	if sess.status == "active" {
		sess.status = "waiting_approval"
	}

	pbList := make([]*hubv1.ToolApproval, 0, len(p.Items))
	now := m.now().UTC()
	for _, it := range p.Items {
		var treeSHA string
		if p.ExpectedGitTreeSHA != nil {
			treeSHA = *p.ExpectedGitTreeSHA
		}
		var rr string
		if it.RiskReason != nil {
			rr = *it.RiskReason
		}
		var cpID string
		if p.CheckpointID != nil {
			cpID = p.CheckpointID.String()
		}
		var reqUser, reqDev, tid string
		if p.RequestedByUserID != nil {
			reqUser = p.RequestedByUserID.String()
		}
		if p.RequestedByDeviceID != nil {
			reqDev = p.RequestedByDeviceID.String()
		}
		if it.ToolID != nil {
			tid = it.ToolID.String()
		}
		pb := &hubv1.ToolApproval{
			Id:                    it.ID.String(),
			WorkspaceId:           p.WorkspaceID.String(),
			SessionId:             p.SessionID.String(),
			MessageBlockId:        it.MessageBlockID.String(),
			ToolId:                tid,
			RequestedByDeviceId:   reqDev,
			RequestedByUserId:     reqUser,
			ToolName:              it.ToolName,
			ArgumentsSnapshotJson: string(it.ArgumentsSnapshot),
			RiskReason:            rr,
			Status:                hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING,
			CheckpointId:          cpID,
			ExpectedGitTreeSha:    treeSHA,
			ExpectedFencingToken:  p.ExpectedFencingToken,
			ApprovalBatchId:       p.ApprovalBatchID.String(),
			CreatedAt:             timestamppb.New(now),
		}
		batchCopy := p.ApprovalBatchID
		m.approvals[it.ID] = &memApproval{
			proto:       pb,
			workspaceID: p.WorkspaceID,
			sessionID:   p.SessionID,
			toolID:      it.ToolID,
			batchID:     &batchCopy,
			status:      "pending",
			expiresAt:   p.ExpiresAt,
			createdAt:   now,
		}
		pbList = append(pbList, pb)
	}

	res := &approval.CreateBatchResult{
		Response: &hubv1.CreateApprovalBatchResponse{
			ApprovalBatchId: p.ApprovalBatchID.String(),
			Approvals:       pbList,
		},
		SessionTaskID: sess.taskID,
	}
	if p.IdempotencyKey != "" {
		m.idempotency[p.WorkspaceID.String()+"|"+p.IdempotencyKey] = res
	}
	return res, nil
}

func (m *memStore) ListPendingApprovals(_ context.Context, p approval.ListPendingParams) (*approval.ListPendingResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now().UTC()
	var list []*memApproval
	for _, a := range m.approvals {
		if a.status != "pending" || !a.expiresAt.After(now) {
			continue
		}
		if p.WorkspaceID != nil && a.workspaceID != *p.WorkspaceID {
			continue
		}
		if p.SessionID != nil && a.sessionID != *p.SessionID {
			continue
		}
		if p.Scope.UserID != nil && p.WorkspaceID == nil {
			if _, isMember := m.members[a.workspaceID.String()+":"+p.Scope.UserID.String()]; !isMember {
				continue
			}
		}
		list = append(list, a)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].createdAt.Equal(list[j].createdAt) {
			return list[i].createdAt.After(list[j].createdAt)
		}
		return list[i].proto.Id > list[j].proto.Id
	})
	out := make([]*hubv1.ToolApproval, 0, len(list))
	for _, item := range list {
		out = append(out, item.proto)
	}
	return &approval.ListPendingResult{Approvals: out}, nil
}

func (m *memStore) GetApproval(_ context.Context, p approval.GetApprovalParams) (*approval.GetApprovalResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	a, ok := m.approvals[p.ApprovalID]
	if !ok || a.workspaceID != p.WorkspaceID {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("approval not found"))
	}
	out := proto.Clone(a.proto).(*hubv1.ToolApproval)
	if sess, ok := m.sessions[a.sessionID]; ok && sess.taskID != nil {
		out.TaskId = sess.taskID.String()
	}
	switch a.status {
	case "approved":
		out.Decision = hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED
	case "modified_approved":
		out.Decision = hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED
	case "rejected":
		out.Decision = hubv1.ApprovalDecision_APPROVAL_DECISION_REJECTED
	}

	var pending, total int32
	if a.batchID != nil {
		for _, other := range m.approvals {
			if other.sessionID == a.sessionID && other.batchID != nil && *other.batchID == *a.batchID {
				total++
				if other.status == "pending" {
					pending++
				}
			}
		}
	} else {
		total = 1
		if a.status == "pending" {
			pending = 1
		}
	}
	return &approval.GetApprovalResult{
		Approval:          out,
		BatchPendingCount: pending,
		BatchTotalCount:   total,
	}, nil
}

func (m *memStore) ListSessionApprovals(_ context.Context, p approval.ListSessionApprovalsParams) (*approval.ListSessionApprovalsResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var list []*memApproval
	for _, a := range m.approvals {
		if a.workspaceID != p.WorkspaceID || a.sessionID != p.SessionID {
			continue
		}
		if p.BatchID != nil && (a.batchID == nil || *a.batchID != *p.BatchID) {
			continue
		}
		list = append(list, a)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].createdAt.Equal(list[j].createdAt) {
			return list[i].createdAt.After(list[j].createdAt)
		}
		return list[i].proto.Id > list[j].proto.Id
	})
	out := make([]*hubv1.ToolApproval, 0, len(list))
	for _, item := range list {
		cp := proto.Clone(item.proto).(*hubv1.ToolApproval)
		if sess, ok := m.sessions[item.sessionID]; ok && sess.taskID != nil {
			cp.TaskId = sess.taskID.String()
		}
		switch item.status {
		case "approved":
			cp.Decision = hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED
		case "modified_approved":
			cp.Decision = hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED
		case "rejected":
			cp.Decision = hubv1.ApprovalDecision_APPROVAL_DECISION_REJECTED
		}
		out = append(out, cp)
	}
	res := &approval.ListSessionApprovalsResult{Approvals: out}
	if sess, ok := m.sessions[p.SessionID]; ok {
		res.SessionStatus = sess.status
		if sess.fencingToken != nil {
			res.ExecutionFence = *sess.fencingToken
		}
	}
	return res, nil
}

func (m *memStore) ResolveApproval(_ context.Context, p approval.ResolveParams) (*approval.ResolveResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if p.IdempotencyKey != "" {
		k := p.WorkspaceID.String() + "|" + p.IdempotencyKey
		if cached, ok := m.idempotency[k]; ok {
			cr := cached.(*approval.ResolveResult)
			return &approval.ResolveResult{
				Response:    cr.Response,
				WakeupEvent: cr.WakeupEvent,
				Replayed:    true,
			}, nil
		}
	}

	a, ok := m.approvals[p.ApprovalID]
	if !ok || a.workspaceID != p.WorkspaceID {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("approval not found"))
	}

	if p.Decision == hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED {
		var schema, execCfg []byte
		if a.toolID != nil {
			if tl, ok := m.toolsByID[*a.toolID]; ok {
				schema = tl.inputSchema
				execCfg = tl.execConfig
			}
		}
		if err := approval.ValidateModifiedArguments(a.proto.ToolName, schema, execCfg, p.ModifiedArgsJSON); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}

	now := m.now().UTC()
	wonCAS := a.status == "pending" && a.expiresAt.After(now)
	if wonCAS {
		a.status = p.TargetStatus
		switch p.Decision {
		case hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED:
			a.proto.Status = hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED
		case hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED:
			a.proto.Status = hubv1.ApprovalStatus_APPROVAL_STATUS_MODIFIED_APPROVED
			a.proto.ModifiedArgumentsJson = string(p.ModifiedArgsJSON)
		case hubv1.ApprovalDecision_APPROVAL_DECISION_REJECTED:
			a.proto.Status = hubv1.ApprovalStatus_APPROVAL_STATUS_REJECTED
		}
		if p.DecisionNote != nil {
			a.proto.DecisionNote = *p.DecisionNote
		}
		if p.DecidedByUserID != nil {
			a.proto.DecidedByUserId = p.DecidedByUserID.String()
		}
		if p.DecidedByDeviceID != nil {
			a.proto.DecidedByDeviceId = p.DecidedByDeviceID.String()
		}
		a.proto.DecidedAt = timestamppb.New(now)
	}

	var remaining int32
	var batchApprovals []*hubv1.ToolApproval
	for _, cand := range m.approvals {
		if cand.workspaceID == p.WorkspaceID && cand.sessionID == a.sessionID && cand.batchID != nil && a.batchID != nil && *cand.batchID == *a.batchID {
			if cand.status == "pending" {
				remaining++
			}
			batchApprovals = append(batchApprovals, cand.proto)
		}
	}

	batchWoken := false
	var wakeup *approval.BatchWakeupEvent
	resolvedRetry := !wonCAS && remaining == 0 && p.TargetStatus == a.status &&
		(a.status == "approved" || a.status == "modified_approved" || a.status == "rejected")
	if (wonCAS && remaining == 0) || resolvedRetry {
		if wonCAS {
			batchWoken = true
		}
		sess := m.sessions[a.sessionID]
		var taskID *uuid.UUID
		var fencing *int64
		if sess != nil {
			taskID = sess.taskID
			fencing = sess.fencingToken
			if wonCAS && sess.status == "waiting_approval" {
				sess.status = "active"
			}
		}
		var batchID uuid.UUID
		if a.batchID != nil {
			batchID = *a.batchID
		}
		var cpID *uuid.UUID
		if a.proto.CheckpointId != "" {
			parsed, _ := uuid.Parse(a.proto.CheckpointId)
			cpID = &parsed
		}
		ft := a.proto.ExpectedFencingToken
		if fencing == nil {
			fencing = &ft
		}
		wakeup = &approval.BatchWakeupEvent{
			WorkspaceID:     p.WorkspaceID,
			SessionID:       a.sessionID,
			TaskID:          taskID,
			ApprovalBatchID: batchID,
			CheckpointID:    cpID,
			ExpectedTreeSHA: a.proto.ExpectedGitTreeSha,
			FencingToken:    fencing,
			Approvals:       batchApprovals,
			ResolvedAt:      now,
		}
	}

	res := &approval.ResolveResult{
		Response: &hubv1.ResolveApprovalResponse{
			Approval:                a.proto,
			WonCas:                  wonCAS,
			RemainingPendingInBatch: remaining,
			BatchWoken:              batchWoken,
		},
		WakeupEvent: wakeup,
	}
	if p.IdempotencyKey != "" {
		m.idempotency[p.WorkspaceID.String()+"|"+p.IdempotencyKey] = res
	}
	return res, nil
}

func (m *memStore) CreateNotificationChannel(ctx context.Context, p approval.CreateChannelParams, v approval.ChannelVault) (*approval.ChannelRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	secretID := p.SecretID
	if p.SecretPlaintext != "" {
		var meta *vault.SecretMetadata
		var err error
		in := vault.CreateSecretInput{
			WorkspaceID:     p.WorkspaceID,
			Name:            "notify-" + p.ChannelID.String(),
			SecretType:      "endpoint_token",
			Plaintext:       []byte(p.SecretPlaintext),
			CreatedByUserID: &p.UserID,
		}
		if p.WorkspaceID != nil {
			meta, err = v.EncryptAndStore(ctx, db.Scope{UserID: &p.UserID, WorkspaceID: p.WorkspaceID}, in)
		} else {
			meta, err = v.EncryptAndStoreSystem(ctx, in)
		}
		if err != nil {
			return nil, false, err
		}
		secretID = &meta.ID
	}

	ct := authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK
	switch p.ChannelTypeDB {
	case "web_push":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH
	case "ntfy":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY
	case "bark":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK
	case "telegram":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM
	case "slack":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK
	case "feishu":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU
	case "wecom":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM
	case "email":
		ct = authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL
	}

	now := m.now().UTC()
	rec := approval.ChannelRecord{
		ID:          p.ChannelID,
		UserID:      p.UserID,
		WorkspaceID: p.WorkspaceID,
		DeviceID:    p.DeviceID,
		ChannelType: ct,
		Name:        p.Name,
		ConfigJSON:  p.ConfigJSON,
		SecretID:    secretID,
		IsEnabled:   p.IsEnabled,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	m.channels[rec.ID] = rec
	return &rec, false, nil
}

func (m *memStore) ListNotificationChannels(_ context.Context, userID uuid.UUID, filterWS *uuid.UUID) ([]approval.ChannelRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []approval.ChannelRecord
	for _, ch := range m.channels {
		if ch.UserID != userID {
			continue
		}
		if filterWS != nil && (ch.WorkspaceID == nil || *ch.WorkspaceID != *filterWS) {
			continue
		}
		out = append(out, ch)
	}
	return out, nil
}

func (m *memStore) ReconcileExpiredApprovals(_ context.Context, limit int32) ([]approval.ExpiredApprovalSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now().UTC()
	for _, a := range m.approvals {
		if a.status == "pending" && !a.expiresAt.After(now) {
			a.status = "expired"
			a.proto.Status = hubv1.ApprovalStatus_APPROVAL_STATUS_EXPIRED
		}
	}

	waiting := make(map[uuid.UUID]struct{})
	for _, a := range m.approvals {
		if a.status == "pending" {
			waiting[a.sessionID] = struct{}{}
		}
	}

	var out []approval.ExpiredApprovalSession
	for id, sess := range m.sessions {
		if sess.status != "waiting_approval" {
			continue
		}
		if _, pending := waiting[id]; pending {
			continue
		}
		sess.status = "active"
		out = append(out, approval.ExpiredApprovalSession{
			WorkspaceID: sess.workspaceID,
			SessionID:   id,
			TaskID:      sess.taskID,
		})
		if len(out) >= int(limit) {
			break
		}
	}
	return out, nil
}

func (m *memStore) DeleteNotificationChannel(_ context.Context, userID uuid.UUID, scopeWS *uuid.UUID, channelID uuid.UUID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch, ok := m.channels[channelID]
	if !ok || ch.UserID != userID {
		return false, nil
	}
	if scopeWS != nil && (ch.WorkspaceID == nil || *ch.WorkspaceID != *scopeWS) {
		return false, connect.NewError(connect.CodePermissionDenied, errors.New("workspace mismatch"))
	}
	delete(m.channels, channelID)
	return true, nil
}

func (m *memStore) GetNotificationChannel(_ context.Context, scope db.Scope, channelID uuid.UUID) (*approval.ChannelRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch, ok := m.channels[channelID]
	if !ok || scope.UserID == nil || ch.UserID != *scope.UserID {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("channel not found"))
	}
	return &ch, nil
}

type memVault struct {
	mu      sync.Mutex
	secrets map[uuid.UUID][]byte
}

func newMemVault() *memVault {
	return &memVault{secrets: make(map[uuid.UUID][]byte)}
}

func (v *memVault) EncryptAndStore(_ context.Context, _ db.Scope, input vault.CreateSecretInput) (*vault.SecretMetadata, error) {
	return v.store(input)
}

func (v *memVault) EncryptAndStoreSystem(_ context.Context, input vault.CreateSecretInput) (*vault.SecretMetadata, error) {
	return v.store(input)
}

func (v *memVault) store(input vault.CreateSecretInput) (*vault.SecretMetadata, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	id := uuid.New()
	cp := make([]byte, len(input.Plaintext))
	copy(cp, input.Plaintext)
	v.secrets[id] = cp
	return &vault.SecretMetadata{
		ID:          id,
		WorkspaceID: input.WorkspaceID,
		Name:        input.Name,
		SecretType:  input.SecretType,
	}, nil
}

func (v *memVault) DecryptSecretSystem(_ context.Context, secretID uuid.UUID) (*vault.DecryptedSecret, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	pt, ok := v.secrets[secretID]
	if !ok {
		return nil, vault.ErrSecretNotFound
	}
	cp := make([]byte, len(pt))
	copy(cp, pt)
	return &vault.DecryptedSecret{
		Metadata:  vault.SecretMetadata{ID: secretID},
		Plaintext: cp,
	}, nil
}

type recordingWakeupPublisher struct {
	mu     sync.Mutex
	events []approval.BatchWakeupEvent
}

func (r *recordingWakeupPublisher) PublishBatchWakeup(_ context.Context, event approval.BatchWakeupEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return nil
}

func (r *recordingWakeupPublisher) Events() []approval.BatchWakeupEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]approval.BatchWakeupEvent, len(r.events))
	copy(out, r.events)
	return out
}

type recordingLifecyclePublisher struct {
	mu       sync.Mutex
	batches  []approval.ApprovalBatchEvent
	statuses []struct {
		WorkspaceID uuid.UUID
		SessionID   uuid.UUID
		Previous    string
		Status      string
		Reason      string
	}
}

func (r *recordingLifecyclePublisher) PublishApprovalBatch(_ context.Context, event approval.ApprovalBatchEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.batches = append(r.batches, event)
	return nil
}

func (r *recordingLifecyclePublisher) PublishSessionStatus(_ context.Context, workspaceID, sessionID uuid.UUID, previousStatus, status, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statuses = append(r.statuses, struct {
		WorkspaceID uuid.UUID
		SessionID   uuid.UUID
		Previous    string
		Status      string
		Reason      string
	}{workspaceID, sessionID, previousStatus, status, reason})
	return nil
}

type failingStatusLifecyclePublisher struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (p *failingStatusLifecyclePublisher) PublishApprovalBatch(_ context.Context, _ approval.ApprovalBatchEvent) error {
	return nil
}

func (p *failingStatusLifecyclePublisher) PublishSessionStatus(_ context.Context, _, _ uuid.UUID, _, _, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return p.err
}

type recordingDispatcher struct {
	mu    sync.Mutex
	notes []approval.ApprovalNotification
	inner *approval.Notifier
}

func (d *recordingDispatcher) DispatchApprovalBatchAsync(_ context.Context, note approval.ApprovalNotification) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.notes = append(d.notes, note)
}

func (d *recordingDispatcher) SendToChannel(ctx context.Context, ch approval.ChannelRecord, secret []byte, payload approval.NotificationPayload) error {
	if d.inner != nil {
		return d.inner.SendToChannel(ctx, ch, secret, payload)
	}
	return nil
}

func (d *recordingDispatcher) SendTestToChannel(ctx context.Context, ch approval.ChannelRecord, secret []byte, payload approval.NotificationPayload) error {
	if d.inner != nil {
		return d.inner.SendTestToChannel(ctx, ch, secret, payload)
	}
	return nil
}

// ============================================================================
// Unit Tests
// ============================================================================

func TestServiceValidationAndDeviceRejection(t *testing.T) {
	if _, err := approval.NewService(approval.ServiceConfig{}); !errors.Is(err, approval.ErrNilPool) {
		t.Fatalf("expected ErrNilPool, got %v", err)
	}

	store := newMemStore(nil)
	svc, err := approval.NewService(approval.ServiceConfig{Store: store})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	ctx := context.Background()
	wsID := uuid.New()
	otherWS := uuid.New()
	devID := uuid.New()
	userID := uuid.New()

	// Unauthenticated.
	if _, err := svc.ListPendingApprovals(ctx, connect.NewRequest(&hubv1.ListPendingApprovalsRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("expected CodeUnauthenticated, got %v", err)
	}

	// Device-only caller without workspace_id rejected on ListPendingApprovals.
	devCtx := approval.WithScope(ctx, db.Scope{DeviceID: &devID})
	if _, err := svc.ListPendingApprovals(devCtx, connect.NewRequest(&hubv1.ListPendingApprovalsRequest{})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected CodeInvalidArgument for device without workspace_id, got %v", err)
	}

	// Device-only caller rejected on NotificationChannelService.
	devScopedCtx := approval.WithScope(ctx, db.Scope{DeviceID: &devID, WorkspaceID: &wsID})
	if _, err := svc.CreateNotificationChannel(devScopedCtx, connect.NewRequest(&authv1.CreateNotificationChannelRequest{
		WorkspaceId: wsID.String(),
		ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK,
		Name:        "dev-hook",
		ConfigJson:  `{"url":"https://example.com/hook"}`,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied for device on CreateNotificationChannel, got %v", err)
	}

	// Workspace mismatch rejected.
	userCtx := approval.WithScope(ctx, db.Scope{UserID: &userID, WorkspaceID: &wsID})
	if _, err := svc.ListPendingApprovals(userCtx, connect.NewRequest(&hubv1.ListPendingApprovalsRequest{
		WorkspaceId: protoString(otherWS.String()),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied on workspace mismatch, got %v", err)
	}
}

func TestResolveApprovalRecordsLatencyAndPending(t *testing.T) {
	fixedNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	now := fixedNow
	store := newMemStore(func() time.Time { return now })
	metrics := &fakeApprovalMetrics{}
	svc, err := approval.NewService(approval.ServiceConfig{
		Store:   store,
		Metrics: metrics,
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	wsID := uuid.New()
	sessID := uuid.New()
	userID := uuid.New()
	store.sessions[sessID] = &memSession{id: sessID, workspaceID: wsID, status: "active"}
	principalCtx := auth.ContextWithPrincipal(context.Background(), auth.Principal{
		UserID:      &userID,
		WorkspaceID: &wsID,
		UserRole:    "owner",
		IsUser:      true,
	})

	createResp, err := svc.CreateApprovalBatch(principalCtx, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId:          wsID.String(),
		SessionId:            sessID.String(),
		CheckpointId:         uuid.NewString(),
		ExpectedGitTreeSha:   "tree-1",
		ExpectedFencingToken: 7,
		TtlSeconds:           600,
		Items: []*hubv1.ApprovalItemInput{{
			MessageBlockId:        uuid.NewString(),
			ToolName:              "bash",
			ArgumentsSnapshotJson: `{"command":"echo hi"}`,
		}},
	}))
	if err != nil {
		t.Fatalf("CreateApprovalBatch: %v", err)
	}

	now = fixedNow.Add(30 * time.Second)
	if _, err := svc.ResolveApproval(principalCtx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: wsID.String(),
		ApprovalId:  createResp.Msg.Approvals[0].Id,
		Decision:    hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
	})); err != nil {
		t.Fatalf("ResolveApproval: %v", err)
	}

	latencies, pending := metrics.snapshot()
	if len(latencies) != 1 || latencies[0] != 30 {
		t.Fatalf("latencies = %v, want [30]", latencies)
	}
	if len(pending) != 2 || pending[0] != 1 || pending[1] != 0 {
		t.Fatalf("pending = %v, want [1 0]", pending)
	}
}

func TestBatchWakeupOnlyWhenLastItemResolvesAndRedaction(t *testing.T) {
	fixedNow := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	store := newMemStore(func() time.Time { return fixedNow })
	wakeup := &recordingWakeupPublisher{}
	disp := &recordingDispatcher{}

	svc, err := approval.NewService(approval.ServiceConfig{
		Store:           store,
		WakeupPublisher: wakeup,
		Notifier:        disp,
		Now:             func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	wsID := uuid.New()
	sessID := uuid.New()
	taskID := uuid.New()
	cpID := uuid.New()
	userID := uuid.New()
	devID := uuid.New()
	batchID := uuid.New()
	fence := int64(42)

	store.sessions[sessID] = &memSession{
		id:           sessID,
		workspaceID:  wsID,
		taskID:       &taskID,
		status:       "active",
		fencingToken: &fence,
	}

	principalCtx := auth.ContextWithPrincipal(context.Background(), auth.Principal{
		UserID:      &userID,
		DeviceID:    &devID,
		WorkspaceID: &wsID,
		UserRole:    "owner",
		IsUser:      true,
	})

	createResp, err := svc.CreateApprovalBatch(principalCtx, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId:          wsID.String(),
		SessionId:            sessID.String(),
		CheckpointId:         cpID.String(),
		ExpectedGitTreeSha:   "deadbeef1234567890",
		ExpectedFencingToken: 42,
		ApprovalBatchId:      batchID.String(),
		TtlSeconds:           600,
		Items: []*hubv1.ApprovalItemInput{
			{
				MessageBlockId:        uuid.NewString(),
				ToolName:              "bash",
				ArgumentsSnapshotJson: `{"command":"curl -H 'Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.sig123' https://api.example.com","token":"sk-ant-api03-secretvalue1234567890"}`,
				RiskReason:            "Uses key ghp_0123456789abcdef0123456789",
			},
			{
				MessageBlockId:        uuid.NewString(),
				ToolName:              "write_file",
				ArgumentsSnapshotJson: `{"path":"src/app.go","content":"ok"}`,
			},
			{
				MessageBlockId:        uuid.NewString(),
				ToolName:              "bash",
				ArgumentsSnapshotJson: `{"command":"go test ./..."}`,
			},
		},
	}))
	if err != nil {
		t.Fatalf("CreateApprovalBatch: %v", err)
	}
	if len(createResp.Msg.Approvals) != 3 {
		t.Fatalf("expected 3 approvals, got %d", len(createResp.Msg.Approvals))
	}

	// Verify frozen checkpoint/tree/fencing/batch + 3-exit redaction.
	first := createResp.Msg.Approvals[0]
	if first.CheckpointId != cpID.String() || first.ExpectedGitTreeSha != "deadbeef1234567890" || first.ExpectedFencingToken != 42 || first.ApprovalBatchId != batchID.String() {
		t.Fatalf("frozen batch fields mismatch: %+v", first)
	}
	if strings.Contains(first.ArgumentsSnapshotJson, "sk-ant-api03") || strings.Contains(first.ArgumentsSnapshotJson, "eyJhbGciOiJIUzI1NiJ9") {
		t.Fatalf("secret leaked in persisted arguments_snapshot_json: %s", first.ArgumentsSnapshotJson)
	}
	if !strings.Contains(first.ArgumentsSnapshotJson, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in arguments_snapshot_json, got %s", first.ArgumentsSnapshotJson)
	}
	if strings.Contains(first.RiskReason, "ghp_") || !strings.Contains(first.RiskReason, "[REDACTED]") {
		t.Fatalf("risk_reason not redacted: %s", first.RiskReason)
	}

	// Verify async notification dispatch received deep link and zero raw arguments/secrets.
	disp.mu.Lock()
	if len(disp.notes) != 1 {
		t.Fatalf("expected 1 async notification dispatch, got %d", len(disp.notes))
	}
	note := disp.notes[0]
	disp.mu.Unlock()
	wantDeepLink := fmt.Sprintf("agentmesh://workspace/%s/task/%s?approval=%s", wsID, taskID, first.Id)
	if note.DeepLink != wantDeepLink {
		t.Fatalf("DeepLink = %q, want %q", note.DeepLink, wantDeepLink)
	}
	if strings.Contains(note.Summary, "sk-ant") || strings.Contains(note.Summary, "curl") {
		t.Fatalf("raw arguments leaked into notification summary: %s", note.Summary)
	}

	// Resolve item 1 -> remaining=2, batch_woken=false.
	r1, err := svc.ResolveApproval(principalCtx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: wsID.String(),
		ApprovalId:  createResp.Msg.Approvals[0].Id,
		Decision:    hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
	}))
	if err != nil {
		t.Fatalf("ResolveApproval #1: %v", err)
	}
	if !r1.Msg.WonCas || r1.Msg.RemainingPendingInBatch != 2 || r1.Msg.BatchWoken {
		t.Fatalf("unexpected resolve #1 state: %+v", r1.Msg)
	}
	if r1.Msg.Approval.DecidedByUserId != userID.String() || r1.Msg.Approval.DecidedByDeviceId != devID.String() {
		t.Fatalf("expected both user_id and device_id recorded, got user=%q dev=%q", r1.Msg.Approval.DecidedByUserId, r1.Msg.Approval.DecidedByDeviceId)
	}
	if len(wakeup.Events()) != 0 {
		t.Fatalf("expected 0 wakeup events after item #1, got %d", len(wakeup.Events()))
	}

	// Resolve item 2 -> remaining=1, batch_woken=false.
	r2, err := svc.ResolveApproval(principalCtx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: wsID.String(),
		ApprovalId:  createResp.Msg.Approvals[1].Id,
		Decision:    hubv1.ApprovalDecision_APPROVAL_DECISION_REJECTED,
	}))
	if err != nil {
		t.Fatalf("ResolveApproval #2: %v", err)
	}
	if !r2.Msg.WonCas || r2.Msg.RemainingPendingInBatch != 1 || r2.Msg.BatchWoken {
		t.Fatalf("unexpected resolve #2 state: %+v", r2.Msg)
	}
	if len(wakeup.Events()) != 0 {
		t.Fatalf("expected 0 wakeup events after item #2, got %d", len(wakeup.Events()))
	}

	// Resolve item 3 (last item) -> remaining=0, batch_woken=true, wakeup published ONCE!
	r3, err := svc.ResolveApproval(principalCtx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId:           wsID.String(),
		ApprovalId:            createResp.Msg.Approvals[2].Id,
		Decision:              hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED,
		ModifiedArgumentsJson: `{"command":"go test -race ./internal/hub/approval/..."}`,
		IdempotencyKey:        "resolve-3-idem",
	}))
	if err != nil {
		t.Fatalf("ResolveApproval #3: %v", err)
	}
	if !r3.Msg.WonCas || r3.Msg.RemainingPendingInBatch != 0 || !r3.Msg.BatchWoken {
		t.Fatalf("unexpected resolve #3 state: %+v", r3.Msg)
	}
	events := wakeup.Events()
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 wakeup event when last item resolves, got %d", len(events))
	}
	if events[0].ApprovalBatchID != batchID || len(events[0].Approvals) != 3 || events[0].ExpectedTreeSHA != "deadbeef1234567890" {
		t.Fatalf("unexpected wakeup event payload: %+v", events[0])
	}

	// Idempotent replay of item 3 re-delivers the wakeup so a retry heals a
	// publish that was lost after the original commit; the event is identical.
	r3Replay, err := svc.ResolveApproval(principalCtx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId:           wsID.String(),
		ApprovalId:            createResp.Msg.Approvals[2].Id,
		Decision:              hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED,
		ModifiedArgumentsJson: `{"command":"go test -race ./internal/hub/approval/..."}`,
		IdempotencyKey:        "resolve-3-idem",
	}))
	if err != nil {
		t.Fatalf("ResolveApproval #3 replay: %v", err)
	}
	replayedEvents := wakeup.Events()
	if !r3Replay.Msg.BatchWoken || len(replayedEvents) != 2 {
		t.Fatalf("idempotent replay wakeup count=%d, want 2 (original + reliable replay)", len(replayedEvents))
	}
	if replayedEvents[1].ApprovalBatchID != batchID || len(replayedEvents[1].Approvals) != 3 {
		t.Fatalf("replayed wakeup payload mismatch: %+v", replayedEvents[1])
	}
}

func TestConcurrentResolveApprovalCASOnlyOneWinner(t *testing.T) {
	store := newMemStore(nil)
	wakeup := &recordingWakeupPublisher{}
	svc, err := approval.NewService(approval.ServiceConfig{
		Store:           store,
		WakeupPublisher: wakeup,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	wsID := uuid.New()
	sessID := uuid.New()
	userID := uuid.New()
	store.sessions[sessID] = &memSession{id: sessID, workspaceID: wsID, status: "active"}
	ctx := approval.WithScope(context.Background(), db.Scope{UserID: &userID, WorkspaceID: &wsID})

	created, err := svc.CreateApprovalBatch(ctx, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId:          wsID.String(),
		SessionId:            sessID.String(),
		CheckpointId:         uuid.NewString(),
		ExpectedGitTreeSha:   "tree-1",
		ExpectedFencingToken: 7,
		Items: []*hubv1.ApprovalItemInput{{
			MessageBlockId:        uuid.NewString(),
			ToolName:              "bash",
			ArgumentsSnapshotJson: `{"command":"ls"}`,
		}},
	}))
	if err != nil {
		t.Fatalf("CreateApprovalBatch: %v", err)
	}
	appID := created.Msg.Approvals[0].Id

	const workers = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	wins := make(chan bool, workers)
	woken := make(chan bool, workers)
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := svc.ResolveApproval(ctx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
				WorkspaceId: wsID.String(),
				ApprovalId:  appID,
				Decision:    hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
			}))
			if err != nil {
				errs <- err
				return
			}
			wins <- resp.Msg.WonCas
			woken <- resp.Msg.BatchWoken
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	close(wins)
	close(woken)

	for err := range errs {
		t.Fatalf("unexpected concurrent ResolveApproval error: %v", err)
	}

	winCount := 0
	for w := range wins {
		if w {
			winCount++
		}
	}
	wokenCount := 0
	for wk := range woken {
		if wk {
			wokenCount++
		}
	}
	if winCount != 1 {
		t.Fatalf("expected exactly 1 CAS winner, got %d", winCount)
	}
	if wokenCount != 1 {
		t.Fatalf("expected exactly 1 CAS winner reporting batch_woken, got %d", wokenCount)
	}
	// Wakeup delivery is at-least-once: the CAS winner publishes, and callers
	// that lose the CAS on an already-resolved batch may re-publish from durable
	// rows so a failed initial publish can be healed by a retry.
	events := wakeup.Events()
	if len(events) < 1 || len(events) > workers {
		t.Fatalf("expected 1..%d wakeup events, got %d", workers, len(events))
	}
	batchID := created.Msg.GetApprovalBatchId()
	for _, ev := range events {
		if ev.ApprovalBatchID.String() != batchID {
			t.Fatalf("wakeup batch id = %s, want %s", ev.ApprovalBatchID, batchID)
		}
	}
}

func TestModifiedApprovedSchemaAndHardConstraintRejection(t *testing.T) {
	bashSchema := []byte(`{
		"type": "object",
		"required": ["command"],
		"additionalProperties": false,
		"properties": {
			"command": {"type": "string", "minLength": 1},
			"timeout_sec": {"type": "integer", "minimum": 1, "maximum": 300}
		}
	}`)
	writeSchema := []byte(`{
		"type": "object",
		"required": ["path", "content"],
		"additionalProperties": false,
		"properties": {
			"path": {"type": "string", "minLength": 1},
			"content": {"type": "string"},
			"mode": {"type": "string", "enum": ["overwrite", "append"]}
		}
	}`)

	badCases := []struct {
		name   string
		tool   string
		schema []byte
		args   string
	}{
		{"schema wrong type command", "bash", bashSchema, `{"command": 123}`},
		{"schema float for integer", "bash", bashSchema, `{"command": "ls", "timeout_sec": 12.5}`},
		{"schema missing required", "bash", bashSchema, `{"timeout_sec": 10}`},
		{"schema additionalProperties false", "bash", bashSchema, `{"command": "ls", "evil": true}`},
		{"schema enum mismatch", "write_file", writeSchema, `{"path": "a.txt", "content": "hi", "mode": "truncate"}`},
		{"shell chain &&", "bash", bashSchema, `{"command": "git status && rm -rf /"}`},
		{"shell semicolon", "bash", bashSchema, `{"command": "ls; whoami"}`},
		{"shell pipe", "bash", bashSchema, `{"command": "cat foo.txt | sh"}`},
		{"shell cmdsubst", "bash", bashSchema, `{"command": "echo $(id)"}`},
		{"shell backticks", "bash", bashSchema, "{\"command\": \"echo `whoami`\"}"},
		{"shell redirect", "bash", bashSchema, `{"command": "echo hi > out.txt"}`},
		{"shell unparseable", "bash", bashSchema, `{"command": "echo \"unterminated"}`},
		{"shell forbidden executable sudo", "bash", bashSchema, `{"command": "sudo ls"}`},
		{"shell destructive rm -rf /", "bash", bashSchema, `{"command": "rm -rf /"}`},
		{"shell forbidden path /etc/passwd", "bash", bashSchema, `{"command": "cat /etc/passwd"}`},
		{"path traversal ..", "write_file", writeSchema, `{"path": "../../etc/passwd", "content": "x"}`},
		{"absolute path", "write_file", writeSchema, `{"path": "/etc/hosts", "content": "x"}`},
		{"home path ~", "write_file", writeSchema, `{"path": "~/.ssh/authorized_keys", "content": "x"}`},
		{"sensitive .env file", "write_file", writeSchema, `{"path": ".env.production", "content": "x"}`},
		{"sensitive pem key", "write_file", writeSchema, `{"path": "certs/server.pem", "content": "x"}`},
	}

	for _, tc := range badCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			if err := approval.ValidateModifiedArguments(tc.tool, tc.schema, nil, []byte(tc.args)); err == nil {
				t.Fatalf("expected validation error for %s (%s), got nil", tc.name, tc.args)
			}
		})
	}

	goodCases := []struct {
		name   string
		tool   string
		schema []byte
		args   string
	}{
		{"valid bash", "bash", bashSchema, `{"command": "go test ./internal/hub/approval/...", "timeout_sec": 60}`},
		{"valid write_file", "write_file", writeSchema, `{"path": "internal/hub/approval/service.go", "content": "package approval", "mode": "overwrite"}`},
	}
	for _, tc := range goodCases {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			if err := approval.ValidateModifiedArguments(tc.tool, tc.schema, nil, []byte(tc.args)); err != nil {
				t.Fatalf("expected valid args for %s, got %v", tc.name, err)
			}
		})
	}

	// Verify Service.ResolveApproval rejects bad MODIFIED_APPROVED and leaves approval pending.
	store := newMemStore(nil)
	svc, err := approval.NewService(approval.ServiceConfig{Store: store})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	wsID := uuid.New()
	sessID := uuid.New()
	userID := uuid.New()
	toolID := uuid.New()
	store.sessions[sessID] = &memSession{id: sessID, workspaceID: wsID, status: "active"}
	store.toolsByID[toolID] = &memTool{id: toolID, workspaceID: &wsID, name: "bash", inputSchema: bashSchema}

	ctx := approval.WithScope(context.Background(), db.Scope{UserID: &userID, WorkspaceID: &wsID})
	created, err := svc.CreateApprovalBatch(ctx, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId:          wsID.String(),
		SessionId:            sessID.String(),
		CheckpointId:         uuid.NewString(),
		ExpectedGitTreeSha:   "tree-1",
		ExpectedFencingToken: 7,
		Items: []*hubv1.ApprovalItemInput{{
			MessageBlockId:        uuid.NewString(),
			ToolId:                toolID.String(),
			ToolName:              "bash",
			ArgumentsSnapshotJson: `{"command":"ls"}`,
		}},
	}))
	if err != nil {
		t.Fatalf("CreateApprovalBatch: %v", err)
	}
	appID := created.Msg.Approvals[0].Id

	_, err = svc.ResolveApproval(ctx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId:           wsID.String(),
		ApprovalId:            appID,
		Decision:              hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED,
		ModifiedArgumentsJson: `{"command":"echo $(cat /etc/passwd)"}`,
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected CodeInvalidArgument, got %v", err)
	}
	if store.approvals[uuid.MustParse(appID)].status != "pending" {
		t.Fatalf("approval must remain pending after rejected MODIFIED_APPROVED")
	}
}

type mockEmailTransport struct {
	mu   sync.Mutex
	addr string
	from string
	to   []string
	msg  []byte
}

func (m *mockEmailTransport) SendMail(_ context.Context, addr string, _ smtp.Auth, from string, to []string, msg []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addr = addr
	m.from = from
	m.to = append([]string(nil), to...)
	m.msg = append([]byte(nil), msg...)
	return nil
}

func TestNotificationChannelPayloadsRedactionAndDeepLinks(t *testing.T) {
	wsID := uuid.New()
	taskID := uuid.New()
	sessID := uuid.New()
	appID := uuid.New()
	deepLink := approval.BuildApprovalDeepLink(wsID, &taskID, sessID, appID)

	rawPayload := approval.NotificationPayload{
		EventType:   "approval.required",
		WorkspaceID: wsID.String(),
		TaskID:      taskID.String(),
		SessionID:   sessID.String(),
		ApprovalID:  appID.String(),
		Title:       "Approval Needed sk-ant-api03-abcdefghijklmnop123456",
		Summary:     "bash tool wants to run with AKIAIOSFODNN7EXAMPLE and ghp_0123456789abcdef0123456789",
		DeepLink:    deepLink,
		Timestamp:   time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
	}

	assertNoSecrets := func(t *testing.T, body string) {
		t.Helper()
		for _, secret := range []string{"sk-ant-api03", "AKIAIOSFODNN7EXAMPLE", "ghp_0123456789"} {
			if strings.Contains(body, secret) {
				t.Fatalf("secret %q leaked in notification payload: %s", secret, body)
			}
		}
		if !strings.Contains(body, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] in payload: %s", body)
		}
		if !strings.Contains(body, deepLink) {
			t.Fatalf("expected deep link %q in payload: %s", deepLink, body)
		}
	}

	// 1. Webhook
	t.Run("webhook_hmac_sha256", func(t *testing.T) {
		var gotHeaders http.Header
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeaders = r.Header.Clone()
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		n := approval.NewNotifier(approval.NotifierConfig{
			HTTPClient: srv.Client(),
			Now:        func() time.Time { return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) },
		})
		secret := []byte("whsec_super_secret")
		ch := approval.ChannelRecord{
			ID:          uuid.New(),
			ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK,
			ConfigJSON:  json.RawMessage(fmt.Sprintf(`{"url":%q}`, srv.URL)),
		}
		if err := n.SendToChannel(context.Background(), ch, secret, rawPayload); err != nil {
			t.Fatalf("Webhook SendToChannel: %v", err)
		}
		assertNoSecrets(t, string(gotBody))
		if !approval.VerifyWebhookSignature(secret, gotHeaders.Get(approval.HeaderWebhookTimestamp), gotBody, gotHeaders.Get(approval.HeaderWebhookSignature256)) {
			t.Fatalf("invalid webhook HMAC signature: %q", gotHeaders.Get(approval.HeaderWebhookSignature256))
		}
	})

	// 2. Web Push (VAPID JWT + RFC 8291 aes128gcm)
	t.Run("webpush_vapid_and_aes128gcm", func(t *testing.T) {
		vapidPriv, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("gen vapid key: %v", err)
		}
		uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("gen ua key: %v", err)
		}
		authSecret := make([]byte, 16)
		if _, err := io.ReadFull(rand.Reader, authSecret); err != nil {
			t.Fatalf("rand auth: %v", err)
		}

		var gotAuthHeader, gotEncoding string
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuthHeader = r.Header.Get("Authorization")
			gotEncoding = r.Header.Get("Content-Encoding")
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
		}))
		defer srv.Close()

		n := approval.NewNotifier(approval.NotifierConfig{HTTPClient: srv.Client()})
		cfgJSON, _ := json.Marshal(map[string]any{
			"endpoint":         srv.URL + "/push/sub1",
			"subject":          "mailto:ops@agent-mesh.local",
			"vapid_public_key": base64.RawURLEncoding.EncodeToString(vapidPriv.PublicKey().Bytes()),
			"keys": map[string]string{
				"p256dh": base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
				"auth":   base64.RawURLEncoding.EncodeToString(authSecret),
			},
		})
		ch := approval.ChannelRecord{
			ID:          uuid.New(),
			ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH,
			ConfigJSON:  cfgJSON,
		}
		if err := n.SendToChannel(context.Background(), ch, vapidPriv.Bytes(), rawPayload); err != nil {
			t.Fatalf("WebPush SendToChannel: %v", err)
		}

		if gotEncoding != "aes128gcm" {
			t.Fatalf("Content-Encoding = %q, want aes128gcm", gotEncoding)
		}
		if !strings.HasPrefix(gotAuthHeader, "vapid t=") {
			t.Fatalf("unexpected VAPID Authorization header: %q", gotAuthHeader)
		}

		// Verify VAPID JWT ES256 signature with VAPID public key.
		parts := strings.Split(strings.TrimPrefix(gotAuthHeader, "vapid t="), ",")
		jwtStr := strings.TrimSpace(parts[0])
		jwtSegs := strings.Split(jwtStr, ".")
		if len(jwtSegs) != 3 {
			t.Fatalf("invalid JWT format")
		}
		sigBytes, err := base64.RawURLEncoding.DecodeString(jwtSegs[2])
		if err != nil || len(sigBytes) != 64 {
			t.Fatalf("invalid ES256 signature bytes")
		}
		vapidPubBytes := vapidPriv.PublicKey().Bytes()
		ecdsaPub := &ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(vapidPubBytes[1:33]),
			Y:     new(big.Int).SetBytes(vapidPubBytes[33:65]),
		}
		digest := sha256.Sum256([]byte(jwtSegs[0] + "." + jwtSegs[1]))
		if !ecdsa.Verify(ecdsaPub, digest[:], new(big.Int).SetBytes(sigBytes[:32]), new(big.Int).SetBytes(sigBytes[32:])) {
			t.Fatalf("VAPID ES256 signature verification failed")
		}

		// Decrypt RFC 8291 aes128gcm body using uaPriv + authSecret and verify redacted payload + deep link!
		decrypted := decryptRFC8291ForTest(t, gotBody, uaPriv, authSecret)
		assertNoSecrets(t, string(decrypted))
	})

	// 2b. Web Push with the Hub-managed VAPID key (no per-channel secret).
	t.Run("webpush_hub_managed_vapid", func(t *testing.T) {
		hubVAPID, err := approval.GenerateVAPIDKeyPair()
		if err != nil {
			t.Fatalf("GenerateVAPIDKeyPair: %v", err)
		}
		uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("gen ua key: %v", err)
		}
		authSecret := make([]byte, 16)
		if _, err := io.ReadFull(rand.Reader, authSecret); err != nil {
			t.Fatalf("rand auth: %v", err)
		}

		var gotAuthHeader string
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuthHeader = r.Header.Get("Authorization")
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
		}))
		defer srv.Close()

		n := approval.NewNotifier(approval.NotifierConfig{
			HTTPClient:   srv.Client(),
			WebPushVAPID: hubVAPID,
		})
		cfgJSON, _ := json.Marshal(map[string]any{
			"endpoint": srv.URL + "/push/hub-key",
			"subject":  "mailto:ops@agent-mesh.local",
			"keys": map[string]string{
				"p256dh": base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
				"auth":   base64.RawURLEncoding.EncodeToString(authSecret),
			},
		})
		ch := approval.ChannelRecord{
			ID:          uuid.New(),
			ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH,
			ConfigJSON:  cfgJSON,
		}
		// Empty secret: the Hub key must be used instead of failing.
		if err := n.SendToChannel(context.Background(), ch, nil, rawPayload); err != nil {
			t.Fatalf("Hub-managed WebPush SendToChannel: %v", err)
		}
		if !strings.Contains(gotAuthHeader, "k="+hubVAPID.PublicKey()) {
			t.Fatalf("Authorization must advertise the Hub VAPID key: %q", gotAuthHeader)
		}
		decrypted := decryptRFC8291ForTest(t, gotBody, uaPriv, authSecret)
		assertNoSecrets(t, string(decrypted))
	})

	// 3. ntfy
	t.Run("ntfy", func(t *testing.T) {
		var gotHeaders http.Header
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeaders = r.Header.Clone()
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		n := approval.NewNotifier(approval.NotifierConfig{HTTPClient: srv.Client()})
		ch := approval.ChannelRecord{
			ID:          uuid.New(),
			ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY,
			ConfigJSON:  json.RawMessage(fmt.Sprintf(`{"server_url":%q,"topic":"approvals"}`, srv.URL)),
		}
		if err := n.SendToChannel(context.Background(), ch, []byte("ntfy-token"), rawPayload); err != nil {
			t.Fatalf("ntfy SendToChannel: %v", err)
		}
		if gotHeaders.Get("Click") != deepLink {
			t.Fatalf("ntfy Click header = %q, want %q", gotHeaders.Get("Click"), deepLink)
		}
		if gotHeaders.Get("Authorization") != "Bearer ntfy-token" {
			t.Fatalf("unexpected Authorization header %q", gotHeaders.Get("Authorization"))
		}
		assertNoSecrets(t, gotHeaders.Get("Title")+"\n"+string(gotBody))
	})

	// 4. Bark
	t.Run("bark", func(t *testing.T) {
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		n := approval.NewNotifier(approval.NotifierConfig{HTTPClient: srv.Client()})
		ch := approval.ChannelRecord{
			ID:          uuid.New(),
			ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK,
			ConfigJSON:  json.RawMessage(fmt.Sprintf(`{"server_url":%q}`, srv.URL)),
		}
		if err := n.SendToChannel(context.Background(), ch, []byte("bark-device-key"), rawPayload); err != nil {
			t.Fatalf("Bark SendToChannel: %v", err)
		}
		assertNoSecrets(t, string(gotBody))
		if !strings.Contains(string(gotBody), `"device_key":"bark-device-key"`) {
			t.Fatalf("missing device_key in bark payload: %s", gotBody)
		}
	})

	// 5-8. IM Adapters (Telegram, Slack, Feishu, WeCom)
	for _, ct := range []authv1.NotificationChannelType{
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM,
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK,
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU,
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM,
	} {
		t.Run(ct.String(), func(t *testing.T) {
			var gotBody []byte
			var gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotBody, _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			var cfgJSON string
			var secret []byte
			switch ct {
			case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM:
				cfgJSON = fmt.Sprintf(`{"chat_id":"-100123","api_base_url":%q}`, srv.URL)
				secret = []byte("123456:ABC-bot-token")
			case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK:
				cfgJSON = fmt.Sprintf(`{"webhook_url":%q,"channel":"#approvals"}`, srv.URL+"/services/T/B/X")
			case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU:
				cfgJSON = fmt.Sprintf(`{"webhook_url":%q}`, srv.URL+"/open-apis/bot/v2/hook/abc")
				secret = []byte("feishu-sign-secret")
			case authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM:
				cfgJSON = fmt.Sprintf(`{"webhook_url":%q}`, srv.URL+"/cgi-bin/webhook/send?key=xyz")
			}

			n := approval.NewNotifier(approval.NotifierConfig{HTTPClient: srv.Client()})
			ch := approval.ChannelRecord{
				ID:          uuid.New(),
				ChannelType: ct,
				ConfigJSON:  json.RawMessage(cfgJSON),
			}
			if err := n.SendToChannel(context.Background(), ch, secret, rawPayload); err != nil {
				t.Fatalf("%s SendToChannel: %v", ct, err)
			}
			assertNoSecrets(t, string(gotBody))
			if ct == authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM && !strings.Contains(gotPath, "/bot123456:ABC-bot-token/sendMessage") {
				t.Fatalf("unexpected telegram path: %s", gotPath)
			}
			if ct == authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU && !strings.Contains(string(gotBody), `"sign"`) {
				t.Fatalf("expected feishu signature field: %s", gotBody)
			}
		})
	}

	// 9. Email
	t.Run("email", func(t *testing.T) {
		em := &mockEmailTransport{}
		n := approval.NewNotifier(approval.NotifierConfig{EmailTransport: em})
		ch := approval.ChannelRecord{
			ID:          uuid.New(),
			ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL,
			ConfigJSON:  json.RawMessage(`{"smtp_addr":"smtp.example.com:587","from":"bot@agent-mesh.local","to":["alice@agent-mesh.local"],"username":"bot"}`),
		}
		if err := n.SendToChannel(context.Background(), ch, []byte("smtp-pass"), rawPayload); err != nil {
			t.Fatalf("Email SendToChannel: %v", err)
		}
		assertNoSecrets(t, string(em.msg))
	})
}

func TestNotificationChannelServiceVaultEncryptionAndNoPlaintextReturn(t *testing.T) {
	store := newMemStore(nil)
	mv := newMemVault()
	em := &mockEmailTransport{}
	notifier := approval.NewNotifier(approval.NotifierConfig{EmailTransport: em})

	svc, err := approval.NewService(approval.ServiceConfig{
		Store:    store,
		Vault:    mv,
		Notifier: notifier,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	userID := uuid.New()
	wsID := uuid.New()
	ctx := approval.WithScope(context.Background(), db.Scope{UserID: &userID, WorkspaceID: &wsID})

	createResp, err := svc.CreateNotificationChannel(ctx, connect.NewRequest(&authv1.CreateNotificationChannelRequest{
		WorkspaceId:     wsID.String(),
		ChannelType:     authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL,
		Name:            "ops-email",
		ConfigJson:      `{"smtp_addr":"smtp.example.com:587","from":"hub@example.com","to":["ops@example.com"],"username":"hub"}`,
		SecretPlaintext: "super-secret-smtp-password",
		IsEnabled:       true,
	}))
	if err != nil {
		t.Fatalf("CreateNotificationChannel: %v", err)
	}
	ch := createResp.Msg.Channel
	if ch.SecretId == "" {
		t.Fatalf("expected non-empty secret_id after Vault encryption")
	}
	if strings.Contains(ch.String(), "super-secret-smtp-password") {
		t.Fatalf("plaintext secret leaked in CreateNotificationChannel response")
	}

	listResp, err := svc.ListNotificationChannels(ctx, connect.NewRequest(&authv1.ListNotificationChannelsRequest{
		WorkspaceId: wsID.String(),
	}))
	if err != nil {
		t.Fatalf("ListNotificationChannels: %v", err)
	}
	if len(listResp.Msg.Channels) != 1 || strings.Contains(listResp.Msg.Channels[0].String(), "super-secret-smtp-password") {
		t.Fatalf("unexpected ListNotificationChannels result: %+v", listResp.Msg.Channels)
	}

	testResp, err := svc.TestNotificationChannel(ctx, connect.NewRequest(&authv1.TestNotificationChannelRequest{
		ChannelId: ch.Id,
		Title:     "Test Alert",
		Body:      "Check key sk-ant-api03-abcdefghijklmnop123456",
	}))
	if err != nil {
		t.Fatalf("TestNotificationChannel: %v", err)
	}
	if !testResp.Msg.Delivered {
		t.Fatalf("expected Delivered=true, got error=%q", testResp.Msg.ErrorMessage)
	}
	if strings.Contains(string(em.msg), "sk-ant-api03") || !strings.Contains(string(em.msg), "[REDACTED]") {
		t.Fatalf("expected redacted email body, got %s", em.msg)
	}

	delResp, err := svc.DeleteNotificationChannel(ctx, connect.NewRequest(&authv1.DeleteNotificationChannelRequest{
		ChannelId: ch.Id,
	}))
	if err != nil || !delResp.Msg.Deleted {
		t.Fatalf("DeleteNotificationChannel: deleted=%v err=%v", delResp.Msg.Deleted, err)
	}
}

// ============================================================================
// NOBYPASSRLS PostgreSQL Integration Tests (skipped when DATABASE_URL is unset)
// ============================================================================

type pgFixtures struct {
	aliceID   uuid.UUID
	bobID     uuid.UUID
	carolID   uuid.UUID
	daveID    uuid.UUID
	wsAID     uuid.UUID
	wsBID     uuid.UUID
	execDevID uuid.UUID
	roDevID   uuid.UUID
	provID    uuid.UUID
	modelID   uuid.UUID
	agentAID  uuid.UUID
	agentBID  uuid.UUID
	toolAID   uuid.UUID
	taskAID   uuid.UUID
	sessAID   uuid.UUID
	sessBID   uuid.UUID
	cpAID     uuid.UUID
	blkA1     uuid.UUID
	blkA2     uuid.UUID
	blkB1     uuid.UUID
	appBID    uuid.UUID
}

func seedPGFixtures(t *testing.T, sysPool *pgxpool.Pool) pgFixtures {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	f := pgFixtures{
		aliceID:   uuid.New(),
		bobID:     uuid.New(),
		carolID:   uuid.New(),
		daveID:    uuid.New(),
		wsAID:     uuid.New(),
		wsBID:     uuid.New(),
		execDevID: uuid.New(),
		roDevID:   uuid.New(),
		provID:    uuid.New(),
		modelID:   uuid.New(),
		agentAID:  uuid.New(),
		agentBID:  uuid.New(),
		toolAID:   uuid.New(),
		taskAID:   uuid.New(),
		sessAID:   uuid.New(),
		sessBID:   uuid.New(),
		cpAID:     uuid.New(),
		blkA1:     uuid.New(),
		blkA2:     uuid.New(),
		blkB1:     uuid.New(),
		appBID:    uuid.New(),
	}
	boardAID := uuid.New()
	colAID := uuid.New()
	msgAID := uuid.New()
	msgBID := uuid.New()

	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role) VALUES
				($1, $5, 'Alice', 'owner'),
				($2, $6, 'Bob', 'member'),
				($3, $7, 'Carol', 'member'),
				($4, $8, 'Dave', 'member')`,
			f.aliceID, f.bobID, f.carolID, f.daveID,
			"alice-"+f.aliceID.String()+"@example.invalid",
			"bob-"+f.bobID.String()+"@example.invalid",
			"carol-"+f.carolID.String()+"@example.invalid",
			"dave-"+f.daveID.String()+"@example.invalid",
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode) VALUES
				($1, 'approval-ws-a', $3, 'team'),
				($2, 'approval-ws-b', $3, 'team')`,
			f.wsAID, f.wsBID, f.aliceID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $3, 'owner'),
				($2, $3, 'owner'),
				($1, $4, 'member'),
				($1, $5, 'viewer'),
				($2, $6, 'member')`,
			f.wsAID, f.wsBID, f.aliceID, f.bobID, f.carolID, f.daveID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id) VALUES
				($1, $3, 'exec-node', 'server_node', $5),
				($2, $4, 'ro-node', 'desktop', $6)`,
			f.execDevID, f.roDevID,
			"fp-exec-"+f.execDevID.String(),
			"fp-ro-"+f.roDevID.String(),
			f.aliceID, f.bobID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES
				($1, $3, 'execute'),
				($2, $3, 'read_only')`,
			f.execDevID, f.roDevID, f.wsAID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO model_providers (id, name, provider_type, base_url) VALUES
				($1, $2, 'openai_compatible', 'https://example.invalid')`,
			f.provID, "prov-"+f.provID.String(),
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens) VALUES
				($1, $2, 'm1', 'M1', 8192, 2048)`,
			f.modelID, f.provID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, is_default) VALUES
				($1, $3, 'agent-a', $5, true),
				($2, $4, 'agent-b', $5, true)`,
			f.agentAID, f.agentBID, f.wsAID, f.wsBID, f.modelID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tools (id, workspace_id, name, description, tool_type, risk_level, input_schema) VALUES
				($1, $2, 'bash', 'Run shell command', 'builtin', 'high', '{"type":"object","required":["command"],"additionalProperties":false,"properties":{"command":{"type":"string","minLength":1}}}')`,
			f.toolAID, f.wsAID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_boards (id, workspace_id, name) VALUES
				($1, $2, 'Board A')`,
			boardAID, f.wsAID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_columns (id, board_id, name, category, position, is_default) VALUES
				($1, $2, 'Ready', 'ready', 1000, true)`,
			colAID, boardAID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks (id, board_id, column_id, title, position) VALUES
				($1, $2, $3, 'Task A1', 1000)`,
			f.taskAID, boardAID, colAID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, workspace_id, agent_id, task_id, max_budget_usd, status, execution_fencing_token) VALUES
				($1, $3, $5, $7, 5.000000, 'active', 7),
				($2, $4, $6, NULL, 5.000000, 'active', 1)`,
			f.sessAID, f.sessBID, f.wsAID, f.wsBID, f.agentAID, f.agentBID, f.taskAID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, role) VALUES
				($1, $3, 'assistant'),
				($2, $4, 'assistant')`,
			msgAID, msgBID, f.sessAID, f.sessBID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type, tool_call_id, payload) VALUES
				($1, $4, 0, 'tool_use', 'call-a1', '{"tool_name":"bash","arguments":{"command":"echo sk-ant-api03-secretvalue1234567890"}}'),
				($2, $4, 1, 'tool_use', 'call-a2', '{"tool_name":"bash","arguments":{"command":"git status"}}'),
				($3, $5, 0, 'tool_use', 'call-b1', '{"tool_name":"bash","arguments":{"command":"echo b"}}')`,
			f.blkA1, f.blkA2, f.blkB1, msgAID, msgBID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO checkpoints (id, session_id, message_id, git_tree_sha) VALUES
				($1, $2, $3, 'abc123tree')`,
			f.cpAID, f.sessAID, msgAID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tool_approvals (id, session_id, message_block_id, tool_name, arguments_snapshot, expires_at) VALUES
				($1, $2, $3, 'bash', '{"command":"echo b"}', now() + interval '15 minutes')`,
			f.appBID, f.sessBID, f.blkB1,
		); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed PG fixtures: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM notification_channels WHERE user_id = ANY($1)`, []uuid.UUID{f.aliceID, f.bobID, f.carolID, f.daveID})
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, []uuid.UUID{f.wsAID, f.wsBID})
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, f.modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, f.provID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = ANY($1)`, []uuid.UUID{f.execDevID, f.roDevID})
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{f.aliceID, f.bobID, f.carolID, f.daveID})
			return nil
		})
	})
	return f
}

func TestApprovalAndNotificationNOBYPASSRLSIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	// Channel secrets are encrypted with this test's throwaway KEK; serialize
	// with vault KEK rotation in other packages.
	db.LockSecretsGlobal(t, sysPool)
	f := seedPGFixtures(t, sysPool)
	ctx := context.Background()

	kek := make([]byte, vault.KEKSize)
	if _, err := io.ReadFull(rand.Reader, kek); err != nil {
		t.Fatalf("rand KEK: %v", err)
	}
	kr, err := vault.NewKeyring("v1", kek)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	vaultSvc, err := vault.NewService(appPool, kr)
	if err != nil {
		t.Fatalf("vault.NewService: %v", err)
	}

	var mu sync.Mutex
	var receivedWebhooks []string
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		receivedWebhooks = append(receivedWebhooks, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	notifier := approval.NewNotifier(approval.NotifierConfig{
		Pool:       appPool,
		Vault:      vaultSvc,
		HTTPClient: whSrv.Client(),
	})
	wakeup := &recordingWakeupPublisher{}
	svc, err := approval.NewService(approval.ServiceConfig{
		Pool:            appPool,
		Vault:           vaultSvc,
		Notifier:        notifier,
		WakeupPublisher: wakeup,
	})
	if err != nil {
		t.Fatalf("approval.NewService: %v", err)
	}

	aliceCtx := approval.WithScope(ctx, db.Scope{UserID: &f.aliceID})
	bobCtx := approval.WithScope(ctx, db.Scope{UserID: &f.bobID})
	daveCtx := approval.WithScope(ctx, db.Scope{UserID: &f.daveID})
	carolWsACtx := approval.WithScope(ctx, db.Scope{UserID: &f.carolID, WorkspaceID: &f.wsAID})
	bobWsBCtx := approval.WithScope(ctx, db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsBID})
	execDevWsACtx := approval.WithScope(ctx, db.Scope{DeviceID: &f.execDevID, WorkspaceID: &f.wsAID})
	roDevWsACtx := approval.WithScope(ctx, db.Scope{DeviceID: &f.roDevID, WorkspaceID: &f.wsAID})

	// Register Alice's webhook channel in wsA (with secret encrypted via Vault) and Dave's in wsB.
	chResp, err := svc.CreateNotificationChannel(approval.WithScope(ctx, db.Scope{UserID: &f.aliceID, WorkspaceID: &f.wsAID}), connect.NewRequest(&authv1.CreateNotificationChannelRequest{
		WorkspaceId:     f.wsAID.String(),
		ChannelType:     authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK,
		Name:            "alice-wsA-hook",
		ConfigJson:      fmt.Sprintf(`{"url":%q}`, whSrv.URL),
		SecretPlaintext: "whsec-pg-integration-secret",
		IsEnabled:       true,
	}))
	if err != nil {
		t.Fatalf("CreateNotificationChannel Alice: %v", err)
	}
	if chResp.Msg.Channel.SecretId == "" {
		t.Fatalf("expected SecretId populated")
	}

	// Verify cross-workspace write without WorkspaceID is denied by db.WithScopeTx.
	if err := db.WithScopeTx(ctx, appPool, db.Scope{UserID: &f.aliceID}, func(ctx context.Context, tx pgx.Tx) error {
		return nil
	}); !errors.Is(err, db.ErrMissingWorkspaceID) {
		t.Fatalf("expected ErrMissingWorkspaceID for write tx without WorkspaceID, got %v", err)
	}

	// read_only device cannot create approval batch under agent_mesh_app.
	if _, err := svc.CreateApprovalBatch(roDevWsACtx, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId:          f.wsAID.String(),
		SessionId:            f.sessAID.String(),
		CheckpointId:         f.cpAID.String(),
		ExpectedGitTreeSha:   "abc123tree",
		ExpectedFencingToken: 7,
		Items: []*hubv1.ApprovalItemInput{{
			MessageBlockId:        f.blkA1.String(),
			ToolName:              "bash",
			ArgumentsSnapshotJson: `{"command":"ls"}`,
		}},
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied for read_only device, got %v", err)
	}

	// execute device creates 2-item batch in wsA with secret in arguments_snapshot_json.
	batchID := uuid.New()
	batchResp, err := svc.CreateApprovalBatch(execDevWsACtx, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId:          f.wsAID.String(),
		SessionId:            f.sessAID.String(),
		CheckpointId:         f.cpAID.String(),
		ExpectedGitTreeSha:   "abc123tree",
		ExpectedFencingToken: 7,
		ApprovalBatchId:      batchID.String(),
		Items: []*hubv1.ApprovalItemInput{
			{
				MessageBlockId:        f.blkA1.String(),
				ToolId:                f.toolAID.String(),
				ToolName:              "bash",
				ArgumentsSnapshotJson: `{"command":"echo sk-ant-api03-secretvalue1234567890"}`,
			},
			{
				MessageBlockId:        f.blkA2.String(),
				ToolId:                f.toolAID.String(),
				ToolName:              "bash",
				ArgumentsSnapshotJson: `{"command":"git status"}`,
			},
		},
	}))
	if err != nil {
		t.Fatalf("CreateApprovalBatch execDev: %v", err)
	}
	notifier.Wait()

	mu.Lock()
	if len(receivedWebhooks) != 1 || strings.Contains(receivedWebhooks[0], "sk-ant-api03") || !strings.Contains(receivedWebhooks[0], "agentmesh://workspace/"+f.wsAID.String()+"/task/"+f.taskAID.String()) {
		t.Fatalf("unexpected webhook deliveries: %v", receivedWebhooks)
	}
	mu.Unlock()

	// Cross-workspace inbox aggregation:
	// - Alice (member of wsA and wsB) sees all 3 approvals (2 in wsA, 1 in wsB).
	aliceList, err := svc.ListPendingApprovals(aliceCtx, connect.NewRequest(&hubv1.ListPendingApprovalsRequest{}))
	if err != nil {
		t.Fatalf("Alice ListPendingApprovals: %v", err)
	}
	if len(aliceList.Msg.Approvals) != 3 {
		t.Fatalf("Alice expected 3 approvals across wsA+wsB, got %d", len(aliceList.Msg.Approvals))
	}
	// - Bob (member of wsA only) sees ONLY the 2 wsA approvals.
	bobList, err := svc.ListPendingApprovals(bobCtx, connect.NewRequest(&hubv1.ListPendingApprovalsRequest{}))
	if err != nil {
		t.Fatalf("Bob ListPendingApprovals: %v", err)
	}
	if len(bobList.Msg.Approvals) != 2 {
		t.Fatalf("Bob expected 2 approvals (wsA only), got %d", len(bobList.Msg.Approvals))
	}
	// - Dave (member of wsB only) sees ONLY the 1 wsB approval.
	daveList, err := svc.ListPendingApprovals(daveCtx, connect.NewRequest(&hubv1.ListPendingApprovalsRequest{}))
	if err != nil {
		t.Fatalf("Dave ListPendingApprovals: %v", err)
	}
	if len(daveList.Msg.Approvals) != 1 || daveList.Msg.Approvals[0].Id != f.appBID.String() {
		t.Fatalf("Dave expected only appBID, got %+v", daveList.Msg.Approvals)
	}
	// - Device-only caller without workspace_id is rejected.
	if _, err := svc.ListPendingApprovals(approval.WithScope(ctx, db.Scope{DeviceID: &f.execDevID}), connect.NewRequest(&hubv1.ListPendingApprovalsRequest{})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected CodeInvalidArgument for device-only inbox, got %v", err)
	}

	// Non-member (Bob -> wsB) and viewer (Carol -> wsA) cannot resolve approval under agent_mesh_app.
	if _, err := svc.ResolveApproval(bobWsBCtx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: f.wsBID.String(),
		ApprovalId:  f.appBID.String(),
		Decision:    hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied for non-member Bob on wsB, got %v", err)
	}
	if _, err := svc.ResolveApproval(carolWsACtx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: f.wsAID.String(),
		ApprovalId:  batchResp.Msg.Approvals[0].Id,
		Decision:    hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied for viewer Carol on wsA, got %v", err)
	}

	// MODIFIED_APPROVED hard constraint rejection under Postgres.
	if _, err := svc.ResolveApproval(approval.WithScope(ctx, db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsAID}), connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId:           f.wsAID.String(),
		ApprovalId:            batchResp.Msg.Approvals[0].Id,
		Decision:              hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED,
		ModifiedArgumentsJson: `{"command":"ls && rm -rf /"}`,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected CodeInvalidArgument for dangerous shell AST, got %v", err)
	}

	// Resolve item 1 -> remaining=1, batch_woken=false.
	bobWsACtx := approval.WithScope(ctx, db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsAID})
	r1, err := svc.ResolveApproval(bobWsACtx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: f.wsAID.String(),
		ApprovalId:  batchResp.Msg.Approvals[0].Id,
		Decision:    hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
	}))
	if err != nil || !r1.Msg.WonCas || r1.Msg.RemainingPendingInBatch != 1 || r1.Msg.BatchWoken {
		t.Fatalf("Postgres resolve #1 unexpected: resp=%+v err=%v", r1, err)
	}

	// Resolve item 2 -> remaining=0, batch_woken=true!
	r2, err := svc.ResolveApproval(bobWsACtx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId:           f.wsAID.String(),
		ApprovalId:            batchResp.Msg.Approvals[1].Id,
		Decision:              hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED,
		ModifiedArgumentsJson: `{"command":"git status"}`,
	}))
	if err != nil || !r2.Msg.WonCas || r2.Msg.RemainingPendingInBatch != 0 || !r2.Msg.BatchWoken {
		t.Fatalf("Postgres resolve #2 unexpected: resp=%+v err=%v", r2, err)
	}
	if len(wakeup.Events()) != 1 {
		t.Fatalf("expected 1 wakeup event in Postgres test, got %d", len(wakeup.Events()))
	}
}

func protoString(s string) *string { return &s }

func decryptRFC8291ForTest(t *testing.T, body []byte, uaPriv *ecdh.PrivateKey, authSecret []byte) []byte {
	t.Helper()
	if len(body) < 21 {
		t.Fatalf("aes128gcm body too short: %d", len(body))
	}
	salt := body[0:16]
	_ = binary.BigEndian.Uint32(body[16:20])
	idLen := int(body[20])
	if len(body) < 21+idLen {
		t.Fatalf("invalid keyid len %d", idLen)
	}
	asPubBytes := body[21 : 21+idLen]
	ciphertext := body[21+idLen:]

	asPubKey, err := ecdh.P256().NewPublicKey(asPubBytes)
	if err != nil {
		t.Fatalf("parse asPubKey: %v", err)
	}
	shared, err := uaPriv.ECDH(asPubKey)
	if err != nil {
		t.Fatalf("ECDH: %v", err)
	}

	hkdfExtract := func(s, ikm []byte) []byte {
		m := hmac.New(sha256.New, s)
		m.Write(ikm)
		return m.Sum(nil)
	}
	hkdfExpand1 := func(prk, info []byte, n int) []byte {
		m := hmac.New(sha256.New, prk)
		m.Write(info)
		m.Write([]byte{0x01})
		return m.Sum(nil)[:n]
	}

	prkKey := hkdfExtract(authSecret, shared)
	keyInfo := append([]byte("WebPush: info\x00"), uaPriv.PublicKey().Bytes()...)
	keyInfo = append(keyInfo, asPubBytes...)
	ikm := hkdfExpand1(prkKey, keyInfo, 32)

	prk := hkdfExtract(salt, ikm)
	cek := hkdfExpand1(prk, []byte("Content-Encoding: aes128gcm\x00"), 16)
	nonce := hkdfExpand1(prk, []byte("Content-Encoding: nonce\x00"), 12)

	blk, err := aes.NewCipher(cek)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		t.Fatalf("gcm.Open: %v", err)
	}
	return bytes.TrimSuffix(plain, []byte{0x02})
}

func TestSafeHTTPClientBlocksInternalDestinations(t *testing.T) {
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer internal.Close()

	client := approval.NewSafeHTTPClient(2 * time.Second)
	resp, err := client.Get(internal.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("safe HTTP client connected to a loopback destination")
	}
	if !strings.Contains(err.Error(), "not a public address") {
		t.Fatalf("unexpected SSRF rejection error: %v", err)
	}
}

func TestWebhookErrorDoesNotEchoUpstreamBody(t *testing.T) {
	secretBody := strings.Repeat("SECRET-UPSTREAM-BODY-", 4000)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(secretBody))
	}))
	defer upstream.Close()

	n := approval.NewNotifier(approval.NotifierConfig{HTTPClient: upstream.Client()})
	ch := approval.ChannelRecord{
		ID:          uuid.New(),
		ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK,
		ConfigJSON:  json.RawMessage(fmt.Sprintf(`{"url":%q}`, upstream.URL)),
	}
	err := n.SendToChannel(context.Background(), ch, []byte("secret"), approval.NotificationPayload{Title: "t", Summary: "s"})
	if err == nil {
		t.Fatal("expected upstream 500 to fail")
	}
	if strings.Contains(err.Error(), "SECRET-UPSTREAM-BODY") {
		t.Fatalf("error leaked upstream body: %v", err)
	}
	if len(err.Error()) > 200 {
		t.Fatalf("error message unexpectedly large: %d bytes", len(err.Error()))
	}
}

func TestCreateApprovalBatchPublishesLifecycleSSE(t *testing.T) {
	store := newMemStore(nil)
	lifecycle := &recordingLifecyclePublisher{}
	svc, err := approval.NewService(approval.ServiceConfig{Store: store, Lifecycle: lifecycle})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	wsID, sessID, userID := uuid.New(), uuid.New(), uuid.New()
	batchID, cpID := uuid.New(), uuid.New()
	store.sessions[sessID] = &memSession{id: sessID, workspaceID: wsID, status: "active"}
	ctx := approval.WithScope(context.Background(), db.Scope{UserID: &userID, WorkspaceID: &wsID})

	req := &hubv1.CreateApprovalBatchRequest{
		WorkspaceId:          wsID.String(),
		SessionId:            sessID.String(),
		CheckpointId:         cpID.String(),
		ExpectedGitTreeSha:   "abc123tree",
		ExpectedFencingToken: 7,
		ApprovalBatchId:      batchID.String(),
		TtlSeconds:           300,
		IdempotencyKey:       "batch-sse-1",
		Items: []*hubv1.ApprovalItemInput{{
			MessageBlockId:        uuid.NewString(),
			ToolName:              "bash",
			ArgumentsSnapshotJson: `{"command":"ls"}`,
		}},
	}
	if _, err := svc.CreateApprovalBatch(ctx, connect.NewRequest(req)); err != nil {
		t.Fatalf("CreateApprovalBatch: %v", err)
	}

	if len(lifecycle.batches) != 1 {
		t.Fatalf("published approval batches = %d, want 1", len(lifecycle.batches))
	}
	ev := lifecycle.batches[0]
	if ev.ApprovalBatchID != batchID || ev.CheckpointID == nil || *ev.CheckpointID != cpID ||
		ev.ExpectedTreeSHA != "abc123tree" || ev.FencingToken != 7 || len(ev.Approvals) != 1 {
		t.Fatalf("approval batch event = %+v, want frozen checkpoint/tree/fencing and approvals", ev)
	}

	// A replay does not re-publish: WAITING_APPROVAL must not be pushed back
	// onto an already-resolved session.
	if _, err := svc.CreateApprovalBatch(ctx, connect.NewRequest(req)); err != nil {
		t.Fatalf("CreateApprovalBatch replay: %v", err)
	}
	if len(lifecycle.batches) != 1 {
		t.Fatalf("replay publishes batches=%d, want 1 (fresh only)", len(lifecycle.batches))
	}
}

func TestReconcileExpiredApprovalsAdvancesSession(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	store := newMemStore(func() time.Time { return now })
	lifecycle := &recordingLifecyclePublisher{}
	svc, err := approval.NewService(approval.ServiceConfig{
		Store:     store,
		Lifecycle: lifecycle,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	wsID, sessID := uuid.New(), uuid.New()
	store.sessions[sessID] = &memSession{id: sessID, workspaceID: wsID, status: "waiting_approval"}
	approvalID := uuid.New()
	store.approvals[approvalID] = &memApproval{
		proto: &hubv1.ToolApproval{
			Id:        approvalID.String(),
			SessionId: sessID.String(),
			Status:    hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING,
		},
		workspaceID: wsID,
		sessionID:   sessID,
		status:      "pending",
		expiresAt:   now.Add(-time.Minute),
		createdAt:   now.Add(-time.Hour),
	}

	advanced, err := svc.ReconcileExpiredApprovals(context.Background(), 10)
	if err != nil {
		t.Fatalf("ReconcileExpiredApprovals: %v", err)
	}
	if advanced != 1 {
		t.Fatalf("advanced sessions = %d, want 1", advanced)
	}
	if got := store.sessions[sessID].status; got != "active" {
		t.Fatalf("session status = %q, want active", got)
	}
	if got := store.approvals[approvalID].status; got != "expired" {
		t.Fatalf("approval status = %q, want expired", got)
	}
	if len(lifecycle.statuses) != 1 || lifecycle.statuses[0].Status != "active" || lifecycle.statuses[0].Reason != "approval_expired" {
		t.Fatalf("status events = %+v, want waiting_approval->active (approval_expired)", lifecycle.statuses)
	}
}

func TestResolveApprovalRetryWithoutIdempotencyKeyHealsLostWakeup(t *testing.T) {
	fixedNow := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	store := newMemStore(func() time.Time { return fixedNow })

	var (
		mu        sync.Mutex
		failNext  = true
		delivered []approval.BatchWakeupEvent
	)
	wakeup := approval.BatchWakeupPublisherFunc(func(_ context.Context, ev approval.BatchWakeupEvent) error {
		mu.Lock()
		defer mu.Unlock()
		if failNext {
			failNext = false
			return errors.New("wakeup broker unavailable")
		}
		delivered = append(delivered, ev)
		return nil
	})
	svc, err := approval.NewService(approval.ServiceConfig{
		Store:           store,
		WakeupPublisher: wakeup,
		Now:             func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	wsID, sessID, userID, cpID, batchID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	store.sessions[sessID] = &memSession{id: sessID, workspaceID: wsID, status: "active"}
	ctx := approval.WithScope(context.Background(), db.Scope{UserID: &userID, WorkspaceID: &wsID})

	created, err := svc.CreateApprovalBatch(ctx, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId:          wsID.String(),
		SessionId:            sessID.String(),
		CheckpointId:         cpID.String(),
		ExpectedGitTreeSha:   "tree-heal",
		ExpectedFencingToken: 7,
		ApprovalBatchId:      batchID.String(),
		TtlSeconds:           600,
		Items: []*hubv1.ApprovalItemInput{{
			MessageBlockId:        uuid.NewString(),
			ToolName:              "bash",
			ArgumentsSnapshotJson: `{"command":"echo heal"}`,
		}},
	}))
	if err != nil {
		t.Fatalf("CreateApprovalBatch: %v", err)
	}
	approvalID := created.Msg.Approvals[0].Id
	approvalUUID := uuid.MustParse(approvalID)

	req := &hubv1.ResolveApprovalRequest{
		WorkspaceId: wsID.String(),
		ApprovalId:  approvalID,
		Decision:    hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
	}

	// The first request commits the decision/session transition but fails to
	// publish the wakeup, so the RPC returns Internal.
	if _, err := svc.ResolveApproval(ctx, connect.NewRequest(req)); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("first ResolveApproval error = %v, want Internal", err)
	}
	if got := store.approvals[approvalUUID].status; got != "approved" {
		t.Fatalf("approval status after failed publish = %q, want approved", got)
	}
	if got := store.sessions[sessID].status; got != "active" {
		t.Fatalf("session status after failed publish = %q, want active", got)
	}

	// Retry without an idempotency key: CAS still loses, but the wakeup is
	// rebuilt from durable committed rows and published.
	retry, err := svc.ResolveApproval(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("retry ResolveApproval: %v", err)
	}
	if retry.Msg.GetWonCas() {
		t.Fatal("retry unexpectedly won CAS")
	}
	if retry.Msg.GetApproval().GetStatus() != hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("retry approval status = %v, want APPROVED", retry.Msg.GetApproval().GetStatus())
	}

	mu.Lock()
	events := append([]approval.BatchWakeupEvent(nil), delivered...)
	mu.Unlock()
	if len(events) != 1 {
		t.Fatalf("delivered wakeup events = %d, want 1", len(events))
	}
	ev := events[0]
	if ev.ApprovalBatchID != batchID || len(ev.Approvals) != 1 ||
		ev.Approvals[0].GetId() != approvalID || ev.SessionID != sessID {
		t.Fatalf("rebuilt wakeup event = %+v, want batch %s approval %s", ev, batchID, approvalID)
	}
}

func TestReconcileExpiredApprovalsSurfacesPublishStatusError(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	store := newMemStore(func() time.Time { return now })
	publishErr := errors.New("status broker unavailable")
	lifecycle := &failingStatusLifecyclePublisher{err: publishErr}
	svc, err := approval.NewService(approval.ServiceConfig{
		Store:     store,
		Lifecycle: lifecycle,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	wsID, sessID := uuid.New(), uuid.New()
	store.sessions[sessID] = &memSession{id: sessID, workspaceID: wsID, status: "waiting_approval"}
	approvalID := uuid.New()
	store.approvals[approvalID] = &memApproval{
		proto: &hubv1.ToolApproval{
			Id:        approvalID.String(),
			SessionId: sessID.String(),
			Status:    hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING,
		},
		workspaceID: wsID,
		sessionID:   sessID,
		status:      "pending",
		expiresAt:   now.Add(-time.Minute),
		createdAt:   now.Add(-time.Hour),
	}

	advanced, err := svc.ReconcileExpiredApprovals(context.Background(), 10)
	if !errors.Is(err, publishErr) {
		t.Fatalf("ReconcileExpiredApprovals error = %v, want wrapped publish failure", err)
	}
	if advanced != 1 {
		t.Fatalf("advanced sessions = %d, want 1 even when publish fails", advanced)
	}
	if lifecycle.calls != 1 {
		t.Fatalf("PublishSessionStatus calls = %d, want 1", lifecycle.calls)
	}
	if got := store.sessions[sessID].status; got != "active" {
		t.Fatalf("session status = %q, want active", got)
	}
	if got := store.approvals[approvalID].status; got != "expired" {
		t.Fatalf("approval status = %q, want expired", got)
	}
}

// TestNotificationChannelIdempotencyAndSecretCleanupIntegration pins P1-13 on
// real PostgreSQL: a same-key retry replays the channel without leaking a second
// Vault secret, and deleting the channel removes its dedicated secret.
func TestNotificationChannelIdempotencyAndSecretCleanupIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	db.LockSecretsGlobal(t, sysPool)
	f := seedPGFixtures(t, sysPool)
	ctx := context.Background()

	kek := make([]byte, vault.KEKSize)
	if _, err := io.ReadFull(rand.Reader, kek); err != nil {
		t.Fatalf("rand KEK: %v", err)
	}
	kr, err := vault.NewKeyring("v1", kek)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	vaultSvc, err := vault.NewService(appPool, kr)
	if err != nil {
		t.Fatalf("vault.NewService: %v", err)
	}
	svc, err := approval.NewService(approval.ServiceConfig{Pool: appPool, Vault: vaultSvc})
	if err != nil {
		t.Fatalf("approval.NewService: %v", err)
	}

	aliceCtx := approval.WithScope(ctx, db.Scope{UserID: &f.aliceID, WorkspaceID: &f.wsAID})
	req := &authv1.CreateNotificationChannelRequest{
		WorkspaceId:     f.wsAID.String(),
		ChannelType:     authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK,
		Name:            "idem-hook",
		ConfigJson:      `{"url":"https://example.invalid/hook"}`,
		SecretPlaintext: "whsec-idem-secret",
		IsEnabled:       true,
		IdempotencyKey:  "channel-idem-1",
	}

	first, err := svc.CreateNotificationChannel(aliceCtx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("CreateNotificationChannel: %v", err)
	}
	if first.Msg.GetChannel().GetSecretId() == "" {
		t.Fatal("expected channel secret_id")
	}
	channelID := first.Msg.GetChannel().GetId()

	replay, err := svc.CreateNotificationChannel(aliceCtx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("CreateNotificationChannel replay: %v", err)
	}
	if replay.Msg.GetChannel().GetId() != channelID || replay.Msg.GetChannel().GetSecretId() != first.Msg.GetChannel().GetSecretId() {
		t.Fatalf("replay returned channel=%s secret=%s, want %s/%s",
			replay.Msg.GetChannel().GetId(), replay.Msg.GetChannel().GetSecretId(),
			channelID, first.Msg.GetChannel().GetSecretId())
	}

	var channels, secrets int
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*)::int FROM notification_channels WHERE user_id = $1`, f.aliceID).Scan(&channels); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*)::int FROM secrets WHERE workspace_id = $1 AND secret_type = 'endpoint_token'`, f.wsAID).Scan(&secrets)
	}); err != nil {
		t.Fatalf("count channel/secret rows: %v", err)
	}
	if channels != 1 || secrets != 1 {
		t.Fatalf("channels=%d secrets=%d after replay, want 1/1 (no orphan secret)", channels, secrets)
	}

	del, err := svc.DeleteNotificationChannel(aliceCtx, connect.NewRequest(&authv1.DeleteNotificationChannelRequest{
		ChannelId: channelID,
	}))
	if err != nil {
		t.Fatalf("DeleteNotificationChannel: %v", err)
	}
	if !del.Msg.GetDeleted() {
		t.Fatal("expected channel to be deleted")
	}
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*)::int FROM secrets WHERE workspace_id = $1 AND secret_type = 'endpoint_token'`, f.wsAID).Scan(&secrets)
	}); err != nil {
		t.Fatalf("count secrets after delete: %v", err)
	}
	if secrets != 0 {
		t.Fatalf("secrets after channel delete = %d, want 0", secrets)
	}
}
