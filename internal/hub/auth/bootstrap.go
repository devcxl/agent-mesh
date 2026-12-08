package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/devcxl/agent-mesh/internal/db"
)

const (
	defaultBootstrapEmail     = "owner@agent-mesh.local"
	defaultBootstrapName      = "Owner"
	defaultBootstrapWorkspace = "Personal"
	defaultBootstrapNote      = "bootstrap-initial-enrollment"
	defaultEnrollmentTTL      = 24 * time.Hour
)

// BootstrapOptions configures idempotent Hub initial owner, personal workspace, and enrollment seeding.
type BootstrapOptions struct {
	OwnerEmail              string
	OwnerDisplayName        string
	OwnerPassword           string
	WorkspaceName           string
	EnrollmentTTL           time.Duration
	EnrollmentACLRole       string
	EnrollmentNote          string
	ForceNewEnrollmentToken bool
	BcryptCost              int
}

// BootstrapResult reports the seeded or existing owner, workspace, board, and enrollment token.
type BootstrapResult struct {
	UserID              uuid.UUID
	UserEmail           string
	WorkspaceID         uuid.UUID
	WorkspaceName       string
	BoardID             uuid.UUID
	EnrollmentTokenID   uuid.UUID
	EnrollmentToken     string
	EnrollmentExpiresAt time.Time
	GeneratedPassword   string
	CreatedUser         bool
	CreatedWorkspace    bool
	CreatedEnrollment   bool
}

// Bootstrap idempotently provisions the initial owner user, personal workspace with canonical
// 5-column default board, and initial device enrollment token inside db.WithSystemTx.
func Bootstrap(ctx context.Context, pool *pgxpool.Pool, opts BootstrapOptions) (*BootstrapResult, error) {
	if pool == nil {
		return nil, db.ErrNilPool
	}

	email := normalizeEmail(opts.OwnerEmail)
	if email == "" {
		email = defaultBootstrapEmail
	}
	displayName := strings.TrimSpace(opts.OwnerDisplayName)
	if displayName == "" {
		displayName = defaultBootstrapName
	}
	wsName := strings.TrimSpace(opts.WorkspaceName)
	if wsName == "" {
		wsName = defaultBootstrapWorkspace
	}
	ttl := opts.EnrollmentTTL
	if ttl <= 0 {
		ttl = defaultEnrollmentTTL
	}
	aclRole := strings.TrimSpace(opts.EnrollmentACLRole)
	if aclRole == "" {
		aclRole = "owner_device"
	}
	if !isValidEnrollmentACLRole(aclRole) {
		return nil, fmt.Errorf("auth: invalid enrollment acl_role %q", aclRole)
	}
	note := strings.TrimSpace(opts.EnrollmentNote)
	if note == "" {
		note = defaultBootstrapNote
	}
	cost := opts.BcryptCost
	if cost == 0 {
		cost = bcrypt.DefaultCost
	}

	res := &BootstrapResult{
		UserEmail: email,
	}

	err := db.WithSystemTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('agent_mesh_bootstrap_' || $1))`, email); err != nil {
			return fmt.Errorf("acquire bootstrap lock: %w", err)
		}

		// 1. Idempotent owner user.
		u, err := getUserByEmailTx(ctx, tx, email)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("lookup owner user: %w", err)
			}

			rawPassword := opts.OwnerPassword
			if rawPassword == "" {
				genBuf := make([]byte, 18)
				if _, err := rand.Read(genBuf); err != nil {
					return fmt.Errorf("generate owner password: %w", err)
				}
				rawPassword = base64.RawURLEncoding.EncodeToString(genBuf)
				res.GeneratedPassword = rawPassword
			}
			hashBytes, err := bcrypt.GenerateFromPassword([]byte(rawPassword), cost)
			if err != nil {
				return fmt.Errorf("hash owner password: %w", err)
			}
			hashStr := string(hashBytes)
			u, err = createUserTx(ctx, tx, uuid.New(), &email, displayName, "owner", "active", "local", nil, &hashStr)
			if err != nil {
				return fmt.Errorf("create owner user: %w", err)
			}
			res.CreatedUser = true
		}
		res.UserID = u.ID

		// 2. Idempotent personal workspace + owner membership + canonical 5-column default board.
		var wsID uuid.UUID
		var existingWSName string
		err = tx.QueryRow(ctx, `
			SELECT id, name
			FROM workspaces
			WHERE owner_user_id = $1
			  AND workspace_mode = 'personal'
			  AND status <> 'deleted'
			ORDER BY created_at ASC, id ASC
			LIMIT 1`,
			u.ID,
		).Scan(&wsID, &existingWSName)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("lookup personal workspace: %w", err)
			}

			wsID = uuid.New()
			wsProto, err := insertWorkspaceWithBoardTx(ctx, tx, createWorkspaceParams{
				ID:                    wsID,
				Name:                  wsName,
				DefaultBranch:         "main",
				SettingsJSON:          []byte("{}"),
				OwnerUserID:           u.ID,
				WorkspaceMode:         "personal",
				MaxConcurrentSessions: 10,
			})
			if err != nil {
				return err
			}
			res.WorkspaceID = wsID
			res.WorkspaceName = wsProto.GetName()
			res.CreatedWorkspace = true
		} else {
			res.WorkspaceID = wsID
			res.WorkspaceName = existingWSName
			if _, err := tx.Exec(ctx, `
				INSERT INTO workspace_members (workspace_id, user_id, role)
				VALUES ($1, $2, 'owner')
				ON CONFLICT (workspace_id, user_id) DO NOTHING`,
				wsID, u.ID,
			); err != nil {
				return fmt.Errorf("ensure owner membership: %w", err)
			}
		}

		boardID, err := ensureDefaultBoardTx(ctx, tx, res.WorkspaceID)
		if err != nil {
			return err
		}
		res.BoardID = boardID

		// 3. Idempotent initial enrollment token.
		if !opts.ForceNewEnrollmentToken {
			var tokID uuid.UUID
			var tokExp time.Time
			err := tx.QueryRow(ctx, `
				SELECT id, expires_at
				FROM enrollment_tokens
				WHERE created_by_user_id = $1
				  AND note = $2
				  AND used_at IS NULL
				  AND expires_at > now()
				ORDER BY created_at DESC
				LIMIT 1`,
				u.ID, note,
			).Scan(&tokID, &tokExp)
			if err == nil {
				res.EnrollmentTokenID = tokID
				res.EnrollmentExpiresAt = tokExp
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("lookup bootstrap enrollment token: %w", err)
			}
		}

		plainTok, hashHex, err := generateOpaqueToken("am_enroll_")
		if err != nil {
			return err
		}
		tokID := uuid.New()
		tokExp := time.Now().UTC().Add(ttl)
		if _, err := tx.Exec(ctx, `
			INSERT INTO enrollment_tokens (
				id, token_hash, acl_role, note, created_by_user_id, target_user_id,
				workspace_ids, expires_at
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7, $8
			)`,
			tokID, hashHex, aclRole, note, u.ID, u.ID, []uuid.UUID{res.WorkspaceID}, tokExp,
		); err != nil {
			return fmt.Errorf("insert bootstrap enrollment token: %w", err)
		}
		res.EnrollmentTokenID = tokID
		res.EnrollmentToken = plainTok
		res.EnrollmentExpiresAt = tokExp
		res.CreatedEnrollment = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func isValidEnrollmentACLRole(role string) bool {
	switch role {
	case "owner_device", "worker_node", "mobile_client", "readonly_client":
		return true
	default:
		return false
	}
}
