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
	MetricLeaseActive           = "agent_mesh.lease.active"
	MetricQueueBacklog          = "agent_mesh.queue.backlog"
	MetricClassificationCostUSD = "agent_mesh.classification.cost_usd"
	MetricClassificationRuns    = "agent_mesh.classification.runs"
	MetricApprovalLatency       = "agent_mesh.approval.latency"
	MetricApprovalPending       = "agent_mesh.approval.pending"
	// MetricHubUp is a process heartbeat gauge (1 while the Hub is running and
	// the collector loop is alive). Prometheus rules use it instead of absent()
	// on a business metric so a healthy but idle Hub never looks dead.
	MetricHubUp = "agent_mesh.hub.up"
)

// Attribute keys shared across instruments.
const (
	AttrLeaseKind = "lease_kind" // "worktree" | "session"
	AttrReason    = "reason"     // reconciliation outcome reason
	AttrQueue     = "queue"      // "tag_classification" | "memory_extraction" | "session_dispatch" | "delegation"
	AttrState     = "state"      // "queued" | "running" | "failed" | "dead_letter"
	AttrModel     = "model"      // model_code or model_id
	AttrOutcome   = "outcome"    // "succeeded" | "failed" | "skipped"
	AttrDecision  = "decision"   // "approved" | "rejected" | "expired" | "cancelled"
)

