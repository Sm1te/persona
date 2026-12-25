package agy

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

type fakeIdleHost struct {
	mu              sync.Mutex
	agent           string
	id              string
	launcher        string
	ready           bool
	closed          bool
	localCompaction bool
	rows            map[string]proto.Session
	closeGen        map[string]uint64
}

func newFakeIdleHost(id string) *fakeIdleHost {
	return &fakeIdleHost{
		agent:           agyIdleAgentName,
		id:              id,
		launcher:        id,
		ready:           true,
		localCompaction: true,
		rows:            map[string]proto.Session{},
		closeGen:        map[string]uint64{},
	}
}

func (f *fakeIdleHost) Agent() string { return f.agent }
func (f *fakeIdleHost) ID() string    { return f.id }
func (f *fakeIdleHost) Row(id string) (proto.Session, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rows[id]
	return r, ok
}
func (f *fakeIdleHost) setRow(r proto.Session) {
	f.mu.Lock()
	f.rows[r.SessionID] = r
	f.mu.Unlock()
}
func (f *fakeIdleHost) HelloLauncher() string { return f.launcher }
func (f *fakeIdleHost) CloseGenOf(id string) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closeGen[id]
}
func (f *fakeIdleHost) Closed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}
func (f *fakeIdleHost) Ready() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ready
}
func (f *fakeIdleHost) LocalCompaction() bool { return f.localCompaction }

type fakeIdleCompaction struct {
	silent     bool
	done       chan struct{}
	checkpoint chan struct{}
	generation string
	mu         sync.Mutex
	err        error
}

func newFakeIdleCompaction(silent bool, gen string) *fakeIdleCompaction {
	return &fakeIdleCompaction{
		silent:     silent,
		done:       make(chan struct{}),
		checkpoint: make(chan struct{}),
		generation: gen,
	}
}

func (c *fakeIdleCompaction) Silent() bool                { return c.silent }
func (c *fakeIdleCompaction) Done() <-chan struct{}       { return c.done }
func (c *fakeIdleCompaction) Checkpoint() <-chan struct{} { return c.checkpoint }
func (c *fakeIdleCompaction) Generation() string          { return c.generation }
func (c *fakeIdleCompaction) Result() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}
func (c *fakeIdleCompaction) finish(err error) {
	c.mu.Lock()
	c.err = err
	c.mu.Unlock()
	close(c.done)
}

type fakeQuotaPermit struct {
	probe bool
}

func (p fakeQuotaPermit) IsProbe() bool { return p.probe }

type fakeQuotaGate struct {
	mu           sync.Mutex
	ready        bool
	retry        bool
	reserveOK    bool
	reserveProbe bool
	flushes      int
	finishes     []fakeQuotaFinish
}

type fakeQuotaFinish struct {
	id      string
	success bool
	quota   bool
	probe   bool
}

func (g *fakeQuotaGate) Flush() {
	g.mu.Lock()
	g.flushes++
	g.mu.Unlock()
}

func (g *fakeQuotaGate) Ready(string, proto.Session, time.Time) (bool, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ready, g.retry
}

func (g *fakeQuotaGate) Reserve(string, time.Time) (IdleQuotaPermit, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.reserveOK {
		return nil, false
	}
	return fakeQuotaPermit{probe: g.reserveProbe}, true
}

func (g *fakeQuotaGate) Finish(permit IdleQuotaPermit, id string, _ time.Time, success, quota bool) {
	g.mu.Lock()
	g.finishes = append(g.finishes, fakeQuotaFinish{
		id:      id,
		success: success,
		quota:   quota,
		probe:   permit != nil && permit.IsProbe(),
	})
	g.mu.Unlock()
}

type fakeCompactHost struct {
	mu               sync.Mutex
	policy           assistantwire.AgyIdleCompaction
	hardLimit        int
	quota            IdleQuotaGate
	assistants       map[string]bool
	managed          map[string]bool
	reloadPreparing  bool
	activeIx         map[string]bool
	guarded          map[string]bool
	revokedErr       map[string]error
	guests           map[string]bool
	persisted        map[string]IdlePersistedMarkers
	owners           map[string]IdleHost
	untrackedOwners  bool
	unlistedRuntimes map[string]bool
	snapshots        []IdleRuntimeSnapshot
	noRuntimes       bool
	activeCompact    map[string]IdleCompaction
	liveGen          map[string]uint64
	startFn          func(ctx context.Context, h IdleHost, id string, assistant, silent, onlyRunning bool) (IdleCompaction, error)
	tryWriteBusy     map[string]bool
	compactFailErr   error
}

func newFakeCompactHost() *fakeCompactHost {
	return &fakeCompactHost{
		policy: assistantwire.AgyIdleCompaction{
			Enabled:                true,
			IdleMinutes:            10,
			ContextTokens:          200_000,
			AssistantIdleMinutes:   10,
			AssistantContextTokens: 200_000,
		},
		assistants:       map[string]bool{},
		managed:          map[string]bool{},
		activeIx:         map[string]bool{},
		guarded:          map[string]bool{},
		revokedErr:       map[string]error{},
		guests:           map[string]bool{},
		persisted:        map[string]IdlePersistedMarkers{},
		owners:           map[string]IdleHost{},
		unlistedRuntimes: map[string]bool{},
		activeCompact:    map[string]IdleCompaction{},
		liveGen:          map[string]uint64{},
		tryWriteBusy:     map[string]bool{},
	}
}

