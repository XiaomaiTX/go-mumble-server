package cluster

import (
	"slices"
	"sync"
)

const CapabilityAudioPolicyV1 = "audio_policy_v1"

func HasCapability(capabilities []string, capability string) bool {
	return slices.Contains(capabilities, capability)
}

// AudioServerInfo is the Core's public server-list information. It is sent at
// handshake and on Core-to-Edge heartbeats, never fetched in the UDP hot path.
type AudioServerInfo struct {
	UserCount    int `json:"user_count"`
	MaxUsers     int `json:"max_users"`
	MaxBandwidth int `json:"max_bandwidth"`
}

type AudioInfoSource interface {
	AudioServerInfo() AudioServerInfo
}

type AudioPolicyHeartbeat struct {
	ServerInfo *AudioServerInfo `json:"server_info,omitempty"`
}

// SessionAudioPolicy is scoped to the session generation and Core connection.
// ForceTunnel both suppresses authenticated UDP Ping and selects TCP for voice.
type SessionAudioPolicy struct {
	Session     SessionRef `json:"session"`
	Revision    uint64     `json:"revision"`
	ForceTunnel bool       `json:"force_tunnel"`
}

type AudioPolicyUpdate struct {
	Sessions []SessionAudioPolicy `json:"sessions"`
}

// AudioPolicyTransport accepts immutable snapshots from the Dispatcher. It
// must not wait on network I/O: callers may be committing an occupancy change.
type AudioPolicyTransport interface {
	PublishAudioPolicies([]SessionAudioPolicy)
}

func (d *Dispatcher) PublishAudioPolicies(edge EdgeID, policies []SessionAudioPolicy) {
	if transport, ok := d.VoiceTransportFor(edge).(AudioPolicyTransport); ok {
		transport.PublishAudioPolicies(policies)
	}
}

// Keep only the latest pending full snapshot per Edge. Splitting into bounded
// writes allows control, voice and heartbeat traffic to keep using the writer
// even when an Edge has many sessions. A later snapshot can replace unsent
// chunks because it contains every current decision for that Edge.
type audioPolicyMailbox struct {
	mu      sync.Mutex
	pending []SessionAudioPolicy
	wake    chan struct{}
}

func (m *audioPolicyMailbox) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *audioPolicyMailbox) put(policies []SessionAudioPolicy) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pending = policies
	m.signal()
}

func (m *audioPolicyMailbox) take() []SessionAudioPolicy {
	const chunkSize = 128
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.pending) <= chunkSize {
		out := m.pending
		m.pending = nil
		return out
	}
	out := m.pending[:chunkSize]
	m.pending = m.pending[chunkSize:]
	m.signal()
	return out
}

func (e *edgeWireConn) PublishAudioPolicies(policies []SessionAudioPolicy) {
	if e.audioInfo == nil {
		return
	}
	select {
	case <-e.done:
		return
	default:
		e.audioOut.put(policies)
	}
}

var _ AudioPolicyTransport = (*edgeWireConn)(nil)
