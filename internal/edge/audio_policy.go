package edge

import (
	"net"
	"time"

	"github.com/dchote/go-mumble-server/internal/cluster"
)

// audioPolicyDelivery is optional; test/embedding transports that do not
// negotiate the extension retain the legacy routing behavior.
type audioPolicyDelivery interface {
	DeliverAudioPolicies([]cluster.SessionAudioPolicy)
}

func (c *RemoteCoreClient) receiveAudioHeartbeat(conn net.Conn, env cluster.WireEnvelope) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != conn || !c.audioPolicyV1 {
		return nil
	}
	var heartbeat cluster.AudioPolicyHeartbeat
	if err := cluster.DecodeWire(env, &heartbeat); err != nil {
		return err
	}
	if heartbeat.ServerInfo != nil {
		c.audioInfo, c.audioInfoAt = heartbeat.ServerInfo, time.Now()
	}
	return nil
}

func (c *RemoteCoreClient) receiveAudioPolicies(conn net.Conn, env cluster.WireEnvelope) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.conn != conn || !c.audioPolicyV1 {
		return nil
	}
	var update cluster.AudioPolicyUpdate
	if err := cluster.DecodeWire(env, &update); err != nil {
		return err
	}
	if delivery, ok := c.delivery.(audioPolicyDelivery); ok {
		delivery.DeliverAudioPolicies(update.Sessions)
	}
	return nil
}

// An older Core explicitly negotiated with this connection may keep using
// legacy local probe counts. Before negotiation or while disconnected we have
// no valid snapshot, and a negotiated but stale snapshot is not substituted.
func (c *RemoteCoreClient) audioProbeInfo(now time.Time) (info cluster.AudioServerInfo, fresh, legacy bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.conn == nil {
		return info, false, false
	}
	if !c.audioPolicyV1 {
		return info, false, true
	}
	if c.audioInfo == nil || now.Sub(c.audioInfoAt) >= c.cfg.HeartbeatTimeout {
		return info, false, false
	}
	return *c.audioInfo, true, false
}

func (c *RemoteCoreClient) audioLinkMode() (connected, negotiated bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.conn != nil, c.audioPolicyV1
}

func (e *EdgeRuntime) audioProbeInfo() (cluster.AudioServerInfo, bool) {
	if c, ok := e.core.(*RemoteCoreClient); ok {
		info, fresh, legacy := c.audioProbeInfo(time.Now())
		if !legacy {
			return info, fresh
		}
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return cluster.AudioServerInfo{UserCount: len(e.sessions), MaxUsers: e.cfg.MaxUsers, MaxBandwidth: e.cfg.MaxBandwidth}, true
}

func (e *EdgeRuntime) forceAudioTunnel(session coreSession) bool {
	if c, ok := e.core.(*RemoteCoreClient); ok {
		connected, negotiated := c.audioLinkMode()
		return !connected || negotiated && (session.audioRevision == 0 || session.forceTunnel)
	}
	return false
}

func (e *EdgeRuntime) DeliverAudioPolicies(policies []cluster.SessionAudioPolicy) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, p := range policies {
		connID, found := e.bySession[p.Session]
		if !found {
			continue
		}
		session, found := e.sessions[connID]
		if !found || session.sessionID != p.Session.SessionID || session.generation != p.Session.Generation || p.Revision <= session.audioRevision {
			continue
		}
		session.audioRevision, session.forceTunnel = p.Revision, p.ForceTunnel
		e.sessions[connID] = session
	}
}

var _ audioPolicyDelivery = (*EdgeRuntime)(nil)
