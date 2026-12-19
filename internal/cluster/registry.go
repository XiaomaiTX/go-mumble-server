package cluster

import (
	"errors"
	"sync"
	"time"
)

var (
	ErrInvalidSession = errors.New("invalid session reference")
	ErrEdgeNotFound   = errors.New("edge is not registered")
	ErrSessionBound   = errors.New("session id is already bound")
	ErrStaleSession   = errors.New("stale session generation")
	ErrInvalidState   = errors.New("invalid session lifecycle transition")
)

type entry struct {
	transition  sync.Mutex
	ref         SessionRef
	edge        EdgeID
	state       SessionState
	announced   bool
	activeSince time.Time
}

type SessionSnapshot struct {
	Ref         SessionRef
	Edge        EdgeID
	State       SessionState
	Announced   bool
	ActiveSince time.Time
}

// Registry is the authoritative location and lifecycle index for live sessions.
// No transport or connection pointer is stored here.
type Registry struct {
	mu       sync.RWMutex
	edges    map[EdgeID]uint64
	sessions map[uint32]*entry
}

func NewRegistry() *Registry {
	return &Registry{edges: make(map[EdgeID]uint64), sessions: make(map[uint32]*entry)}
}

// RegisterEdge records an edge instance. generation is process-local today and
// reserves the stale-instance check needed by the future network protocol.
func (r *Registry) RegisterEdge(id EdgeID, generation uint64) error {
	if id == "" || generation == 0 {
		return ErrEdgeNotFound
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if current, ok := r.edges[id]; ok && current != generation {
		return ErrSessionBound
	}
	r.edges[id] = generation
	return nil
}

// EdgeRegistered reports whether an edge with this ID is currently registered.
// Read-only composition introspection; it changes no lifecycle state.
func (r *Registry) EdgeRegistered(id EdgeID) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.edges[id]
	return ok
}

// EdgeGeneration returns the currently registered incarnation of an edge.
func (r *Registry) EdgeGeneration(id EdgeID) (uint64, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	g, ok := r.edges[id]
	return g, ok
}

// SessionsForEdge returns only sessions owned by the exact edge incarnation.
// Callers use the generation check to ensure a delayed disconnect from an old
// socket cannot clean up sessions belonging to a replacement connection.
func (r *Registry) SessionsForEdge(instance EdgeInstanceRef) []SessionRef {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if current, ok := r.edges[instance.EdgeID]; !ok || current != instance.Generation {
		return nil
	}
	refs := make([]SessionRef, 0)
	for _, e := range r.sessions {
		if e.edge == instance.EdgeID {
			refs = append(refs, e.ref)
		}
	}
	return refs
}

func (r *Registry) Bind(ref SessionRef, edge EdgeID) error {
	if !ref.Valid() {
		return ErrInvalidSession
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.edges[edge]; !ok {
		return ErrEdgeNotFound
	}
	if old := r.sessions[ref.SessionID]; old != nil {
		if old.ref == ref && old.edge == edge {
			return nil
		}
		return ErrSessionBound
	}
	r.sessions[ref.SessionID] = &entry{ref: ref, edge: edge, state: StateSyncing}
	return nil
}

func (r *Registry) Snapshot(ref SessionRef) (SessionSnapshot, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e := r.sessions[ref.SessionID]
	if e == nil || e.ref != ref {
		return SessionSnapshot{}, false
	}
	return snapshot(e), true
}

func (r *Registry) Ref(sessionID uint32) (SessionRef, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e := r.sessions[sessionID]
	if e == nil {
		return SessionRef{}, false
	}
	return e.ref, true
}

func (r *Registry) Active(ref SessionRef) bool {
	s, ok := r.Snapshot(ref)
	return ok && s.State == StateActive
}

func (r *Registry) transition(ref SessionRef) (*entry, error) {
	r.mu.RLock()
	e := r.sessions[ref.SessionID]
	r.mu.RUnlock()
	if e == nil || e.ref != ref {
		return nil, ErrStaleSession
	}
	e.transition.Lock()
	return e, nil
}

// withTransition 将操作与指定 generation 的生命周期迁移串行化。
func (r *Registry) withTransition(ref SessionRef, fn func(SessionSnapshot) error) error {
	e, err := r.transition(ref)
	if err != nil {
		return err
	}
	defer e.transition.Unlock()
	r.mu.RLock()
	current := r.sessions[ref.SessionID]
	if current != e || e.ref != ref {
		r.mu.RUnlock()
		return ErrStaleSession
	}
	snap := snapshot(e)
	r.mu.RUnlock()
	return fn(snap)
}

// WithSession 将异步业务结果与同一代会话的关闭串行化。回调不得关闭本会话。
func (r *Registry) WithSession(ref SessionRef, fn func() error) error {
	return r.withTransition(ref, func(s SessionSnapshot) error {
		if s.State != StateSyncing && s.State != StateActive {
			return ErrInvalidState
		}
		return fn()
	})
}

// TryWithActiveSession applies a best-effort observation only to the exact
// current owner and session. It never waits for a sync or teardown transition;
// in particular a telemetry frame must not block the Edge's flush receipt.
// The callback must not perform network I/O or a lifecycle transition.
func (r *Registry) TryWithActiveSession(ref SessionRef, owner EdgeInstanceRef, use func()) {
	r.mu.RLock()
	e := r.sessions[ref.SessionID]
	r.mu.RUnlock()
	if e == nil || e.ref != ref || !e.transition.TryLock() {
		return
	}
	defer e.transition.Unlock()
	r.mu.RLock()
	generation, owned := r.edges[owner.EdgeID]
	valid := r.sessions[ref.SessionID] == e && e.edge == owner.EdgeID && e.state == StateActive && owned && generation == owner.Generation
	r.mu.RUnlock()
	if valid {
		use()
	}
}

func (r *Registry) CommitActive(ref SessionRef) error {
	return r.CommitActiveAndAnnounce(ref, nil)
}

// CommitActiveAndAnnounce 将激活、加入广播和关闭串行化；回调不得关闭本会话。
func (r *Registry) CommitActiveAndAnnounce(ref SessionRef, announce func()) error {
	e, err := r.transition(ref)
	if err != nil {
		return err
	}
	defer e.transition.Unlock()
	if err := r.commitActive(ref); err != nil {
		return err
	}
	if announce != nil {
		announce()
		r.mu.Lock()
		e.announced = true
		r.mu.Unlock()
	}
	return nil
}

func (r *Registry) commitActive(ref SessionRef) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.sessions[ref.SessionID]
	if e == nil || e.ref != ref {
		return ErrStaleSession
	}
	if e.state != StateSyncing {
		return ErrInvalidState
	}
	e.state = StateActive
	e.activeSince = time.Now()
	return nil
}

