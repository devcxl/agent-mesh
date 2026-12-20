package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	a2av1 "github.com/devcxl/agent-mesh/gen/proto/a2a/v1"
	"github.com/devcxl/agent-mesh/gen/proto/a2a/v1/a2av1connect"
	"github.com/devcxl/agent-mesh/internal/node/gitops"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

var _ a2av1connect.DelegationServiceHandler = (*Server)(nil)

// HeartbeatFunc reports a lease heartbeat to the Hub. Nodes call this every
// HeartbeatInterval (20s) while a delegated task runs.
type HeartbeatFunc func(ctx context.Context, delegationID uuid.UUID, ticket, claimToken, leaseOwner string, leaseSeconds int32) error

// taskSpec is decoded from SubmitTask.input_payload_json.
type taskSpec struct {
	RepoURL       string            `json:"repo_url"`
	BaseRef       string            `json:"base_ref"`
	BaseCommitSHA string            `json:"base_commit_sha"`
	GitToken      string            `json:"git_token"`
	Command       []string          `json:"command"`
	Env           map[string]string `json:"env"`
}

type runningTask struct {
	delegationID uuid.UUID
	workspaceID  uuid.UUID
	ticket       string
	claims       *TicketClaims
	worktree     *Worktree
	cancel       context.CancelFunc
	done         chan struct{}
	startedAt    time.Time
	claimToken   string

	mu              sync.Mutex
	finishedAt      time.Time
	exitErr         error
	heartbeatErr    error
	returnCommitSHA string
	returnArtifact  *gitops.SyncArtifact
	mergeStatus     string
	cancelled       bool
}

// Server is the node-side A2A delegation endpoint.
type Server struct {
	root              string
	verifier          TicketVerifier
	now               func() time.Time
	heartbeatInterval time.Duration
	leaseTTL          time.Duration
	gcTTL             time.Duration
	leaseOwner        string
	heartbeatFn       HeartbeatFunc
	runner            sandbox.Runner
	localDeviceID     string
	localWorkspaceID  string

	mu    sync.Mutex
	tasks map[string]*runningTask
}

// ServerOption configures Server.
type ServerOption func(*Server)

// WithServerRoot sets the node-local root for bare repos/worktrees.
func WithServerRoot(root string) ServerOption {
	return func(s *Server) {
		if strings.TrimSpace(root) != "" {
			s.root = root
		}
	}
}

// WithServerClock overrides time.Now.
func WithServerClock(now func() time.Time) ServerOption {
	return func(s *Server) {
		if now != nil {
			s.now = now
		}
	}
}

// WithServerHeartbeatInterval overrides the 20s heartbeat cadence.
func WithServerHeartbeatInterval(d time.Duration) ServerOption {
	return func(s *Server) {
		if d > 0 {
			s.heartbeatInterval = d
		}
	}
}

// WithServerLeaseTTL overrides the 60s lease duration.
func WithServerLeaseTTL(d time.Duration) ServerOption {
	return func(s *Server) {
		if d > 0 {
			s.leaseTTL = d
		}
	}
}

// WithServerGCTTL overrides the worktree TTL for garbage collection.
func WithServerGCTTL(d time.Duration) ServerOption {
	return func(s *Server) {
		if d > 0 {
			s.gcTTL = d
		}
	}
}

// WithServerHeartbeatFunc injects the Hub heartbeat sink.
func WithServerHeartbeatFunc(fn HeartbeatFunc) ServerOption {
	return func(s *Server) {
		if fn != nil {
			s.heartbeatFn = fn
		}
	}
}

// WithServerLeaseOwner overrides the lease owner id (defaults to hostname).
func WithServerLeaseOwner(owner string) ServerOption {
	return func(s *Server) {
		if strings.TrimSpace(owner) != "" {
			s.leaseOwner = owner
		}
	}
}

// WithServerIdentity binds the server to the local node device and workspace.
// Tickets whose target_device_id/workspace_id do not match are rejected so a
// ticket issued for one node cannot be replayed against another.
func WithServerIdentity(deviceID, workspaceID string) ServerOption {
	return func(s *Server) {
		if trimmed := strings.TrimSpace(deviceID); trimmed != "" {
			s.localDeviceID = trimmed
		}
		if trimmed := strings.TrimSpace(workspaceID); trimmed != "" {
			s.localWorkspaceID = trimmed
		}
	}
}