func (h *fakeCompactHost) Policy() assistantwire.AgyIdleCompaction {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.policy.Normalize()
}

func (h *fakeCompactHost) HardLimit(row proto.Session) int {
	if row.ContextWindow > 0 {
		return int(row.ContextWindow)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hardLimit
}

func (h *fakeCompactHost) QuotaScope(rt IdleHost, row proto.Session) string {
	id, launcher := "", ""
	if rt != nil {
		id, launcher = rt.ID(), rt.HelloLauncher()
	}
	return IdleQuotaScope(row.Launcher, launcher, id, agyIdleAgentName, func(runtime, l string) string {
		return runtime + ":" + l
	})
}

func (h *fakeCompactHost) Quota() IdleQuotaGate {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.quota
}

func (h *fakeCompactHost) IsAssistant(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.assistants[id]
}

func (h *fakeCompactHost) IsManaged(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.managed[id]
}

func (h *fakeCompactHost) ReloadPreparing() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reloadPreparing
}

func (h *fakeCompactHost) HasActiveInteraction(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.activeIx[id]
}

func (h *fakeCompactHost) SessionGuarded(id, _ string, _ bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.guarded[id]
}

func (h *fakeCompactHost) RevokedGuestError(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.revokedErr[id]
}

func (h *fakeCompactHost) IsGuestSession(id, _ string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.guests[id]
}

func (h *fakeCompactHost) PersistedMarkers(id string) IdlePersistedMarkers {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.persisted[id]
}

func (h *fakeCompactHost) UpdatePersistedMarkers(id string, update IdleMarkerUpdate) {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := h.persisted[id]
	if update.ClearUncompactable() {
		m.hasUncompactable = false
		m.uncompactableRowAt = time.Time{}
	}
	if update.ClearCompacted() {
		m.hasCompacted = false
		m.compactedRowAt = time.Time{}
	}
	if at, ok := update.UncompactableRowAt(); ok {
		m = m.WithUncompactable(at)
	}
	if at, ok := update.CompactedRowAt(); ok {
		m = m.WithCompacted(at)
	}
	h.persisted[id] = m
}

func (h *fakeCompactHost) OwnerOf(id string) (IdleHost, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.untrackedOwners {
		return nil, false
	}
	return h.owners[id], true
}

func (h *fakeCompactHost) HasUnlistedRuntime(rt IdleHost) bool {
	if rt == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.unlistedRuntimes[rt.ID()]
}

func (h *fakeCompactHost) RuntimeSnapshots() ([]IdleRuntimeSnapshot, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.noRuntimes {
		return nil, false
	}
	out := make([]IdleRuntimeSnapshot, len(h.snapshots))
	copy(out, h.snapshots)
	return out, true
}

func (h *fakeCompactHost) ActiveCompaction(id string) IdleCompaction {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.activeCompact[id]
}

func (h *fakeCompactHost) OwnsLiveAtGen(rt IdleHost, id string, gen uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.owners[id] == rt && h.liveGen[id] == gen
}

func (h *fakeCompactHost) StartCompaction(ctx context.Context, rt IdleHost, id string, assistant, silent, onlyRunning bool) (IdleCompaction, error) {
	h.mu.Lock()
	fn := h.startFn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, rt, id, assistant, silent, onlyRunning)
	}
	c := newFakeIdleCompaction(silent, "gen-1")
	c.finish(nil)
	return c, nil
}

func (h *fakeCompactHost) TakeWrite(string) func() { return func() {} }
func (h *fakeCompactHost) TryTakeWrite(id string) (func(), bool) {
	h.mu.Lock()
	busy := h.tryWriteBusy[id]
	h.mu.Unlock()
	if busy {
		return nil, false
	}
	return func() {}, true
}
func (h *fakeCompactHost) TakeIdleWrite(id string) (func(), bool) { return h.TryTakeWrite(id) }
func (h *fakeCompactHost) CompactFailed(_ context.Context, detail string) error {
	if h.compactFailErr != nil {
		return h.compactFailErr
	}
	return errors.New("compact_failed: " + detail)
}
func (h *fakeCompactHost) Logf(string, ...any) {}

func TestIdleCompactorSlotCapAndConcurrency(t *testing.T) {
	var c IdleCompactor
	if got := c.MaxConcurrent(); got != DefaultIdleMaxConcurrent {
		t.Fatalf("default MaxConcurrent = %d, want %d", got, DefaultIdleMaxConcurrent)
	}
	for i := range DefaultIdleMaxConcurrent {
		if !c.TryAcquireSlot() {
			t.Fatalf("slot %d rejected below cap", i)
		}
	}
	if c.TryAcquireSlot() {
		t.Fatal("TryAcquireSlot exceeded default concurrency cap")
	}
	if got := c.InFlight(); got != DefaultIdleMaxConcurrent {
		t.Fatalf("InFlight = %d, want %d", got, DefaultIdleMaxConcurrent)
	}

	c.ReleaseSlot()
	if got := c.InFlight(); got != DefaultIdleMaxConcurrent-1 {
		t.Fatalf("InFlight after release = %d, want %d", got, DefaultIdleMaxConcurrent-1)
	}
	c.ReleaseSlot()
	c.ReleaseSlot() // extra release must clamp at 0
	if got := c.InFlight(); got != 0 {
		t.Fatalf("InFlight after extra release = %d, want 0", got)
	}

	c.SetMaxConcurrent(3)
	if got := c.MaxConcurrent(); got != 3 {
		t.Fatalf("MaxConcurrent(3) = %d, want 3", got)
	}
	c.SetMaxConcurrent(0)
	if got := c.MaxConcurrent(); got != DefaultIdleMaxConcurrent {
		t.Fatalf("MaxConcurrent(0) = %d, want default %d", got, DefaultIdleMaxConcurrent)
	}

	// Concurrent slot stress: in-flight count must never exceed the cap.
	c.SetMaxConcurrent(2)
	var peak atomic.Int32
	var cur atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				if c.TryAcquireSlot() {
					n := cur.Add(1)
					for {
						old := peak.Load()
						if n <= old || peak.CompareAndSwap(old, n) {
							break
						}
					}
					cur.Add(-1)
					c.ReleaseSlot()
				}
			}
		}()
	}
	wg.Wait()
	if p := peak.Load(); p > 2 {
		t.Fatalf("concurrent peak slots = %d, want <= 2", p)
	}
	if got := c.InFlight(); got != 0 {
		t.Fatalf("InFlight after stress = %d, want 0", got)
	}
}

