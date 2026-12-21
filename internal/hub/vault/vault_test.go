package vault_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
)

func randomKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, vault.KEKSize)
	if _, err := rand.Read(k); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	return k
}

func TestKeyringLoadFromEnvAndRedaction(t *testing.T) {
	k1 := randomKey(t)
	k2 := randomKey(t)
	hexK1 := hex.EncodeToString(k1)
	b64K2 := base64.StdEncoding.EncodeToString(k2)

	t.Run("missing primary KEK fails", func(t *testing.T) {
		t.Setenv(vault.EnvVaultKEK, "")
		t.Setenv(vault.EnvVaultKEKPrevious, "")
		if _, err := vault.LoadKeyringFromEnv(); !errors.Is(err, vault.ErrMissingKEK) {
			t.Fatalf("got %v, want ErrMissingKEK", err)
		}
	})

	t.Run("wrong length KEK fails", func(t *testing.T) {
		t.Setenv(vault.EnvVaultKEK, base64.StdEncoding.EncodeToString([]byte("too-short")))
		if _, err := vault.LoadKeyringFromEnv(); !errors.Is(err, vault.ErrInvalidKEK) {
			t.Fatalf("got %v, want ErrInvalidKEK", err)
		}
	})

	t.Run("loads hex primary and base64 previous and redacts String/GoString", func(t *testing.T) {
		t.Setenv(vault.EnvVaultKEK, hexK1)
		t.Setenv(vault.EnvVaultKEKVersion, "v2")
		t.Setenv(vault.EnvVaultKEKPrevious, b64K2)
		t.Setenv(vault.EnvVaultKEKPreviousVersion, "v1")

		kr, err := vault.LoadKeyringFromEnv()
		if err != nil {
			t.Fatalf("LoadKeyringFromEnv: %v", err)
		}
		if kr.PrimaryVersion() != "v2" {
			t.Fatalf("PrimaryVersion = %q, want v2", kr.PrimaryVersion())
		}
		if !kr.HasVersion("v1") || !kr.HasVersion("v2") {
			t.Fatalf("expected v1 and v2 in keyring, got %v", kr.Versions())
		}

		s := fmt.Sprintf("%s | %#v", kr.String(), kr)
		if strings.Contains(s, hexK1) || strings.Contains(s, b64K2) {
			t.Fatalf("keyring string leaked key material: %s", s)
		}
	})

	t.Run("infers previous version when unset", func(t *testing.T) {
		t.Setenv(vault.EnvVaultKEK, hexK1)
		t.Setenv(vault.EnvVaultKEKVersion, "v2")
		t.Setenv(vault.EnvVaultKEKPrevious, b64K2)
		t.Setenv(vault.EnvVaultKEKPreviousVersion, "")

		kr, err := vault.LoadKeyringFromEnv()
		if err != nil {
			t.Fatalf("LoadKeyringFromEnv: %v", err)
		}
		if !kr.HasVersion("v1") {
			t.Fatalf("expected inferred previous version v1, got %v", kr.Versions())
		}
	})
}

