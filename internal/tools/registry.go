package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"viktor/internal/client"
	"viktor/internal/config"
	"viktor/internal/history"
	"viktor/internal/memory"
	"viktor/internal/reflection"
	"viktor/internal/shadow"
	"viktor/internal/trajectory"
)

type toolStats struct {
	calls    atomic.Uint64
	failures atomic.Uint64
	nanos    atomic.Int64
}

type StatsRow struct {
	Tool     string
	Calls    uint64
	Failures uint64
	TotalMS  int64
}

type Registry struct {
	server      *mcp.Server
	apiPtr      atomic.Pointer[client.Client]
	names       []string
	mu          sync.RWMutex
	clients     map[string]*client.Client
	active      string
	ctxProj     int
	statsMu     sync.Mutex
	stats       map[string]*toolStats
	logger      *slog.Logger
	toolTimeout time.Duration

	shadowStore *shadow.Store
	reachable   atomic.Bool
	lastProbe   atomic.Int64

	// trajectory journal per instance (ADR 0006, card #1697); lazy.
	trajMu       sync.Mutex
	trajJournals map[string]*trajectory.Journal
	// trajectory drift counters (card #1699): surfaced in mmu_status.
	trajDrifts  atomic.Uint64
	trajDeduped atomic.Uint64
	trajHinted  atomic.Uint64 // drift events answered with trajectory_hints
	// trajectoryMMU is the optional MMU closure: epic target pinning
	// and drift pages (card #1699); nil = feature off. Errors are
	// swallowed by contract (degrade pattern, card MMU-2.1).
	trajMMU TrajectoryMMU

	memoryCfgs map[string]memory.Config
	// reflection journal config and per-instance store cache (card #853)
	reflectCfgs   map[string]reflection.Config
	reflectStores map[string]reflection.Store
	// history search config and per-instance store cache (card #867)
	histCfgs   map[string]history.Config
	histStores map[string]history.Store
	// repowise enables the optional change-risk digest in verify_review
	// (card #823); nil = feature off.
	repowise *config.RepowiseSection
	// board is the optional kanban board profile config (card #845);
	// nil = builtin default profile.
	board *config.BoardSection
	// mmuSearch serves the mmu_search translator (card MMU-5.2); nil =
	// feature off (tool answers not_configured).
	mmuSearch MMUSearchProvider
	// pageSink records MMU page accesses for fault detection
	// (ADR 0005, cards MMU-2.1/2.2); nil = feature off. Its errors are
	// swallowed by contract: the sink never breaks the tool path.
	pageSink PageAccessSink
	// mmuStatus serves the mmu_status report (card MMU-4.3); nil =
	// feature off (tool answers not_configured).
	mmuStatus MMUStatusProvider
}

// PageAccessSink records page accesses for the semantic MMU fault
// layer. Satisfied by *mmu.PageRegistry (structural interface keeps the
// tools package free of an mmu import). Implementations must be
// best-effort: instrument() logs and drops their errors.
type PageAccessSink interface {
	RecordPageAccess(ctx context.Context, sessionID, pageKey, state, tool string) error
}

// SetPageSink installs the optional MMU page access sink (card MMU-2.1).
func (r *Registry) SetPageSink(sink PageAccessSink) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pageSink = sink
}

// pageSinkFor returns the installed sink or nil.
func (r *Registry) pageSinkFor() PageAccessSink {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.pageSink
}

// PageSink returns the installed sink for tool handlers that map calls
// to page keys (card MMU-2.2). Nil = fault detection off.
func (r *Registry) PageSink() PageAccessSink {
	return r.pageSinkFor()
}

// TrajectoryMMU is the optional MMU closure of the trajectory operator
// (card #1699): pin the epic's target page, record drift pages.
// Satisfied by *mmu.PageRegistry (structural interface, card MMU-2.1
// pattern). Implementations must be best-effort: errors never alter the
// tool result.
type TrajectoryMMU interface {
	PinEpicTarget(ctx context.Context, sessionID, pageKey, tool string) error
	RecordDriftPage(ctx context.Context, sessionID, pageKey, tool string) error
}

// SetTrajectoryMMU installs the MMU closure (session field of Registry).
func (r *Registry) SetTrajectoryMMU(p TrajectoryMMU) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.trajMMU = p
}

