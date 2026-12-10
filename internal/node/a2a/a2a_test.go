package a2a

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	a2av1 "github.com/devcxl/agent-mesh/gen/proto/a2a/v1"
	"github.com/devcxl/agent-mesh/gen/proto/a2a/v1/a2av1connect"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

// localTestRunner runs commands on the test host with the same sanitized
// environment the production sandbox would build. Tests never need bwrap.
type localTestRunner struct{}

func (localTestRunner) Run(ctx context.Context, cfg sandbox.Config, spec sandbox.CommandSpec) (*sandbox.Result, error) {
	cmd := exec.CommandContext(ctx, spec.Command, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = sandbox.BuildSanitizedEnv(cfg, spec)
	// Ensure a cancelled context unblocks Run even when a grandchild keeps the
	// stdout/stderr pipes open (e.g. `sh -c "sleep 30"`).
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := &sandbox.Result{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if ctxErr := ctx.Err(); ctxErr != nil {
		res.Killed = true
		return res, ctxErr
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		return res, err
	}
	return res, nil
}

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v (%s)", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func makeBareRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	src := t.TempDir()
	gitT(t, src, "init", "-b", "main", "--quiet")
	gitT(t, src, "config", "user.email", "test@example.invalid")
	gitT(t, src, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(src, "tracked.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, src, "add", "tracked.txt")
	gitT(t, src, "commit", "-m", "base", "--quiet")

	bare := filepath.Join(t.TempDir(), "origin.git")
	gitT(t, src, "init", "--bare", "--quiet", bare)
	gitT(t, src, "remote", "add", "origin", bare)
	gitT(t, src, "push", "--quiet", "origin", "main")
	return bare
}

func signTicket(t *testing.T, key []byte, delegationID, workspaceID string, exp time.Time) string {
	t.Helper()
	claims := TicketClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    TicketIssuer,
			Audience:  jwt.ClaimStrings{TicketAudience},
			Subject:   delegationID,
			ID:        uuid.NewString(),
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Minute)),
			ExpiresAt: jwt.NewNumericDate(exp),
		},
		WorkspaceID:     workspaceID,
		DelegationID:    delegationID,
		ParentSessionID: uuid.NewString(),
		SourceDeviceID:  uuid.NewString(),
		TargetDeviceID:  uuid.NewString(),
		TargetAgentID:   uuid.NewString(),
		BudgetLimitUSD:  "1.000000",
		CallChain:       []string{uuid.NewString()},
		DelegationDepth: 1,
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(key)
	if err != nil {
		t.Fatalf("sign ticket: %v", err)
	}
	return tok
}

func TestHMACVerifier(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	v, err := NewHMACVerifier(key)
	if err != nil {
		t.Fatal(err)
	}
	ok := signTicket(t, key, uuid.NewString(), uuid.NewString(), time.Now().Add(time.Minute))
	if _, err := v.Verify(ok); err != nil {
		t.Fatalf("valid ticket rejected: %v", err)
	}

	expired := signTicket(t, key, uuid.NewString(), uuid.NewString(), time.Now().Add(-time.Minute))
	if _, err := v.Verify(expired); !errors.Is(err, ErrTicketExpired) {
		t.Fatalf("expired ticket: got %v, want ErrTicketExpired", err)
	}

	other, _ := NewHMACVerifier(key, WithHMACVerifierIdentity(TicketIssuer, "other-audience"))
	if _, err := other.Verify(ok); !errors.Is(err, ErrTicketAudience) {
		t.Fatalf("wrong audience: got %v, want ErrTicketAudience", err)
	}

	if _, err := v.Verify(ok + "tampered"); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("tampered token: got %v, want ErrTicketInvalid", err)
	}
}

