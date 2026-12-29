// Package agents is the node-agent cluster.Backend (ADR-0013, ADR-0016). Each machine's agent syncs
// with it: it records what the agent reports, and answers with what the machine should run, worked
// out from the store on every sync, so nothing about desired state lives only in memory. What
// agents report never decides a machine's owner, region, or a driver's isolation, and their words
// never reach a timeline.
package agents

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/catalog"
	"github.com/krishnanand20/einsora/controlplane/internal/cluster"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/output"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

type Options struct {
	// Region is the one region this backend serves: a machine in another is refused (rule 9).
	Region domain.Region
	// PollTimeout is how long a sync waits for a change before answering anyway.
	PollTimeout time.Duration
	// OfflineAfter is how long after its last sync a machine that isn't waiting in one counts as
	// offline.
	OfflineAfter time.Duration
	// LostAfter is how long a machine may stay offline before its running workloads fail: they
	// aren't running, and shouldn't hold quota or be accounted forever.
	LostAfter time.Duration
	// AllowSim accepts agents' sim driver, which runs nothing (development only).
	AllowSim bool
	// OutputMaxBytes is how much output each workload keeps; beyond it, its oldest output is
	// removed, and readers are told (ADR-0024).
	OutputMaxBytes int64
	// AuthorizeRemote rechecks durable credentials before cached remote inventory is used.
	// It is called outside the hub mutex. In-process agents use their local registration.
	AuthorizeRemote func(context.Context, uuid.UUID) error
}

const (
	defaultPollTimeout  = 20 * time.Second
	defaultOfflineAfter = 45 * time.Second
	defaultLostAfter    = 10 * time.Minute
	// DefaultOutputMaxBytes is the output each workload keeps unless EINSORA_OUTPUT_MAX_MIB says otherwise.
	DefaultOutputMaxBytes = 64 << 20
	// heartbeatEvery limits how often a machine's last-seen time is written, so syncs stay reads.
	heartbeatEvery = time.Minute
	// relayGrace is how long a machine's relay may be gone before its workloads count as cut off
	// (Reachable): an agent whose relay drops connects it again within a few seconds.
	relayGrace  = 20 * time.Second
	maxStatuses = 1000
	maxDrivers  = 16
)

// Offline is the reason a workload waits while its machine is offline.
const Offline = "its machine is offline; waiting for it to reconnect"

type Hub struct {
	store   store.Store
	catalog *catalog.Catalog
	opts    Options
	log     *slog.Logger
	now     func() time.Time
	started time.Time // machines reconnect in the first OfflineAfter; nothing is decided on their absence

	mu       sync.Mutex
	sessions map[uuid.UUID]*session
	relays   map[uuid.UUID]protocol.Relay // each remote machine's relay connection (ADR-0035)
	// relayGone is when a machine's relay ended, while it has none: how long its workloads have
	// been cut off (Reachable).
	relayGone map[uuid.UUID]time.Time
}

var (
	_ cluster.Backend      = (*Hub)(nil)
	_ cluster.Leader       = (*Hub)(nil)
	_ cluster.Reachability = (*Hub)(nil)
	_ cluster.Progress     = (*Hub)(nil)
)

// session is what the hub knows about one machine's agent since the hub started: runtime state,
// rebuilt from the agent's next sync after a restart.
type session struct {
	inventory     protocol.Inventory // validated
	hasInventory  bool
	statuses      map[uuid.UUID]protocol.Status
	starts        map[uuid.UUID]start // how far the workloads in progress have come (LastProgress)
	since         time.Time           // when the agent first synced since the hub started
	lastSync      time.Time
	heartbeatAt   time.Time
	polling       int    // syncs waiting right now
	generation    uint64 // bumped whenever the machine's desired state may have changed
	wake          chan struct{}
	statusesKnown bool // a sync has reported the agent's complete status
	// local means the agent runs in this process, on this machine: its workloads' sockets are
	// reachable here (ADR-0017). Remote machines' workloads are reached through their relay
	// (ADR-0035), never by the sockets they report.
	local bool
	// inventoryRefused means the last report didn't fit the machine: it isn't offered for placement.
	inventoryRefused bool
	refusedReport    *protocol.Inventory // the last refused report, logged once
	// applied is the generation the agent last finished applying. sent is each workload's attempt
	// and mode in the desired state last sent, and sentAt the generation that first sent them. A
	// status answers the store only for the attempt and mode it expects, once the agent has
	// applied them; until then it's stale (an old failure after a restart, an old "ready" after
	// a stop), and absence means nothing yet.
	applied uint64
	sent    map[uuid.UUID]instruction
	sentAt  map[uuid.UUID]uint64
}

// start is how far one attempt of a workload that isn't ready yet has come.
type start struct {
	attempt int64
	at      time.Time // when it last got further
	// steps is how far each step had come when it was last reported, by its fixed reason, so an agent's
	// own words are never kept. Only a step it hadn't been at, or more of one, counts, so a report that
	// goes back and forth between two isn't progress.
	steps map[string]int64
}

