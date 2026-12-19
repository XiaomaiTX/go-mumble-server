package mumble

import (
	"math"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/dchote/go-mumble-server/internal/acl"
	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/pkg/mumble"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/messages"
)

const userStatsFreshFor = 20 * time.Second
const maxUserStatsQueryBytes = 1024

type userStatsEntry struct {
	at     time.Time
	sample cluster.UserStatsSnapshot
}

type userStatsStore struct {
	mu    sync.RWMutex
	byRef map[cluster.SessionRef]userStatsEntry
}

func (s *Server) clearUserStats(ref cluster.SessionRef) {
	s.userStats.mu.Lock()
	defer s.userStats.mu.Unlock()
	delete(s.userStats.byRef, ref)
}

func (s *Server) recordUserStats(ref cluster.SessionRef, owner cluster.EdgeInstanceRef, sample cluster.UserStatsSnapshot) {
	// Lock order is session transition -> metrics. Teardown uses the same
	// order, so a delayed snapshot can neither recreate a retired entry nor
	// reach a successor that happens to have the same session ID.
	s.registry.TryWithActiveSession(ref, owner, func() {
		sample = sample.Sanitized()
		if sample.TCPPingAvg != nil {
			s.users.UpdateUserRef(ref, func(u *mumble.User) { u.Ping = *sample.TCPPingAvg })
		}
		s.userStats.mu.Lock()
		if s.userStats.byRef == nil {
			s.userStats.byRef = make(map[cluster.SessionRef]userStatsEntry)
		}
		s.userStats.byRef[ref] = userStatsEntry{at: time.Now(), sample: sample}
		s.userStats.mu.Unlock()
	})
}

func (s *Server) handleUserStats(_ protocol.MessageType, payload []byte, c Peer) error {
	var req messages.UserStats
	if len(payload) > maxUserStatsQueryBytes || req.Unmarshal(payload) != nil {
		// A malformed client query is not a Core/Edge transport error.
		return nil
	}
	actorRef := cluster.SessionRef{SessionID: c.SessionID(), Generation: c.SessionGeneration()}
	targetID := actorRef.SessionID
	if req.Has(messages.UserStatsSetSession) {
		targetID = req.Session
	}
	if targetID == 0 {
		return nil
	}

	// Membership and visibility are one Core decision. Sending queues a
	// bounded control message and does not wait for a socket write.
	s.channelTxn.Lock()
	defer s.channelTxn.Unlock()
	if !s.registry.Active(actorRef) {
		return nil
	}
	actor, found := s.users.SnapshotRef(actorRef)
	if !found {
		return nil
	}
	targetRef, found := s.registry.Ref(targetID)
	if !found {
		return nil
	}
	membership, found := s.registry.Snapshot(targetRef)
	if !found || membership.State != cluster.StateActive {
		return nil
	}
	target, found := s.users.SnapshotRef(targetRef)
	if !found {
		return nil
	}

	subject := acl.SubjectOf(actor)
	extended := actorRef == targetRef || s.aclCheck(subject, s.chans.RootID(), mumble.PermissionBan)
	if !extended && !s.aclCheck(subject, target.ChannelID, mumble.PermissionEnter) {
		_ = c.WriteMessage(protocol.MessagePermissionDenied, &messages.PermissionDenied{
			Type: messages.DenyPermission, Permission: uint32(mumble.PermissionEnter),
			ChannelID: target.ChannelID, Session: actorRef.SessionID,
		})
		return nil
	}
	local := extended || actor.ChannelID == target.ChannelID
	now := time.Now()
	resp := &messages.UserStats{Session: targetID, SetFields: messages.UserStatsSetSession}
	if !membership.ActiveSince.IsZero() {
		resp.OnlineSecs = statsSeconds(now.Sub(membership.ActiveSince))
		resp.SetFields |= messages.UserStatsSetOnlineSecs
	}

	s.userStats.mu.RLock()
	entry, sampled := s.userStats.byRef[targetRef]
	s.userStats.mu.RUnlock()
	if sampled && now.Sub(entry.at) <= userStatsFreshFor {
		applyUserStatsSample(resp, entry, now, local)
	}
	if extended && !req.StatsOnly {
		applyUserStatsDetails(resp, target, entry.sample)
	}
	_ = c.WriteMessage(protocol.MessageUserStats, resp)
	return nil
}