func TestAES256GCMRoundtripAndAADTamping(t *testing.T) {
	kr, err := vault.NewKeyring("v1", randomKey(t))
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}

	id := uuid.New()
	wsA := uuid.New()
	wsB := uuid.New()
	name := "anthropic-prod"
	secretType := "api_key"
	plaintext := []byte("sk-ant-api03-super-secret-value")

	aadWS, err := vault.BuildAAD(1, id, &wsA, name, secretType)
	if err != nil {
		t.Fatalf("BuildAAD ws: %v", err)
	}
	wantAAD := fmt.Sprintf("v1|%s|%s|%s|%s", id.String(), wsA.String(), name, secretType)
	if string(aadWS) != wantAAD {
		t.Fatalf("AAD = %q, want %q", string(aadWS), wantAAD)
	}

	aadGlobal, err := vault.BuildAAD(1, id, nil, name, secretType)
	if err != nil {
		t.Fatalf("BuildAAD global: %v", err)
	}
	wantGlobal := fmt.Sprintf("v1|%s|global|%s|%s", id.String(), name, secretType)
	if string(aadGlobal) != wantGlobal {
		t.Fatalf("global AAD = %q, want %q", string(aadGlobal), wantGlobal)
	}

	enc1, err := kr.Encrypt(id, &wsA, name, secretType, plaintext)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	enc2, err := kr.Encrypt(id, &wsA, name, secretType, plaintext)
	if err != nil {
		t.Fatalf("Encrypt 2: %v", err)
	}
	if len(enc1.Nonce) != vault.GCMNonceSize {
		t.Fatalf("nonce len = %d, want %d", len(enc1.Nonce), vault.GCMNonceSize)
	}
	if bytes.Equal(enc1.Nonce, enc2.Nonce) || bytes.Equal(enc1.Ciphertext, enc2.Ciphertext) {
		t.Fatal("expected distinct random nonces and ciphertexts across encryptions")
	}

	got, err := kr.Decrypt(enc1.KeyVersion, enc1.AADVersion, id, &wsA, name, secretType, enc1.Ciphertext, enc1.Nonce)
	if err != nil {
		t.Fatalf("Decrypt valid: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("Decrypt mismatch: got %q, want %q", got, plaintext)
	}

	// AAD swap & tamper checks must fail GCM authentication.
	tamperCases := []struct {
		label      string
		keyVer     string
		aadVer     int16
		id         uuid.UUID
		ws         *uuid.UUID
		name       string
		secretType string
		mutateCT   bool
		mutateIV   bool
		wantErr    error
	}{
		{"swapped workspace", enc1.KeyVersion, enc1.AADVersion, id, &wsB, name, secretType, false, false, vault.ErrDecryptionFailed},
		{"swapped workspace to global", enc1.KeyVersion, enc1.AADVersion, id, nil, name, secretType, false, false, vault.ErrDecryptionFailed},
		{"swapped secret ID", enc1.KeyVersion, enc1.AADVersion, uuid.New(), &wsA, name, secretType, false, false, vault.ErrDecryptionFailed},
		{"swapped name", enc1.KeyVersion, enc1.AADVersion, id, &wsA, "other-name", secretType, false, false, vault.ErrDecryptionFailed},
		{"swapped secret_type", enc1.KeyVersion, enc1.AADVersion, id, &wsA, name, "git_token", false, false, vault.ErrDecryptionFailed},
		{"tampered ciphertext", enc1.KeyVersion, enc1.AADVersion, id, &wsA, name, secretType, true, false, vault.ErrDecryptionFailed},
		{"tampered nonce", enc1.KeyVersion, enc1.AADVersion, id, &wsA, name, secretType, false, true, vault.ErrDecryptionFailed},
		{"unsupported aad_version", enc1.KeyVersion, 2, id, &wsA, name, secretType, false, false, vault.ErrUnsupportedAAD},
		{"unknown key_version", "v99", enc1.AADVersion, id, &wsA, name, secretType, false, false, vault.ErrUnknownKeyVersion},
	}

	for _, tc := range tamperCases {
		t.Run(tc.label, func(t *testing.T) {
			ct := append([]byte(nil), enc1.Ciphertext...)
			iv := append([]byte(nil), enc1.Nonce...)
			if tc.mutateCT {
				ct[len(ct)-1] ^= 0xFF
			}
			if tc.mutateIV {
				iv[0] ^= 0xFF
			}
			out, err := kr.Decrypt(tc.keyVer, tc.aadVer, tc.id, tc.ws, tc.name, tc.secretType, ct, iv)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err=%v (out=%x), want %v", err, out, tc.wantErr)
			}
		})
	}
}