// follow updates how far the machine's starts have come from its latest statuses (ADR-0049). The first
// report of an attempt counts as progress. A download that starts over, as when its machine's Docker or
// agent restarts, counts again from there: how long that can go on is bounded by the controller. A start
// its agent doesn't mention, such as right after the agent restarted, keeps what it had for as long as
// the agent is told to run it, and one it wasn't told to run is ignored. Call with h.mu held.
func (s *session) follow(statuses map[uuid.UUID]protocol.Status, now time.Time) {
	starts := map[uuid.UUID]start{}
	for id, was := range s.starts {
		if _, reported := statuses[id]; !reported && s.sent[id] == (instruction{was.attempt, protocol.ModeRun}) {
			starts[id] = was
		}
	}
	for id, st := range statuses {
		if st.State != protocol.StateProgressing || s.sent[id] != (instruction{st.Attempt, protocol.ModeRun}) {
			continue
		}
		step := protocol.ProgressReason(st.Code)
		was, ok := s.starts[id]
		if !ok || was.attempt != st.Attempt {
			was = start{attempt: st.Attempt, at: now, steps: map[string]int64{step: st.Progress}}
		}
		if last, been := was.steps[step]; !been || st.Progress > last {
			was.at = now
		}
		was.steps[step] = st.Progress
		starts[id] = was
	}
	s.starts = starts
}

// LastProgress is when the agent last reported that ref's current attempt got further. Before its first
// report, that's when the hub started: what was reported to an earlier one isn't known.
func (h *Hub) LastProgress(ref cluster.Ref) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s, ok := h.sessions[ref.MachineID]; ok {
		if st, ok := s.starts[ref.ID]; ok && st.attempt == ref.Attempt {
			return st.at
		}
	}
	return h.started
}

// instruction is what a desired state told an agent to do with one workload.
type instruction struct {
	attempt int64
	mode    protocol.Mode
}

// modeFor is what the agent should do with a workload of kind in state: run it while it's admitted,
// remove it when it's being deleted, and otherwise park it, keeping its disk. An endpoint that isn't
// running keeps nothing, so it's removed, unless it restarts on its own and keeps its download
// meanwhile (keeps, Workload.KeepsDownload).
func modeFor(kind domain.WorkloadKind, state domain.State, keeps bool) protocol.Mode {
	switch {
	case state == domain.StateDeleting || state == domain.StateDeleted:
		return protocol.ModeRemove
	case state == domain.StateProvisioning || state == domain.StateRunning:
		return protocol.ModeRun
	case kind == domain.KindEndpoint && !keeps:
		return protocol.ModeRemove
	}
	return protocol.ModePark
}

func New(st store.Store, cat *catalog.Catalog, opts Options, log *slog.Logger, now func() time.Time) *Hub {
	if now == nil {
		now = time.Now
	}
	if opts.Region == "" {
		opts.Region = domain.RegionLocal
	}
	if opts.PollTimeout <= 0 {
		opts.PollTimeout = defaultPollTimeout
	}
	if opts.OfflineAfter <= 0 {
		opts.OfflineAfter = defaultOfflineAfter
	}
	if opts.LostAfter <= 0 {
		opts.LostAfter = defaultLostAfter
	}
	if opts.OutputMaxBytes <= 0 {
		opts.OutputMaxBytes = DefaultOutputMaxBytes
	}
	return &Hub{store: st, catalog: cat, opts: opts, log: log, now: now, started: now(), sessions: map[uuid.UUID]*session{},
		relays: map[uuid.UUID]protocol.Relay{}, relayGone: map[uuid.UUID]time.Time{}}
}

// Session times keep Go's monotonic clock reading (no .UTC(), which strips it), so a change of the
// wall clock can't make a machine look offline or lost. Only the stored LastSeenAt is UTC.

// starting reports whether machines may still be reconnecting after the hub started.
func (h *Hub) starting() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.startingLocked()
}

// startingLocked is starting, for callers holding h.mu.
func (h *Hub) startingLocked() bool { return h.now().Sub(h.started) < h.opts.OfflineAfter }

// Lead starts the reconnect window when the hub's controller starts leading its region: machines'
// agents sync only with a leader, so a standby that takes over late must not read their absence
// until then as their being lost (cluster.Leader).
func (h *Hub) Lead() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.started = h.now()
}

// Conn is the in-process connection for machine id's agent (Solo). Phase 2's HTTPS transport
// calls Sync the same way, with the machine taken from its client certificate.
func (h *Hub) Conn(id uuid.UUID) protocol.Conn { return localConn{h: h, id: id} }

type localConn struct {
	h  *Hub
	id uuid.UUID
}

func (c localConn) Sync(ctx context.Context, req protocol.SyncRequest) (protocol.SyncResponse, error) {
	return c.h.sync(ctx, c.id, req, true)
}

func (c localConn) Output(ctx context.Context, req protocol.OutputRequest) (protocol.OutputResponse, error) {
	return c.h.Output(ctx, c.id, req)
}

