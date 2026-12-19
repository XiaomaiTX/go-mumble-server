package edge

import (
	"net"
	"time"

	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/internal/connection"
)

// Telemetry is isolated from the bounded reliable control and voice queue so
// telemetry saturation cannot reject a heartbeat or control write.
type userStatsMailbox struct {
	wake    chan struct{}
	pending map[cluster.SessionRef]queuedUserStats
}

type queuedUserStats struct {
	at time.Time
	up cluster.UserStatsUp
}

func (m *userStatsMailbox) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (e *EdgeRuntime) reportUserStats(c *connection.Conn, sample cluster.UserStatsSnapshot) {
	client, supported := e.core.(*RemoteCoreClient)
	if !supported || c.State() != connection.StateActive {
		return
	}
	id := c.SessionID() // this is the Edge's ClientConnRef, not a Core session ID
	e.mu.RLock()
	defer e.mu.RUnlock()
	s, ok := e.sessions[id]
	if ok && e.conns[id] == c {
		client.queueUserStats(id, cluster.SessionRef{SessionID: s.sessionID, Generation: s.generation}, sample)
	}
}

func (c *RemoteCoreClient) queueUserStats(id uint32, ref cluster.SessionRef, m cluster.UserStatsSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil || !c.userStatsV1 || !ref.Valid() || c.sessions[id] != ref {
		return
	}
	mailbox := &c.userStatsOut
	if _, exists := mailbox.pending[ref]; !exists && len(mailbox.pending) >= c.cfg.QueueSize {
		return
	}
	if mailbox.pending == nil {
		mailbox.pending = make(map[cluster.SessionRef]queuedUserStats)
	}
	mailbox.pending[ref] = queuedUserStats{at: time.Now(), up: cluster.UserStatsUp{
		ConnectionID: uint64(id), Session: ref, Sample: m.Sanitized(),
	}}
	mailbox.signal()
}

func (c *RemoteCoreClient) takeUserStats(raw net.Conn) (cluster.UserStatsUp, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != raw || !c.userStatsV1 {
		if len(c.userStatsOut.pending) != 0 {
			c.userStatsOut.signal()
		}
		return cluster.UserStatsUp{}, false
	}
	for ref, entry := range c.userStatsOut.pending {
		delete(c.userStatsOut.pending, ref)
		if time.Since(entry.at) > 5*time.Second || c.sessions[uint32(entry.up.ConnectionID)] != ref {
			continue
		}
		if len(c.userStatsOut.pending) != 0 {
			c.userStatsOut.signal()
		}
		return entry.up, true
	}
	return cluster.UserStatsUp{}, false
}