// WithServerRunner overrides the command sandbox runner (tests use a local
// runner; production defaults to sandbox.DefaultRunner).
func WithServerRunner(runner sandbox.Runner) ServerOption {
	return func(s *Server) {
		if runner != nil {
			s.runner = runner
		}
	}
}

// NewServer constructs a node-side A2A server.
func NewServer(verifier TicketVerifier, opts ...ServerOption) (*Server, error) {
	if verifier == nil {
		return nil, errors.New("a2a: ticket verifier is required")
	}
	owner, _ := os.Hostname()
	if strings.TrimSpace(owner) == "" {
		owner = "agent-node"
	}
	s := &Server{
		root:              filepath.Join(os.TempDir(), "agent-mesh-a2a"),
		verifier:          verifier,
		now:               time.Now,
		heartbeatInterval: HeartbeatInterval,
		leaseTTL:          DefaultLeaseTTL,
		gcTTL:             24 * time.Hour,
		leaseOwner:        owner,
		runner:            sandbox.DefaultRunner(),
		tasks:             make(map[string]*runningTask),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

// Handler returns the Connect path and HTTP handler for mounting.
func (s *Server) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return a2av1connect.NewDelegationServiceHandler(s, opts...)
}

// SubmitTask verifies the ticket, cold-starts an isolated worktree and starts
// the delegated command.
func (s *Server) SubmitTask(
	ctx context.Context,
	req *connect.Request[a2av1.SubmitTaskRequest],
) (*connect.Response[a2av1.SubmitTaskResponse], error) {
	msg := req.Msg
	claims, err := s.verifyTicket(msg.GetTicket())
	if err != nil {
		return nil, err
	}
	if claims.DelegationID != msg.GetDelegationId() || claims.WorkspaceID != msg.GetWorkspaceId() {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrTicketInvalid)
	}
	now := s.now()
	if dl := msg.GetDeadlineAt(); dl != nil && now.After(dl.AsTime()) {
		return nil, connect.NewError(connect.CodeDeadlineExceeded, errors.New("a2a: delegation deadline exceeded"))
	}
	if claims.ExpiresAt != nil && now.After(claims.ExpiresAt.Time) {
		return nil, connect.NewError(connect.CodeDeadlineExceeded, ErrTicketExpired)
	}
	// The task must never outlive the ticket or the explicit delegation
	// deadline; the earlier of the two wins.
	effectiveDeadline := now.Add(DefaultLeaseTTL)
	if claims.ExpiresAt != nil {
		effectiveDeadline = claims.ExpiresAt.Time
	}
	if dl := msg.GetDeadlineAt(); dl != nil && dl.AsTime().Before(effectiveDeadline) {
		effectiveDeadline = dl.AsTime()
	}

	delegationID, err := uuid.Parse(claims.DelegationID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("a2a: invalid delegation id"))
	}
	workspaceID, err := uuid.Parse(claims.WorkspaceID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("a2a: invalid workspace id"))
	}

	spec, err := decodeTaskSpec(msg.GetInputPayloadJson())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	taskCtx, cancel := context.WithDeadline(context.Background(), effectiveDeadline)
	task := &runningTask{
		delegationID: delegationID,
		workspaceID:  workspaceID,
		ticket:       msg.GetTicket(),
		claims:       claims,
		cancel:       cancel,
		done:         make(chan struct{}),
		startedAt:    s.now().UTC(),
		claimToken:   uuid.NewString(),
		mergeStatus:  "none",
	}

	// Reserve the delegation slot before doing any slow worktree setup so
	// concurrent/retried submissions cannot both create a task or overwrite
	// each other in s.tasks.
	s.mu.Lock()
	if existing, ok := s.tasks[claims.DelegationID]; ok {
		s.mu.Unlock()
		cancel()
		return connect.NewResponse(&a2av1.SubmitTaskResponse{
			Accepted:     true,
			DelegationId: claims.DelegationID,
			Status:       a2av1.DelegationStatus_DELEGATION_STATUS_RUNNING,
			Reason:       "already_submitted",
			AcceptedAt:   timestamppb.New(existing.startedAt),
		}), nil
	}
	s.tasks[claims.DelegationID] = task
	s.mu.Unlock()

	abandon := func() {
		s.mu.Lock()
		if s.tasks[claims.DelegationID] == task {
			delete(s.tasks, claims.DelegationID)
		}
		s.mu.Unlock()
		task.mu.Lock()
		task.exitErr = errors.New("a2a: task setup failed")
		task.finishedAt = s.now().UTC()
		task.mu.Unlock()
		cancel()
		close(task.done)
	}

	var wt *Worktree
	if strings.TrimSpace(spec.RepoURL) != "" {
		wt, err = EnsureWorktree(ctx, WorktreeOptions{
			Root:          s.root,
			DelegationID:  claims.DelegationID,
			RepoURL:       spec.RepoURL,
			BaseRef:       spec.BaseRef,
			BaseCommitSHA: firstNonEmpty(spec.BaseCommitSHA, msg.GetBaseCommitSha()),
			GitToken:      spec.GitToken,
		})
		if err != nil {
			abandon()
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	} else {
		dir := filepath.Join(s.root, "worktrees", safeSegment(claims.DelegationID))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			abandon()
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		wt = &Worktree{Dir: dir, CreatedAt: s.now().UTC()}
	}

	task.mu.Lock()
	task.worktree = wt
	task.mu.Unlock()

	go s.runTask(taskCtx, task, spec)
	return connect.NewResponse(&a2av1.SubmitTaskResponse{
		Accepted:     true,
		DelegationId: claims.DelegationID,
		Status:       a2av1.DelegationStatus_DELEGATION_STATUS_RUNNING,
		AcceptedAt:   timestamppb.New(task.startedAt),
	}), nil
}

