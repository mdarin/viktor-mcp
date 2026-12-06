package memory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"viktor/internal/platform"
)

// syncState is the local index state for one instance: the newest task
// timestamp seen and per-chunk content hashes used for idempotent syncs
// (unchanged chunks produce zero upserts).
type syncState struct {
	Cursor string `json:"cursor,omitempty"`
	// LastFullSync (RFC3339) is the last time a scan ran that could see
	// deletions (a complete batch) — the ghost-cleanup reference age
	// surfaced by status (card #836).
	LastFullSync string `json:"last_full_sync,omitempty"`
	// ReflectionCursor is the newest reflection journal id seen by the
	// indexer (card #853); the journal is append-only, so a numeric id
	// cursor is enough. 0 = nothing indexed yet.
	ReflectionCursor int64             `json:"reflection_cursor,omitempty"`
	Hashes           map[string]string `json:"hashes"` // chunk key -> hash(text)
}

func loadState(path string) (*syncState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &syncState{Hashes: map[string]string{}}, nil
		}
		return nil, err
	}
	var st syncState
	if err := json.Unmarshal(data, &st); err != nil {
		// A corrupt state file restarts indexing from scratch; never fatal.
		return &syncState{Hashes: map[string]string{}}, nil
	}
	if st.Hashes == nil {
		st.Hashes = map[string]string{}
	}
	return &st, nil
}

func (s *syncState) save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	// Windows: antivirus/indexer briefly holds a freshly created file
	// open, so MoveFileEx over an existing target can fail with Access
	// denied right after a checkpoint save (card #8). Retry the rename
	// for up to ~1s before giving up; the write itself is already durable.
	var rerr error
	for i := 0; i < 20; i++ {
		if rerr = os.Rename(tmp, path); rerr == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return rerr
}

// DefaultStateRoot returns the memory state root (platform state dir,
// see internal/platform) — the same base the shadow queue uses.
func DefaultStateRoot() string {
	base, err := platform.StateDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "viktor-memory")
	}
	return base
}

// DefaultStatePath returns the sync state file path for an instance.
func DefaultStatePath(instance string) string {
	if instance == "" {
		instance = "default"
	}
	return statePath(DefaultStateRoot(), instance)
}
