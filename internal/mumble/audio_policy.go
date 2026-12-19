package mumble

import (
	"sync"

	"github.com/dchote/go-mumble-server/internal/cluster"
)

type audioPolicyState struct {
	mu       sync.RWMutex
	revision uint64
	sessions map[cluster.SessionRef]routedAudioPolicy
}

type routedAudioPolicy struct {
	edge   cluster.EdgeID
	policy cluster.SessionAudioPolicy
}

// RefreshAudioPolicy is the post-commit hook for link/tree mutations. Likewise
// UpdateChannelCrypto must be called after any membership or crypto-mode change,
// including a change in root channel (channel ID 0). Call outside channel and
// user manager locks. Publishing never waits for Edge or client I/O.
func (s *Server) RefreshAudioPolicy() {
	state := &s.audioPolicy
	state.mu.Lock()
	defer state.mu.Unlock()

	active := make(map[cluster.SessionRef]cluster.EdgeID)
	for _, snap := range s.registry.Sessions() {
		if snap.State == cluster.StateActive {
			active[snap.Ref] = snap.Edge
		}
	}
	users := s.users.SnapshotAll()
	channelModes := make(map[uint32]string)
	for _, u := range users {
		ref := cluster.SessionRef{SessionID: u.SessionID, Generation: u.SessionGeneration}
		if _, ok := active[ref]; ok && u.CryptoMode != "" {
			channelModes[u.ChannelID] = mergeCryptoMode(channelModes[u.ChannelID], u.CryptoMode)
		}
	}

	// Build the undirected linked-channel graph once per refresh, not once per
	// recipient or Ping. An old one-sided link has the same semantics either way.
	graph := make(map[uint32][]uint32)
	tree := s.chans.GetTree()
	for _, channel := range tree {
		graph[channel.ID] = nil
	}
	for _, channel := range tree {
		for _, peer := range channel.Links {
			if _, ok := graph[peer]; ok && peer != channel.ID {
				graph[channel.ID] = append(graph[channel.ID], peer)
				graph[peer] = append(graph[peer], channel.ID)
			}
		}
	}
	mixed := make(map[uint32]bool, len(graph))
	visited := make(map[uint32]bool, len(graph))
	for root := range graph {
		if visited[root] {
			continue
		}
		visited[root] = true
		component := []uint32{root}
		var mode string
		for i := 0; i < len(component); i++ {
			cid := component[i]
			mode = mergeCryptoMode(mode, channelModes[cid])
			for _, peer := range graph[cid] {
				if !visited[peer] {
					visited[peer] = true
					component = append(component, peer)
				}
			}
		}
		for _, cid := range component {
			mixed[cid] = mode == "mixed"
		}
	}

	current := make(map[cluster.SessionRef]routedAudioPolicy, len(active))
	changedEdges := make(map[cluster.EdgeID]bool)
	for _, u := range users {
		ref := cluster.SessionRef{SessionID: u.SessionID, Generation: u.SessionGeneration}
		owner, exists := active[ref]
		if !exists {
			continue
		}
		forceTunnel := mixed[u.ChannelID]
		previous, found := state.sessions[ref]
		if found && previous.edge == owner && previous.policy.ForceTunnel == forceTunnel {
			current[ref] = previous
			continue
		}
		state.revision++
		current[ref] = routedAudioPolicy{edge: owner, policy: cluster.SessionAudioPolicy{Session: ref, Revision: state.revision, ForceTunnel: forceTunnel}}
		changedEdges[owner] = true
	}
	for ref, old := range state.sessions {
		if _, exists := current[ref]; !exists {
			changedEdges[old.edge] = true
		}
	}
	state.sessions = current

	s.channelCryptoMu.Lock()
	s.channelCrypto = channelModes
	s.channelCryptoMu.Unlock()

	if s.dispatcher != nil {
		byEdge := make(map[cluster.EdgeID][]cluster.SessionAudioPolicy)
		for _, p := range current {
			if changedEdges[p.edge] && p.edge != cluster.LocalEdgeID {
				byEdge[p.edge] = append(byEdge[p.edge], p.policy)
			}
		}
		for edge := range changedEdges {
			if edge != cluster.LocalEdgeID {
				s.dispatcher.PublishAudioPolicies(edge, byEdge[edge])
			}
		}
	}
}

func mergeCryptoMode(a, b string) string {
	switch {
	case a == "" || a == b:
		return b
	case b == "":
		return a
	default:
		return "mixed"
	}
}

func (s *Server) shouldForceAudioTunnel(ref cluster.SessionRef) bool {
	s.audioPolicy.mu.RLock()
	routed, known := s.audioPolicy.sessions[ref]
	s.audioPolicy.mu.RUnlock()
	if known {
		return routed.policy.ForceTunnel
	}
	// The Local Edge can see a newly active session while its membership hook
	// is still pending. Use the current channel decision until a policy exists.
	u, live := s.users.SnapshotRef(ref)
	return !live || s.channelHasMixedCrypto(u.ChannelID)
}

// AudioServerInfo is used on the Core-to-Edge handshake and heartbeat, and
// for public and extended authenticated probes on the local transport.
func (s *Server) AudioServerInfo() cluster.AudioServerInfo {
	return cluster.AudioServerInfo{
		UserCount:    s.registry.ActiveCount(),
		MaxUsers:     max(0, s.cfg.MaxUsers),
		MaxBandwidth: max(0, s.cfg.MaxBandwidth),
	}
}

func (s *Server) audioProbeInfo() (cluster.AudioServerInfo, bool) {
	return s.AudioServerInfo(), true
}

var _ cluster.AudioInfoSource = (*Server)(nil)