func TestIdleCompactorRowAndSessionGuards(t *testing.T) {
	base := time.Date(2026, 11, 27, 13, 0, 0, 0, time.UTC)
	now := base.Add(15 * time.Minute)
	var c IdleCompactor
	host := newFakeCompactHost()
	rt := newFakeIdleHost("agy")
	managedID := "agy-11111111-2222-3333-4444-555555555555"
	unmanagedID := "agy-55555555-6666-7777-8888-999999999999"
	host.managed[managedID] = true
	host.owners[managedID] = rt
	host.owners[unmanagedID] = rt

	readyRow := func(id string) proto.Session {
		return proto.Session{
			SessionID: id, Status: proto.StatusDone, Rev: 1, ContextTokens: 250_000, UpdatedAt: base,
		}
	}

	cases := []struct {
		name  string
		setup func() (proto.Session, func())
	}{
		{"unmanaged session", func() (proto.Session, func()) { return readyRow(unmanagedID), nil }},
		{"working", func() (proto.Session, func()) {
			r := readyRow(managedID)
			r.Status = proto.StatusWorking
			return r, nil
		}},
		{"blocked", func() (proto.Session, func()) {
			r := readyRow(managedID)
			r.Status = proto.StatusBlocked
			return r, nil
		}},
		{"starting", func() (proto.Session, func()) { r := readyRow(managedID); r.Starting = true; return r, nil }},
		{"archived", func() (proto.Session, func()) { r := readyRow(managedID); r.Archived = true; return r, nil }},
		{"subagent", func() (proto.Session, func()) { r := readyRow(managedID); r.IsSubagent = true; return r, nil }},
		{"needs you state", func() (proto.Session, func()) { r := readyRow(managedID); r.State = proto.StateNeedsYou; return r, nil }},
		{"pending interactions on row", func() (proto.Session, func()) { r := readyRow(managedID); r.PendingInteractions = 1; return r, nil }},
		{"background working", func() (proto.Session, func()) { r := readyRow(managedID); r.BackgroundWorking = true; return r, nil }},
		{"background waiting", func() (proto.Session, func()) { r := readyRow(managedID); r.BackgroundWaiting = true; return r, nil }},
		{"background tasks list", func() (proto.Session, func()) {
			r := readyRow(managedID)
			r.Background = []proto.BackgroundTask{{ID: "bg1"}}
			return r, nil
		}},
		{"woke by task", func() (proto.Session, func()) { r := readyRow(managedID); r.WokeByTask = true; return r, nil }},
		{"loop active", func() (proto.Session, func()) {
			r := readyRow(managedID)
			r.Loop = &proto.LoopInfo{Prompt: "watch"}
			return r, nil
		}},
		{"running subagent", func() (proto.Session, func()) {
			r := readyRow(managedID)
			r.Subagents = []proto.Subagent{{ID: "s1", Running: true}}
			return r, nil
		}},
		{"running workflow", func() (proto.Session, func()) {
			r := readyRow(managedID)
			r.Workflows = []proto.Workflow{{TaskID: "w1", Running: true}}
			return r, nil
		}},
		{"queued messages", func() (proto.Session, func()) {
			r := readyRow(managedID)
			r.Queued = []string{"wait"}
			return r, nil
		}},
		{"active interaction", func() (proto.Session, func()) {
			host.activeIx[managedID] = true
			return readyRow(managedID), func() { delete(host.activeIx, managedID) }
		}},
		{"host guarded", func() (proto.Session, func()) {
			host.guarded[managedID] = true
			return readyRow(managedID), func() { delete(host.guarded, managedID) }
		}},
		{"active compaction", func() (proto.Session, func()) {
			host.activeCompact[managedID] = newFakeIdleCompaction(true, "")
			return readyRow(managedID), func() { delete(host.activeCompact, managedID) }
		}},
		{"reload preparing", func() (proto.Session, func()) {
			host.reloadPreparing = true
			return readyRow(managedID), func() { host.reloadPreparing = false }
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row, cleanup := tc.setup()
			if cleanup != nil {
				defer cleanup()
			}
			limits := c.Limits(host, host.Policy(), row.SessionID, false)
			if match := c.Ready(host, rt, row, limits, now, true); match.Threshold() != 0 {
				t.Fatalf("guard %q unexpectedly allowed compaction: %+v", tc.name, match)
			}
		})
	}

	// Clean session is ready once all guards clear.
	limits := c.Limits(host, host.Policy(), managedID, false)
	if match := c.Ready(host, rt, readyRow(managedID), limits, now, true); match.Threshold() != 200_000 {
		t.Fatalf("clean session match = %+v, want Threshold=200000", match)
	}
}

