package notification

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/audit"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
)

// ============================================================================
// PostgreSQL RLS Store
// ============================================================================

type pgxStore struct {
	pool           *pgxpool.Pool
	now            func() time.Time
	idempotencyTTL time.Duration
}

func (s *pgxStore) CreateNotificationChannel(ctx context.Context, p CreateChannelParams, v ChannelVault) (*ChannelRecord, bool, error) {
	var userRole string
	if p.WorkspaceID != nil {
		checkScope := db.Scope{UserID: &p.UserID, WorkspaceID: p.WorkspaceID}
		err := db.WithScopeReadOnlyTx(ctx, s.pool, checkScope, func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `
				SELECT role
				FROM workspace_members
				WHERE workspace_id = $1 AND user_id = $2`,
				*p.WorkspaceID, p.UserID,
			).Scan(&userRole); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return connect.NewError(connect.CodePermissionDenied, errors.New("user is not a member of workspace"))
				}
				return err
			}

			if p.SecretID != nil {
				var dummy int
				if err := tx.QueryRow(ctx, `SELECT 1 FROM secrets WHERE id = $1`, *p.SecretID).Scan(&dummy); err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return connect.NewError(connect.CodePermissionDenied, errors.New("secret_id not accessible in workspace"))
					}
					return err
				}
			}
			return nil
		})
		if err != nil {
			return nil, false, err
		}
	} else if p.SecretID != nil {
		return nil, false, connect.NewError(connect.CodePermissionDenied, errors.New("global notification channel cannot bind an existing secret_id; provide secret_plaintext instead"))
	}

	secretID := p.SecretID
	var createdSecretID uuid.UUID
	if p.SecretPlaintext != "" {
		secInput := vault.CreateSecretInput{
			WorkspaceID:     p.WorkspaceID,
			Name:            fmt.Sprintf("notify-channel-%s", p.ChannelID.String()),
			SecretType:      "endpoint_token",
			Plaintext:       []byte(p.SecretPlaintext),
			CreatedByUserID: &p.UserID,
		}
		var (
			meta *vault.SecretMetadata
			err  error
		)
		if p.WorkspaceID != nil && (userRole == "owner" || userRole == "admin") {
			meta, err = v.EncryptAndStore(ctx, db.Scope{UserID: &p.UserID, WorkspaceID: p.WorkspaceID}, secInput)
		} else {
			meta, err = v.EncryptAndStoreSystem(ctx, secInput)
		}
		if err != nil {
			return nil, false, err
		}
		secretID = &meta.ID
		createdSecretID = meta.ID
	}

	var (
		rec        ChannelRecord
		cachedResp *authv1.CreateNotificationChannelResponse
	)
	insertFn := func(ctx context.Context, tx pgx.Tx) error {
		// Acquire the idempotency key in the same transaction that inserts the
		// channel: a failed insert rolls the claim back, so a stuck in_progress
		// key can never block retries for the whole TTL.
		if p.WorkspaceID != nil && p.IdempotencyKey != "" {
			cached, hit, err := idempotency.AcquireHashed(ctx, tx, *p.WorkspaceID, p.IdempotencyKey, "notify.CreateNotificationChannel", p.RequestHash, s.now().UTC(), s.idempotencyTTL)
			if err != nil {
				return err
			}
			if hit {
				var out authv1.CreateNotificationChannelResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return fmt.Errorf("unmarshal cached CreateNotificationChannel response: %w", err)
				}
				cachedResp = &out
				return nil
			}
		}

		var err error
		rec, err = scanChannelRow(tx.QueryRow(ctx, `
			INSERT INTO notification_channels (
				id, user_id, workspace_id, device_id, channel_type,
				name, config, secret_id, is_enabled
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8, $9
			)
			RETURNING
				id, user_id, workspace_id, device_id, channel_type,
				name, config, secret_id, is_enabled, created_at, updated_at`,
			p.ChannelID, p.UserID, p.WorkspaceID, p.DeviceID, p.ChannelTypeDB,
			p.Name, p.ConfigJSON, secretID, p.IsEnabled,
		))
		if err != nil {
			return err
		}
		if p.WorkspaceID != nil && p.IdempotencyKey != "" {
			payload, err := protojson.Marshal(&authv1.CreateNotificationChannelResponse{
				Channel: rec.toProto(),
			})
			if err != nil {
				return err
			}
			if err := idempotency.CompletePayload(ctx, tx, *p.WorkspaceID, p.IdempotencyKey, payload); err != nil {
				return err
			}
		}
		if err := audit.RecordTx(ctx, tx, audit.Event{
			WorkspaceID:  p.WorkspaceID,
			Source:       audit.SourceNotification,
			EventType:    "notification.channel_created",
			Actor:        audit.UserActor(p.UserID),
			ResourceType: "notification_channel",
			ResourceID:   &rec.ID,
			Summary:      "notification channel created: " + p.ChannelTypeDB,
			Payload:      map[string]any{"channel_type": p.ChannelTypeDB, "is_enabled": p.IsEnabled},
			SourceID:     p.ChannelID.String(),
		}); err != nil {
			return err
		}
		return nil
	}

	var err error
	if p.WorkspaceID != nil {
		err = db.WithScopeTx(ctx, s.pool, db.Scope{UserID: &p.UserID, WorkspaceID: p.WorkspaceID}, insertFn)
	} else {
		err = db.WithSystemTx(ctx, s.pool, insertFn)
	}
	if err != nil || cachedResp != nil {
		// Compensate the freshly created Vault secret: on a replay the cached
		// channel already references its original secret, and on failure there is
		// no channel to reference this one.
		if createdSecretID != uuid.Nil {
			s.deleteSecretSystem(ctx, createdSecretID)
		}
	}
	if err != nil {
		return nil, false, err
	}
	if cachedResp != nil {
		rec = protoToChannelRecord(cachedResp.GetChannel())
		return &rec, true, nil
	}
	return &rec, false, nil
}

