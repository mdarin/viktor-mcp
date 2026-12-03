package mmu

import (
	"context"
	"errors"
	"fmt"
	"time"

	"viktor/internal/memory"
)

// DefaultCollection is the mmu collection name; overridden per instance
// via Config.
const DefaultCollection = "viktor_mmu_pages"

// DefaultDim matches the memory embedding model (bge-m3, 1024-dim) so
// one Ollama deployment serves both layers.
const DefaultDim = 1024

// Config is the mmu layer configuration (ADR 0005). An empty QdrantURL
// means "mmu not configured" — callers answer {supported:false} by the
// project degrade pattern, never an error.
type Config struct {
	QdrantURL  string
	APIKey     string
	Instance   string
	Collection string
	Dim        int
}

func (c *Config) fill() {
	if c.Collection == "" {
		c.Collection = DefaultCollection
	}
	if c.Dim == 0 {
		c.Dim = DefaultDim
	}
	if c.Instance == "" {
		c.Instance = "default"
	}
}

// Store is the mmu page store over a Qdrant collection dedicated to
// this layer (never the memory collection).
type Store struct {
	cfg   Config
	store qdrantStore
}

// qdrantStore is the subset of the Qdrant client mmu needs. Satisfied
// by *memory.QdrantClient; faked in unit tests.
type qdrantStore interface {
	CollectionExists(ctx context.Context, name string) (bool, error)
	CreateCollection(ctx context.Context, name string, dim int) error
	CreatePayloadIndex(ctx context.Context, name, field, schema string) error
	Upsert(ctx context.Context, name string, points []memory.Point) error
	DeletePoints(ctx context.Context, name string, ids []uint64) error
	SetPayload(ctx context.Context, name string, payload map[string]any, ids []uint64) error
	ScrollByFilter(ctx context.Context, name string, filter *memory.SearchFilter, limit int) ([]memory.Point, error)
	Count(ctx context.Context, name string) (int64, error)
}

// NewStore wires a store against a real Qdrant endpoint.
func NewStore(cfg Config) *Store {
	cfg.fill()
	return &Store{cfg: cfg, store: memory.NewQdrant(cfg.QdrantURL, cfg.APIKey)}
}

// newStoreWith is the test seam.
func newStoreWith(cfg Config, store qdrantStore) *Store {
	cfg.fill()
	return &Store{cfg: cfg, store: store}
}

// payload indexes created on EnsureCollection; the tier/session filters
// then run below HNSW traversal (SEMANTIC-MMC stage 1).
var payloadIndexes = []struct{ field, schema string }{
	{"task_id", "integer"},
	{"session_id", "keyword"},
	{"tier", "keyword"},
}

// EnsureCollection idempotently provisions the mmu collection and its
// payload indexes: safe to call on every operation. A collection with a
// foreign dimension fails fast with an actionable error (card #822
// pattern) — the caller decides to reconfigure, never silently write.
func (s *Store) EnsureCollection(ctx context.Context) error {
	exists, err := s.store.CollectionExists(ctx, s.cfg.Collection)
	if err != nil {
		return fmt.Errorf("mmu: check collection: %w", err)
	}
	if exists {
		dim, found, err := s.collectionDim(ctx)
		if err != nil {
			return err
		}
		if found && dim != s.cfg.Dim {
			return fmt.Errorf("mmu: collection %s has dim %d, want %d — reconfigure mmu.dim or drop the collection", s.cfg.Collection, dim, s.cfg.Dim)
		}
	} else if err := s.store.CreateCollection(ctx, s.cfg.Collection, s.cfg.Dim); err != nil {
		return fmt.Errorf("mmu: create collection: %w", err)
	}
	for _, idx := range payloadIndexes {
		if err := s.store.CreatePayloadIndex(ctx, s.cfg.Collection, idx.field, idx.schema); err != nil {
			return fmt.Errorf("mmu: payload index %s: %w", idx.field, err)
		}
	}
	return nil
}

