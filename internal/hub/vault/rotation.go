package vault

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/devcxl/agent-mesh/internal/db"
)

// RotationReport summarizes the outcome of a KEK rotation pass.
type RotationReport struct {
	TargetKeyVersion string
	RotatedCount     int64
}

type secretRotationRow struct {
	ID             uuid.UUID
	WorkspaceID    *uuid.UUID
	Name           string
	SecretType     string
	EncryptedValue []byte
	IVNonce        []byte
	KeyVersion     string
	AADVersion     int16
}

// RotateKEK re-encrypts all secrets currently encrypted under previous key versions
// to targetKeyVersion (which must match the keyring's primary key version, or empty
// to default to the primary key version) atomically inside db.WithSystemTx.
func (s *Service) RotateKEK(ctx context.Context, targetKeyVersion string) (RotationReport, error) {
	if s == nil || s.pool == nil {
		return RotationReport{}, ErrNilPool
	}
	if s.keyring == nil {
		return RotationReport{}, ErrMissingKEK
	}

	primary := s.keyring.PrimaryVersion()
	if targetKeyVersion == "" {
		targetKeyVersion = primary
	}
	if targetKeyVersion != primary {
		return RotationReport{}, fmt.Errorf("%w: target=%q primary=%q", ErrInvalidRotationTarget, targetKeyVersion, primary)
	}

	var rotated int64
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, name, secret_type, encrypted_value, iv_nonce, key_version, aad_version
			FROM secrets
			WHERE key_version <> $1
			ORDER BY created_at ASC, id ASC
			FOR UPDATE`,
			targetKeyVersion,
		)
		if err != nil {
			return err
		}

		var pending []secretRotationRow
		for rows.Next() {
			var r secretRotationRow
			if err := rows.Scan(
				&r.ID,
				&r.WorkspaceID,
				&r.Name,
				&r.SecretType,
				&r.EncryptedValue,
				&r.IVNonce,
				&r.KeyVersion,
				&r.AADVersion,
			); err != nil {
				rows.Close()
				return err
			}
			pending = append(pending, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for _, r := range pending {
			plaintext, err := s.keyring.Decrypt(
				r.KeyVersion,
				r.AADVersion,
				r.ID,
				r.WorkspaceID,
				r.Name,
				r.SecretType,
				r.EncryptedValue,
				r.IVNonce,
			)
			if err != nil {
				return fmt.Errorf("rotate secret %s (%q): %w", r.ID, r.Name, err)
			}

			reencrypted, err := s.keyring.EncryptWithVersion(
				targetKeyVersion,
				r.ID,
				r.WorkspaceID,
				r.Name,
				r.SecretType,
				plaintext,
			)
			clear(plaintext)
			if err != nil {
				return fmt.Errorf("re-encrypt secret %s (%q): %w", r.ID, r.Name, err)
			}

			if _, err := tx.Exec(ctx, `
				UPDATE secrets
				SET encrypted_value = $2,
				    iv_nonce        = $3,
				    key_version     = $4,
				    aad_version     = $5
				WHERE id = $1`,
				r.ID,
				reencrypted.Ciphertext,
				reencrypted.Nonce,
				reencrypted.KeyVersion,
				reencrypted.AADVersion,
			); err != nil {
				return fmt.Errorf("update rotated secret %s: %w", r.ID, err)
			}
			rotated++
		}
		return nil
	})
	if err != nil {
		return RotationReport{}, mapPGError(err)
	}

	return RotationReport{
		TargetKeyVersion: targetKeyVersion,
		RotatedCount:     rotated,
	}, nil
}
