package real_e2e

type nodeRunArgs struct {
	name       string
	hubURL     string
	workspace  string
	sessionID  string
	worktreeID string
	repoDir    string
	modelID    string
	token      string
	stateDir   string
	socket     string
}

func (h *harness) startNode(args nodeRunArgs) *managedProcess {
	h.t.Helper()
	name := args.name
	if name == "" {
		name = "agent-node"
	}
	env := cleanEnv(map[string]string{
		"HOME":                 h.tempDir,
		"TMPDIR":               h.tempDir,
		"AGENT_MESH_TOKEN":     args.token,
		"AGENT_MESH_STATE_DIR": args.stateDir,
	})
	return h.startProcessWithBinary(name, "agent-node", env,
		"--hub-url", args.hubURL,
		"--workspace-id", args.workspace,
		"--session-id", args.sessionID,
		"--worktree-id", args.worktreeID,
		"--worktree-dir", args.repoDir,
		"--model-id", args.modelID,
		"--state-dir", args.stateDir,
		"--socket", args.socket,
		"--lease-seconds", "60",
		"--execution-timeout-seconds", "120",
		"--node-id", "real-e2e-node",
		"--system-prompt", "You are a deterministic smoke-test responder.",
	)
}