func TestIdleCompactorClockRollbackClampsSafeIdleSince(t *testing.T) {
	base := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	var c IdleCompactor
	host := newFakeCompactHost()
	rt := newFakeIdleHost("agy")
	s1 := "agy-clock-rollback-1"
	host.managed[s1] = true
	host.owners[s1] = rt

	// Simulate safeIdleSince ahead of wall clock (clock rolled back from +30m to +25m).
	c.mu.Lock()
	c.sessions = map[string]*idleSession{
		s1: {
			host:          rt,
			safeIdleSince: base.Add(30 * time.Minute),
			lastRowTime:   base,
			lastTokens:    240_000,
		},
	}
	c.mu.Unlock()

	now := base.Add(25 * time.Minute)
	row := proto.Session{SessionID: s1, Status: proto.StatusDone, Rev: 3, ContextTokens: 240_000, UpdatedAt: base}
	limits := c.Limits(host, host.Policy(), s1, false)
	if match := c.Ready(host, rt, row, limits, now, true); match.Threshold() != 0 {
		t.Fatalf("clock rollback fell back to older row.UpdatedAt and triggered instant compaction: %+v", match)
	}
	snap, ok := c.Snapshot(s1)
	if !ok || !snap.SafeIdleSince().Equal(now) {
		t.Fatalf("SafeIdleSince after rollback = (%v, %v), want %v", snap.SafeIdleSince(), ok, now)
	}
}

func TestIdleCompactorMaxAgeBoundsAndClockEdgeCases(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	var c IdleCompactor
	host := newFakeCompactHost()
	host.policy = assistantwire.AgyIdleCompaction{
		Enabled:                true,
		IdleMinutes:            10,
		ContextTokens:          150_000,
		AssistantIdleMinutes:   10,
		AssistantContextTokens: 150_000,
		MainCompactWindow:      400_000,
	}
	rt := newFakeIdleHost("agy")

	ids := []string{"recent", "exactMax", "justOver", "weekOld", "noStamp", "warmOld", "warmRecent", "future"}
	for _, id := range ids {
		host.managed[id] = true
		host.owners[id] = rt
	}
	host.assistants["recent"] = true
	host.assistants["weekOld"] = true
	host.assistants["warmOld"] = true
	host.assistants["warmRecent"] = true

	readyAt := func(row proto.Session, at time.Time, proactive bool) bool {
		limits := c.Limits(host, host.Policy(), row.SessionID, false)
		return c.Ready(host, rt, row, limits, at, proactive).Threshold() != 0
	}

	recentRow := proto.Session{SessionID: "recent", Status: proto.StatusDone, ContextTokens: 180_000, UpdatedAt: now.Add(-15 * time.Minute)}
	exactMaxRow := proto.Session{SessionID: "exactMax", Status: proto.StatusDone, ContextTokens: 180_000, UpdatedAt: now.Add(-24 * time.Hour)}
	justOverRow := proto.Session{SessionID: "justOver", Status: proto.StatusDone, ContextTokens: 180_000, UpdatedAt: now.Add(-24*time.Hour - time.Second)}
	weekOldRow := proto.Session{SessionID: "weekOld", Status: proto.StatusDone, ContextTokens: 220_000, UpdatedAt: now.Add(-170 * time.Hour)}
	noStampRow := proto.Session{SessionID: "noStamp", Status: proto.StatusDone, ContextTokens: 220_000}
	warmOldRow := proto.Session{SessionID: "warmOld", Status: proto.StatusDone, ContextTokens: 450_000, UpdatedAt: now.Add(-72 * time.Hour)}
	warmRecentRow := proto.Session{SessionID: "warmRecent", Status: proto.StatusDone, ContextTokens: 450_000, UpdatedAt: now.Add(-2 * time.Minute)}

	if !readyAt(recentRow, now, true) {
		t.Fatal("recent idle session (15m) should be eligible")
	}
	if !readyAt(exactMaxRow, now, true) {
		t.Fatal("session at exact 24h max idle age boundary should be eligible")
	}
	if readyAt(justOverRow, now, true) {
		t.Fatal("session past 24h max idle age (24h+1s) must be skipped by proactive sweep")
	}
	if readyAt(weekOldRow, now, true) {
		t.Fatal("multi-day-old dormant session (170h) must be skipped by proactive sweep")
	}
	if !readyAt(weekOldRow, now, false) {
		t.Fatal("pre-input compaction (proactive=false) must still allow resuming dormant session")
	}
	if readyAt(warmOldRow, now, true) {
		t.Fatal("72h-old assistant session over warm threshold must be skipped by both warm and idle branches")
	}
	if readyAt(noStampRow, now.Add(15*time.Minute), true) {
		t.Fatal("session with missing UpdatedAt must be skipped by proactive sweep")
	}
	if !readyAt(warmRecentRow, now, true) {
		t.Fatal("warm compaction regressed for recent assistant conversation over MainCompactWindow")
	}

	// Wall-clock rollback on a 72h-old dormant session must NOT turn it into a fresh idle session.
	c.mu.Lock()
	c.sessions["weekOld"] = &idleSession{
		host:          rt,
		safeIdleSince: now.Add(10 * time.Minute),
		lastRowTime:   weekOldRow.UpdatedAt,
		lastTokens:    220_000,
	}
	c.mu.Unlock()
	if readyAt(weekOldRow, now, true) {
		t.Fatal("dormant session became ready on clock rollback")
	}
	if readyAt(weekOldRow, now.Add(15*time.Minute), true) {
		t.Fatal("dormant session became proactively ready 15m after clock rollback")
	}

	// Future row.UpdatedAt (clock rolled back before UpdatedAt) must wait until clock catches up + IdleMinutes.
	futureAt := now.Add(5 * time.Minute)
	futureRow := proto.Session{SessionID: "future", Status: proto.StatusDone, ContextTokens: 200_000, UpdatedAt: futureAt}
	c.mu.Lock()
	c.sessions["future"] = &idleSession{
		host:          rt,
		safeIdleSince: now.Add(-20 * time.Minute),
		lastRowTime:   futureAt,
		lastTokens:    200_000,
	}
	c.mu.Unlock()
	if readyAt(futureRow, now, true) {
		t.Fatal("session with future UpdatedAt must not proactively compact before now reaches UpdatedAt")
	}
	if !readyAt(futureRow, futureAt.Add(10*time.Minute), true) {
		t.Fatal("session should compact once clock passes UpdatedAt + IdleMinutes")
	}

	// Max configurable IdleMinutes (1440m = 24h) retains a 1h grace window (24h..25h) and skips past 25h.
	host.policy = assistantwire.AgyIdleCompaction{
		Enabled:       true,
		IdleMinutes:   assistantwire.MaxAgyIdleAutoCompactMinutes,
		ContextTokens: 150_000,
	}
	host.managed["maxIdle"] = true
	host.owners["maxIdle"] = rt
	maxIdleRow := proto.Session{SessionID: "maxIdle", Status: proto.StatusDone, ContextTokens: 200_000, UpdatedAt: now}
	if readyAt(maxIdleRow, now.Add(24*time.Hour-time.Minute), true) {
		t.Fatal("IdleMinutes=1440 ready before 24h elapsed")
	}
	if !readyAt(maxIdleRow, now.Add(24*time.Hour), true) {
		t.Fatal("IdleMinutes=1440 should be ready at 24h")
	}
	if !readyAt(maxIdleRow, now.Add(24*time.Hour+30*time.Minute), true) {
		t.Fatal("IdleMinutes=1440 should remain eligible during its 1h grace window")
	}
	if !readyAt(maxIdleRow, now.Add(25*time.Hour), true) {
		t.Fatal("IdleMinutes=1440 should remain eligible at exact 25h upper boundary")
	}
	if readyAt(maxIdleRow, now.Add(25*time.Hour+time.Second), true) {
		t.Fatal("IdleMinutes=1440 must be skipped past its 25h upper boundary")
	}
}

