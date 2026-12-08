package vault_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
)

func TestKeyring_AADCrossRowSwapAndContextValidation(t *testing.T) {
	k := randomKey(t)
	kr, err := vault.NewKeyring("v1", k)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}

	wsA := uuid.New()
	wsB := uuid.New()
	row1ID := uuid.New()
	row2ID := uuid.New()

	pt1 := []byte("sk-row1-secret")
	pt2 := []byte("sk-row2-secret")

	// Two rows in the SAME workspace with identical secret_type and different IDs/names.
	enc1, err := kr.Encrypt(row1ID, &wsA, "openai-key", "api_key", pt1)
	if err != nil {
		t.Fatalf("Encrypt row1: %v", err)
	}
	enc2, err := kr.Encrypt(row2ID, &wsA, "anthropic-key", "api_key", pt2)
	if err != nil {
		t.Fatalf("Encrypt row2: %v", err)
	}

	// Cross-row swap: decrypt row1 ciphertext+nonce using row2's metadata (and vice versa).
	if out, err := kr.Decrypt(enc1.KeyVersion, enc1.AADVersion, row2ID, &wsA, "anthropic-key", "api_key", enc1.Ciphertext, enc1.Nonce); !errors.Is(err, vault.ErrDecryptionFailed) {
		t.Fatalf("cross-row swap 1->2 succeeded or wrong err: out=%x err=%v", out, err)
	}
	if out, err := kr.Decrypt(enc2.KeyVersion, enc2.AADVersion, row1ID, &wsA, "openai-key", "api_key", enc2.Ciphertext, enc2.Nonce); !errors.Is(err, vault.ErrDecryptionFailed) {
		t.Fatalf("cross-row swap 2->1 succeeded or wrong err: out=%x err=%v", out, err)
	}

	// Same row ID and name, swapped workspace (wsA vs wsB vs global).
	if out, err := kr.Decrypt(enc1.KeyVersion, enc1.AADVersion, row1ID, &wsB, "openai-key", "api_key", enc1.Ciphertext, enc1.Nonce); !errors.Is(err, vault.ErrDecryptionFailed) {
		t.Fatalf("cross-workspace AAD swap succeeded or wrong err: out=%x err=%v", out, err)
	}
	if out, err := kr.Decrypt(enc1.KeyVersion, enc1.AADVersion, row1ID, nil, "openai-key", "api_key", enc1.Ciphertext, enc1.Nonce); !errors.Is(err, vault.ErrDecryptionFailed) {
		t.Fatalf("workspace-to-global AAD swap succeeded or wrong err: out=%x err=%v", out, err)
	}

	// Global secret swapped into workspace row.
	encGlobal, err := kr.Encrypt(row1ID, nil, "global-key", "api_key", pt1)
	if err != nil {
		t.Fatalf("Encrypt global: %v", err)
	}
	if out, err := kr.Decrypt(encGlobal.KeyVersion, encGlobal.AADVersion, row1ID, &wsA, "global-key", "api_key", encGlobal.Ciphertext, encGlobal.Nonce); !errors.Is(err, vault.ErrDecryptionFailed) {
		t.Fatalf("global-to-workspace AAD swap succeeded or wrong err: out=%x err=%v", out, err)
	}

	// Invalid AAD context inputs must fail closed.
	if _, err := vault.BuildAAD(1, uuid.Nil, &wsA, "n", "api_key"); !errors.Is(err, vault.ErrInvalidAADContext) {
		t.Fatalf("expected ErrInvalidAADContext for nil id, got %v", err)
	}
	nilWS := uuid.Nil
	if _, err := vault.BuildAAD(1, row1ID, &nilWS, "n", "api_key"); !errors.Is(err, vault.ErrInvalidAADContext) {
		t.Fatalf("expected ErrInvalidAADContext for nil workspace uuid, got %v", err)
	}
	if _, err := vault.BuildAAD(1, row1ID, &wsA, "", "api_key"); !errors.Is(err, vault.ErrInvalidAADContext) {
		t.Fatalf("expected ErrInvalidAADContext for empty name, got %v", err)
	}
	if _, err := vault.BuildAAD(1, row1ID, &wsA, "n", ""); !errors.Is(err, vault.ErrInvalidAADContext) {
		t.Fatalf("expected ErrInvalidAADContext for empty secretType, got %v", err)
	}

	// Truncated nonce / ciphertext must return ErrInvalidCiphertext.
	if _, err := kr.Decrypt(enc1.KeyVersion, enc1.AADVersion, row1ID, &wsA, "openai-key", "api_key", enc1.Ciphertext, enc1.Nonce[:4]); !errors.Is(err, vault.ErrInvalidCiphertext) {
		t.Fatalf("expected ErrInvalidCiphertext for short nonce, got %v", err)
	}
	if _, err := kr.Decrypt(enc1.KeyVersion, enc1.AADVersion, row1ID, &wsA, "openai-key", "api_key", []byte{1, 2, 3}, enc1.Nonce); !errors.Is(err, vault.ErrInvalidCiphertext) {
		t.Fatalf("expected ErrInvalidCiphertext for short ciphertext, got %v", err)
	}

	// Valid decrypt sanity check.
	got, err := kr.Decrypt(enc1.KeyVersion, enc1.AADVersion, row1ID, &wsA, "openai-key", "api_key", enc1.Ciphertext, enc1.Nonce)
	if err != nil || !bytes.Equal(got, pt1) {
		t.Fatalf("expected valid decrypt to succeed, got %q err=%v", got, err)
	}
}

func TestVault_DatabaseCrossRowCiphertextSwapRejectedIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedVaultFixtures(t, sysPool)
	ctx := context.Background()

	kr, err := vault.NewKeyring("v1", randomKey(t))
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	svc, err := vault.NewService(appPool, kr)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	scopeA := db.Scope{UserID: &f.ownerID, WorkspaceID: &f.wsAID}
	m1, err := svc.EncryptAndStore(ctx, scopeA, vault.CreateSecretInput{
		WorkspaceID: &f.wsAID,
		Name:        "row-one",
		SecretType:  "api_key",
		Plaintext:   []byte("secret-one"),
	})
	if err != nil {
		t.Fatalf("EncryptAndStore m1: %v", err)
	}
	m2, err := svc.EncryptAndStore(ctx, scopeA, vault.CreateSecretInput{
		WorkspaceID: &f.wsAID,
		Name:        "row-two",
		SecretType:  "api_key",
		Plaintext:   []byte("secret-two"),
	})
	if err != nil {
		t.Fatalf("EncryptAndStore m2: %v", err)
	}

	// Simulate an attacker swapping (encrypted_value, iv_nonce) between row m1 and m2 in DB.
	err = db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		var ct2, iv2 []byte
		if err := tx.QueryRow(ctx, `SELECT encrypted_value, iv_nonce FROM secrets WHERE id = $1`, m2.ID).Scan(&ct2, &iv2); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE secrets SET encrypted_value = $2, iv_nonce = $3 WHERE id = $1`, m1.ID, ct2, iv2)
		return err
	})
	if err != nil {
		t.Fatalf("swap ciphertext in DB: %v", err)
	}

	if _, err := svc.DecryptSecretSystem(ctx, m1.ID); !errors.Is(err, vault.ErrDecryptionFailed) {
		t.Fatalf("expected ErrDecryptionFailed after DB cross-row ciphertext swap, got %v", err)
	}
}