func TestDualKEKDecryptionUnitAndHandlerCompile(t *testing.T) {
	k1 := randomKey(t)
	k2 := randomKey(t)

	krV1, err := vault.NewKeyring("v1", k1)
	if err != nil {
		t.Fatalf("NewKeyring v1: %v", err)
	}
	id := uuid.New()
	ws := uuid.New()
	pt := []byte("dual-kek-secret-payload")
	encV1, err := krV1.Encrypt(id, &ws, "gh-pat", "git_token", pt)
	if err != nil {
		t.Fatalf("Encrypt v1: %v", err)
	}

	krV2, err := vault.NewKeyring("v2", k2, vault.KeyMaterial{Version: "v1", Key: k1})
	if err != nil {
		t.Fatalf("NewKeyring v2: %v", err)
	}
	got, err := krV2.Decrypt(encV1.KeyVersion, encV1.AADVersion, id, &ws, "gh-pat", "git_token", encV1.Ciphertext, encV1.Nonce)
	if err != nil {
		t.Fatalf("Decrypt v1 with dual keyring: %v", err)
	}
	if !bytes.Equal(got, pt) {
		t.Fatalf("got %q, want %q", got, pt)
	}

	encV2, err := krV2.Encrypt(id, &ws, "gh-pat", "git_token", pt)
	if err != nil {
		t.Fatalf("Encrypt v2: %v", err)
	}
	if encV2.KeyVersion != "v2" {
		t.Fatalf("KeyVersion = %q, want v2", encV2.KeyVersion)
	}

	ds := vault.DecryptedSecret{
		Metadata:  vault.SecretMetadata{ID: id, Name: "gh-pat", SecretType: "git_token"},
		Plaintext: pt,
	}
	if strings.Contains(ds.String(), string(pt)) || strings.Contains(fmt.Sprintf("%#v", ds), string(pt)) {
		t.Fatalf("DecryptedSecret leaked plaintext in String/GoString")
	}

	// Verify VaultServiceHandler satisfies hubv1connect.VaultServiceHandler and fails closed when unauthenticated.
	svc, err := vault.NewService(&pgxpool.Pool{}, krV2)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	var handler hubv1connect.VaultServiceHandler = vault.NewVaultServiceHandler(svc, nil)
	_, err = handler.CreateSecret(context.Background(), connect.NewRequest(&hubv1.CreateSecretRequest{
		WorkspaceId:    ws.String(),
		Name:           "x",
		SecretType:     hubv1.SecretType_SECRET_TYPE_API_KEY,
		PlaintextValue: "secret",
	}))
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("expected CodeUnauthenticated, got %v", err)
	}
}

type vaultTestFixtures struct {
	ownerID  uuid.UUID
	adminID  uuid.UUID
	memberID uuid.UUID
	viewerID uuid.UUID
	wsAID    uuid.UUID
	wsBID    uuid.UUID
}