func TestIdleCompactorPruneNilHostOrphanAndTOCTOUABAGuard(t *testing.T) {
	base := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	var c IdleCompactor
	host := newFakeCompactHost()
	h1 := newFakeIdleHost("agy")

	// Nil-host orphan entry in sessions is pruned cleanly when unowned.
	orphanID := "agy-orphan"
	c.mu.Lock()
	c.sessions = map[string]*idleSession{
		orphanID: {host: nil, attempted: true},
	}
	c.mu.Unlock()
	c.PruneStates(host, nil)
	if _, kept := c.Snapshot(orphanID); kept {
		t.Fatal("nil-host orphan entry was not pruned by PruneStates")
	}

	// Unlock/relock TOCTOU generation & pointer guard prevents deleting updated or ABA-recreated state.
	toctouID := "agy-toctou"
	orig := &idleSession{host: h1, gen: 1}
	c.mu.Lock()
	c.sessions[toctouID] = orig
	c.mu.Unlock()
	staleCand := idlePruneCandidate{id: toctouID, host: h1, state: orig, gen: orig.gen}

	// Same pointer mutated (gen bumped by MarkAttempt) must NOT be deleted by stale candidate.
	c.MarkAttempt(h1, toctouID, base, false)
	c.deleteCandidates([]idlePruneCandidate{staleCand})
	c.mu.Lock()
	afterGenBump := c.sessions[toctouID]
	c.mu.Unlock()
	if afterGenBump != orig || !afterGenBump.attempted {
		t.Fatalf("stale prune candidate deleted gen-bumped entry: %+v", afterGenBump)
	}

	// ABA pointer replacement with the same host and same gen=1 must NOT be deleted by stale candidate.
	recreated := &idleSession{host: h1, gen: 1, attempted: true}
	c.mu.Lock()
	c.sessions[toctouID] = recreated
	c.mu.Unlock()
	c.deleteCandidates([]idlePruneCandidate{staleCand})
	c.mu.Lock()
	afterABA := c.sessions[toctouID]
	c.mu.Unlock()
	if afterABA != recreated {
		t.Fatalf("stale prune candidate deleted ABA-replaced entry: %+v", afterABA)
	}

	// Exact pointer + gen match deletes cleanly.
	c.deleteCandidates([]idlePruneCandidate{{id: toctouID, host: h1, state: recreated, gen: recreated.gen}})
	if _, afterExact := c.Snapshot(toctouID); afterExact {
		t.Fatal("exact candidate failed to delete entry")
	}

	// Unlisted reconnecting runtime preserves its latched entry until listed.
	reconnID := "agy-reconn-session"
	hReconn := newFakeIdleHost("agy-reconn")
	hReconn.closed = true
	c.MarkAttempt(hReconn, reconnID, base, false)
	host.unlistedRuntimes["agy-reconn"] = true
	c.PruneStates(host, nil)
	if snap, ok := c.Snapshot(reconnID); !ok || !snap.Attempted() {
		t.Fatalf("PruneStates wiped latch while reconnecting runtime was unlisted: (%+v, %v)", snap, ok)
	}
	delete(host.unlistedRuntimes, "agy-reconn")
	c.PruneStates(host, nil)
	if _, ok := c.Snapshot(reconnID); ok {
		t.Fatal("PruneStates failed to drop unowned session once reconnecting runtime listed")
	}
}