func (r *Registry) BeginClose(ref SessionRef) (SessionSnapshot, error) {
	return r.BeginCloseAndNotify(ref, nil)
}

// BeginCloseAndNotify 让关闭广播与同一 generation 的解绑串行化。
// notify 不得再次关闭或解绑本会话。
func (r *Registry) BeginCloseAndNotify(ref SessionRef, notify func(SessionSnapshot)) (SessionSnapshot, error) {
	e0, err := r.transition(ref)
	if err != nil {
		return SessionSnapshot{}, err
	}
	defer e0.transition.Unlock()
	snap, err := r.beginClose(ref)
	if err == nil && notify != nil {
		notify(snap)
	}
	return snap, err
}

func (r *Registry) beginClose(ref SessionRef) (SessionSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.sessions[ref.SessionID]
	if e == nil || e.ref != ref {
		return SessionSnapshot{}, ErrStaleSession
	}
	if e.state == StateClosing || e.state == StateClosed {
		s := snapshot(e)
		s.Announced = false
		return s, nil
	}
	if e.state != StateSyncing && e.state != StateActive {
		return SessionSnapshot{}, ErrInvalidState
	}
	e.state = StateClosing
	return snapshot(e), nil
}

func (r *Registry) Unbind(ref SessionRef) error {
	e, err := r.transition(ref)
	if err != nil {
		return err
	}
	defer e.transition.Unlock()
	return r.unbind(ref)
}

func (r *Registry) unbind(ref SessionRef) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.sessions[ref.SessionID]
	if e == nil || e.ref != ref {
		return ErrStaleSession
	}
	e.state = StateClosed
	delete(r.sessions, ref.SessionID)
	return nil
}

func (r *Registry) RemoveEdge(id EdgeID, generation uint64) []SessionRef {
	r.mu.Lock()
	defer r.mu.Unlock()
	if current, ok := r.edges[id]; !ok || current != generation {
		return nil
	}
	delete(r.edges, id)
	var removed []SessionRef
	for sid, e := range r.sessions {
		if e.edge == id {
			removed = append(removed, e.ref)
			delete(r.sessions, sid)
		}
	}
	return removed
}

// ActiveCount reports the running Core's active sessions, not those that are
// still syncing or closing. It does not allocate a session snapshot.
func (r *Registry) ActiveCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	count := 0
	for _, e := range r.sessions {
		if e.state == StateActive {
			count++
		}
	}
	return count
}

func (r *Registry) Sessions() []SessionSnapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]SessionSnapshot, 0, len(r.sessions))
	for _, e := range r.sessions {
		out = append(out, snapshot(e))
	}
	return out
}

func snapshot(e *entry) SessionSnapshot {
	return SessionSnapshot{Ref: e.ref, Edge: e.edge, State: e.state, Announced: e.announced, ActiveSince: e.activeSince}
}

// CloseAndUnbind 将同一 generation 的清理串行化，回调只执行一次。
func (r *Registry) CloseAndUnbind(ref SessionRef, cleanup func(SessionSnapshot)) error {
	e, err := r.transition(ref)
	if err != nil {
		return err
	}
	defer e.transition.Unlock()
	r.mu.Lock()
	if r.sessions[ref.SessionID] != e {
		r.mu.Unlock()
		return ErrStaleSession
	}
	snap := snapshot(e)
	if e.state == StateClosing {
		snap.Announced = false
	}
	e.state = StateClosing
	r.mu.Unlock()
	cleanup(snap)
	return r.unbind(ref)
}