func seedVaultFixtures(t *testing.T, sysPool *pgxpool.Pool) vaultTestFixtures {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	f := vaultTestFixtures{
		ownerID:  uuid.New(),
		adminID:  uuid.New(),
		memberID: uuid.New(),
		viewerID: uuid.New(),
		wsAID:    uuid.New(),
		wsBID:    uuid.New(),
	}

	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role) VALUES
				($1, $5, 'Owner', 'owner'),
				($2, $6, 'Admin', 'admin'),
				($3, $7, 'Member', 'member'),
				($4, $8, 'Viewer', 'member')`,
			f.ownerID, f.adminID, f.memberID, f.viewerID,
			"owner-"+f.ownerID.String()+"@example.invalid",
			"admin-"+f.adminID.String()+"@example.invalid",
			"member-"+f.memberID.String()+"@example.invalid",
			"viewer-"+f.viewerID.String()+"@example.invalid",
		); err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode) VALUES
				($1, 'vault-ws-a', $3, 'team'),
				($2, 'vault-ws-b', $3, 'team')`,
			f.wsAID, f.wsBID, f.ownerID,
		); err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $3, 'owner'),
				($1, $4, 'admin'),
				($1, $5, 'member'),
				($1, $6, 'viewer'),
				($2, $3, 'owner')`,
			f.wsAID, f.wsBID, f.ownerID, f.adminID, f.memberID, f.viewerID,
		); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seedVaultFixtures: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, []uuid.UUID{f.wsAID, f.wsBID})
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{f.ownerID, f.adminID, f.memberID, f.viewerID})
			return nil
		})
	})

	return f
}

func assertSQLState(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected SQLSTATE %s, got nil", want)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("expected *pgconn.PgError (%s), got %T: %v", want, err, err)
	}
	if pgErr.Code != want {
		t.Fatalf("expected SQLSTATE %s, got %s (%s): %v", want, pgErr.Code, pgErr.Message, err)
	}
}

func TestVaultRLSAndRotationIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	// RotateKEK re-encrypts every secret in the database, so no other package's secrets
	// may be live while this test runs (see db.LockSecretsGlobal).
	db.LockSecretsGlobal(t, sysPool)
	f := seedVaultFixtures(t, sysPool)
	ctx := context.Background()

	k1 := randomKey(t)
	k2 := randomKey(t)
	kr1, err := vault.NewKeyring("v1", k1)
	if err != nil {
		t.Fatalf("NewKeyring v1: %v", err)
	}

	svcV1, err := vault.NewService(appPool, kr1)
	if err != nil {
		t.Fatalf("NewService v1: %v", err)
	}

	// Seed a global secret (system-only) and a wsB secret (system-only for isolation check).
	globalMeta, err := svcV1.EncryptAndStoreSystem(ctx, vault.CreateSecretInput{
		WorkspaceID: nil,
		Name:        "global-llm-key-" + uuid.NewString(),
		SecretType:  "api_key",
		Plaintext:   []byte("sk-global-secret-123456"),
	})
	if err != nil {
		t.Fatalf("EncryptAndStoreSystem global: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1`, globalMeta.ID)
			return nil
		})
	})

	wsBScope := db.Scope{UserID: &f.ownerID, WorkspaceID: &f.wsBID}
	wsBMeta, err := svcV1.EncryptAndStore(ctx, wsBScope, vault.CreateSecretInput{
		WorkspaceID: &f.wsBID,
		Name:        "ws-b-token",
		SecretType:  "git_token",
		Plaintext:   []byte("ghp_wsB_secret_token"),
	})
	if err != nil {
		t.Fatalf("EncryptAndStore wsB: %v", err)
	}

	// Owner creates a secret in wsA via ConnectRPC handler (including idempotency replay).
	ownerCtx := auth.WithScope(ctx, db.Scope{UserID: &f.ownerID, WorkspaceID: &f.wsAID})
	createResp, err := svcV1.CreateSecret(ownerCtx, connect.NewRequest(&hubv1.CreateSecretRequest{
		WorkspaceId:    f.wsAID.String(),
		Name:           "ws-a-api-key",
		SecretType:     hubv1.SecretType_SECRET_TYPE_API_KEY,
		PlaintextValue: "sk-ant-wsA-secret-999",
		IdempotencyKey: "create-ws-a-1",
	}))
	if err != nil {
		t.Fatalf("owner CreateSecret: %v", err)
	}
	wsASecretID := uuid.MustParse(createResp.Msg.GetSecret().GetId())

	replayResp, err := svcV1.CreateSecret(ownerCtx, connect.NewRequest(&hubv1.CreateSecretRequest{
		WorkspaceId:    f.wsAID.String(),
		Name:           "ws-a-api-key",
		SecretType:     hubv1.SecretType_SECRET_TYPE_API_KEY,
		PlaintextValue: "sk-ant-wsA-secret-999",
		IdempotencyKey: "create-ws-a-1",
	}))
	if err != nil {
		t.Fatalf("owner CreateSecret idempotent replay: %v", err)
	}
	if replayResp.Msg.GetSecret().GetId() != wsASecretID.String() {
		t.Fatalf("idempotent replay returned id=%s, want %s", replayResp.Msg.GetSecret().GetId(), wsASecretID)
	}

	// Admin in wsA creates another secret and lists metadata (sees wsA only, never global or wsB).
	adminCtx := auth.WithScope(ctx, db.Scope{UserID: &f.adminID, WorkspaceID: &f.wsAID})
	adminCreateResp, err := svcV1.CreateSecret(adminCtx, connect.NewRequest(&hubv1.CreateSecretRequest{
		WorkspaceId:    f.wsAID.String(),
		Name:           "ws-a-admin-env",
		SecretType:     hubv1.SecretType_SECRET_TYPE_ENV_VAR,
		PlaintextValue: "ADMIN_TOKEN=abc123",
	}))
	if err != nil {
		t.Fatalf("admin CreateSecret: %v", err)
	}
	adminSecretID := uuid.MustParse(adminCreateResp.Msg.GetSecret().GetId())

	listAdmin, err := svcV1.ListSecretsMetadata(adminCtx, connect.NewRequest(&hubv1.ListSecretsMetadataRequest{
		WorkspaceId: f.wsAID.String(),
	}))
	if err != nil {
		t.Fatalf("admin ListSecretsMetadata: %v", err)
	}
	if len(listAdmin.Msg.GetSecrets()) != 2 {
		t.Fatalf("admin saw %d secrets, want 2 (wsA only)", len(listAdmin.Msg.GetSecrets()))
	}
	for _, sm := range listAdmin.Msg.GetSecrets() {
		if sm.GetWorkspaceId() != f.wsAID.String() {
			t.Fatalf("admin saw non-wsA secret %s (ws=%q)", sm.GetId(), sm.GetWorkspaceId())
		}
	}

	// A system owner may create a global secret; it is not bound to the
	// workspace header used for the RPC.
	globalResp, err := svcV1.CreateSecret(ownerCtx, connect.NewRequest(&hubv1.CreateSecretRequest{
		WorkspaceId:    "",
		Name:           "global-model-provider-" + uuid.NewString(),
		SecretType:     hubv1.SecretType_SECRET_TYPE_API_KEY,
		PlaintextValue: "sk-global-admin-owned",
	}))
	if err != nil {
		t.Fatalf("owner CreateSecret(global): %v", err)
	}
	if ws := globalResp.Msg.GetSecret().GetWorkspaceId(); ws != "" {
		t.Fatalf("global secret returned workspace_id %q", ws)
	}
	globalSecretID := uuid.MustParse(globalResp.Msg.GetSecret().GetId())

	// A plain member can neither create nor delete a global secret.
	memberGlobalCtx := auth.WithScope(ctx, db.Scope{UserID: &f.memberID})
	if _, err := svcV1.CreateSecret(memberGlobalCtx, connect.NewRequest(&hubv1.CreateSecretRequest{
		Name:           "member-global",
		SecretType:     hubv1.SecretType_SECRET_TYPE_API_KEY,
		PlaintextValue: "nope",
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member global create got %v, want CodePermissionDenied", err)
	}
	if _, err := svcV1.ListSecretsMetadata(memberGlobalCtx, connect.NewRequest(&hubv1.ListSecretsMetadataRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member global list got %v, want CodePermissionDenied", err)
	}
	if _, err := svcV1.DeleteSecret(memberGlobalCtx, connect.NewRequest(&hubv1.DeleteSecretRequest{
		SecretId: globalSecretID.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member global delete got %v, want CodePermissionDenied", err)
	}

	// Admin without a workspace scope lists and deletes only global secrets.
	adminGlobalCtx := auth.WithScope(ctx, db.Scope{UserID: &f.adminID})
	globalList, err := svcV1.ListSecretsMetadata(adminGlobalCtx, connect.NewRequest(&hubv1.ListSecretsMetadataRequest{}))
	if err != nil {
		t.Fatalf("admin global list: %v", err)
	}
	for _, sm := range globalList.Msg.GetSecrets() {
		if sm.GetWorkspaceId() != "" {
			t.Fatalf("global list leaked workspace secret %s (ws=%q)", sm.GetId(), sm.GetWorkspaceId())
		}
	}
	if _, err := svcV1.DeleteSecret(adminGlobalCtx, connect.NewRequest(&hubv1.DeleteSecretRequest{
		SecretId: globalSecretID.String(),
	})); err != nil {
		t.Fatalf("admin global delete: %v", err)
	}

	// NOBYPASSRLS: member and viewer get 0 rows on SELECT and 42501 on INSERT/UPDATE/DELETE.
	for _, tc := range []struct {
		name   string
		userID uuid.UUID
	}{
		{"member", f.memberID},
		{"viewer", f.viewerID},
	} {
		t.Run("RLS denies "+tc.name, func(t *testing.T) {
			roleScope := db.Scope{UserID: &tc.userID, WorkspaceID: &f.wsAID}
			roleCtx := auth.WithScope(ctx, roleScope)

			// Service ListSecretsMetadata returns 0 rows.
			listResp, err := svcV1.ListSecretsMetadata(roleCtx, connect.NewRequest(&hubv1.ListSecretsMetadataRequest{
				WorkspaceId: f.wsAID.String(),
			}))
			if err != nil {
				t.Fatalf("%s ListSecretsMetadata: %v", tc.name, err)
			}
			if len(listResp.Msg.GetSecrets()) != 0 {
				t.Fatalf("%s saw %d secrets, want 0", tc.name, len(listResp.Msg.GetSecrets()))
			}

			// Service CreateSecret returns PermissionDenied (42501).
			_, err = svcV1.CreateSecret(roleCtx, connect.NewRequest(&hubv1.CreateSecretRequest{
				WorkspaceId:    f.wsAID.String(),
				Name:           "unauth-" + tc.name,
				SecretType:     hubv1.SecretType_SECRET_TYPE_API_KEY,
				PlaintextValue: "blocked",
			}))
			if connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatalf("%s CreateSecret got %v, want CodePermissionDenied", tc.name, err)
			}

			// Direct SQL on appPool (NOBYPASSRLS) confirms 0 rows on SELECT and 42501 on INSERT/UPDATE/DELETE.
			err = db.WithScopeTx(ctx, appPool, roleScope, func(ctx context.Context, tx pgx.Tx) error {
				var count int
				if err := tx.QueryRow(ctx, `SELECT count(*) FROM secrets WHERE id = ANY($1)`,
					[]uuid.UUID{globalMeta.ID, wsASecretID, wsBMeta.ID},
				).Scan(&count); err != nil {
					return err
				}
				if count != 0 {
					return fmt.Errorf("%s raw SELECT returned %d rows, want 0", tc.name, count)
				}

				if _, err := tx.Exec(ctx, `SAVEPOINT sp_ins`); err != nil {
					return err
				}
				_, err = tx.Exec(ctx, `
					INSERT INTO secrets (workspace_id, name, secret_type, encrypted_value, iv_nonce)
					VALUES ($1, 'raw-ins', 'api_key', '\x01', '\x02')`,
					f.wsAID,
				)
				assertSQLState(t, err, "42501")
				if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_ins`); err != nil {
					return err
				}

				// UPDATE / DELETE under RLS FOR ALL USING either raise 42501 or match 0 rows;
				// verify zero rows modified and row stays intact.
				if _, err := tx.Exec(ctx, `SAVEPOINT sp_upd`); err != nil {
					return err
				}
				tag, err := tx.Exec(ctx, `UPDATE secrets SET name = 'pwned' WHERE id = $1`, wsASecretID)
				if err != nil {
					assertSQLState(t, err, "42501")
					if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_upd`); err != nil {
						return err
					}
				} else {
					if tag.RowsAffected() != 0 {
						return fmt.Errorf("%s UPDATE affected %d rows, want 0", tc.name, tag.RowsAffected())
					}
					if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT sp_upd`); err != nil {
						return err
					}
				}

				if _, err := tx.Exec(ctx, `SAVEPOINT sp_del`); err != nil {
					return err
				}
				tag, err = tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1`, wsASecretID)
				if err != nil {
					assertSQLState(t, err, "42501")
					if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_del`); err != nil {
						return err
					}
				} else {
					if tag.RowsAffected() != 0 {
						return fmt.Errorf("%s DELETE affected %d rows, want 0", tc.name, tag.RowsAffected())
					}
					if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT sp_del`); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				t.Fatalf("%s raw RLS tx failed: %v", tc.name, err)
			}
		})
	}

	// Owner of wsA cannot read/write wsB under wsA scope, nor see global secret.
	err = db.WithScopeTx(ctx, appPool, db.Scope{UserID: &f.ownerID, WorkspaceID: &f.wsAID}, func(ctx context.Context, tx pgx.Tx) error {
		var seen []uuid.UUID
		rows, err := tx.Query(ctx, `SELECT id FROM secrets WHERE id = ANY($1)`,
			[]uuid.UUID{globalMeta.ID, wsASecretID, adminSecretID, wsBMeta.ID},
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return err
			}
			seen = append(seen, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(seen) != 2 {
			return fmt.Errorf("owner in wsA saw %d secrets, want 2 (no global, no wsB)", len(seen))
		}

		if _, err := tx.Exec(ctx, `SAVEPOINT sp_cross`); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO secrets (workspace_id, name, secret_type, encrypted_value, iv_nonce)
			VALUES ($1, 'cross-ws', 'api_key', '\x01', '\x02')`,
			f.wsBID,
		)
		assertSQLState(t, err, "42501")
		if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_cross`); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("owner isolation check failed: %v", err)
	}

	// Dual-KEK rotation: rotate v1 secrets -> v2 inside db.WithSystemTx, then decrypt with v2-only keyring.
	krDual, err := vault.NewKeyring("v2", k2, vault.KeyMaterial{Version: "v1", Key: k1})
	if err != nil {
		t.Fatalf("NewKeyring dual: %v", err)
	}
	svcDual, err := vault.NewService(appPool, krDual)
	if err != nil {
		t.Fatalf("NewService dual: %v", err)
	}

	dryReport, err := svcDual.RotateKEKWithOptions(ctx, vault.RotationOptions{TargetKeyVersion: "v2", DryRun: true})
	if err != nil {
		t.Fatalf("RotateKEK dry-run: %v", err)
	}
	if !dryReport.DryRun || dryReport.RotatedCount < 4 {
		t.Fatalf("unexpected dry-run report: %+v", dryReport)
	}
	// Dry-run must not change any key_version.
	var stillV1 int
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM secrets WHERE id = $1 AND key_version = 'v1'`, globalMeta.ID).Scan(&stillV1)
	}); err != nil || stillV1 != 1 {
		t.Fatalf("dry-run mutated key_version: count=%d err=%v", stillV1, err)
	}

	limited, err := svcDual.RotateKEKWithOptions(ctx, vault.RotationOptions{TargetKeyVersion: "v2", Limit: 1})
	if err != nil {
		t.Fatalf("RotateKEK limited: %v", err)
	}
	if limited.RotatedCount != 1 {
		t.Fatalf("limited rotation rotated %d, want 1", limited.RotatedCount)
	}

	report, err := svcDual.RotateKEK(ctx, "v2")
	if err != nil {
		t.Fatalf("RotateKEK: %v", err)
	}
	if report.TargetKeyVersion != "v2" || report.RotatedCount < 3 {
		t.Fatalf("unexpected rotation report: %+v", report)
	}

	// Now build a service with ONLY v2 (v1 retired) and verify all rotated secrets decrypt cleanly.
	krV2Only, err := vault.NewKeyring("v2", k2)
	if err != nil {
		t.Fatalf("NewKeyring v2-only: %v", err)
	}
	svcV2Only, err := vault.NewService(appPool, krV2Only)
	if err != nil {
		t.Fatalf("NewService v2-only: %v", err)
	}

	decGlobal, err := svcV2Only.DecryptSecretSystem(ctx, globalMeta.ID)
	if err != nil || string(decGlobal.Plaintext) != "sk-global-secret-123456" {
		t.Fatalf("DecryptSecretSystem global after rotation: err=%v pt=%q", err, string(decGlobal.Plaintext))
	}
	decWSA, err := svcV2Only.DecryptSecretSystem(ctx, wsASecretID)
	if err != nil || string(decWSA.Plaintext) != "sk-ant-wsA-secret-999" {
		t.Fatalf("DecryptSecretSystem wsA after rotation: err=%v", err)
	}
	decWSB, err := svcV2Only.DecryptSecretSystem(ctx, wsBMeta.ID)
	if err != nil || string(decWSB.Plaintext) != "ghp_wsB_secret_token" {
		t.Fatalf("DecryptSecretSystem wsB after rotation: err=%v", err)
	}

	// DeleteSecret removes admin's secret in wsA.
	delResp, err := svcV2Only.DeleteSecret(adminCtx, connect.NewRequest(&hubv1.DeleteSecretRequest{
		SecretId:    adminSecretID.String(),
		WorkspaceId: f.wsAID.String(),
	}))
	if err != nil || !delResp.Msg.GetDeleted() {
		t.Fatalf("admin DeleteSecret: err=%v resp=%v", err, delResp)
	}
	if _, err := svcV2Only.DecryptSecretSystem(ctx, adminSecretID); !errors.Is(err, vault.ErrSecretNotFound) {
		t.Fatalf("expected ErrSecretNotFound after delete, got %v", err)
	}

	// Expired secret is rejected by DecryptSecretSystem.
	past := time.Now().Add(-time.Minute)
	expMeta, err := svcV2Only.EncryptAndStoreSystem(ctx, vault.CreateSecretInput{
		WorkspaceID: &f.wsAID,
		Name:        "expired-key",
		SecretType:  "api_key",
		Plaintext:   []byte("expired-secret"),
		ExpiresAt:   &past,
	})
	if err != nil {
		t.Fatalf("store expired secret: %v", err)
	}
	if _, err := svcV2Only.DecryptSecretSystem(ctx, expMeta.ID); !errors.Is(err, vault.ErrSecretExpired) {
		t.Fatalf("expected ErrSecretExpired, got %v", err)
	}
}
