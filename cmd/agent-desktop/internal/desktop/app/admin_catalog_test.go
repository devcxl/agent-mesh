package app

import (
	"fmt"
	"strings"
	"testing"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

func workspaceAdminProfile() hubclient.UserProfile {
	return hubclient.UserProfile{
		ID: "u-ws-admin", Email: "ws-admin@example.invalid", DisplayName: "Workspace Admin",
		SystemRole:  "member",
		Memberships: []hubclient.Membership{{WorkspaceID: "ws-1", Role: "admin"}},
	}
}

func TestAdminCatalogRefreshLoadsScopes(t *testing.T) {
	admin := &fakeAdmin{
		providers: []hubclient.ModelProvider{{ID: "p-1", Name: "acme", SecretID: "s-global"}},
		models:    []hubclient.Model{{ID: "m-1", ProviderID: "p-1", ModelCode: "m"}},
		secrets: []hubclient.SecretMetadata{
			{ID: "s-global", Name: "global"},
			{ID: "s-work", WorkspaceID: "ws-1", Name: "workspace"},
		},
		channels: []hubclient.NotificationChannel{{ID: "c-1", Name: "hooks", SecretID: "s-global"}},
	}
	a := newAdminApp(t, admin, ownerProfile())

	a.RefreshAdmin()
	waitFor(t, "catalog loaded", func() bool {
		st := a.State()
		return !st.Admin.ProvidersLoading && !st.Admin.ModelsLoading &&
			!st.Admin.SecretsLoading && !st.Admin.ChannelsLoading
	})
	st := a.State()
	if len(st.Admin.Providers) != 1 || len(st.Admin.Models) != 1 ||
		len(st.Admin.Secrets) != 2 || len(st.Admin.Channels) != 1 {
		t.Fatalf("sections = providers %d models %d secrets %d channels %d",
			len(st.Admin.Providers), len(st.Admin.Models), len(st.Admin.Secrets), len(st.Admin.Channels))
	}
	if admin.inspect().listSecretCalls != 2 {
		t.Fatalf("system admin must list both global and workspace secrets")
	}
	providers, channels := st.AdminSecretDependents("s-global")
	if providers != 1 || channels != 1 {
		t.Fatalf("dependents = %d/%d", providers, channels)
	}
}

func TestAdminCatalogWritesScopeRBAC(t *testing.T) {
	admin := &fakeAdmin{
		providers: []hubclient.ModelProvider{
			{ID: "p-ws", WorkspaceID: "ws-1", Name: "ws-acme"},
			{ID: "p-global", Name: "global-acme"},
		},
		models: []hubclient.Model{
			{ID: "m-global", ProviderID: "p-global", ModelCode: "global-m"},
		},
	}
	a := newAdminApp(t, admin, workspaceAdminProfile())
	a.RefreshAdmin()
	waitFor(t, "catalog loaded for rbac test", func() bool {
		st := a.State()
		return !st.Admin.ProvidersLoading && !st.Admin.ModelsLoading && len(st.Admin.Providers) == 2
	})

	// Global catalog writes are rejected for a workspace admin before reaching the Hub.
	a.UpsertModelProvider(hubclient.UpsertModelProviderInput{Name: "nope", ProviderType: "openai_compatible", BaseURL: "https://x"})
	a.UpsertModel(hubclient.UpsertModelInput{ProviderID: "p-global", ModelCode: "m", DisplayName: "M", ContextWindow: 10, MaxOutputTokens: 10})
	a.DeleteModelProvider("p-global")
	a.DeleteModel("m-global")
	a.CreateSecret(true, hubclient.CreateSecretInput{Name: "global", SecretType: "api_key", PlaintextValue: "v"})

	view := admin.inspect()
	if view.providerUpsertCalls+view.modelUpsertCalls+view.providerDeleteCalls+view.modelDeleteCalls+view.secretCreateCalls != 0 {
		t.Fatalf("global catalog writes reached the Hub for a workspace admin")
	}
	if got := a.State().Admin.Err; got == "" || !strings.Contains(got, "system owner") && got != i18n.T("admin.error.systemOnly") && got != i18n.T("admin.error.globalSecretForbidden") {
		t.Fatalf("err = %q", got)
	}

	// Workspace-scoped provider/model writes and workspace secrets are allowed.
	a.UpsertModelProvider(hubclient.UpsertModelProviderInput{
		WorkspaceID: "ws-1", Name: "ws-acme", ProviderType: "openai_compatible", BaseURL: "https://x", IsEnabled: true,
	})
	waitFor(t, "workspace provider saved", func() bool { return admin.inspect().providerUpsertCalls == 1 })
	if got := admin.inspect().providerUpsertInput.WorkspaceID; got != "ws-1" {
		t.Fatalf("workspace provider scope = %q, want ws-1", got)
	}
	a.UpsertModel(hubclient.UpsertModelInput{
		WorkspaceID: "ws-1", ProviderID: "p-ws", ModelCode: "m", DisplayName: "WS M", ContextWindow: 10, MaxOutputTokens: 10,
	})
	waitFor(t, "workspace model saved", func() bool { return admin.inspect().modelUpsertCalls == 1 })
	if got := admin.inspect().modelUpsertInput.WorkspaceID; got != "ws-1" {
		t.Fatalf("workspace model scope = %q, want ws-1", got)
	}

	// Workspace secrets and notification channels are within a workspace
	// admin's RBAC.
	a.CreateSecret(false, hubclient.CreateSecretInput{Name: "workspace", SecretType: "api_key", PlaintextValue: "v"})
	waitFor(t, "workspace secret created", func() bool { return admin.inspect().secretCreateCalls == 1 })
	if admin.inspect().secretCreateWS != "ws-1" {
		t.Fatalf("workspace secret scope = %q", admin.inspect().secretCreateWS)
	}
}

func TestAdminCatalogValidationRejectsBeforeRPC(t *testing.T) {
	admin := &fakeAdmin{}
	a := newAdminApp(t, admin, ownerProfile())

	a.UpsertModelProvider(hubclient.UpsertModelProviderInput{
		Name: "bad", ProviderType: "openai_compatible", BaseURL: "https://x", ExtraHeadersJSON: "{",
	})
	if got := a.State().Admin.Err; got != i18n.T("admin.error.invalidJSON") {
		t.Fatalf("json err = %q", got)
	}

	a.UpsertModel(hubclient.UpsertModelInput{
		ProviderID: "p-1", ModelCode: "m", DisplayName: "M", ContextWindow: 10, MaxOutputTokens: 10,
		Pricing: hubclient.ModelPricing{InputUSD: "-1"},
	})
	if got := a.State().Admin.Err; got != i18n.T("admin.error.invalidUSD") {
		t.Fatalf("usd err = %q", got)
	}

	a.UpsertModel(hubclient.UpsertModelInput{
		ProviderID: "p-1", ModelCode: "m", DisplayName: "M", ContextWindow: 0, MaxOutputTokens: 10,
	})
	if got := a.State().Admin.Err; got != i18n.T("admin.error.tokenLimits") {
		t.Fatalf("token err = %q", got)
	}

	view := admin.inspect()
	if view.providerUpsertCalls != 0 || view.modelUpsertCalls != 0 {
		t.Fatalf("invalid forms reached the Hub")
	}

	a.UpsertModelProvider(hubclient.UpsertModelProviderInput{
		Name: "acme", ProviderType: "openai_compatible", BaseURL: "https://x", ExtraHeadersJSON: `{"a":1}`, IsEnabled: true,
	})
	waitFor(t, "provider saved", func() bool { return admin.inspect().providerUpsertCalls == 1 })
	if got := admin.inspect().providerUpsertInput.IdempotencyKey; got == "" {
		t.Fatal("provider write must carry an idempotency key")
	}
}

func TestAdminSecretPlaintextNeverEntersState(t *testing.T) {
	const plaintext = "super-secret-value"
	admin := &fakeAdmin{}
	a := newAdminApp(t, admin, ownerProfile())

	a.CreateSecret(false, hubclient.CreateSecretInput{Name: "token", SecretType: "api_key", PlaintextValue: plaintext})
	waitFor(t, "secret created", func() bool { return admin.inspect().secretCreateCalls == 1 })
	if admin.inspect().secretCreateInput.PlaintextValue != plaintext {
		t.Fatalf("plaintext was not passed to the RPC")
	}
	if strings.Contains(fmt.Sprintf("%+v", a.State()), plaintext) {
		t.Fatalf("state retained the plaintext secret")
	}
	if a.State().Admin.NotificationTest != nil {
		t.Fatalf("unexpected notification test state")
	}
}

func TestAdminDeleteConfirmationsDispatchScopedDeletes(t *testing.T) {
	admin := &fakeAdmin{}
	a := newAdminApp(t, admin, ownerProfile())

	a.RequestDeleteSecret("s-1", true)
	confirm := a.State().Admin.Confirm
	if confirm == nil || confirm.Kind != AdminConfirmDeleteSecret || !confirm.SecretGlobal {
		t.Fatalf("confirm = %+v", confirm)
	}
	a.ConfirmAdmin()
	waitFor(t, "secret deleted", func() bool { return admin.inspect().secretDeleteCalls == 1 })
	waitFor(t, "global secret notice", func() bool {
		return a.State().Admin.Notice == i18n.T("admin.notice.secretDeleted")
	})
	if admin.inspect().secretDeleteWS != "" || admin.inspect().secretDeleteID != "s-1" {
		t.Fatalf("global delete = %q/%q", admin.inspect().secretDeleteWS, admin.inspect().secretDeleteID)
	}

	a.RequestDeleteProvider("p-1")
	a.ConfirmAdmin()
	waitFor(t, "provider deleted", func() bool { return admin.inspect().providerDeleteCalls == 1 })
	if admin.inspect().providerDeleteID != "p-1" {
		t.Fatalf("provider delete = %q", admin.inspect().providerDeleteID)
	}

	a.RequestDeleteModel("m-1")
	a.ConfirmAdmin()
	waitFor(t, "model deleted", func() bool { return admin.inspect().modelDeleteCalls == 1 })

	a.RequestDeleteChannel("c-1")
	a.ConfirmAdmin()
	waitFor(t, "channel deleted", func() bool { return admin.inspect().channelDeleteCalls == 1 })
}

func TestAdminNotificationTestSurfacesResultAndError(t *testing.T) {
	admin := &fakeAdmin{}
	a := newAdminApp(t, admin, ownerProfile())

	a.TestNotificationChannel("c-1", "hello", "world")
	waitFor(t, "test result", func() bool {
		test := a.State().Admin.NotificationTest
		return test != nil && test.Delivered
	})
	test := a.State().Admin.NotificationTest
	if test.ChannelID != "c-1" || !test.Delivered || test.TestedAt.IsZero() {
		t.Fatalf("test = %+v", test)
	}
	if admin.inspect().channelTestTitle != "hello" || admin.inspect().channelTestBody != "world" {
		t.Fatalf("test payload = %q/%q", admin.inspect().channelTestTitle, admin.inspect().channelTestBody)
	}

	admin.mu.Lock()
	admin.testErr = fmt.Errorf("%w: dispatcher unavailable", hubclient.ErrPermissionDenied)
	admin.mu.Unlock()
	a.TestNotificationChannel("c-1", "", "")
	waitFor(t, "test error", func() bool { return a.State().Admin.Err != "" })
	if a.State().Admin.NotificationTest != nil {
		t.Fatalf("failed test must clear the result")
	}
}

func TestAdminSecretDependentCounts(t *testing.T) {
	st := State{Admin: AdminState{
		Providers: []hubclient.ModelProvider{{ID: "p-1", SecretID: "s-1"}, {ID: "p-2", SecretID: "s-2"}},
		Channels:  []hubclient.NotificationChannel{{ID: "c-1", SecretID: "s-1"}},
	}}
	providers, channels := st.AdminSecretDependents("s-1")
	if providers != 1 || channels != 1 {
		t.Fatalf("dependents = %d/%d", providers, channels)
	}
	if p, c := st.AdminSecretDependents(""); p != 0 || c != 0 {
		t.Fatalf("empty id must have no dependents")
	}
}
