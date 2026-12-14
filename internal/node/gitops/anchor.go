package gitops

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// AnchorCheckpointTree creates the checkpoint anchor ref in repoDir so the
// snapshot tree survives git gc. refName must be under CheckpointRefPrefix; if
// empty or unsafe, refs/agent-checkpoints/<checkpointID> is used.
func AnchorCheckpointTree(ctx context.Context, repoDir, checkpointID, refName, treeSHA string) (string, error) {
	if strings.TrimSpace(repoDir) == "" {
		return "", errors.New("repoDir is required")
	}
	treeSHA = strings.TrimSpace(treeSHA)
	if treeSHA == "" {
		return "", errors.New("tree SHA is required")
	}
	ref := strings.TrimSpace(refName)
	if ref == "" || !strings.HasPrefix(ref, CheckpointRefPrefix) {
		id := strings.TrimSpace(checkpointID)
		if id == "" || strings.ContainsAny(id, "/\\ \t\r\n") {
			return "", fmt.Errorf("invalid checkpoint id %q for anchor ref", checkpointID)
		}
		ref = CheckpointRefPrefix + id
	}
	if _, err := runGit(ctx, repoDir, nil, nil, "check-ref-format", ref); err != nil {
		return "", fmt.Errorf("invalid checkpoint ref %q: %w", ref, err)
	}
	objType, err := runGit(ctx, repoDir, nil, nil, "cat-file", "-t", treeSHA)
	if err != nil || strings.TrimSpace(objType) != "tree" {
		return "", fmt.Errorf("checkpoint tree %q is not a tree: %v", treeSHA, err)
	}
	if _, err := runGit(ctx, repoDir, nil, nil, "update-ref", ref, treeSHA); err != nil {
		return "", fmt.Errorf("anchor checkpoint ref %s: %w", ref, err)
	}
	return ref, nil
}