func newTestServer(t *testing.T, key []byte, hb func()) (*Server, *httptest.Server, string) {
	t.Helper()
	verifier, err := NewHMACVerifier(key)
	if err != nil {
		t.Fatal(err)
	}
	var hbCount atomic.Int32
	opts := []ServerOption{
		WithServerRoot(t.TempDir()),
		WithServerHeartbeatInterval(20 * time.Millisecond),
		WithServerRunner(localTestRunner{}),
	}
	if hb != nil {
		opts = append(opts, WithServerHeartbeatFunc(func(context.Context, uuid.UUID, string, string, string, int32) error {
			hbCount.Add(1)
			hb()
			return nil
		}))
	}
	srv, err := NewServer(verifier, opts...)
	if err != nil {
		t.Fatal(err)
	}
	path, handler := srv.Handler()
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return srv, ts, path
}

func TestSubmitTaskColdStartHeartbeatCancel(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	bare := makeBareRepo(t)
	var heartbeats atomic.Int32
	srv, ts, _ := newTestServer(t, key, func() { heartbeats.Add(1) })

	delegationID := uuid.NewString()
	workspaceID := uuid.NewString()
	ticket := signTicket(t, key, delegationID, workspaceID, time.Now().Add(5*time.Minute))
	client, err := NewClient(ts.Client(), ts.URL, ticket)
	if err != nil {
		t.Fatal(err)
	}

	payload := fmt.Sprintf(`{"repo_url":%q,"base_ref":"main","command":["sh","-c","sleep 30"]}`, bare)
	deadline := time.Now().Add(5 * time.Minute)
	resp, err := client.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
		DelegationId:     delegationID,
		WorkspaceId:      workspaceID,
		TaskTitle:        "cold start",
		InputPayloadJson: payload,
		DeadlineAt:       timestamppb.New(deadline),
	})
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	if !resp.Accepted || resp.Status != a2av1.DelegationStatus_DELEGATION_STATUS_RUNNING {
		t.Fatalf("unexpected response: %+v", resp)
	}

	worktree := filepath.Join(srv.root, "worktrees", safeSegment(delegationID))
	if _, err := os.Stat(filepath.Join(worktree, "tracked.txt")); err != nil {
		t.Fatalf("cold-start worktree missing tracked file: %v", err)
	}

	deadlineWait := time.Now().Add(2 * time.Second)
	for heartbeats.Load() == 0 && time.Now().Before(deadlineWait) {
		time.Sleep(20 * time.Millisecond)
	}
	if heartbeats.Load() == 0 {
		t.Fatal("expected at least one heartbeat")
	}

	cancelResp, err := client.Cancel(context.Background(), &a2av1.CancelRequest{
		DelegationId: delegationID,
		WorkspaceId:  workspaceID,
		Reason:       "test cancel",
		Propagate:    true,
	})
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !cancelResp.Cancelled || cancelResp.CancelledCount != 1 {
		t.Fatalf("unexpected cancel response: %+v", cancelResp)
	}

	fetchResp, err := client.FetchReturnArtifact(context.Background(), &a2av1.FetchReturnArtifactRequest{
		DelegationId: delegationID,
		WorkspaceId:  workspaceID,
	})
	if err != nil {
		t.Fatalf("FetchReturnArtifact after cancel: %v", err)
	}
	if fetchResp.Status != a2av1.DelegationStatus_DELEGATION_STATUS_CANCELLED {
		t.Fatalf("status = %v, want CANCELLED", fetchResp.Status)
	}
}