func (s *Server) runTask(ctx context.Context, task *runningTask, spec taskSpec) {
	defer close(task.done)
	defer task.cancel()

	stopHB := make(chan struct{})
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		s.heartbeatLoop(ctx, task, stopHB)
	}()

	if len(spec.Command) > 0 {
		err := s.runSandboxed(ctx, task, spec)
		task.mu.Lock()
		if task.heartbeatErr == nil {
			task.exitErr = err
		}
		task.mu.Unlock()
	} else {
		<-ctx.Done()
	}

	// Wait for the heartbeat goroutine to exit before finalizing the task so
	// no heartbeat can race with completion or outlive runTask.
	close(stopHB)
	<-hbDone

	task.mu.Lock()
	if task.heartbeatErr != nil {
		task.exitErr = task.heartbeatErr
	}
	cancelled := task.cancelled
	task.mu.Unlock()

	if !cancelled {
		s.collectReturnArtifact(task, spec)
	}

	// Mark finished only after the return artifact has been collected, so
	// Ready=true guarantees the artifact metadata is already published.
	task.mu.Lock()
	task.finishedAt = s.now().UTC()
	task.mu.Unlock()
}

// runSandboxed executes the delegated command through the platform sandbox with
// a sanitized environment. Host process environment, including node tokens and
// WireGuard private keys, is never inherited.
func (s *Server) runSandboxed(ctx context.Context, task *runningTask, spec taskSpec) error {
	runner := s.runner
	if runner == nil {
		return errors.New("a2a: no sandbox runner configured")
	}
	timeout := DefaultLeaseTTL
	if deadline, ok := ctx.Deadline(); ok {
		timeout = time.Until(deadline)
	}
	if timeout <= 0 {
		return context.DeadlineExceeded
	}
	cfg := sandbox.Config{
		WorktreeDir: task.worktree.Dir,
		TempDir:     filepath.Join(s.root, "tmp"),
		Timeout:     timeout,
	}
	if err := os.MkdirAll(cfg.TempDir, 0o700); err != nil {
		return err
	}
	env := map[string]string{}
	for k, v := range spec.Env {
		env[k] = v
	}
	for _, kv := range gitAuthEnv(spec.GitToken) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	res, err := runner.Run(ctx, cfg, sandbox.CommandSpec{
		Command: spec.Command[0],
		Args:    spec.Command[1:],
		Dir:     task.worktree.Dir,
		Env:     env,
	})
	if err != nil {
		return err
	}
	if res != nil && res.ExitCode != 0 {
		return fmt.Errorf("a2a: command exited with code %d", res.ExitCode)
	}
	return nil
}