// Output keeps what machine id's agent sends of its workloads' output (ADR-0024). Output is
// accepted only for workloads placed on the machine, and stored under the workload's tenant from
// the store, never anything the agent says; it's the workload's own output, shown only to that
// tenant, and never reaches a timeline.
func (h *Hub) Output(ctx context.Context, id uuid.UUID, req protocol.OutputRequest) (protocol.OutputResponse, error) {
	if req.Version != protocol.Version {
		return protocol.OutputResponse{}, domain.Errorf(domain.CodeInvalid, "protocol version %d isn't supported; this control plane speaks %d", req.Version, protocol.Version)
	}
	if len(req.Chunks) > protocol.MaxOutputChunks {
		return protocol.OutputResponse{}, domain.Errorf(domain.CodeInvalid, "too many output chunks")
	}
	total := 0
	for _, c := range req.Chunks {
		total += len(c.Data)
		switch {
		case c.Stream != domain.StreamStdout && c.Stream != domain.StreamStderr:
			return protocol.OutputResponse{}, domain.Errorf(domain.CodeInvalid, "unknown output stream %q", c.Stream)
		case len(c.Data) > protocol.MaxOutputChunk || c.Offset < 0:
			return protocol.OutputResponse{}, domain.Errorf(domain.CodeInvalid, "output chunk too large, or at a negative offset")
		case c.Source == "" || len(c.Source) > 256 || !printable(c.Source):
			return protocol.OutputResponse{}, domain.Errorf(domain.CodeInvalid, "an output chunk needs a short, printable source")
		}
	}
	if total > protocol.MaxOutputRequest {
		return protocol.OutputResponse{}, domain.Errorf(domain.CodeInvalid, "output request too large")
	}
	now := h.now()
	var resp protocol.OutputResponse
	err := h.store.InTx(ctx, func(q store.Queries) error {
		m, err := q.MachineByID(ctx, id)
		if err != nil {
			return err
		}
		if m.Region != h.opts.Region {
			return domain.Errorf(domain.CodeForbidden, "machine %s is in region %s, not this control plane's %s", m.Name, m.Region, h.opts.Region)
		}
		ws, err := q.WorkloadsOnMachine(ctx, id)
		if err != nil {
			return err
		}
		mine := make(map[uuid.UUID]domain.Workload, len(ws))
		for _, w := range ws {
			mine[w.ID] = w
		}
		resp.Streams = make([]protocol.OutputCursor, 0, len(req.Chunks))
		for _, c := range req.Chunks {
			w, ok := mine[c.ID]
			if !ok {
				resp.Streams = append(resp.Streams, protocol.OutputCursor{ID: c.ID, Stream: c.Stream, Ignored: true})
				continue
			}
			next, err := output.Append(ctx, q, w, output.Piece{Stream: c.Stream, Source: c.Source, Restart: c.Restart,
				Offset: c.Offset, Data: c.Data, Discontinuity: c.Discontinuity}, h.opts.OutputMaxBytes, now)
			if err != nil {
				return err
			}
			resp.Streams = append(resp.Streams, protocol.OutputCursor{ID: c.ID, Stream: c.Stream, Source: c.Source, Next: next})
		}
		return nil
	})
	if err != nil {
		return protocol.OutputResponse{}, err
	}
	return resp, nil
}

func (h *Hub) session(id uuid.UUID) *session {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.sessions[id]
	if !ok {
		// Not 0, which a starting agent sends, nor a small number an agent from before a restart
		// might hold: its first sync is always answered at once.
		now := h.now()
		s = &session{statuses: map[uuid.UUID]protocol.Status{}, generation: uint64(now.UnixNano()), wake: make(chan struct{}), since: now}
		h.sessions[id] = s
	}
	return s
}

// Sync records machine id's report and answers with its desired state, waiting up to PollTimeout
// for a change when the agent is already up to date.
func (h *Hub) Sync(ctx context.Context, id uuid.UUID, req protocol.SyncRequest) (protocol.SyncResponse, error) {
	return h.sync(ctx, id, req, false)
}

