package gitops

import "os"

// GitRefBackup records a ref's value before the restore. An empty SHA means the
// ref did not exist (or was symbolic/unborn) and rollback must delete it.
type GitRefBackup struct {
	RefName string `json:"ref_name"`
	SHA     string `json:"sha,omitempty"`
}

// GitOriginalState is the complete pre-mutation Git state needed to roll back a
// restore exactly: HEAD form, index content (raw bytes stay in the caller's
// artifact store), staged tree and every ref the restore may modify.
type GitOriginalState struct {
	HeadRef      string         `json:"head_ref,omitempty"`
	HeadDetached bool           `json:"head_detached,omitempty"`
	HeadSHA      string         `json:"head_sha,omitempty"`
	IndexTreeSHA string         `json:"index_tree_sha,omitempty"`
	IndexExists  bool           `json:"index_exists,omitempty"`
	IndexSHA256  string         `json:"index_sha256,omitempty"`
	Refs         []GitRefBackup `json:"refs,omitempty"`
}

// ProtectedPath is one local path that a safety snapshot excludes (ignored,
// sensitive by name, or oversized). Cleanup must never delete it and a
// destructive collision with the target tree is rejected before any mutation.
type ProtectedPath struct {
	Path      string `json:"path"`
	Tracked   bool   `json:"tracked,omitempty"`
	Ignored   bool   `json:"ignored,omitempty"`
	Sensitive bool   `json:"sensitive,omitempty"`
	Oversized bool   `json:"oversized,omitempty"`
	Mode      uint32 `json:"mode,omitempty"`
	Size      int64  `json:"size,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	BlobSHA   string `json:"blob_sha,omitempty"`
}

// ProtectedFileBackup holds the pre-restore bytes of a tracked excluded file
// (for example a tracked certs/key.pem that matches the target tree) so rollback
// can recreate it after the safety snapshot tree (which omits it) is applied.
type ProtectedFileBackup struct {
	Path string      `json:"path"`
	Mode os.FileMode `json:"mode"`
	Data []byte      `json:"-"`
}

// RestoreTarget is the checkpoint Git state to restore to.
type RestoreTarget struct {
	TreeSHA      string `json:"tree_sha"`
	BranchName   string `json:"branch_name,omitempty"`
	HeadDetached bool   `json:"head_detached,omitempty"`
	HeadSHA      string `json:"head_sha,omitempty"`
}
