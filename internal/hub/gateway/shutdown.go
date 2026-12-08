package gateway

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

const (
	DefaultShutdownTimeout     = 15 * time.Second
	DefaultReconnectRetryAfter = 1500
	defaultReconnectGraceWait  = 50 * time.Millisecond
)

// ShutdownConfig configures graceful SIGTERM draining for the gateway.
type ShutdownConfig struct {
	DualPlane          *DualPlaneServer
	Broker             *Broker
	Flusher            *Flusher
	Timeout            time.Duration
	ReconnectGraceWait time.Duration
	RetryAfterMs       int32
	Reason             string
	Logger             *slog.Logger
}

// GracefulShutdown coordinates ordered gateway draining on SIGTERM/SIGINT:
// 1. Broadcasts ReconnectHintEvent to all active stream subscribers;
// 2. Waits briefly for SSE/Connect streams to flush the reconnect hint;
// 3. Drains HTTP/Connect listeners cleanly via DualPlaneServer.Shutdown;
// 4. Stops the Flusher ticker and force-flushes all buffered blocks to PostgreSQL;
// 5. Closes the PubSub Broker.
func GracefulShutdown(ctx context.Context, cfg ShutdownConfig) error {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultShutdownTimeout
	}
	drainCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	reason := cfg.Reason
	if reason == "" {
		reason = "server_shutting_down"
	}
	retryAfter := cfg.RetryAfterMs
	if retryAfter <= 0 {
		retryAfter = DefaultReconnectRetryAfter
	}
	graceWait := cfg.ReconnectGraceWait
	if graceWait <= 0 {
		graceWait = defaultReconnectGraceWait
	}

	var errs []error

	if cfg.Broker != nil {
		notified := cfg.Broker.BroadcastReconnectHint(reason, retryAfter)
		if notified > 0 {
			logger.InfoContext(drainCtx, "broadcast reconnect hint to active stream topics",
				slog.Int("topics", notified),
				slog.String("reason", reason),
			)
			select {
			case <-time.After(graceWait):
			case <-drainCtx.Done():
			}
		}
		// Close subscriber channels so active streaming RPCs exit cleanly before http.Server.Shutdown waits.
		cfg.Broker.Close()
	}

	if cfg.DualPlane != nil {
		if err := cfg.DualPlane.Shutdown(drainCtx); err != nil {
			errs = append(errs, err)
		}
	}

	if cfg.Flusher != nil {
		if err := cfg.Flusher.Shutdown(drainCtx); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}
