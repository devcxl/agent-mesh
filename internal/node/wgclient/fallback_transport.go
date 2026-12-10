package wgclient

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
)

// FailoverRoundTripper routes each request over the control plane currently selected by the
// FallbackController. Transport failures on the direct plane are reported to the state machine,
// which switches subsequent requests to the 443/TCP WSS tunnel.
//
// In-flight requests are deliberately NOT retried here: replaying an arbitrary request could
// duplicate a non-idempotent side effect. Callers that must survive a mid-flight switch use
// FallbackController.Send/Flush, which keeps the request in the idempotency outbox until it is
// acknowledged.
//
// The outbox is not wired into RoundTrip itself because a generic http.Request does not carry a
// Hub idempotency key: the ConnectRPC key lives inside the protobuf body, so synthesizing one
// here would either duplicate side effects or require decoding every RPC schema. Producers that
// own an idempotency key call Send/Flush directly; the state machine still records transport
// failures so they can replay after the plane switch.
type FailoverRoundTripper struct {
	ctrl     *FallbackController
	direct   http.RoundTripper
	fallback http.RoundTripper
}

// NewFailoverRoundTripper constructs a plane-aware RoundTripper. Both transports are required.
func NewFailoverRoundTripper(ctrl *FallbackController, direct, fallback http.RoundTripper) (*FailoverRoundTripper, error) {
	if ctrl == nil {
		return nil, errors.New("wgclient: failover controller is required")
	}
	if direct == nil || fallback == nil {
		return nil, errors.New("wgclient: direct and fallback transports are required")
	}
	return &FailoverRoundTripper{ctrl: ctrl, direct: direct, fallback: fallback}, nil
}

// RoundTrip implements http.RoundTripper.
func (t *FailoverRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.ctrl.Plane() == PlaneFallbackWSS {
		return t.fallback.RoundTrip(req)
	}
	resp, err := t.direct.RoundTrip(req)
	if err != nil && isTransportError(err) {
		t.ctrl.ReportTransportError(err)
	}
	return resp, err
}

// CloseIdleConnections implements the optional interface honoured by http.Client.
func (t *FailoverRoundTripper) CloseIdleConnections() {
	if closer, ok := t.direct.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
	if closer, ok := t.fallback.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// isTransportError reports whether err looks like a dataplane/connectivity failure rather than
// an application-level RPC error.
func isTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr)
}