func TestIdleCompactorRecordFailureAndSuccessStaleOwnerRollback(t *testing.T) {
	base := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	var c IdleCompactor
	host := newFakeCompactHost()
	h1 := newFakeIdleHost("agy")
	h2 := newFakeIdleHost("agy-alt")
	s1 := "agy-stale-owner"
	host.managed[s1] = true
	host.owners[s1] = h2 // h2 has already taken over ownership from h1

	limits := c.Limits(host, host.Policy(), s1, false)
	row := proto.Session{SessionID: s1, Status: proto.StatusDone, Rev: 5, ContextTokens: 240_000, UpdatedAt: base}

	// 1. Stale-owner failure after host takeover rolls back cleanly without cooldown.
	attempt := c.MarkAttempt(h1, s1, base, true)
	c.UpdateState(host, h2, row, true, limits, base)
	c.RecordFailure(host, h1, s1, base, attempt, false, false, base)
	snap, _ := c.Snapshot(s1)
	if snap.Host() != h2 || snap.Attempted() || !snap.LastAttempt().IsZero() || snap.AttemptToken() != 0 || snap.WarmAttempt() {
		t.Fatalf("stale-owner failure after host takeover did not roll back cleanly: %+v", snap)
	}

	// Late failure with older attemptToken is a strict no-op when newer owner has an active attempt.
	oldAttempt := c.MarkAttempt(h1, s1, base, true)
	tNew := base.Add(time.Minute)
	newAttempt := c.MarkAttempt(h2, s1, tNew, false)
	c.RecordFailure(host, h1, s1, tNew.Add(time.Second), oldAttempt, false, false, base)
	snap, _ = c.Snapshot(s1)
	if snap.Host() != h2 || !snap.Attempted() || !snap.LastAttempt().Equal(tNew) || snap.AttemptToken() != newAttempt.Token() || snap.WarmAttempt() {
		t.Fatalf("stale-owner late failure clobbered newer owner attempt: %+v", snap)
	}

	// 2. Stale-owner success after host takeover rolls back without persisting compacted watermark.
	c.mu.Lock()
	c.sessions[s1] = &idleSession{host: h1, gen: 1}
	c.mu.Unlock()
	attempt = c.MarkAttempt(h1, s1, base, true)
	c.UpdateState(host, h2, row, true, limits, base)
	c.RecordSuccess(host, h1, s1, attempt, base)
	snap, _ = c.Snapshot(s1)
	if snap.Host() != h2 || snap.Attempted() || !snap.LastAttempt().IsZero() || snap.AttemptToken() != 0 || snap.WarmAttempt() || !snap.CompactedRowAt().IsZero() {
		t.Fatalf("stale-owner success after host takeover left attempt latched: %+v", snap)
	}
	if host.PersistedMarkers(s1).hasCompacted {
		t.Fatal("stale-owner success persisted compactedRowAt")
	}

	// Late success with older attemptToken is a strict no-op when newer owner has an active attempt.
	oldAttempt = c.MarkAttempt(h1, s1, base, true)
	newAttempt = c.MarkAttempt(h2, s1, tNew, false)
	c.RecordSuccess(host, h1, s1, oldAttempt, base)
	snap, _ = c.Snapshot(s1)
	if snap.Host() != h2 || !snap.Attempted() || !snap.LastAttempt().Equal(tNew) || snap.AttemptToken() != newAttempt.Token() || snap.WarmAttempt() {
		t.Fatalf("stale-owner late success clobbered newer owner attempt: %+v", snap)
	}

	// Active owner h2 recording success clears attemptToken and persists compactedRowAt.
	afterWork := base.Add(10 * time.Minute)
	c.RecordSuccess(host, h2, s1, newAttempt, afterWork)
	snap, _ = c.Snapshot(s1)
	if snap.AttemptToken() != 0 || !snap.Attempted() || !snap.CompactedRowAt().Equal(afterWork) {
		t.Fatalf("active owner success state = %+v, want attemptToken=0 attempted=true compactedRowAt=%v", snap, afterWork)
	}
	if m := host.PersistedMarkers(s1); !m.hasCompacted || !m.compactedRowAt.Equal(afterWork) {
		t.Fatalf("persisted markers = %+v, want hasCompacted=true compactedRowAt=%v", m, afterWork)
	}
}