// Instruments bundles the standard agent-mesh metrics. All fields are non-nil
// after a successful New, so callers can record without nil checks.
type Instruments struct {
	// LeaseExpirations counts leases reaped after expiry (worktree/session).
	LeaseExpirations metric.Int64Counter
	// LeaseActive reports whether this process currently holds a lease for a kind.
	LeaseActive metric.Int64Gauge
	// QueueBacklog reports the instantaneous depth of a durable queue/state pair.
	QueueBacklog metric.Int64Gauge
	// ClassificationCostUSD accumulates tag/memory classification spend in USD.
	ClassificationCostUSD metric.Float64Counter
	// ClassificationRuns counts completed classification runs by model and outcome.
	ClassificationRuns metric.Int64Counter
	// ApprovalLatencySeconds observes time from approval request to decision.
	ApprovalLatencySeconds metric.Float64Histogram
	// ApprovalPending reports the number of pending approvals observed on a surface.
	ApprovalPending metric.Int64Gauge
	// HubUp is 1 while the Hub process is serving; used as a heartbeat.
	HubUp metric.Int64Gauge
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

	active, err := meter.Int64Gauge(
		MetricLeaseActive,
		metric.WithDescription("Lease currently held by this process (1) or released (0)"),
		metric.WithUnit("{lease}"),
	)
	if err != nil {
		return nil, fmt.Errorf("lease active gauge: %w", err)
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
		// The instrument name already carries _usd, so keep the unit
		// dimensionless. A unit of "USD" (or "{USD}") makes the Prometheus
		// exporter append another _USD suffix and produces
		// agent_mesh_classification_cost_usd_USD_total.
		metric.WithUnit("1"),
	)
	if err != nil {
		return nil, fmt.Errorf("classification cost counter: %w", err)
	}

	runs, err := meter.Int64Counter(
		MetricClassificationRuns,
		metric.WithDescription("Classification runs by model and outcome"),
		metric.WithUnit("{run}"),
	)
	if err != nil {
		return nil, fmt.Errorf("classification runs counter: %w", err)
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

	pending, err := meter.Int64Gauge(
		MetricApprovalPending,
		metric.WithDescription("Pending approvals observed on a request surface"),
		metric.WithUnit("{approval}"),
	)
	if err != nil {
		return nil, fmt.Errorf("approval pending gauge: %w", err)
	}

	hubUp, err := meter.Int64Gauge(
		MetricHubUp,
		metric.WithDescription("Hub process heartbeat: 1 while the process is serving"),
		metric.WithUnit("1"),
	)
	if err != nil {
		return nil, fmt.Errorf("hub up gauge: %w", err)
	}

	return &Instruments{
		LeaseExpirations:       expirations,
		LeaseActive:            active,
		QueueBacklog:           backlog,
		ClassificationCostUSD:  cost,
		ClassificationRuns:     runs,
		ApprovalLatencySeconds: latency,
		ApprovalPending:        pending,
		HubUp:                  hubUp,
	}, nil
}

// primeZeroSeries records zero-valued data points for the label sets that
// production actually emits. OTel only exports series that have been observed,
// so without this a healthy but idle Hub has no queue/lease series at all and
// the AgentMeshTelemetryAbsent alert fires forever. Seeding zero keeps the
// series present while the process is up; a stopped process still goes absent.
func (i *Instruments) primeZeroSeries(ctx context.Context) {
	if i == nil {
		return
	}
	if i.HubUp != nil {
		// 1 = alive. The queue-depth collector re-records this every interval,
		// giving Prometheus a stale-after-N-seconds heartbeat.
		i.HubUp.Record(ctx, 1)
	}
	if i.LeaseExpirations != nil {
		i.LeaseExpirations.Add(ctx, 0, metric.WithAttributes(
			attribute.String(AttrLeaseKind, "session"),
			attribute.String(AttrReason, "reconcile"),
		))
	}
	if i.QueueBacklog != nil {
		for _, series := range [][2]string{
			// DB-backed queue depth, refreshed by cmd/agent-hub's collector.
			{"session_dispatch", "queued"},
			{"tag_classification", "queued"},
			{"tag_classification", "running"},
			{"tag_classification", "failed"},
			{"memory_extraction", "queued"},
			{"memory_extraction", "running"},
			{"memory_extraction", "failed"},
			{"memory_extraction", "dead_letter"},
			// Gateway-mediated cross-device delegations that exhausted retries
			// (failed/timed_out) are the gateway's dead-letter queue.
			{"delegation", "dead_letter"},
		} {
			i.QueueBacklog.Record(ctx, 0, metric.WithAttributes(
				attribute.String(AttrQueue, series[0]),
				attribute.String(AttrState, series[1]),
			))
		}
	}
	if i.ApprovalPending != nil {
		i.ApprovalPending.Record(ctx, 0)
	}
}

// RecordLeaseExpiration increments the lease-expiration counter.
func (i *Instruments) RecordLeaseExpiration(ctx context.Context, leaseKind, reason string) {
	i.RecordLeaseExpirations(ctx, leaseKind, reason, 1)
}

// RecordLeaseExpirations increments the lease-expiration counter by count.
func (i *Instruments) RecordLeaseExpirations(ctx context.Context, leaseKind, reason string, count int64) {
	if i == nil || i.LeaseExpirations == nil || count <= 0 {
		return
	}
	i.LeaseExpirations.Add(ctx, count, metric.WithAttributes(
		attribute.String(AttrLeaseKind, leaseKind),
		attribute.String(AttrReason, reason),
	))
}

// RecordActiveLeases sets the active-lease gauge for one lease kind.
func (i *Instruments) RecordActiveLeases(ctx context.Context, leaseKind string, active int64) {
	if i == nil || i.LeaseActive == nil {
		return
	}
	i.LeaseActive.Record(ctx, active, metric.WithAttributes(
		attribute.String(AttrLeaseKind, leaseKind),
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

// RecordHubUp sets the process heartbeat gauge (1 = serving). Call it on every
// successful collector tick so Prometheus can detect a wedged Hub.
func (i *Instruments) RecordHubUp(ctx context.Context, up int64) {
	if i == nil || i.HubUp == nil {
		return
	}
	i.HubUp.Record(ctx, up)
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

// RecordClassificationRun increments the classification run counter.
func (i *Instruments) RecordClassificationRun(ctx context.Context, model, outcome string) {
	if i == nil || i.ClassificationRuns == nil {
		return
	}
	i.ClassificationRuns.Add(ctx, 1, metric.WithAttributes(
		attribute.String(AttrModel, model),
		attribute.String(AttrOutcome, outcome),
	))
}

// RecordApprovalPending sets the pending-approval gauge.
func (i *Instruments) RecordApprovalPending(ctx context.Context, pending int64) {
	if i == nil || i.ApprovalPending == nil || pending < 0 {
		return
	}
	i.ApprovalPending.Record(ctx, pending)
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