func (s *Server) heartbeatLoop(ctx context.Context, task *runningTask, stop <-chan struct{}) {
	if s.heartbeatFn == nil || s.heartbeatInterval <= 0 {
		return
	}
	ticker := time.NewTicker(s.heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			select {
			case <-stop:
				return
			default:
			}
			hbCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := s.heartbeatFn(hbCtx, task.delegationID, task.ticket, task.claimToken, s.leaseOwner, int32(s.leaseTTL.Seconds()))
			cancel()
			if err != nil {
				task.mu.Lock()
				if task.heartbeatErr == nil {
					task.heartbeatErr = fmt.Errorf("a2a: heartbeat failed: %w", err)
				}
				task.mu.Unlock()
				// Losing the lease means this node can no longer safely hold
				// the delegation; cancel the running command.
				task.cancel()
				return
			}
		}
	}
}

// collectReturnArtifactTimeout bounds git rev-parse and PackOutbound so a stuck
// git process cannot keep a task unfinished forever.
var collectReturnArtifactTimeout = 30 * time.Second

func (s *Server) collectReturnArtifact(task *runningTask, spec taskSpec) {
	if task.worktree == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), collectReturnArtifactTimeout)
	defer cancel()
	if head, err := runGit(ctx, task.worktree.Dir, nil, "rev-parse", "--verify", "HEAD"); err == nil {
		task.mu.Lock()
		task.returnCommitSHA = strings.TrimSpace(head)
		task.mu.Unlock()
	}
	artifact, err := gitops.PackOutbound(ctx, task.worktree.Dir, gitops.OutboundOptions{
		BaseCommitSHA: firstNonEmpty(spec.BaseCommitSHA, task.worktree.BaseSHA),
		DelegationID:  task.delegationID.String(),
	})
	if err == nil {
		task.mu.Lock()
		task.returnArtifact = artifact
		task.mergeStatus = "pending"
		task.mu.Unlock()
	}
}

// FetchReturnArtifact returns the B -> A return state once the task is done.
func (s *Server) FetchReturnArtifact(
	_ context.Context,
	req *connect.Request[a2av1.FetchReturnArtifactRequest],
) (*connect.Response[a2av1.FetchReturnArtifactResponse], error) {
	msg := req.Msg
	claims, err := s.verifyTicket(msg.GetTicket())
	if err != nil {
		return nil, err
	}
	if claims.DelegationID != msg.GetDelegationId() || claims.WorkspaceID != msg.GetWorkspaceId() {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrTicketInvalid)
	}

	s.mu.Lock()
	task := s.tasks[claims.DelegationID]
	s.mu.Unlock()
	if task == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("a2a: delegation task not found"))
	}

	task.mu.Lock()
	defer task.mu.Unlock()
	resp := &a2av1.FetchReturnArtifactResponse{
		Ready:           !task.finishedAt.IsZero(),
		DelegationId:    claims.DelegationID,
		Status:          a2av1.DelegationStatus_DELEGATION_STATUS_RUNNING,
		ReturnCommitSha: task.returnCommitSHA,
		MergeStatus:     mergeStatusToProto(task.mergeStatus),
	}
	if !task.finishedAt.IsZero() {
		resp.Status = a2av1.DelegationStatus_DELEGATION_STATUS_COMPLETED
		if task.exitErr != nil {
			resp.Status = a2av1.DelegationStatus_DELEGATION_STATUS_FAILED
			resp.Reason = task.exitErr.Error()
		}
		if task.cancelled {
			resp.Status = a2av1.DelegationStatus_DELEGATION_STATUS_CANCELLED
		}
	}
	if task.returnArtifact != nil {
		resp.ReturnArtifact = &a2av1.GitArtifactRef{
			Kind:          artifactKind(task.returnArtifact.Kind),
			Filename:      task.returnArtifact.Filename,
			SizeBytes:     task.returnArtifact.SizeBytes,
			Sha256:        task.returnArtifact.SHA256,
			BaseCommitSha: task.returnArtifact.BaseCommitSHA,
			HeadCommitSha: task.returnArtifact.HeadCommitSHA,
		}
	}
	return connect.NewResponse(resp), nil
}