func TestFetchReturnArtifactProducesPatch(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	bare := makeBareRepo(t)
	_, ts, _ := newTestServer(t, key, nil)

	delegationID := uuid.NewString()
	workspaceID := uuid.NewString()
	ticket := signTicket(t, key, delegationID, workspaceID, time.Now().Add(5*time.Minute))
	client, err := NewClient(ts.Client(), ts.URL, ticket)
	if err != nil {
		t.Fatal(err)
	}

	payload := fmt.Sprintf(`{"repo_url":%q,"base_ref":"main","command":["sh","-c","echo two > tracked.txt"]}`, bare)
	if _, err := client.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
		DelegationId:     delegationID,
		WorkspaceId:      workspaceID,
		InputPayloadJson: payload,
	}); err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	var resp *a2av1.FetchReturnArtifactResponse
	for time.Now().Before(deadline) {
		resp, err = client.FetchReturnArtifact(context.Background(), &a2av1.FetchReturnArtifactRequest{
			DelegationId: delegationID,
			WorkspaceId:  workspaceID,
		})
		if err == nil && resp.GetReady() && resp.GetReturnArtifact() != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if resp == nil || !resp.GetReady() || resp.GetReturnArtifact() == nil {
		t.Fatalf("return artifact not ready: %+v (err=%v)", resp, err)
	}
	if resp.GetStatus() != a2av1.DelegationStatus_DELEGATION_STATUS_COMPLETED {
		t.Fatalf("status = %v, want COMPLETED", resp.GetStatus())
	}
	art := resp.GetReturnArtifact()
	if art.GetKind() != a2av1.GitArtifactKind_GIT_ARTIFACT_KIND_PATCH {
		t.Fatalf("artifact kind = %v, want PATCH", art.GetKind())
	}
	if art.GetSizeBytes() <= 0 || art.GetSha256() == "" {
		t.Fatalf("artifact metadata missing: %+v", art)
	}
}

// returnRegistrationRecorder captures RegisterReturnArtifact calls so the node
// client contract can be tested without a Hub database.
type returnRegistrationRecorder struct {
	a2av1connect.UnimplementedDelegationServiceHandler
	got *a2av1.RegisterReturnArtifactRequest
}

func (r *returnRegistrationRecorder) RegisterReturnArtifact(
	_ context.Context,
	req *connect.Request[a2av1.RegisterReturnArtifactRequest],
) (*connect.Response[a2av1.RegisterReturnArtifactResponse], error) {
	r.got = req.Msg
	return connect.NewResponse(&a2av1.RegisterReturnArtifactResponse{
		DelegationId:      req.Msg.GetDelegationId(),
		Status:            a2av1.DelegationStatus_DELEGATION_STATUS_COMPLETED,
		MergeStatus:       req.Msg.GetMergeStatus(),
		ReturnCommitSha:   req.Msg.GetReturnCommitSha(),
		ReleasedBudgetUsd: "1.000000",
		BudgetSettled:     true,
	}), nil
}

func TestClientRegisterReturnArtifactInjectsTicket(t *testing.T) {
	recorder := &returnRegistrationRecorder{}
	path, handler := a2av1connect.NewDelegationServiceHandler(recorder)
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	client, err := NewClient(ts.Client(), ts.URL, "ticket-abc")
	if err != nil {
		t.Fatal(err)
	}
	delegationID := uuid.NewString()
	resp, err := client.RegisterReturnArtifact(context.Background(), &a2av1.RegisterReturnArtifactRequest{
		DelegationId:    delegationID,
		WorkspaceId:     uuid.NewString(),
		ReturnCommitSha: "abc1234",
		MergeStatus:     a2av1.MergeStatus_MERGE_STATUS_MERGED,
	})
	if err != nil {
		t.Fatalf("RegisterReturnArtifact: %v", err)
	}
	if recorder.got == nil || recorder.got.GetTicket() != "ticket-abc" {
		t.Fatalf("client did not attach the delegation ticket: %+v", recorder.got)
	}
	if resp.GetDelegationId() != delegationID || !resp.GetBudgetSettled() {
		t.Fatalf("unexpected response: %+v", resp)
	}

	noTicket, err := NewClient(ts.Client(), ts.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := noTicket.RegisterReturnArtifact(context.Background(), &a2av1.RegisterReturnArtifactRequest{
		DelegationId: delegationID,
	}); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("missing ticket error = %v, want ErrTicketInvalid", err)
	}
}

