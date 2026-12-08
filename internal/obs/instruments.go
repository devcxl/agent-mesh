package obs

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// instrumentationName namespaces every instrument this package registers.
const instrumentationName = "github.com/devcxl/agent-mesh/internal/obs"

// Standard metric instrument names. The OTel Prometheus exporter translates
// dots to underscores and appends "_total" to counters, so these map to:
//
//	agent_mesh.lease.expirations            -> agent_mesh_lease_expirations_total
//	agent_mesh.queue.backlog                -> agent_mesh_queue_backlog
//	agent_mesh.classification.cost_usd      -> agent_mesh_classification_cost_usd_total
//	agent_mesh.approval.latency             -> agent_mesh_approval_latency_seconds_*
const (
	MetricLeaseExpirations      = "agent_mesh.lease.expirations"
	MetricQueueBacklog          = "agent_mesh.queue.backlog"
	MetricClassificationCostUSD = "agent_mesh.classification.cost_usd"
	MetricApprovalLatency       = "agent_mesh.approval.latency"
)

// Attribute keys shared across instruments.
const (
	AttrLeaseKind = "lease_kind" // "worktree" | "session"
	AttrReason    = "reason"     // reconciliation outcome reason
	AttrQueue     = "queue"      // "tag_classification" | "memory_extraction"
	AttrState     = "state"      // backlog state: "queued" | "running" | "dead_letter"
	AttrModel     = "model"      // model_code or model_id
	AttrOutcome   = "outcome"    // "succeeded" | "failed" | "skipped"
	AttrDecision  = "decision"   // "approved" | "rejected" | "expired" | "cancelled"
)

// Instruments bundles the standard agent-mesh metrics. All fields are non-nil
// after a successful New, so callers can record without nil checks.
type Instruments struct {
	// LeaseExpirations counts leases reaped after expiry (worktree/session).
	LeaseExpirations metric.Int64Counter
	// QueueBacklog reports the instantaneous number of queued/running/dead-letter rows.
	QueueBacklog metric.Int64Gauge
	// ClassificationCostUSD accumulates tag/memory classification spend in USD.
	ClassificationCostUSD metric.Float64Counter
	// ApprovalLatencySeconds observes time from approval request to decision.
	ApprovalLatencySeconds metric.Float64Histogram
}

func newInstruments(meter metric.Meter) (*Instruments, error) {
	expirations, err := meter.Int64Counter(
		MetricLeaseExpirations,
		metric.WithDescription("Leases reaped after their expiry deadline"),
		metric.WithUnit("{lease}"),
	)
	if err != nil {
		return nil, fmt.Errorf("lease expirations counter: %w", err)
	}

	backlog, err := meter.Int64Gauge(
		MetricQueueBacklog,
		metric.WithDescription("Pending rows per persistent queue"),
		metric.WithUnit("{row}"),
	)
	if err != nil {
		return nil, fmt.Errorf("queue backlog gauge: %w", err)
	}

	cost, err := meter.Float64Counter(
		MetricClassificationCostUSD,
		metric.WithDescription("Classification spend in USD"),
		metric.WithUnit("USD"),
	)
	if err != nil {
		return nil, fmt.Errorf("classification cost counter: %w", err)
	}

	latency, err := meter.Float64Histogram(
		MetricApprovalLatency,
		metric.WithDescription("Approval request-to-decision latency"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(1, 5, 15, 30, 60, 120, 300, 600, 1800),
	)
	if err != nil {
		return nil, fmt.Errorf("approval latency histogram: %w", err)
	}

	return &Instruments{
		LeaseExpirations:       expirations,
		QueueBacklog:           backlog,
		ClassificationCostUSD:  cost,
		ApprovalLatencySeconds: latency,
	}, nil
}

// RecordLeaseExpiration increments the lease-expiration counter.
func (i *Instruments) RecordLeaseExpiration(ctx context.Context, leaseKind, reason string) {
	if i == nil || i.LeaseExpirations == nil {
		return
	}
	i.LeaseExpirations.Add(ctx, 1, metric.WithAttributes(
		attribute.String(AttrLeaseKind, leaseKind),
		attribute.String(AttrReason, reason),
	))
}

// RecordQueueBacklog records the current backlog size for a queue/state pair.
func (i *Instruments) RecordQueueBacklog(ctx context.Context, queue, state string, size int64) {
	if i == nil || i.QueueBacklog == nil {
		return
	}
	i.QueueBacklog.Record(ctx, size, metric.WithAttributes(
		attribute.String(AttrQueue, queue),
		attribute.String(AttrState, state),
	))
}

// RecordClassificationCost records classification spend in USD.
func (i *Instruments) RecordClassificationCost(ctx context.Context, model, outcome string, usd float64) {
	if i == nil || i.ClassificationCostUSD == nil || usd < 0 {
		return
	}
	i.ClassificationCostUSD.Add(ctx, usd, metric.WithAttributes(
		attribute.String(AttrModel, model),
		attribute.String(AttrOutcome, outcome),
	))
}

// RecordApprovalLatency records seconds between request and decision.
func (i *Instruments) RecordApprovalLatency(ctx context.Context, decision string, seconds float64) {
	if i == nil || i.ApprovalLatencySeconds == nil || seconds < 0 {
		return
	}
	i.ApprovalLatencySeconds.Record(ctx, seconds, metric.WithAttributes(
		attribute.String(AttrDecision, decision),
	))
}