func (r *Registry) trajectoryMMUFor() TrajectoryMMU {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.trajMMU
}

// observeTrajectoryPage pins/records a trajectory page best-effort:
// no MMU wired, no session, a broken sink — all degrade to a no-op.
func (r *Registry) observeTrajectoryPage(ctx context.Context, sessionID, pageKey, tool string, pin bool) {
	if sessionID == "" || pageKey == "" {
		return
	}
	m := r.trajectoryMMUFor()
	if m == nil {
		return
	}
	defer func() { _ = recover() }() //nolint:errcheck // a broken MMU must not take the tool path down
	var err error
	if pin {
		err = m.PinEpicTarget(ctx, sessionID, pageKey, tool)
	} else {
		err = m.RecordDriftPage(ctx, sessionID, pageKey, tool)
	}
	if err != nil && r.logger != nil {
		r.logger.LogAttrs(ctx, slog.LevelDebug, "trajectory mmu error", slog.String("page", pageKey), slog.Any("err", err))
	}
}

type ctxKey int

const sessionIDKey ctxKey = 1

// SessionIDFromContext returns the MCP session id instrument() attached
// to the call context, or "" outside a call.
func SessionIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(sessionIDKey).(string)
	return id
}

// observePageAccess records a page access best-effort: errors and
// panics of the sink must never alter the tool call result (degrade
// pattern, card MMU-2.1).
func (r *Registry) observePageAccess(ctx context.Context, sessionID, pageKey, state, tool string) {
	if sessionID == "" || pageKey == "" {
		return
	}
	sink := r.pageSinkFor()
	if sink == nil {
		return
	}
	defer func() { _ = recover() }() //nolint:errcheck // a broken sink must not take the tool path down
	if err := sink.RecordPageAccess(ctx, sessionID, pageKey, state, tool); err != nil && r.logger != nil {
		r.logger.LogAttrs(ctx, slog.LevelDebug, "mmu page sink error",
			slog.String("session", sessionID),
			slog.String("page", pageKey),
			slog.String("error", err.Error()),
		)
	}
}

func NewRegistry(server *mcp.Server, api *client.Client) *Registry {
	r := &Registry{server: server}
	r.apiPtr.Store(api)
	r.clients = map[string]*client.Client{"default": api}
	r.active = "default"
	r.reachable.Store(true)
	return r
}

func (r *Registry) SetLogger(l *slog.Logger) {
	r.logger = l
}

// SetRepowise installs the optional change-risk config (card #823).
func (r *Registry) SetRepowise(cfg *config.RepowiseSection) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.repowise = cfg
}

func (r *Registry) repowiseFor() *config.RepowiseSection {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.repowise
}

// SetBoard installs the optional kanban board profile config (card #845).
func (r *Registry) SetBoard(cfg *config.BoardSection) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.board = cfg
}

// boardProfile resolves the effective board profile: global config first,
// then a repo-local ./.viktor.json (board.profile) override, then the
// builtin default.
func (r *Registry) boardProfile() []string {
	r.mu.RLock()
	global := r.board
	r.mu.RUnlock()
	if repo, err := config.LoadRepoBoard("."); err == nil && repo != nil && len(repo.Profile) > 0 {
		return repo.Profile
	}
	return global.ProfileFor()
}

func (r *Registry) SetToolTimeout(d time.Duration) {
	r.toolTimeout = d
}

func (r *Registry) statsFor(name string) *toolStats {
	r.statsMu.Lock()
	defer r.statsMu.Unlock()
	if r.stats == nil {
		r.stats = map[string]*toolStats{}
	}
	st, ok := r.stats[name]
	if !ok {
		st = &toolStats{}
		r.stats[name] = st
	}
	return st
}

func (r *Registry) StatsSnapshot() []StatsRow {
	r.statsMu.Lock()
	defer r.statsMu.Unlock()
	names := make([]string, 0, len(r.stats))
	for name := range r.stats {
		names = append(names, name)
	}
	sort.Strings(names)
	rows := make([]StatsRow, 0, len(names))
	for _, name := range names {
		st := r.stats[name]
		rows = append(rows, StatsRow{
			Tool:     name,
			Calls:    st.calls.Load(),
			Failures: st.failures.Load(),
			TotalMS:  st.nanos.Load() / int64(time.Millisecond),
		})
	}
	return rows
}