// sync is Sync, from the agent in this process (local) or another machine's. A ready workload's
// token is kept, for the access proxy; its socket only from the local agent (ADR-0017): a remote
// agent's names a file on its own machine, which means nothing here, and its workloads are reached
// through its relay (ADR-0035).
func (h *Hub) sync(ctx context.Context, id uuid.UUID, req protocol.SyncRequest, local bool) (protocol.SyncResponse, error) {
	if req.Version != protocol.Version {
		return protocol.SyncResponse{}, domain.Errorf(domain.CodeInvalid, "protocol version %d isn't supported; this control plane speaks %d", req.Version, protocol.Version)
	}
	if len(req.Statuses) > maxStatuses {
		return protocol.SyncResponse{}, domain.Errorf(domain.CodeInvalid, "too many statuses")
	}
	var m domain.Machine
	if err := h.store.InTx(ctx, func(q store.Queries) error {
		var err error
		m, err = q.MachineByID(ctx, id)
		return err
	}); err != nil {
		return protocol.SyncResponse{}, err
	}
	if m.Region != h.opts.Region {
		return protocol.SyncResponse{}, domain.Errorf(domain.CodeForbidden, "machine %s is in region %s, not this control plane's %s", m.Name, m.Region, h.opts.Region)
	}
	s := h.session(id)
	now := h.now()

	statuses := map[uuid.UUID]protocol.Status{}
	for _, st := range req.Statuses {
		switch st.State {
		case protocol.StateProgressing, protocol.StateReady, protocol.StateStopped, protocol.StateFailed:
		default:
			st.State, st.Code = protocol.StateFailed, "" // an unknown state reads as a problem
		}
		if a := st.Access; a != nil {
			switch {
			case st.State != protocol.StateReady || len(a.Token) > 512:
				st.Access = nil
			case !local:
				st.Access = &protocol.Access{Token: a.Token}
			case !filepath.IsAbs(a.Socket) || filepath.Clean(a.Socket) != a.Socket || len(a.Socket) > protocol.MaxSocketPath:
				st.Access = nil
			}
		}
		statuses[st.ID] = st
	}
	h.mu.Lock()
	s.statuses, s.statusesKnown, s.lastSync, s.applied, s.local = statuses, true, now, req.Applied, local
	s.follow(statuses, now)
	h.mu.Unlock()

	if err := h.recordInventory(ctx, s, m, req.Inventory, now); err != nil {
		return protocol.SyncResponse{}, err
	}

	h.mu.Lock()
	gen, wake, has := s.generation, s.wake, s.hasInventory && !s.inventoryRefused
	reported := s.hasInventory || s.inventoryRefused // even a refused report means waiting, not asking again at once
	s.polling++
	h.mu.Unlock()
	if req.Generation == gen && reported {
		timer := time.NewTimer(h.opts.PollTimeout)
		select {
		case <-wake:
		case <-timer.C:
		case <-ctx.Done():
		}
		timer.Stop()
	}
	h.mu.Lock()
	s.polling--
	s.lastSync = h.now()
	gen = s.generation
	h.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return protocol.SyncResponse{}, err
	}
	desired, err := h.desired(ctx, m, statuses)
	if err != nil {
		return protocol.SyncResponse{}, err
	}
	h.mu.Lock()
	h.recordSent(s, gen, desired)
	h.mu.Unlock()
	return protocol.SyncResponse{Generation: gen, Workloads: desired, SendInventory: !has}, nil
}

// recordSent notes when each workload's attempt or mode was first sent. Call with h.mu held.
func (h *Hub) recordSent(s *session, gen uint64, desired []protocol.Desired) {
	if s.sent == nil {
		s.sent, s.sentAt = map[uuid.UUID]instruction{}, map[uuid.UUID]uint64{}
	}
	listed := map[uuid.UUID]bool{}
	for _, d := range desired {
		listed[d.ID] = true
		if in := (instruction{d.Attempt, d.Mode}); s.sent[d.ID] != in {
			s.sent[d.ID], s.sentAt[d.ID] = in, gen
		}
	}
	for id := range s.sent {
		if !listed[id] {
			delete(s.sent, id)
			delete(s.sentAt, id)
		}
	}
}