// RegisterReturnArtifact is owned by the Hub; the node endpoint rejects it so a
// ticket scoped to this node cannot be used to mutate Hub settlement state.
func (s *Server) RegisterReturnArtifact(
	context.Context,
	*connect.Request[a2av1.RegisterReturnArtifactRequest],
) (*connect.Response[a2av1.RegisterReturnArtifactResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("a2a: register_return_artifact is handled by the hub"))
}

// Cancel terminates the remote process tree and propagates along the call_chain.
func (s *Server) Cancel(
	ctx context.Context,
	req *connect.Request[a2av1.CancelRequest],
) (*connect.Response[a2av1.CancelResponse], error) {
	msg := req.Msg
	claims, err := s.verifyTicket(msg.GetTicket())
	if err != nil {
		return nil, err
	}
	if claims.DelegationID != msg.GetDelegationId() || claims.WorkspaceID != msg.GetWorkspaceId() {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrTicketInvalid)
	}

	targets := s.cancelTargets(claims.DelegationID, claims.CallChain, msg.GetPropagate())
	cancelled := make([]string, 0, len(targets))
	for _, t := range targets {
		t.mu.Lock()
		t.cancelled = true
		t.mu.Unlock()
		// The sandbox runner owns the process group and terminates the whole
		// tree when the context is cancelled.
		t.cancel()
		select {
		case <-t.done:
		case <-time.After(5 * time.Second):
		case <-ctx.Done():
		}
		cancelled = append(cancelled, t.delegationID.String())
	}
	return connect.NewResponse(&a2av1.CancelResponse{
		Cancelled:              len(cancelled) > 0,
		CancelledCount:         int32(len(cancelled)),
		CancelledDelegationIds: cancelled,
		Reason:                 msg.GetReason(),
	}), nil
}

func (s *Server) cancelTargets(delegationID string, callChain []string, propagate bool) []*runningTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*runningTask, 0, 1)
	if t, ok := s.tasks[delegationID]; ok {
		out = append(out, t)
	}
	if !propagate {
		return out
	}
	set := make(map[string]struct{}, len(callChain))
	for _, id := range callChain {
		set[id] = struct{}{}
	}
	for _, t := range s.tasks {
		if t.delegationID.String() == delegationID {
			continue
		}
		for _, id := range t.claims.CallChain {
			if _, ok := set[id]; ok {
				out = append(out, t)
				break
			}
		}
	}
	return out
}

// GarbageCollect removes finished worktrees older than the GC TTL.
func (s *Server) GarbageCollect(_ context.Context) int {
	cutoff := s.now().Add(-s.gcTTL)
	removed := 0

	protected := make(map[string]struct{})
	s.mu.Lock()
	for id, t := range s.tasks {
		t.mu.Lock()
		finished := t.finishedAt
		dir := ""
		if t.worktree != nil {
			dir = t.worktree.Dir
		}
		t.mu.Unlock()
		if !finished.IsZero() && finished.Before(cutoff) {
			if dir != "" {
				_ = os.RemoveAll(dir)
			}
			delete(s.tasks, id)
			removed++
			continue
		}
		// Protect worktrees that still belong to a task (running or not yet
		// GC-eligible), including tasks still reserving their worktree.
		if dir == "" {
			dir = filepath.Join(s.root, "worktrees", safeSegment(t.delegationID.String()))
		}
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
		protected[filepath.Clean(dir)] = struct{}{}
	}
	s.mu.Unlock()

	orphanRoot := filepath.Join(s.root, "worktrees")
	entries, err := os.ReadDir(orphanRoot)
	if err != nil {
		return removed
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		full := filepath.Join(orphanRoot, e.Name())
		if abs, absErr := filepath.Abs(full); absErr == nil {
			full = abs
		}
		if _, ok := protected[filepath.Clean(full)]; ok {
			continue
		}
		_ = os.RemoveAll(full)
		removed++
	}
	return removed
}

