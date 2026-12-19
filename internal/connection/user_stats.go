package connection

import (
	"math"
	"slices"
	"sync"
	"time"

	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/messages"
)

const userStatsInterval = time.Second
const voiceRateSeconds = 5

type voiceRateBucket struct {
	second int64
	bytes  uint64
}

// userStatsCollector belongs to the physical connection. Client activity and
// pings only update its latest state; the timer publishes a coalesced snapshot
// no more than once per second and never holds the collector lock while calling
// an exporter.
type userStatsCollector struct {
	mu           sync.Mutex
	report       func(*Conn, cluster.UserStatsSnapshot)
	timer        *time.Timer
	stopped      bool
	activeAt     time.Time
	lastActivity time.Time
	lastReport   time.Time
	sample       cluster.UserStatsSnapshot
	voice        [voiceRateSeconds]voiceRateBucket
}

func (c *Conn) SetUserStatsReporter(report func(*Conn, cluster.UserStatsSnapshot)) {
	s := &c.userStats
	s.mu.Lock()
	defer s.mu.Unlock()
	s.report = report
	s.scheduleLocked(c, time.Now())
}

func (c *Conn) SetUserStatsVersion(release, os, osVersion string) {
	s := &c.userStats
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeAt.IsZero() && !s.stopped {
		s.sample.Release, s.sample.OS, s.sample.OSVersion = release, os, osVersion
		s.sample = s.sample.Sanitized()
	}
}

func (c *Conn) SetUserStatsCodecs(opus bool, celt []int32) {
	s := &c.userStats
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeAt.IsZero() && !s.stopped {
		s.sample.Opus = &opus
		s.sample.CeltVersions = nil
		if len(celt) <= 32 {
			s.sample.CeltVersions = slices.Clone(celt)
		}
	}
}

func (c *Conn) beginUserStats() {
	now := time.Now()
	s := &c.userStats
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopped && s.activeAt.IsZero() {
		s.activeAt, s.lastActivity = now, now
		s.scheduleLocked(c, now)
	}
}

func (c *Conn) stopUserStats() {
	s := &c.userStats
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
}

func (s *userStatsCollector) scheduleLocked(c *Conn, now time.Time) {
	if s.stopped || s.timer != nil || s.report == nil || s.activeAt.IsZero() {
		return
	}
	// Delay the initial report through the normal sync barrier, and give the
	// first voice rate a full second to measure. Subsequent reports coalesce.
	last := s.lastReport
	if last.IsZero() {
		last = s.activeAt
	}
	delay := max(0, userStatsInterval-now.Sub(last))
	s.timer = time.AfterFunc(delay, c.publishUserStats)
}

func (c *Conn) publishUserStats() {
	now := time.Now()
	s := &c.userStats
	s.mu.Lock()
	s.timer = nil
	if s.stopped || s.report == nil {
		s.mu.Unlock()
		return
	}
	s.lastReport = now
	report, sample := s.report, s.snapshotLocked(now)
	s.mu.Unlock()
	report(c, sample)
}

func (s *userStatsCollector) snapshotLocked(now time.Time) cluster.UserStatsSnapshot {
	sample := s.sample
	age := now.Sub(s.activeAt).Seconds()
	if age >= 1 {
		second := int64(age)
		var total uint64
		for _, bucket := range s.voice {
			if bucket.second <= second && second-bucket.second < voiceRateSeconds {
				total += bucket.bytes
			}
		}
		bandwidth := uint32(min(float64(math.MaxUint32), float64(total)/min(voiceRateSeconds, age)))
		sample.Bandwidth = &bandwidth
	}
	idle := uint32(min(float64(math.MaxUint32), max(0, now.Sub(s.lastActivity).Seconds())))
	sample.IdleSecs = &idle
	return sample
}

// RecordUserStatsVoice tracks mumbled audio payload bytes only after the Edge
// has authenticated and decoded a voice packet, not Ping or rejected packets.
func (c *Conn) RecordUserStatsVoice(bytes int) {
	if bytes <= 0 {
		return
	}
	s := &c.userStats
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.report == nil || s.activeAt.IsZero() {
		return
	}
	now := time.Now()
	second := int64(now.Sub(s.activeAt).Seconds())
	i := second % voiceRateSeconds
	if s.voice[i].second != second {
		s.voice[i] = voiceRateBucket{second: second}
	}
	s.voice[i].bytes = min(math.MaxUint32, s.voice[i].bytes+uint64(bytes))
	s.lastActivity = now
	s.scheduleLocked(c, now)
}

func (c *Conn) recordUserStatsControl(kind protocol.MessageType) {
	// Keep passive polling (Ping, UserStats, PermissionQuery) out of idle
	// accounting, as Murmur does. Other connection setup messages aren't votes
	// of activity either.
	switch kind {
	case protocol.MessageUserState, protocol.MessageTextMessage, protocol.MessageChannelState,
		protocol.MessageChannelRemove, protocol.MessageUserRemove, protocol.MessageACL,
		protocol.MessageBanList, protocol.MessageContextAction, protocol.MessageUserList,
		protocol.MessageQueryUsers:
	default:
		return
	}
	now := time.Now()
	s := &c.userStats
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopped && s.report != nil && !s.activeAt.IsZero() {
		s.lastActivity = now
		s.scheduleLocked(c, now)
	}
}

func (c *Conn) recordUserStatsPing(p, pong messages.Ping, encrypted bool) {
	s := &c.userStats
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.report == nil || s.activeAt.IsZero() {
		return
	}
	var m cluster.UserStatsSnapshot
	if p.Has(messages.PingSetUDPPackets) {
		m.UDPPackets = &p.UDPPackets
	}
	if p.Has(messages.PingSetTCPPackets) {
		m.TCPPackets = &p.TCPPackets
	}
	if p.Has(messages.PingSetUDPPingAvg) && cluster.ValidPingMetric(p.UDPPingAvg) {
		m.UDPPingAvg = &p.UDPPingAvg
	}
	if p.Has(messages.PingSetUDPPingVar) && cluster.ValidPingMetric(p.UDPPingVar) {
		m.UDPPingVar = &p.UDPPingVar
	}
	if p.Has(messages.PingSetTCPPingAvg) && cluster.ValidPingMetric(p.TCPPingAvg) {
		m.TCPPingAvg = &p.TCPPingAvg
	}
	if p.Has(messages.PingSetTCPPingVar) && cluster.ValidPingMetric(p.TCPPingVar) {
		m.TCPPingVar = &p.TCPPingVar
	}
	if encrypted {
		m.FromClient = &cluster.UserStatsPacketCounters{Good: &pong.Good, Late: &pong.Late, Lost: &pong.Lost, Resync: &pong.Resync}
		if p.SetFields&(messages.PingSetGood|messages.PingSetLate|messages.PingSetLost|messages.PingSetResync) != 0 {
			m.FromServer = &cluster.UserStatsPacketCounters{}
			if p.Has(messages.PingSetGood) {
				m.FromServer.Good = &p.Good
			}
			if p.Has(messages.PingSetLate) {
				m.FromServer.Late = &p.Late
			}
			if p.Has(messages.PingSetLost) {
				m.FromServer.Lost = &p.Lost
			}
			if p.Has(messages.PingSetResync) {
				m.FromServer.Resync = &p.Resync
			}
		}
	}
	m.Release, m.OS, m.OSVersion, m.CeltVersions, m.Opus = s.sample.Release, s.sample.OS, s.sample.OSVersion, s.sample.CeltVersions, s.sample.Opus
	s.sample = m
	s.scheduleLocked(c, time.Now())
}
