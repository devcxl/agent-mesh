package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
)

var (
	// ErrOIDCNotConfigured is returned when LoginOIDC is called without an OIDCVerifier.
	ErrOIDCNotConfigured = errors.New("auth: OIDC verifier is not configured")
	// ErrOIDCVerificationFailed is returned when an OIDC ID token or authorization code fails verification.
	ErrOIDCVerificationFailed = errors.New("auth: OIDC credential verification failed")
)

// OIDCIdentity represents the verified subject and profile claims returned by an OIDC provider.
type OIDCIdentity struct {
	Provider      string
	Subject       string
	Email         string
	EmailVerified bool
	DisplayName   string
}

// OIDCVerifier verifies an incoming OIDC login request (ID token or authorization code).
type OIDCVerifier interface {
	Verify(ctx context.Context, req *authv1.LoginOIDCRequest) (*OIDCIdentity, error)
}

// OIDCVerifierFunc adapts a function to the OIDCVerifier interface.
type OIDCVerifierFunc func(ctx context.Context, req *authv1.LoginOIDCRequest) (*OIDCIdentity, error)

// Verify implements OIDCVerifier.
func (f OIDCVerifierFunc) Verify(ctx context.Context, req *authv1.LoginOIDCRequest) (*OIDCIdentity, error) {
	return f(ctx, req)
}

// StaticOIDCVerifier maps provider+token pairs to fixed identities for local integration and unit tests.
type StaticOIDCVerifier struct {
	Identities map[string]OIDCIdentity
}

// Verify implements OIDCVerifier by looking up "<provider>:<id_token>" or "<id_token>".
func (v *StaticOIDCVerifier) Verify(_ context.Context, req *authv1.LoginOIDCRequest) (*OIDCIdentity, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: nil request", ErrOIDCVerificationFailed)
	}
	provider := strings.ToLower(strings.TrimSpace(req.GetProvider()))
	token := strings.TrimSpace(req.GetIdToken())
	if token == "" {
		token = strings.TrimSpace(req.GetAuthorizationCode())
	}
	if provider == "" || token == "" {
		return nil, fmt.Errorf("%w: provider and token are required", ErrOIDCVerificationFailed)
	}
	if ident, ok := v.Identities[provider+":"+token]; ok {
		if ident.Provider == "" {
			ident.Provider = provider
		}
		return &ident, nil
	}
	if ident, ok := v.Identities[token]; ok {
		if ident.Provider == "" {
			ident.Provider = provider
		}
		return &ident, nil
	}
	return nil, fmt.Errorf("%w: unrecognized token for provider %q", ErrOIDCVerificationFailed, provider)
}

func formatExternalSubject(provider, subject string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	s := strings.TrimSpace(subject)
	if p == "" {
		return s
	}
	return p + ":" + s
}