func TestIdleCompactorWatermarksBackoffAndUncompactableLifecycle(t *testing.T) {
	base := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	var c IdleCompactor
	host := newFakeCompactHost()
	host.policy = assistantwire.AgyIdleCompaction{
		Enabled:       true,
		IdleMinutes:   1,
		ContextTokens: 200_000,
	}
	rt := newFakeIdleHost("agy")
	id := "agy-lifecycle"
	host.managed[id] = true
	host.owners[id] = rt

	limits := c.Limits(host, host.Policy(), id, false)
	row := proto.Session{SessionID: id, Status: proto.StatusDone, Rev: 1, ContextTokens: 250_000, UpdatedAt: base}

	// Transient failures follow exponential backoff (5m, 10m, 20m) and reset on newer row activity.
	attemptAt := base.Add(time.Minute)
	for i, wait := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute} {
		a := c.MarkAttempt(rt, id, attemptAt, false)
		c.RecordFailure(host, rt, id, attemptAt, a, false, false, base)
		if match := c.Ready(host, rt, row, limits, attemptAt.Add(wait-time.Second), true); match.Threshold() != 0 {
			t.Fatalf("failure %d ready before backoff %s elapsed", i+1, wait)
		}
		attemptAt = attemptAt.Add(wait)
		if match := c.Ready(host, rt, row, limits, attemptAt, true); match.Threshold() == 0 {
			t.Fatalf("failure %d not ready at backoff %s", i+1, wait)
		}
	}

	// New activity resets backoff immediately once idle again.
	active := attemptAt.Add(time.Minute)
	row.Rev, row.UpdatedAt = 2, active
	c.UpdateState(host, rt, row, true, limits, active)
	if snap, _ := c.Snapshot(id); snap.Failures() != 0 || !snap.LastAttempt().IsZero() {
		t.Fatalf("activity did not reset failure backoff: %+v", snap)
	}

	// Permanent unreadable failure latches and persists uncompactable; skips even past 24h.
	a := c.MarkAttempt(rt, id, active.Add(time.Minute), false)
	c.RecordFailure(host, rt, id, active.Add(time.Minute), a, true, false, active)
	if m := host.PersistedMarkers(id); !m.hasUncompactable || !m.uncompactableRowAt.Equal(active) {
		t.Fatalf("persisted uncompactable = %+v, want at %v", m, active)
	}
	if match := c.Ready(host, rt, row, limits, active.Add(24*time.Hour), true); match.Threshold() != 0 {
		t.Fatal("uncompactable session remained ready")
	}

	// Advancing UpdatedAt clears uncompactable and its persisted marker.
	moved := active.Add(25 * time.Hour)
	row.Rev, row.UpdatedAt = 3, moved
	c.UpdateState(host, rt, row, true, limits, moved)
	if host.PersistedMarkers(id).hasUncompactable {
		t.Fatal("persisted uncompactable not cleared after UpdatedAt advanced")
	}

	// Compacted watermark survives <=5s post-compact settlement and clears past >5s or on StatusWorking.
	a = c.MarkAttempt(rt, id, moved.Add(time.Minute), false)
	c.RecordSuccess(host, rt, id, a, moved)
	trailing := row
	trailing.UpdatedAt = moved.Add(5 * time.Second)
	c.UpdateState(host, rt, trailing, true, limits, moved.Add(10*time.Minute))
	if snap, _ := c.Snapshot(id); !snap.Attempted() {
		t.Fatal("trailing <=5s timestamp cleared compacted latch")
	}
	newer := row
	newer.UpdatedAt = moved.Add(6 * time.Second)
	c.UpdateState(host, rt, newer, true, limits, moved.Add(10*time.Minute))
	if snap, _ := c.Snapshot(id); snap.Attempted() || host.PersistedMarkers(id).hasCompacted {
		t.Fatalf("activity >5s past compacted watermark did not clear latch/persisted marker: %+v", snap)
	}

	// Quota failure defers to account cooldown without incrementing per-session failure counter.
	qg := &fakeQuotaGate{ready: true, reserveOK: true, reserveProbe: false}
	host.quota = qg
	a = c.MarkAttempt(rt, id, moved.Add(11*time.Minute), false)
	c.RecordFailure(host, rt, id, moved.Add(11*time.Minute), a, false, true, newer.UpdatedAt)
	if snap, _ := c.Snapshot(id); snap.Failures() != 0 || !snap.LastAttempt().IsZero() {
		t.Fatalf("quota failure incremented session backoff instead of deferring to quota gate: %+v", snap)
	}
	if len(qg.finishes) != 1 || !qg.finishes[0].quota || qg.finishes[0].success {
		t.Fatalf("quota gate finishes = %+v, want 1 quota failure", qg.finishes)
	}
}