func TestNodeServerRejectsRegisterReturnArtifact(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	_, ts, _ := newTestServer(t, key, nil)
	delegationID := uuid.NewString()
	workspaceID := uuid.NewString()
	ticket := signTicket(t, key, delegationID, workspaceID, time.Now().Add(time.Minute))
	client, err := NewClient(ts.Client(), ts.URL, ticket)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.RegisterReturnArtifact(context.Background(), &a2av1.RegisterReturnArtifactRequest{
		DelegationId: delegationID,
		WorkspaceId:  workspaceID,
		MergeStatus:  a2av1.MergeStatus_MERGE_STATUS_MERGED,
	})
	if connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Fatalf("node RegisterReturnArtifact error = %v, want Unimplemented", err)
	}
}

func TestSubmitTaskRejectsTicketMismatch(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	_, ts, _ := newTestServer(t, key, nil)
	ticket := signTicket(t, key, uuid.NewString(), uuid.NewString(), time.Now().Add(time.Minute))
	client, err := NewClient(ts.Client(), ts.URL, ticket)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
		DelegationId: uuid.NewString(),
		WorkspaceId:  uuid.NewString(),
	})
	if err == nil {
		t.Fatal("expected ticket mismatch to be rejected")
	}
}

func TestGitAuthEnvIsInMemoryOnly(t *testing.T) {
	env := gitAuthEnv("super-secret-token")
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, TicketEnvToken+"=super-secret-token") {
		t.Fatalf("token not injected via env: %v", env)
	}
	if !strings.Contains(joined, "GIT_ASKPASS=") {
		t.Fatalf("GIT_ASKPASS must be empty (no on-disk helper): %v", env)
	}
	if !strings.Contains(joined, "credential.helper") {
		t.Fatalf("inline credential helper missing: %v", env)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_ASKPASS=") && strings.TrimPrefix(kv, "GIT_ASKPASS=") != "" {
			t.Fatalf("GIT_ASKPASS must not reference a file: %q", kv)
		}
	}
}