// recordInventory checks and stores a reported inventory, or writes a heartbeat now and then. A
// report that doesn't fit the machine is refused, and the machine isn't offered for placement until
// a good one arrives; it still gets its desired state, so stops and removals reach it.
func (h *Hub) recordInventory(ctx context.Context, s *session, m domain.Machine, inv *protocol.Inventory, now time.Time) error {
	h.mu.Lock()
	beat := s.hasInventory && now.Sub(s.heartbeatAt) >= heartbeatEvery
	h.mu.Unlock()
	if inv == nil && !beat {
		return nil
	}
	if inv != nil {
		checked, err := h.checkInventory(m, *inv)
		if err != nil {
			h.mu.Lock()
			repeat := s.refusedReport != nil && reflect.DeepEqual(*s.refusedReport, *inv)
			s.inventoryRefused, s.refusedReport = true, inv
			h.mu.Unlock()
			if !repeat {
				h.log.Warn("agent inventory refused; the machine isn't offered for placement until its report fits it",
					"machine", m.ID, "err", err)
			}
			return nil
		}
		m.OS, m.Arch, m.CPUs, m.MemoryMiB, m.Accelerators = checked.OS, checked.Arch, checked.CPUs, checked.MemoryMiB, checked.Accelerators
		inv = &checked
	}
	m.LastSeenAt = now.UTC()
	if err := h.store.InTx(ctx, func(q store.Queries) error { return q.UpdateMachineInventory(ctx, m) }); err != nil {
		return fmt.Errorf("record machine %s: %w", m.ID, err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s.heartbeatAt = now
	if inv != nil {
		s.inventory, s.hasInventory, s.inventoryRefused = *inv, true, false
	}
	return nil
}

// checkInventory validates what an agent reports and keeps only drivers the control plane knows.
func (h *Hub) checkInventory(m domain.Machine, inv protocol.Inventory) (protocol.Inventory, error) {
	m.OS, m.Arch, m.CPUs, m.MemoryMiB, m.Accelerators = inv.OS, inv.Arch, inv.CPUs, inv.MemoryMiB, inv.Accelerators
	if err := m.Validate(); err != nil {
		return inv, err
	}
	if inv.UsableCPUs < 0 || inv.UsableCPUs > inv.CPUs || inv.UsableMemoryMiB < 0 || inv.UsableMemoryMiB > inv.MemoryMiB ||
		len(inv.AgentVersion) > 64 || !printable(inv.AgentVersion) || len(inv.Drivers) > maxDrivers {
		return inv, domain.Errorf(domain.CodeInvalid, "machine %s: its inventory is out of range", m.Name)
	}
	// The accelerators must make sense for the machine: one Apple GPU, only on an Apple Silicon Mac,
	// with no more memory than the Mac has; NVIDIA and AMD GPUs only on Linux. Counts decide how many
	// workloads share nothing, so they're never taken on trust.
	apple := 0
	for _, a := range inv.Accelerators {
		switch a.Kind {
		case domain.AcceleratorApple:
			apple++
			if inv.OS != "darwin" || inv.Arch != "arm64" || a.Count != 1 || apple > 1 || a.MemoryMiB > inv.MemoryMiB {
				return inv, domain.Errorf(domain.CodeInvalid, "machine %s: its Apple GPU report doesn't fit the machine", m.Name)
			}
		case domain.AcceleratorNVIDIA, domain.AcceleratorAMD:
			if inv.OS != "linux" {
				return inv, domain.Errorf(domain.CodeInvalid, "machine %s: %s GPUs are supported on Linux only", m.Name, a.Kind)
			}
		case domain.AcceleratorCPU:
			return inv, domain.Errorf(domain.CodeInvalid, "machine %s: CPUs aren't reported as accelerators", m.Name)
		}
	}
	var drivers []protocol.Driver
	seen := map[string]bool{}
	for _, d := range inv.Drivers {
		spec, ok := domain.LookupDriver(d.Name)
		if !ok || seen[d.Name] || (d.Name == domain.DriverSim && !h.opts.AllowSim) || (spec.OS != "" && spec.OS != inv.OS) {
			h.log.Warn("agent driver ignored", "machine", m.ID, "driver", fmt.Sprintf("%.40q", d.Name))
			continue
		}
		seen[d.Name] = true
		var accelerators []domain.AcceleratorKind
		for _, a := range d.Accelerators {
			if slices.Contains(spec.Accelerators, a) && !slices.Contains(accelerators, a) {
				accelerators = append(accelerators, a)
			}
		}
		drivers = append(drivers, protocol.Driver{Name: d.Name, Accelerators: accelerators})
	}
	inv.Drivers = drivers
	return inv, nil
}

func printable(s string) bool {
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// desired is what machine m should be doing: every workload placed on it, by state. Placed and
// admitted ones run; deleting ones are removed; endpoints that stopped are removed (they keep
// nothing); everything else is parked, keeping its disk.
func (h *Hub) desired(ctx context.Context, m domain.Machine, has map[uuid.UUID]protocol.Status) ([]protocol.Desired, error) {
	var ws, left []domain.Workload
	if err := h.store.InTx(ctx, func(q store.Queries) error {
		var err error
		if ws, err = q.WorkloadsOnMachine(ctx, m.ID); err != nil {
			return err
		}
		left, err = leftBehind(ctx, q, m, ws, has)
		return err
	}); err != nil {
		return nil, err
	}
	out := make([]protocol.Desired, 0, len(ws)+len(left))
	for _, w := range left {
		out = append(out, protocol.Desired{ID: w.ID, Mode: protocol.ModeRemove, Attempt: w.Attempt, Kind: w.Kind, Driver: w.Driver})
	}
	for _, w := range ws {
		d := protocol.Desired{ID: w.ID, Mode: modeFor(w.Kind, w.State, w.KeepsDownload()), Attempt: w.Attempt, Kind: w.Kind, Driver: w.Driver,
			StrongIsolation: w.TenantID != m.TenantID}
		if err := h.describe(&d, w, m); err != nil && d.Mode == protocol.ModeRun {
			// Removed from the catalog since. An agent leaves a workload that's already running
			// alone, and refuses to start one it can't be told how to run; the controller decides
			// what happens next. Removing and parking need no description.
			h.log.Warn("workload can't be fully described to its agent", "workload", w.ID, "err", err)
		}
		out = append(out, d)
	}
	return out, nil
}

// maxLeftBehind bounds the lookups for one sync. A machine has few of these, if any; the rest wait for the
// next one.
const maxLeftBehind = 32

// leftBehind is the endpoints that m still has though the store placed them on another machine since:
// one that kept its download to restart (Workload.KeepsDownload), and restarted elsewhere. An agent never
// removes what it isn't told to, so it's told. Only an endpoint of the machine's own team that the store
// knows is somewhere else counts: anything else a machine has and the store doesn't list is kept.
func leftBehind(ctx context.Context, q store.Queries, m domain.Machine, placed []domain.Workload, has map[uuid.UUID]protocol.Status) ([]domain.Workload, error) {
	var out []domain.Workload
	looked := 0
	for id := range has {
		if slices.ContainsFunc(placed, func(w domain.Workload) bool { return w.ID == id }) {
			continue
		}
		if looked++; looked > maxLeftBehind {
			break
		}
		w, err := q.GetWorkloadHistory(ctx, m.TenantID, id)
		if domain.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if w.Kind == domain.KindEndpoint && w.MachineID != uuid.Nil && w.MachineID != m.ID {
			out = append(out, w)
		}
	}
	return out, nil
}

// describe fills in what the agent needs to run w on m: its placed class's size (first, so even a
// workload being removed says which GPUs it holds), and its image's runtime for that class's
// accelerator. A class that takes any model names the models of m's GPUs in it (ADR-0044).
func (h *Hub) describe(d *protocol.Desired, w domain.Workload, m domain.Machine) error {
	class := w.PlacedClass
	if class == "" {
		class = w.GPUClass
	}
	g, ok := h.catalog.GPUClass(class)
	if !ok {
		return fmt.Errorf("class %q isn't in the catalog", class)
	}
	d.Accelerator, d.VCPUs, d.MemoryMiB = g.Accelerator, g.VCPUsPerGPU*w.GPUCount, int64(g.MemoryGiBPerGPU)*1024*int64(w.GPUCount)
	if g.Accelerator != domain.AcceleratorCPU {
		d.Devices = w.GPUCount
		d.DeviceModels = slices.Clone(g.Models)
		if g.AnyModel {
			d.DeviceModels = h.catalog.ModelsFor(g.ID, m.Accelerators, m.Region)
		}
	}
	img, ok := h.catalog.Image(w.ImageID)
	if !ok {
		return fmt.Errorf("image %q isn't in the catalog", w.ImageID)
	}
	rt, ok := img.LaunchRuntime(g.Accelerator, w.Driver)
	if !ok {
		return fmt.Errorf("image %q has no runtime for %s", w.ImageID, g.Accelerator)
	}
	d.ImageID, d.DiskGiB = img.ID, img.RootDiskGiB
	d.Runtime = protocol.Runtime{Ref: rt.Ref, Server: rt.Server, ModelFormat: rt.ModelFormat}
	d.ModelURI, d.SSHPublicKey = w.Params[domain.ParamModelURI], w.Params[domain.ParamSSHPublicKey]
	return nil
}

// online reports whether s's agent is in a sync now or synced recently. Call with h.mu held.
func (h *Hub) online(s *session) bool {
	return s.polling > 0 || h.now().Sub(s.lastSync) < h.opts.OfflineAfter
}

// Capacity lists the machines connected now, with their devices per class, the CPUs and memory
// their agents let Einsora use, and their drivers. The controller places on them. Right after the
// hub starts, while machines in its region haven't all reconnected, it says it's settling, so a
// restart doesn't queue workloads for machines that are about to come back.
func (h *Hub) Capacity(ctx context.Context) (cluster.Capacity, error) {
	settling := false
	if h.starting() {
		var machines []domain.Machine
		if err := h.store.InTx(ctx, func(q store.Queries) error {
			var err error
			machines, err = q.MachinesInRegion(ctx, h.opts.Region)
			return err
		}); err != nil {
			return cluster.Capacity{}, err
		}
		h.mu.Lock()
		for _, m := range machines {
			if s, ok := h.sessions[m.ID]; !ok || !s.hasInventory {
				settling = true
			}
		}
		h.mu.Unlock()
	}
	h.mu.Lock()
	out := cluster.Capacity{Machines: []cluster.MachineCapacity{}, Settling: settling}
	remote := map[uuid.UUID]bool{}
	for id, s := range h.sessions {
		if !s.hasInventory || s.inventoryRefused || !h.online(s) {
			continue
		}
		mc := cluster.MachineCapacity{ID: id, Devices: h.catalog.DevicesOn(s.inventory.Accelerators, h.opts.Region),
			VCPUs: s.inventory.UsableCPUs, MemoryMiB: s.inventory.UsableMemoryMiB}
		for _, d := range s.inventory.Drivers {
			mc.Drivers = append(mc.Drivers, cluster.Driver{Name: d.Name, Accelerators: slices.Clone(d.Accelerators)})
		}
		out.Machines = append(out.Machines, mc)
		remote[id] = !s.local
	}
	h.mu.Unlock()
	if h.opts.AuthorizeRemote != nil {
		allowed := out.Machines[:0]
		for _, m := range out.Machines {
			if remote[m.ID] && h.opts.AuthorizeRemote(ctx, m.ID) != nil {
				continue
			}
			allowed = append(allowed, m)
		}
		out.Machines = allowed
	}
	slices.SortFunc(out.Machines, func(a, b cluster.MachineCapacity) int { return cmp.Compare(a.ID.String(), b.ID.String()) })
	return out, nil
}

// Run, Park, and Delete wake the machine's agent: its desired state comes from the store, which the
// controller has already changed.
func (h *Hub) Run(_ context.Context, s cluster.Spec) error { h.nudge(s.Workload.MachineID); return nil }
func (h *Hub) Park(_ context.Context, s cluster.Spec) error {
	h.nudge(s.Workload.MachineID)
	return nil
}
func (h *Hub) Delete(_ context.Context, ref cluster.Ref) error {
	h.nudge(ref.MachineID)
	return nil
}

func (h *Hub) nudge(id uuid.UUID) {
	if id == uuid.Nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if s, ok := h.sessions[id]; ok {
		s.generation++
		close(s.wake)
		s.wake = make(chan struct{})
	}
}

// Observe reports what the workload's agent last said, with reasons from a fixed vocabulary.
func (h *Hub) Observe(ctx context.Context, ref cluster.Ref) (cluster.Observed, string, error) {
	if ref.MachineID == uuid.Nil {
		return cluster.ObservedAbsent, "", nil // never placed on a machine
	}
	authorized := true
	if h.opts.AuthorizeRemote != nil {
		h.mu.Lock()
		current, exists := h.sessions[ref.MachineID]
		remote := exists && !current.local
		h.mu.Unlock()
		if remote {
			authorized = h.opts.AuthorizeRemote(ctx, ref.MachineID) == nil
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.sessions[ref.MachineID]
	if !ok || !s.statusesKnown || !h.online(s) || !authorized {
		offlineSince := h.started
		if ok && s.lastSync.After(offlineSince) {
			offlineSince = s.lastSync
		}
		switch away := h.now().Sub(offlineSince); {
		case !ok && h.startingLocked():
			return cluster.ObservedUnknown, "", nil // reconnecting after a restart: nothing to say yet
		case away > h.opts.LostAfter:
			return cluster.ObservedFailed, fmt.Sprintf("its machine has been offline for over %s", h.opts.LostAfter), nil
		}
		return cluster.ObservedUnknown, Offline, nil
	}
	// Only a report from after the agent applied what the store now expects answers it; anything
	// earlier, even no status at all, is still in progress.
	want := instruction{ref.Attempt, modeFor(ref.Kind, ref.State, false)} // only an endpoint that failed or waits keeps its download
	if g, sent := s.sentAt[ref.ID]; !sent || s.sent[ref.ID] != want || s.applied < g {
		return cluster.ObservedProgressing, "", nil
	}
	st, ok := s.statuses[ref.ID]
	if !ok {
		return cluster.ObservedAbsent, "", nil
	}
	if want.mode == protocol.ModeRun && st.Attempt != ref.Attempt {
		return cluster.ObservedProgressing, "", nil // about another attempt
	}
	switch st.State {
	case protocol.StateReady:
		return cluster.ObservedReady, "", nil
	case protocol.StateStopped:
		return cluster.ObservedStopped, "", nil
	case protocol.StateFailed:
		return cluster.ObservedFailed, protocol.FailureReason(st.Code), nil
	}
	if ref.State == domain.StateRunning {
		return cluster.ObservedProgressing, protocol.TroubleReason(st.Code), nil
	}
	return cluster.ObservedProgressing, protocol.ProgressReason(st.Code), nil
}

// Target is how the access proxy reaches workload id on machine, where the store placed it: the token
// its server expects, and how to connect to it, its Unix socket for the agent in this process
// (ADR-0017) or the machine's relay for another's (ADR-0035). Only that machine's agent answers,
// only for a workload it was told to run, while it's online and reports it ready, and, for a remote
// machine, while its relay is connected. The token is never stored or logged. A workload without one
// is a VM, whose server is its sshd: it's reached through SSH only (ADR-0046).
func (h *Hub) Target(machine, id uuid.UUID) (token string, dial func(context.Context) (net.Conn, error), ok bool) {
	token, dial, ok = h.reach(machine, id)
	if token == "" {
		return "", nil, false
	}
	return token, dial, ok
}

// SSH is how the access proxy connects to VM id's sshd on machine, where the store placed it: as
// Target, for a workload that has no token.
func (h *Hub) SSH(machine, id uuid.UUID) (dial func(context.Context) (net.Conn, error), ok bool) {
	token, dial, ok := h.reach(machine, id)
	if token != "" {
		return nil, false
	}
	return dial, ok
}

func (h *Hub) reach(machine, id uuid.UUID) (token string, dial func(context.Context) (net.Conn, error), ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, has := h.sessions[machine]
	if !has || !h.online(s) || s.sent[id].mode != protocol.ModeRun {
		return "", nil, false
	}
	st, has := s.statuses[id]
	if !has || st.State != protocol.StateReady || st.Access == nil {
		return "", nil, false
	}
	if s.local {
		socket := st.Access.Socket
		return st.Access.Token, func(ctx context.Context) (net.Conn, error) { return (&net.Dialer{}).DialContext(ctx, "unix", socket) }, true
	}
	r, has := h.liveRelay(machine)
	if !has {
		return "", nil, false
	}
	return st.Access.Token, func(ctx context.Context) (net.Conn, error) { return r.Dial(ctx, id) }, true
}

// liveRelay is machine's relay, if it has one that hasn't ended. Call with h.mu held.
func (h *Hub) liveRelay(machine uuid.UUID) (protocol.Relay, bool) {
	r, has := h.relays[machine]
	if !has {
		return nil, false
	}
	select {
	case <-r.Done():
		return nil, false
	default:
		return r, true
	}
}

// Reachable reports whether the access proxy can reach ref's workload, ready on another machine,
// through that machine's relay (cluster.Reachability). A relay gone for less than relayGrace still
// counts, as does one that hasn't connected since the agent or the hub started, for as long. Only a
// workload the machine was told to run and reports ready, with a way in, is tracked, and only while
// the machine is online: an offline machine's workloads are already waiting for it (Observe).
// Workloads of the agent in this process are never cut off, and nothing is said while machines
// reconnect after the hub starts.
func (h *Hub) Reachable(ref cluster.Ref) (reachable, tracked bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, has := h.sessions[ref.MachineID]
	if !has || s.local || h.startingLocked() || !h.online(s) || s.sent[ref.ID].mode != protocol.ModeRun {
		return false, false
	}
	if st, has := s.statuses[ref.ID]; !has || st.State != protocol.StateReady || st.Access == nil {
		return false, false
	}
	if _, has := h.relays[ref.MachineID]; has { // connected, or ended so lately that Relay hasn't noted it yet
		return true, true
	}
	gone := h.started
	for _, t := range []time.Time{s.since, h.relayGone[ref.MachineID]} {
		if t.After(gone) {
			gone = t
		}
	}
	return h.now().Sub(gone) < relayGrace, true
}

// Relay makes r machine's relay connection, replacing an earlier one, until it ends (ADR-0035). The
// agent listener calls it once the machine's certificate and registration are checked.
func (h *Hub) Relay(machine uuid.UUID, r protocol.Relay) {
	h.mu.Lock()
	old := h.relays[machine]
	h.relays[machine] = r
	delete(h.relayGone, machine)
	h.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	go func() {
		<-r.Done()
		h.mu.Lock()
		if h.relays[machine] == r {
			delete(h.relays, machine)
			h.relayGone[machine] = h.now()
		}
		h.mu.Unlock()
	}()
}

// RegisterLocal finds or creates the record of the control plane's own machine, owned by the tenant
// with slug owner, for the in-process agent (Solo). id is the machine's ID from an earlier start, or
// uuid.Nil the first time. A known machine is found by ID alone, so a new hostname is only a new
// label: registering it again as an empty machine would make its workloads look gone. Its owner
// and region never change (rule 9); a mismatch is refused. Phase 2 enrolment registers other
// machines.
func RegisterLocal(ctx context.Context, st store.Store, id uuid.UUID, owner, name, goos, goarch string, region domain.Region, now time.Time) (domain.Machine, error) {
	var m domain.Machine
	err := st.InTx(ctx, func(q store.Queries) error {
		t, err := q.TenantBySlug(ctx, owner)
		if err != nil {
			return err
		}
		if id != uuid.Nil {
			existing, err := q.MachineByID(ctx, id)
			switch {
			case err == nil && existing.TenantID != t.ID:
				return domain.Errorf(domain.CodeConflict, "this machine belongs to another tenant than %s (EINSORA_MACHINE_OWNER); a machine's owner can't change yet", owner)
			case err == nil && existing.Region != region:
				return domain.Errorf(domain.CodeConflict, "this machine is registered in region %s, not %s; a machine never moves region", existing.Region, region)
			case err == nil:
				if _, err := q.AgentCertificate(ctx, existing.TenantID, existing.ID); err == nil {
					return domain.Errorf(domain.CodeConflict, "this identity belongs to a network agent")
				} else if !domain.IsNotFound(err) {
					return err
				}
				m = existing
				return nil
			case !domain.IsNotFound(err):
				return err
			} // not in this database: registered below with the same ID
		} else {
			ms, err := q.ListMachines(ctx, t.ID)
			if err != nil {
				return err
			}
			for _, existing := range ms {
				if existing.Name == name {
					if existing.Region != region {
						return domain.Errorf(domain.CodeConflict, "machine %s is registered in region %s, not %s; a machine never moves region", name, existing.Region, region)
					}
					if _, err := q.AgentCertificate(ctx, existing.TenantID, existing.ID); err == nil {
						return domain.Errorf(domain.CodeConflict, "this machine name belongs to a network agent")
					} else if !domain.IsNotFound(err) {
						return err
					}
					m = existing
					return nil
				}
			}
			id = uuid.Must(uuid.NewV7())
		}
		m = domain.Machine{ID: id, TenantID: t.ID, Name: name, Region: region, OS: goos, Arch: goarch,
			Sharing: domain.SharingPrivate, CreatedAt: now.UTC()}
		if err := m.Validate(); err != nil {
			return err
		}
		return q.CreateMachine(ctx, m)
	})
	return m, err
}