func TestIdleCompactorLimitsMainLeadsOnlyAndExplicitCompactCloseGenGuard(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	var c IdleCompactor
	host := newFakeCompactHost()
	rt := newFakeIdleHost("agy")
	mainID, sideID, taskID := "agy-main", "agy-side", "agy-task"
	for _, id := range []string{mainID, sideID, taskID} {
		host.managed[id] = true
		host.owners[id] = rt
	}
	host.assistants[mainID] = true
	host.assistants[sideID] = true
	host.policy = assistantwire.AgyIdleCompaction{
		Enabled:                true,
		IdleMinutes:            10,
		ContextTokens:          200_000,
		AssistantIdleMinutes:   10,
		AssistantContextTokens: 200_000,
		AssistantMainLeadsOnly: true,
		MainCompactWindow:      400_000,
		MainCompactSessions:    []string{mainID},
	}

	// Side assistant chat skips long-idle backstop proactively, but keeps warm & pre-input triggers.
	sideLimits := c.Limits(host, host.Policy(), sideID, false)
	if !sideLimits.skipIdleBackstop || sideLimits.warmTokens != 400_000 {
		t.Fatalf("side limits = %+v, want skipIdleBackstop=true warmTokens=400000", sideLimits)
	}
	sideRow := proto.Session{SessionID: sideID, Status: proto.StatusDone, ContextTokens: 250_000, UpdatedAt: base}
	if match := c.Ready(host, rt, sideRow, sideLimits, base.Add(15*time.Minute), true); match.Threshold() != 0 {
		t.Fatalf("main-leads-only failed to skip proactive idle backstop for side chat: %+v", match)
	}
	if match := c.Ready(host, rt, sideRow, sideLimits, base.Add(15*time.Minute), false); match.Threshold() == 0 {
		t.Fatal("pre-input compaction must still work for side chat under main-leads-only")
	}
	mainLimits := c.Limits(host, host.Policy(), mainID, false)
	if mainLimits.skipIdleBackstop {
		t.Fatal("main session must not skip idle backstop")
	}

	// Explicit CompactIdleTask enforces closeGen / gen liveness before and after compaction.
	c.SetClock(func() time.Time { return base })
	taskRow := proto.Session{
		SessionID: taskID, Status: proto.StatusIdle, Rev: 1, UpdatedAt: base,
		ContextTokens: 90_000, ContextWindow: 100_000,
		Capabilities: &proto.SessionCapabilities{Send: true, IdleCompactIfFull: true},
	}
	rt.setRow(taskRow)
	rt.closeGen[taskID] = 7
	host.liveGen[taskID] = 3

	// Mismatched closeGen must be rejected before starting compaction.
	if _, err := c.CompactIdleTask(context.Background(), host, rt, taskID, 3, 6); err == nil {
		t.Fatal("CompactIdleTask accepted stale closeGen")
	}

	// If closeGen advances during compaction, CompactIdleTask fails closed and releases slot.
	host.startFn = func(_ context.Context, _ IdleHost, id string, _, silent, onlyRunning bool) (IdleCompaction, error) {
		if !silent || !onlyRunning {
			t.Fatalf("explicit start flags silent=%v onlyRunning=%v, want true/true", silent, onlyRunning)
		}
		rt.mu.Lock()
		rt.closeGen[id] = 8
		rt.mu.Unlock()
		comp := newFakeIdleCompaction(true, "gen-close")
		comp.finish(nil)
		return comp, nil
	}
	if _, err := c.CompactIdleTask(context.Background(), host, rt, taskID, 3, 7); err == nil {
		t.Fatal("CompactIdleTask succeeded after closeGen changed during compaction")
	}
	if got := c.InFlight(); got != 0 {
		t.Fatalf("InFlight after failed explicit compact = %d, want 0", got)
	}

	// Matching closeGen + gen succeeds and returns compaction generation.
	rt.closeGen[taskID] = 8
	// Reset latch by advancing row time past 5s settlement grace so explicit retry is eligible.
	taskRow.Rev = 2
	taskRow.UpdatedAt = base.Add(10 * time.Second)
	rt.setRow(taskRow)
	c.SetClock(func() time.Time { return base.Add(10 * time.Second) })
	host.startFn = func(_ context.Context, _ IdleHost, _ string, _, _, _ bool) (IdleCompaction, error) {
		comp := newFakeIdleCompaction(true, "gen-ok")
		comp.finish(nil)
		return comp, nil
	}
	gen, err := c.CompactIdleTask(context.Background(), host, rt, taskID, 3, 8)
	if err != nil || gen != "gen-ok" {
		t.Fatalf("CompactIdleTask = (%q, %v), want (gen-ok, nil)", gen, err)
	}
	if got := c.InFlight(); got != 0 {
		t.Fatalf("InFlight after successful explicit compact = %d, want 0", got)
	}
}

func TestIdleCompactorSweepCapsAndReleasesSlots(t *testing.T) {
	base := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	now := base.Add(15 * time.Minute)
	var c IdleCompactor
	c.SetClock(func() time.Time { return now })
	host := newFakeCompactHost()
	rt := newFakeIdleHost("agy")

	ids := []string{"s1", "s2", "s3", "s4"}
	started := make(chan *fakeIdleCompaction, len(ids))
	for _, id := range ids {
		row := proto.Session{SessionID: id, Status: proto.StatusDone, Rev: 1, ContextTokens: 250_000, UpdatedAt: base}
		host.managed[id] = true
		host.owners[id] = rt
		rt.setRow(row)
		host.snapshots = append(host.snapshots, NewIdleRuntimeSnapshot(rt, row))
	}
	host.startFn = func(_ context.Context, _ IdleHost, id string, _, _, _ bool) (IdleCompaction, error) {
		comp := newFakeIdleCompaction(true, "g-"+id)
		started <- comp
		return comp, nil
	}

	c.Sweep(context.Background(), host, now)
	var running []*fakeIdleCompaction
	for range DefaultIdleMaxConcurrent {
		select {
		case comp := <-started:
			running = append(running, comp)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %d compactions to start", DefaultIdleMaxConcurrent)
		}
	}
	if got := c.InFlight(); got != DefaultIdleMaxConcurrent {
		t.Fatalf("InFlight during sweep = %d, want %d", got, DefaultIdleMaxConcurrent)
	}

	// Finish running compactions with transient unreadable error on first, success on second; slots must drain to 0.
	running[0].finish(&rpc.Error{Code: "failed", Message: "Failed to read session"})
	running[1].finish(nil)

	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for c.InFlight() != 0 {
		select {
		case <-timeout.C:
			t.Fatalf("slots did not drain to 0, still %d", c.InFlight())
		case <-tick.C:
		}
	}
}
