package real_e2e

import "strconv"

type nodeRunArgs struct {
	name         string
	hubURL       string
	workspace    string
	sessionID    string
	worktreeID   string
	repoDir      string
	modelID      string
	token        string
	stateDir     string
	socket       string
	follow       bool
	handoff      bool
	maxTurns     int
	daemon       bool
	maxSessions  int
	leaseSeconds int
	// Optional B2 crash-window test seam: after an approved tool's external
	// side effect but before the runtime journal completion, append to an
	// external marker file and optionally pause for the test to kill the node.
	afterToolEffectMarker string
	pauseAfterToolEffect  bool
}

func (h *harness) startNode(args nodeRunArgs) *managedProcess {
	h.t.Helper()
	name := args.name
	if name == "" {
		name = "agent-node"
	}
	envOverrides := map[string]string{
		"HOME":                 h.tempDir,
		"TMPDIR":               h.tempDir,
		"AGENT_MESH_TOKEN":     args.token,
		"AGENT_MESH_STATE_DIR": args.stateDir,
	}
	if args.afterToolEffectMarker != "" {
		envOverrides["AGENT_MESH_TEST_AFTER_TOOL_EFFECT_FILE"] = args.afterToolEffectMarker
	}
	if args.pauseAfterToolEffect {
		envOverrides["AGENT_MESH_TEST_AFTER_TOOL_EFFECT_PAUSE"] = "1"
	}
	env := cleanEnv(envOverrides)
	leaseSeconds := args.leaseSeconds
	if leaseSeconds <= 0 {
		leaseSeconds = 60
	}
	argv := []string{
		"--hub-url", args.hubURL,
		"--state-dir", args.stateDir,
		"--socket", args.socket,
		"--lease-seconds", strconv.Itoa(leaseSeconds),
		"--execution-timeout-seconds", "120",
		"--node-id", "real-e2e-node",
	}
	if args.daemon {
		// A resident daemon is not pinned to a session, worktree, workspace or
		// model: every value arrives through WaitForWork.
		argv = append(argv, "--daemon")
		if args.maxSessions > 0 {
			argv = append(argv, "--max-sessions", strconv.Itoa(args.maxSessions))
		}
	} else {
		if args.handoff {
			// Matches the desktop handoff arguments: explicitly force
			// single-session mode even if node.json says daemon=true.
			argv = append(argv, "--daemon=false", "--follow=false")
		}
		argv = append(argv,
			"--workspace-id", args.workspace,
			"--session-id", args.sessionID,
			"--worktree-id", args.worktreeID,
			"--worktree-dir", args.repoDir,
			"--model-id", args.modelID,
			"--system-prompt", "You are a deterministic smoke-test responder.",
		)
		if args.follow {
			argv = append(argv, "--follow")
		}
		if args.maxTurns > 0 {
			argv = append(argv, "--max-turns", strconv.Itoa(args.maxTurns))
		}
	}
	return h.startProcessWithBinary(name, "agent-node", env, argv...)
}