func applyUserStatsSample(resp *messages.UserStats, entry userStatsEntry, now time.Time, local bool) {
	m := entry.sample
	for _, field := range [...]struct {
		from *uint32
		to   *uint32
		flag messages.UserStatsFields
	}{
		{m.UDPPackets, &resp.UDPPackets, messages.UserStatsSetUDPPackets},
		{m.TCPPackets, &resp.TCPPackets, messages.UserStatsSetTCPPackets},
	} {
		if field.from != nil {
			*field.to = *field.from
			resp.SetFields |= field.flag
		}
	}
	for _, field := range [...]struct {
		from *float32
		to   *float32
		flag messages.UserStatsFields
	}{
		{m.UDPPingAvg, &resp.UDPPingAvg, messages.UserStatsSetUDPPingAvg},
		{m.UDPPingVar, &resp.UDPPingVar, messages.UserStatsSetUDPPingVar},
		{m.TCPPingAvg, &resp.TCPPingAvg, messages.UserStatsSetTCPPingAvg},
		{m.TCPPingVar, &resp.TCPPingVar, messages.UserStatsSetTCPPingVar},
	} {
		if field.from != nil {
			*field.to = *field.from
			resp.SetFields |= field.flag
		}
	}
	if !local {
		return
	}
	resp.FromClient = makeUserStatsCounters(m.FromClient)
	resp.FromServer = makeUserStatsCounters(m.FromServer)
	if m.Bandwidth != nil {
		resp.Bandwidth = *m.Bandwidth
		resp.SetFields |= messages.UserStatsSetBandwidth
	}
	if m.IdleSecs != nil {
		idle := uint64(*m.IdleSecs) + uint64(statsSeconds(now.Sub(entry.at)))
		resp.IdleSecs = uint32(min(idle, math.MaxUint32))
		resp.SetFields |= messages.UserStatsSetIdleSecs
	}
}

func makeUserStatsCounters(m *cluster.UserStatsPacketCounters) *messages.UserStatsCounters {
	if m == nil {
		return nil
	}
	out := &messages.UserStatsCounters{}
	for _, field := range [...]struct {
		from *uint32
		to   *uint32
		flag messages.UserStatsCounterFields
	}{
		{m.Good, &out.Good, messages.UserStatsCounterGood},
		{m.Late, &out.Late, messages.UserStatsCounterLate},
		{m.Lost, &out.Lost, messages.UserStatsCounterLost},
		{m.Resync, &out.Resync, messages.UserStatsCounterResync},
	} {
		if field.from != nil {
			*field.to = *field.from
			out.SetFields |= field.flag
		}
	}
	if out.SetFields == 0 {
		return nil
	}
	return out
}

func applyUserStatsDetails(resp *messages.UserStats, target mumble.User, sample cluster.UserStatsSnapshot) {
	if address, err := netip.ParseAddr(target.Address); err == nil {
		ip := address.As16() // Mumble HostAddress uses the IPv4-mapped 16-byte representation.
		resp.Address = ip[:]
	}
	resp.StrongCertificate = target.CertificateVerified
	resp.SetFields |= messages.UserStatsSetStrongCertificate
	if target.ClientVersion != 0 || sample.Release != "" || sample.OS != "" || sample.OSVersion != "" {
		v2 := target.ClientVersion
		var v1 uint32
		// Murmur clamps v1 components that overflow their older 8-bit slots.
		if v2 != 0 {
			v1 = uint32(v2>>48)<<16 | uint32(min(v2>>32&0xffff, 255))<<8 | uint32(min(v2>>16&0xffff, 255))
		}
		resp.Version = &messages.Version{VersionV1: v1, VersionV2: v2, Release: sample.Release, OS: sample.OS, OSVersion: sample.OSVersion}
	}
	if sample.Opus != nil {
		resp.Opus = *sample.Opus
		resp.SetFields |= messages.UserStatsSetOpus
	}
	resp.CeltVersions = slices.Clone(sample.CeltVersions)
}

func statsSeconds(d time.Duration) uint32 {
	return uint32(min(int64(math.MaxUint32), int64(max(0, d)/time.Second)))
}
