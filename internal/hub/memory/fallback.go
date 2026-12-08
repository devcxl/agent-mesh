package memory

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

// FallbackExtractor keeps extraction available when a primary (cloud) extractor
// fails: provider errors, timeouts, invalid JSON and missing credentials all
// degrade to the configured fallback instead of dropping the queue batch.
type FallbackExtractor struct {
	Primary  Extractor
	Fallback Extractor
	Redactor TextRedactor
	Logger   *slog.Logger
	// Label names the primary in logs (e.g. "llm").
	Label string
}

// Extract runs the primary and, on a non-cancellation error, the fallback. The
// logged reason is redacted and truncated so a provider response cannot leak a
// credential.
func (f FallbackExtractor) Extract(ctx context.Context, input ExtractionInput) (ExtractionResult, error) {
	fallback := f.Fallback
	if fallback == nil {
		fallback = DeterministicExtractor{}
	}
	if f.Primary == nil {
		return fallback.Extract(ctx, input)
	}

	result, err := f.Primary.Extract(ctx, input)
	if err == nil {
		return result, nil
	}
	// A canceled context means the lease was lost; the worker will requeue the
	// run, so spending a fallback call here would be wasted (and misleading).
	if ctx.Err() != nil {
		return ExtractionResult{}, err
	}

	reason := sanitizedError(err, f.Redactor)
	if f.Logger != nil {
		label := strings.TrimSpace(f.Label)
		if label == "" {
			label = "primary"
		}
		f.Logger.WarnContext(ctx, "memory extraction failed; falling back to deterministic",
			"extractor", label, "reason", reason)
	}
	fallbackResult, fallbackErr := fallback.Extract(ctx, input)
	if fallbackErr != nil {
		return ExtractionResult{}, fmt.Errorf("%w: primary extraction failed (%s); deterministic fallback failed: %v",
			ErrInvalidInput, reason, fallbackErr)
	}
	return fallbackResult, nil
}

func sanitizedError(err error, redactor TextRedactor) string {
	msg := err.Error()
	if redactor == nil {
		redactor = protocol.DefaultRedactor
	}
	msg, _ = redactor.RedactText(msg)
	msg = strings.TrimSpace(msg)
	return truncateRunes(msg, 512)
}