func TestGarbageCollectRemovesFinishedWorktrees(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	bare := makeBareRepo(t)
	verifier, err := NewHMACVerifier(key)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(verifier,
		WithServerRoot(t.TempDir()),
		WithServerGCTTL(10*time.Millisecond),
		WithServerRunner(localTestRunner{}),
	)
	if err != nil {
		t.Fatal(err)
	}
	path, handler := srv.Handler()
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	delegationID := uuid.NewString()
	workspaceID := uuid.NewString()
	ticket := signTicket(t, key, delegationID, workspaceID, time.Now().Add(time.Minute))
	client, err := NewClient(ts.Client(), ts.URL, ticket)
	if err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"repo_url":%q,"base_ref":"main","command":["sh","-c","true"]}`, bare)
	if _, err := client.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
		DelegationId:     delegationID,
		WorkspaceId:      workspaceID,
		InputPayloadJson: payload,
	}); err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}

	srv.mu.Lock()
	task := srv.tasks[delegationID]
	srv.mu.Unlock()
	if task == nil {
		t.Fatal("task not registered")
	}
	select {
	case <-task.done:
	case <-time.After(10 * time.Second):
		t.Fatal("task did not finish")
	}
	worktree := filepath.Join(srv.root, "worktrees", safeSegment(delegationID))
	if _, err := os.Stat(worktree); err != nil {
		t.Fatalf("worktree missing before GC: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if removed := srv.GarbageCollect(context.Background()); removed == 0 {
		t.Fatal("expected GC to remove at least one worktree")
	}
	if _, err := os.Stat(worktree); !os.IsNotExist(err) {
		t.Fatalf("worktree still present after GC: %v", err)
	}
}

func signTicketWithAlg(t *testing.T, key []byte, method jwt.SigningMethod, claims TicketClaims) string {
	t.Helper()
	tok, err := jwt.NewWithClaims(method, claims).SignedString(key)
	if err != nil {
		t.Fatalf("sign ticket: %v", err)
	}
	return tok
}

func baseTicketClaims(delegationID, workspaceID string, exp time.Time) TicketClaims {
	return TicketClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    TicketIssuer,
			Audience:  jwt.ClaimStrings{TicketAudience},
			Subject:   delegationID,
			ID:        uuid.NewString(),
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Minute)),
			ExpiresAt: jwt.NewNumericDate(exp),
		},
		WorkspaceID:     workspaceID,
		DelegationID:    delegationID,
		ParentSessionID: uuid.NewString(),
		SourceDeviceID:  uuid.NewString(),
		TargetDeviceID:  uuid.NewString(),
		TargetAgentID:   uuid.NewString(),
		BudgetLimitUSD:  "1.000000",
		CallChain:       []string{uuid.NewString()},
		DelegationDepth: 1,
	}
}

func TestHMACVerifierRejectsEmptyDefaultKey(t *testing.T) {
	rotated := []byte("rotated-key-0123456789abcdef")
	v, err := NewHMACVerifierWithKeys(map[string][]byte{"rotated": rotated})
	if err != nil {
		t.Fatal(err)
	}
	delegationID, workspaceID := uuid.NewString(), uuid.NewString()
	claims := baseTicketClaims(delegationID, workspaceID, time.Now().Add(time.Minute))
	// No kid, signed with an empty key: golang-jwt would accept this if the
	// verifier fell back to a nil map lookup.
	emptySigned := signTicketWithAlg(t, []byte{}, jwt.SigningMethodHS256, claims)
	if _, err := v.Verify(emptySigned); err == nil {
		t.Fatal("ticket signed with empty key must be rejected when no default key exists")
	}
	// A ticket with an explicit unknown kid is also rejected.
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tok.Header["kid"] = "missing"
	signed, _ := tok.SignedString(rotated)
	if _, err := v.Verify(signed); err == nil {
		t.Fatal("unknown kid must be rejected")
	}
	// The configured rotation key works with its kid.
	tok = jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tok.Header["kid"] = "rotated"
	signed, _ = tok.SignedString(rotated)
	if _, err := v.Verify(signed); err != nil {
		t.Fatalf("valid rotated key rejected: %v", err)
	}
}

func TestHMACVerifierRejectsNonHS256(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	v, err := NewHMACVerifier(key)
	if err != nil {
		t.Fatal(err)
	}
	delegationID, workspaceID := uuid.NewString(), uuid.NewString()
	claims := baseTicketClaims(delegationID, workspaceID, time.Now().Add(time.Minute))
	if _, err := v.Verify(signTicketWithAlg(t, key, jwt.SigningMethodHS512, claims)); err == nil {
		t.Fatal("HS512 ticket must be rejected")
	}
	none := jwt.NewWithClaims(jwt.SigningMethodNone, claims)
	signedNone, err := none.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(signedNone); err == nil {
		t.Fatal("none-alg ticket must be rejected")
	}
}

func TestServerRejectsCrossNodeTicket(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	verifier, err := NewHMACVerifier(key)
	if err != nil {
		t.Fatal(err)
	}
	localDevice, workspaceID := uuid.NewString(), uuid.NewString()
	srv, err := NewServer(verifier,
		WithServerRoot(t.TempDir()),
		WithServerRunner(localTestRunner{}),
		WithServerIdentity(localDevice, workspaceID),
	)
	if err != nil {
		t.Fatal(err)
	}
	path, handler := srv.Handler()
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	delegationID := uuid.NewString()
	otherClaims := baseTicketClaims(delegationID, workspaceID, time.Now().Add(time.Minute))
	otherClaims.TargetDeviceID = uuid.NewString()
	otherTicket := signTicketWithAlg(t, key, jwt.SigningMethodHS256, otherClaims)
	client, err := NewClient(ts.Client(), ts.URL, otherTicket)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
		DelegationId: delegationID,
		WorkspaceId:  workspaceID,
	})
	if err == nil {
		t.Fatal("ticket for another device must be rejected")
	}

	// Correct device but wrong workspace is rejected too.
	wrongWS := baseTicketClaims(uuid.NewString(), uuid.NewString(), time.Now().Add(time.Minute))
	wrongWS.TargetDeviceID = localDevice
	client2, err := NewClient(ts.Client(), ts.URL, signTicketWithAlg(t, key, jwt.SigningMethodHS256, wrongWS))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client2.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
		DelegationId: wrongWS.DelegationID,
		WorkspaceId:  wrongWS.WorkspaceID,
	})
	if err == nil {
		t.Fatal("ticket for another workspace must be rejected")
	}
}

type captureRunner struct {
	got sandbox.CommandSpec
}

func (c *captureRunner) Run(_ context.Context, cfg sandbox.Config, spec sandbox.CommandSpec) (*sandbox.Result, error) {
	c.got = spec
	env := sandbox.BuildSanitizedEnv(cfg, spec)
	if strings.Contains(strings.Join(env, "\n"), "A2A_TEST_HOST_SECRET") {
		return nil, errors.New("host environment leaked into sandbox spec")
	}
	return &sandbox.Result{}, nil
}

func TestSandboxedTaskUsesSanitizedEnv(t *testing.T) {
	t.Setenv("A2A_TEST_HOST_SECRET", "super-secret")
	key := []byte("0123456789abcdef0123456789abcdef")
	verifier, err := NewHMACVerifier(key)
	if err != nil {
		t.Fatal(err)
	}
	runner := &captureRunner{}
	srv, err := NewServer(verifier,
		WithServerRoot(t.TempDir()),
		WithServerRunner(runner),
	)
	if err != nil {
		t.Fatal(err)
	}
	path, handler := srv.Handler()
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	delegationID, workspaceID := uuid.NewString(), uuid.NewString()
	ticket := signTicket(t, key, delegationID, workspaceID, time.Now().Add(time.Minute))
	client, err := NewClient(ts.Client(), ts.URL, ticket)
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"command":["sh","-c","true"],"env":{"EXPLICIT_OK":"1"}}`
	if _, err := client.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
		DelegationId:     delegationID,
		WorkspaceId:      workspaceID,
		InputPayloadJson: payload,
	}); err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	srv.mu.Lock()
	task := srv.tasks[delegationID]
	srv.mu.Unlock()
	select {
	case <-task.done:
	case <-time.After(5 * time.Second):
		t.Fatal("task did not finish")
	}
	if runner.got.Command != "sh" {
		t.Fatalf("runner got command %q", runner.got.Command)
	}
	if runner.got.Env["EXPLICIT_OK"] != "1" {
		t.Fatalf("explicit env not propagated: %+v", runner.got.Env)
	}
	if _, ok := runner.got.Env["A2A_TEST_HOST_SECRET"]; ok {
		t.Fatal("host env leaked into explicit env")
	}
}

func TestServerCloseCancelsRunningTasks(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	verifier, err := NewHMACVerifier(key)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(verifier,
		WithServerRoot(t.TempDir()),
		WithServerRunner(localTestRunner{}),
	)
	if err != nil {
		t.Fatal(err)
	}
	path, handler := srv.Handler()
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	delegationID, workspaceID := uuid.NewString(), uuid.NewString()
	ticket := signTicket(t, key, delegationID, workspaceID, time.Now().Add(time.Minute))
	client, err := NewClient(ts.Client(), ts.URL, ticket)
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"command":["sh","-c","sleep 30"]}`
	if _, err := client.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
		DelegationId:     delegationID,
		WorkspaceId:      workspaceID,
		InputPayloadJson: payload,
	}); err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	srv.mu.Lock()
	task := srv.tasks[delegationID]
	srv.mu.Unlock()
	if task == nil {
		t.Fatal("task not registered")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-task.done:
	default:
		t.Fatal("task still running after Close")
	}
}