// deleteSecretSystem removes an orphaned channel secret without RLS scoping.
// Best effort: the channel row is already gone, so a failure only leaves an
// unreferenced secret rather than breaking the user-visible operation.
func (s *pgxStore) deleteSecretSystem(ctx context.Context, secretID uuid.UUID) {
	if secretID == uuid.Nil {
		return
	}
	_ = db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1`, secretID)
		return err
	})
}

func (s *pgxStore) ListNotificationChannels(ctx context.Context, userID uuid.UUID, filterWS *uuid.UUID) ([]ChannelRecord, error) {
	readScope := db.Scope{UserID: &userID, WorkspaceID: filterWS}
	var out []ChannelRecord
	err := db.WithScopeReadOnlyTx(ctx, s.pool, readScope, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, user_id, workspace_id, device_id, channel_type,
			       name, config, secret_id, is_enabled, created_at, updated_at
			FROM notification_channels
			WHERE ($1::uuid IS NULL OR workspace_id = $1::uuid)
			ORDER BY created_at ASC, id ASC`,
			filterWS,
		)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			rec, err := scanChannelRow(rows)
			if err != nil {
				return err
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *pgxStore) DeleteNotificationChannel(ctx context.Context, userID uuid.UUID, scopeWS *uuid.UUID, channelID uuid.UUID) (bool, error) {
	var found bool
	var targetWS *uuid.UUID
	err := db.WithScopeReadOnlyTx(ctx, s.pool, db.Scope{UserID: &userID}, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT workspace_id
			FROM notification_channels
			WHERE id = $1`,
			channelID,
		).Scan(&targetWS)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		found = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	if scopeWS != nil && (targetWS == nil || *scopeWS != *targetWS) {
		return false, connect.NewError(connect.CodePermissionDenied, errors.New("channel does not belong to authenticated workspace scope"))
	}

	var deleted bool
	var secretID *uuid.UUID
	var channelName, channelType string
	auditDeleted := func(ctx context.Context, tx pgx.Tx) error {
		wsPtr := targetWS
		return audit.RecordTx(ctx, tx, audit.Event{
			WorkspaceID:  wsPtr,
			Source:       audit.SourceNotification,
			EventType:    "notification.channel_deleted",
			Actor:        audit.UserActor(userID),
			ResourceType: "notification_channel",
			ResourceID:   &channelID,
			Summary:      "notification channel deleted: " + channelType,
			Payload:      map[string]any{"channel_type": channelType, "name": channelName},
			SourceID:     channelID.String(),
		})
	}
	if targetWS != nil {
		err = db.WithScopeTx(ctx, s.pool, db.Scope{UserID: &userID, WorkspaceID: targetWS}, func(ctx context.Context, tx pgx.Tx) error {
			err := tx.QueryRow(ctx, `DELETE FROM notification_channels WHERE id = $1 RETURNING secret_id, name, channel_type`, channelID).Scan(&secretID, &channelName, &channelType)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil
				}
				return err
			}
			deleted = true
			return auditDeleted(ctx, tx)
		})
	} else {
		err = db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
			err := tx.QueryRow(ctx, `DELETE FROM notification_channels WHERE id = $1 AND user_id = $2 AND workspace_id IS NULL RETURNING secret_id, name, channel_type`, channelID, userID).Scan(&secretID, &channelName, &channelType)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil
				}
				return err
			}
			deleted = true
			return auditDeleted(ctx, tx)
		})
	}
	if err != nil {
		return false, err
	}
	if deleted && secretID != nil {
		// Only remove the dedicated secret this channel created; a user-supplied
		// secret_id may be shared with other channels.
		s.deleteChannelSecretSystem(ctx, *secretID, channelID)
	}
	return deleted, nil
}

// deleteChannelSecretSystem removes the dedicated secret a channel created
// (named notify-channel-<channelID>). Best effort: the channel row is already
// gone, so a failure only leaves an unreferenced secret.
func (s *pgxStore) deleteChannelSecretSystem(ctx context.Context, secretID, channelID uuid.UUID) {
	if secretID == uuid.Nil {
		return
	}
	_ = db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1 AND name = $2`,
			secretID, "notify-channel-"+channelID.String())
		return err
	})
}