// collectionDim reads the vector size; found=false when the collection
// does not exist.
func (s *Store) collectionDim(ctx context.Context) (int, bool, error) {
	exists, err := s.store.CollectionExists(ctx, s.cfg.Collection)
	if err != nil || !exists {
		return 0, false, err
	}
	// dimStore carries CollectionDim; the qdrantStore interface does not
	// (fakes may omit it), so probe via the concrete client when present.
	if dc, ok := s.store.(interface {
		CollectionDim(ctx context.Context, name string) (int, bool, error)
	}); ok {
		return dc.CollectionDim(ctx, s.cfg.Collection)
	}
	return 0, false, nil
}

// ErrNotConfigured is returned by operations when no Qdrant URL is set.
var ErrNotConfigured = errors.New("mmu: not configured (set mmu.qdrant_url)")

// UpsertPages writes pages with their embeddings. Embedding is the
// caller's job (pipeline cards own the embedder); the store stays
// model-agnostic and testable with deterministic vectors.
func (s *Store) UpsertPages(ctx context.Context, vectors [][]float32, pages ...Page) error {
	if s.cfg.QdrantURL == "" {
		return ErrNotConfigured
	}
	if len(vectors) != len(pages) {
		return fmt.Errorf("mmu: %d vectors for %d pages", len(vectors), len(pages))
	}
	points := make([]memory.Point, 0, len(pages))
	for i, p := range pages {
		if err := validatePage(p); err != nil {
			return err
		}
		if p.CreatedAt == "" {
			p.CreatedAt = time.Now().UTC().Format(time.RFC3339)
		}
		points = append(points, p.point(s.cfg.Instance, vectors[i]))
	}
	if err := s.EnsureCollection(ctx); err != nil {
		return err
	}
	if err := s.store.Upsert(ctx, s.cfg.Collection, points); err != nil {
		return fmt.Errorf("mmu: upsert: %w", err)
	}
	return nil
}

// GetPages returns pages matching the filter, newest-key-first is not
// guaranteed (scroll order). limit <= 0 means 100.
func (s *Store) GetPages(ctx context.Context, f Filter, limit int) ([]Page, error) {
	if s.cfg.QdrantURL == "" {
		return nil, ErrNotConfigured
	}
	if limit <= 0 {
		limit = 100
	}
	var qf *memory.SearchFilter
	if must := f.must(); len(must) > 0 {
		qf = &memory.SearchFilter{Must: must}
	}
	points, err := s.store.ScrollByFilter(ctx, s.cfg.Collection, qf, limit)
	if err != nil {
		return nil, fmt.Errorf("mmu: scroll: %w", err)
	}
	out := make([]Page, 0, len(points))
	for _, p := range points {
		if pg, ok := pageFromPoint(p); ok {
			out = append(out, pg)
		}
	}
	return out, nil
}

// DeletePages removes pages by key (unknown keys are a no-op, matching
// Qdrant point-delete semantics).
func (s *Store) DeletePages(ctx context.Context, keys ...string) error {
	if s.cfg.QdrantURL == "" {
		return ErrNotConfigured
	}
	if len(keys) == 0 {
		return nil
	}
	ids := make([]uint64, 0, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		ids = append(ids, PageID(s.cfg.Instance, k))
	}
	if len(ids) == 0 {
		return nil
	}
	if err := s.store.DeletePoints(ctx, s.cfg.Collection, ids); err != nil {
		return fmt.Errorf("mmu: delete: %w", err)
	}
	return nil
}

// Count returns the number of stored pages.
func (s *Store) Count(ctx context.Context) (int64, error) {
	if s.cfg.QdrantURL == "" {
		return 0, ErrNotConfigured
	}
	return s.store.Count(ctx, s.cfg.Collection)
}

// qdrantClient returns the concrete client when the store is wired to
// a real Qdrant (test cleanup); nil with fakes.
func (s *Store) qdrantClient() *memory.QdrantClient {
	if c, ok := s.store.(*memory.QdrantClient); ok {
		return c
	}
	return nil
}
