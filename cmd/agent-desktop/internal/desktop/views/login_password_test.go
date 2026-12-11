package views

import (
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
)

// passwordField returns the password input of the rendered login form.
func passwordField(t *testing.T, tt *ui.Tester) ui.Rect {
	t.Helper()
	info, ok := tt.AccessByRole(ui.RoleTextField, "Password")
	if !ok {
		t.Fatalf("password field not rendered: %+v", tt.AccessAll())
	}
	if !info.Password {
		t.Fatalf("field %q must be a password input", info.Name)
	}
	return info.Bounds
}

// TestLoginPasswordTypingSurvivesRerenders is the regression test for the
// desktop login form: typing into the password field re-renders the view, and
// the field must keep what the user typed across those renders.
func TestLoginPasswordTypingSurvivesRerenders(t *testing.T) {
	st := app.State{Phase: app.PhaseLoggedOut}
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1200, 800)
	tt.Frame()

	f := passwordField(t, tt)
	tt.ClickAt(f.X+f.W/2, f.Y+f.H/2)
	tt.Type("hunter2")
	if shell.loginPassword != "hunter2" {
		t.Fatalf("typing did not reach the field: %q", shell.loginPassword)
	}

	// Every keystroke invalidates the view, so re-render repeatedly: the value
	// must survive.
	for i := 0; i < 3; i++ {
		tt.Frame()
		if shell.loginPassword != "hunter2" {
			t.Fatalf("render %d wiped the password: %q", i, shell.loginPassword)
		}
	}
	// Switching between non-ready phases keeps the form (and the value).
	for _, phase := range []app.Phase{app.PhaseLoading, app.PhaseLoggedOut} {
		st.Phase = phase
		tt.Frame()
		if shell.loginPassword != "hunter2" {
			t.Fatalf("phase %s wiped the password: %q", phase, shell.loginPassword)
		}
	}
}

// TestLoginPasswordClearedOnSuccessfulLogin checks the secret is dropped once
// the form is replaced by the authenticated shell.
func TestLoginPasswordClearedOnSuccessfulLogin(t *testing.T) {
	st := app.State{Phase: app.PhaseLoggedOut}
	shell := &Shell{State: func() app.State { return st }, Actions: &fakeActions{}}
	tt := ui.NewTester(shell.View, 1600, 900)
	tt.Frame()

	f := passwordField(t, tt)
	tt.ClickAt(f.X+f.W/2, f.Y+f.H/2)
	tt.Type("s3cret")
	if shell.loginPassword != "s3cret" {
		t.Fatalf("typing did not reach the field: %q", shell.loginPassword)
	}

	st = readyState()
	tt.Frame()
	if shell.loginPassword != "" {
		t.Fatalf("password kept after successful login: %q", shell.loginPassword)
	}
	tt.Frame()
	if shell.loginPassword != "" {
		t.Fatalf("password resurrected on a later ready render: %q", shell.loginPassword)
	}
}

func TestSyncLoginPassword(t *testing.T) {
	const secret = "correct horse battery staple"
	tests := []struct {
		name   string
		prev   app.Phase
		phases []app.Phase
		kept   bool
	}{
		{name: "logged-out renders", prev: app.PhaseLoggedOut,
			phases: []app.Phase{app.PhaseLoggedOut, app.PhaseLoggedOut}, kept: true},
		{name: "loading while signing in", prev: app.PhaseLoggedOut,
			phases: []app.Phase{app.PhaseLoading, app.PhaseLoading}, kept: true},
		{name: "setup form", prev: app.PhaseLoggedOut,
			phases: []app.Phase{app.PhaseSetup, app.PhaseSetup}, kept: true},
		{name: "failed login keeps the password", prev: app.PhaseLoggedOut,
			phases: []app.Phase{app.PhaseLoading, app.PhaseLoggedOut}, kept: true},
		{name: "successful login clears", prev: app.PhaseLoading,
			phases: []app.Phase{app.PhaseReady}, kept: false},
		{name: "logout clears", prev: app.PhaseReady,
			phases: []app.Phase{app.PhaseLoggedOut}, kept: false},
		{name: "logout to setup clears", prev: app.PhaseReady,
			phases: []app.Phase{app.PhaseSetup}, kept: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			shell := &Shell{loginPassword: secret, lastPhase: tc.prev}
			for _, phase := range tc.phases {
				shell.syncLoginPassword(phase)
			}
			if tc.kept && shell.loginPassword != secret {
				t.Fatalf("password lost: %q", shell.loginPassword)
			}
			if !tc.kept && shell.loginPassword != "" {
				t.Fatalf("password retained: %q", shell.loginPassword)
			}
		})
	}
}