func (s *pgxStore) GetNotificationChannel(ctx context.Context, scope db.Scope, channelID uuid.UUID) (*ChannelRecord, error) {
	var rec ChannelRecord
	err := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		row, err := scanChannelRow(tx.QueryRow(ctx, `
			SELECT id, user_id, workspace_id, device_id, channel_type,
			       name, config, secret_id, is_enabled, created_at, updated_at
			FROM notification_channels
			WHERE id = $1`,
			channelID,
		))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("notification channel not found"))
			}
			return err
		}
		rec = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *pgxStore) ListNotificationDeliveries(ctx context.Context, p ListDeliveriesParams) ([]*adminv1.NotificationDelivery, int64, error) {
	var deliveries []*adminv1.NotificationDelivery
	var total int64
	scope := db.Scope{UserID: &p.UserID, WorkspaceID: &p.WorkspaceID}
	err := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireActiveWorkspaceMemberTx(ctx, tx, p.WorkspaceID); err != nil {
			return err
		}
		q := db.New(tx)
		params := db.AdminListNotificationDeliveriesParams{
			WorkspaceID: pgUUID(p.WorkspaceID),
			ChannelID:   uuidPtrToPG(p.ChannelID),
			Status:      p.Status,
			FromTs:      timePtrToPG(p.From),
			ToTs:        timePtrToPG(p.To),
			PageLimit:   p.Limit,
			PageOffset:  p.Offset,
		}
		count, err := q.AdminCountNotificationDeliveries(ctx, db.AdminCountNotificationDeliveriesParams{
			WorkspaceID: params.WorkspaceID,
			ChannelID:   params.ChannelID,
			Status:      params.Status,
			FromTs:      params.FromTs,
			ToTs:        params.ToTs,
		})
		if err != nil {
			return fmt.Errorf("count notification deliveries: %w", err)
		}
		rows, err := q.AdminListNotificationDeliveries(ctx, params)
		if err != nil {
			return fmt.Errorf("list notification deliveries: %w", err)
		}
		out := make([]*adminv1.NotificationDelivery, 0, len(rows))
		for _, row := range rows {
			out = append(out, deliveryFromRow(row))
		}
		deliveries = out
		total = count
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return deliveries, total, nil
}

func requireActiveWorkspaceMemberTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) error {
	var userID uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT app_current_user_id()`).Scan(&userID); err != nil {
		return err
	}
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM users WHERE id = $1`, userID).Scan(&status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return connect.NewError(connect.CodePermissionDenied, errors.New("user not found"))
		}
		return err
	}
	if status != "active" {
		return connect.NewError(connect.CodePermissionDenied, errors.New("user account is disabled"))
	}
	var role string
	if err := tx.QueryRow(ctx, `SELECT role FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`, wsID, userID).Scan(&role); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return connect.NewError(connect.CodePermissionDenied, errors.New("not a member of workspace"))
		}
		return err
	}
	switch role {
	case "owner", "admin", "member", "viewer":
		return nil
	default:
		return connect.NewError(connect.CodePermissionDenied, errors.New("workspace role not allowed"))
	}
}

func deliveryFromRow(row db.AdminListNotificationDeliveriesRow) *adminv1.NotificationDelivery {
	return &adminv1.NotificationDelivery{
		Id:              pgUUIDString(row.ID),
		ChannelId:       pgUUIDString(row.ChannelID),
		ChannelType:     channelTypeFromDB(row.ChannelType),
		ChannelName:     row.ChannelName,
		EventType:       row.EventType,
		ApprovalBatchId: pgUUIDString(row.ApprovalBatchID),
		ApprovalId:      pgUUIDString(row.ApprovalID),
		Status:          deliveryStatusFromDB(row.Status),
		Attempt:         int32(row.Attempt),
		HttpStatus:      row.HttpStatus,
		ErrorCode:       row.ErrorCode,
		ErrorRedacted:   row.ErrorRedacted,
		DurationMs:      row.DurationMs,
		RecipientHint:   row.RecipientHint,
		CreatedAt:       timestampOrNil(row.CreatedAt),
		FinishedAt:      timestampOrNil(row.FinishedAt),
	}
}