// IssueTicket / Heartbeat / Converge are Hub-side RPCs.
func (s *Server) IssueTicket(context.Context, *connect.Request[a2av1.IssueTicketRequest]) (*connect.Response[a2av1.IssueTicketResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("a2a: issue_ticket is handled by the hub"))
}

func (s *Server) Heartbeat(context.Context, *connect.Request[a2av1.HeartbeatRequest]) (*connect.Response[a2av1.HeartbeatResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("a2a: heartbeat is handled by the hub"))
}

func (s *Server) Converge(context.Context, *connect.Request[a2av1.ConvergeRequest]) (*connect.Response[a2av1.ConvergeResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("a2a: converge is handled by the hub"))
}

// ListDelegations / GetDelegation are Hub-side admin-console reads.
func (s *Server) ListDelegations(context.Context, *connect.Request[a2av1.ListDelegationsRequest]) (*connect.Response[a2av1.ListDelegationsResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("a2a: list_delegations is handled by the hub"))
}

func (s *Server) GetDelegation(context.Context, *connect.Request[a2av1.GetDelegationRequest]) (*connect.Response[a2av1.GetDelegationResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("a2a: get_delegation is handled by the hub"))
}

func (s *Server) verifyTicket(token string) (*TicketClaims, error) {
	if s.verifier == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("a2a: no ticket verifier configured"))
	}
	claims, err := s.verifier.Verify(token)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, err)
	}
	if s.localDeviceID != "" && claims.TargetDeviceID != s.localDeviceID {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%w: ticket targets device %s", ErrTicketTarget, claims.TargetDeviceID))
	}
	if s.localWorkspaceID != "" && claims.WorkspaceID != s.localWorkspaceID {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%w: ticket targets workspace %s", ErrTicketTarget, claims.WorkspaceID))
	}
	return claims, nil
}

func decodeTaskSpec(raw string) (taskSpec, error) {
	var spec taskSpec
	if strings.TrimSpace(raw) == "" {
		return spec, nil
	}
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		return spec, fmt.Errorf("a2a: invalid input_payload_json: %w", err)
	}
	return spec, nil
}

// Close cancels every running delegated task and waits for their process trees
// to exit, bounded by ctx. It is safe to call multiple times.
func (s *Server) Close(ctx context.Context) error {
	s.mu.Lock()
	tasks := make([]*runningTask, 0, len(s.tasks))
	for _, t := range s.tasks {
		tasks = append(tasks, t)
	}
	s.mu.Unlock()

	for _, t := range tasks {
		t.mu.Lock()
		t.cancelled = true
		t.mu.Unlock()
		t.cancel()
	}
	var errs []error
	for _, t := range tasks {
		select {
		case <-t.done:
		case <-ctx.Done():
			errs = append(errs, ctx.Err())
			return errors.Join(errs...)
		}
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func artifactKind(kind string) a2av1.GitArtifactKind {
	if kind == gitops.KindGitBundle {
		return a2av1.GitArtifactKind_GIT_ARTIFACT_KIND_BUNDLE
	}
	if kind == gitops.KindGitPatch {
		return a2av1.GitArtifactKind_GIT_ARTIFACT_KIND_PATCH
	}
	return a2av1.GitArtifactKind_GIT_ARTIFACT_KIND_UNSPECIFIED
}

func mergeStatusToProto(status string) a2av1.MergeStatus {
	switch status {
	case "pending":
		return a2av1.MergeStatus_MERGE_STATUS_PENDING
	case "applied":
		return a2av1.MergeStatus_MERGE_STATUS_APPLIED
	case "conflict":
		return a2av1.MergeStatus_MERGE_STATUS_CONFLICT
	case "rejected":
		return a2av1.MergeStatus_MERGE_STATUS_REJECTED
	default:
		return a2av1.MergeStatus_MERGE_STATUS_NONE
	}
}