func (r *Registry) DumpStats(l *slog.Logger) {
	if l == nil {
		return
	}
	rows := r.StatsSnapshot()
	for _, row := range rows {
		l.Info("tool stats",
			slog.String("tool", row.Tool),
			slog.Uint64("calls", row.Calls),
			slog.Uint64("failures", row.Failures),
			slog.Int64("total_ms", row.TotalMS),
		)
	}
}

func (r *Registry) SetInstances(clients map[string]*client.Client, active string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clients = clients
	r.active = active
	if c, ok := clients[active]; ok {
		r.apiPtr.Store(c)
	}
}

func (r *Registry) api() *client.Client {
	return r.apiPtr.Load()
}

func (r *Registry) clientFor(instance string) (*client.Client, error) {
	if instance == "" {
		return r.api(), nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.clients[instance]
	if !ok {
		return nil, fmt.Errorf("unknown instance %q", instance)
	}
	return c, nil
}

func (r *Registry) allClients() (string, map[string]*client.Client) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]*client.Client, len(r.clients))
	for k, v := range r.clients {
		out[k] = v
	}
	return r.active, out
}

func (r *Registry) switchTo(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.clients[name]
	if !ok {
		return fmt.Errorf("unknown instance %q", name)
	}
	r.active = name
	r.apiPtr.Store(c)
	return nil
}

func Add[In, Out any](r *Registry, name, description string, h mcp.ToolHandlerFor[In, Out]) {
	r.names = append(r.names, name)
	mcp.AddTool(r.server, &mcp.Tool{Name: name, Description: description}, instrument(r, name, h))
}

func instrument[In, Out any](r *Registry, name string, h mcp.ToolHandlerFor[In, Out]) mcp.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		if r.toolTimeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, r.toolTimeout)
			defer cancel()
		}
		start := time.Now()
		st := r.statsFor(name)
		st.calls.Add(1)
		// MMU fault-detection seam (card MMU-2.1): attach the MCP
		// session id to the call context so handlers can record page
		// accesses via r.PageSink() without an mcp dependency.
		if req != nil && req.Session != nil {
			if sid := req.Session.ID(); sid != "" {
				ctx = context.WithValue(ctx, sessionIDKey, sid)
			}
		}
		result, out, err := h(ctx, req, in)
		if err != nil && errors.Is(err, client.ErrUnreachable) {
			if _, isWrite := shadowWriteScope[name]; isWrite {
				result, out, err = handleUnreachable[In, Out](r, name, in, err)
			} else if shadowReadScope[name] && !r.probe(ctx) {
				result, out, err = serveMirror[Out](r, name, in)
			} else if !shadowReadScope[name] {
				result, out, err = handleUnreachable[In, Out](r, name, in, err)
			}
		} else if err == nil {
			// A call succeeded: update reachability; auto-sync on restore.
			r.noteReachable(ctx, true)
		}
		elapsed := time.Since(start)
		st.nanos.Add(int64(elapsed))
		status := "ok"
		if err != nil || (result != nil && result.IsError) {
			status = "error"
			st.failures.Add(1)
		}
		if r.logger != nil {
			attrs := []slog.Attr{
				slog.String("tool", name),
				slog.Int64("duration_ms", elapsed.Milliseconds()),
				slog.String("status", status),
			}
			if err != nil {
				attrs = append(attrs, slog.String("error", err.Error()))
			}
			r.logger.LogAttrs(ctx, slog.LevelInfo, "tool call", attrs...)
		}
		return result, out, err
	}
}

func (r *Registry) Names() []string {
	return append([]string(nil), r.names...)
}

func (r *Registry) RegisterAll() {
	registerToday(r)
	registerTask(r)
	registerProject(r)
	registerBatch(r)
	registerKanban(r)
	registerView(r)
	registerLabel(r)
	registerComment(r)
	registerSearch(r)
	registerInstance(r)
	registerConfig(r)
	registerShadow(r)
	registerCalendar(r)
	registerAssign(r)
	registerTeams(r)
	registerBots(r)
	registerMemory(r)
	registerReflection(r)
	registerHistory(r)
	registerFsm(r)
	registerWatchdog(r)
	registerVerifier(r)
}
