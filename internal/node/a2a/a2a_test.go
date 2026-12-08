package a2a

import (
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

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	a2av1 "github.com/devcxl/agent-mesh/gen/proto/a2a/v1"
)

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
