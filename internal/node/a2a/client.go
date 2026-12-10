package a2a

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"

	a2av1 "github.com/devcxl/agent-mesh/gen/proto/a2a/v1"
	"github.com/devcxl/agent-mesh/gen/proto/a2a/v1/a2av1connect"
)

// Client calls the A2A DelegationService (node-to-node, or node-to-hub for
// heartbeat/cancel). Every request is signed by the Delegation Ticket.
type Client struct {
	svc    a2av1connect.DelegationServiceClient
	ticket string
}

// NewClient constructs an A2A client. ticket is the Delegation Ticket JWT; it is
// attached to every request and must be verified by the receiver.
func NewClient(httpClient connect.HTTPClient, baseURL, ticket string, opts ...connect.ClientOption) (*Client, error) {
	if httpClient == nil {
		return nil, errors.New("a2a: http client is required")
	}
	if strings.TrimSpace(baseURL) == "" {
		return nil, errors.New("a2a: base URL is required")
	}
	return &Client{
		svc:    a2av1connect.NewDelegationServiceClient(httpClient, baseURL, opts...),
		ticket: strings.TrimSpace(ticket),
	}, nil
}

func (c *Client) withTicket(ticket string) string {
	if strings.TrimSpace(ticket) != "" {
		return ticket
	}
	return c.ticket
}

// SubmitTask sends a task to the target node.
func (c *Client) SubmitTask(ctx context.Context, req *a2av1.SubmitTaskRequest) (*a2av1.SubmitTaskResponse, error) {
	if req == nil {
		return nil, errors.New("a2a: submit task request is required")
	}
	req.Ticket = c.withTicket(req.GetTicket())
	if req.GetTicket() == "" {
		return nil, ErrTicketInvalid
	}
	resp, err := c.svc.SubmitTask(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// FetchReturnArtifact fetches the return commit/artifact metadata.
func (c *Client) FetchReturnArtifact(ctx context.Context, req *a2av1.FetchReturnArtifactRequest) (*a2av1.FetchReturnArtifactResponse, error) {
	if req == nil {
		return nil, errors.New("a2a: fetch return artifact request is required")
	}
	req.Ticket = c.withTicket(req.GetTicket())
	if req.GetTicket() == "" {
		return nil, ErrTicketInvalid
	}
	resp, err := c.svc.FetchReturnArtifact(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// RegisterReturnArtifact records the B -> A return state with the Hub.
func (c *Client) RegisterReturnArtifact(ctx context.Context, req *a2av1.RegisterReturnArtifactRequest) (*a2av1.RegisterReturnArtifactResponse, error) {
	if req == nil {
		return nil, errors.New("a2a: register return artifact request is required")
	}
	req.Ticket = c.withTicket(req.GetTicket())
	if req.GetTicket() == "" {
		return nil, ErrTicketInvalid
	}
	resp, err := c.svc.RegisterReturnArtifact(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// Cancel propagates cancellation to the target node.
func (c *Client) Cancel(ctx context.Context, req *a2av1.CancelRequest) (*a2av1.CancelResponse, error) {
	if req == nil {
		return nil, errors.New("a2a: cancel request is required")
	}
	req.Ticket = c.withTicket(req.GetTicket())
	if req.GetTicket() == "" {
		return nil, ErrTicketInvalid
	}
	resp, err := c.svc.Cancel(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// Heartbeat renews a delegation lease on the Hub.
func (c *Client) Heartbeat(ctx context.Context, req *a2av1.HeartbeatRequest) (*a2av1.HeartbeatResponse, error) {
	if req == nil {
		return nil, errors.New("a2a: heartbeat request is required")
	}
	req.Ticket = c.withTicket(req.GetTicket())
	if req.GetTicket() == "" {
		return nil, ErrTicketInvalid
	}
	resp, err := c.svc.Heartbeat(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}
