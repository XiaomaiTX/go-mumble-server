package cluster

import (
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

const CapabilityUserStatsV1 = "user_stats_v1"

// UserStatsUp contains only bounded diagnostic data, never client certificates,
// usernames, credentials, or socket/crypto objects. The Core assigns the receive
// time and verifies both connection and logical session ownership.
type UserStatsUp struct {
	ConnectionID uint64            `json:"connection_id"`
	Session      SessionRef        `json:"session"`
	Sample       UserStatsSnapshot `json:"sample"`
}

type UserStatsSnapshot struct {
	UDPPackets *uint32  `json:"udp_packets,omitempty"`
	TCPPackets *uint32  `json:"tcp_packets,omitempty"`
	UDPPingAvg *float32 `json:"udp_ping_avg,omitempty"`
	UDPPingVar *float32 `json:"udp_ping_var,omitempty"`
	TCPPingAvg *float32 `json:"tcp_ping_avg,omitempty"`
	TCPPingVar *float32 `json:"tcp_ping_var,omitempty"`

	FromClient *UserStatsPacketCounters `json:"from_client,omitempty"`
	FromServer *UserStatsPacketCounters `json:"from_server,omitempty"`
	Bandwidth  *uint32                  `json:"bandwidth,omitempty"` // measured incoming voice bytes/second
	IdleSecs   *uint32                  `json:"idle_secs,omitempty"`

	Release      string  `json:"release,omitempty"`
	OS           string  `json:"os,omitempty"`
	OSVersion    string  `json:"os_version,omitempty"`
	CeltVersions []int32 `json:"celt_versions,omitempty"`
	Opus         *bool   `json:"opus,omitempty"`
}

type UserStatsPacketCounters struct {
	Good   *uint32 `json:"good,omitempty"`
	Late   *uint32 `json:"late,omitempty"`
	Lost   *uint32 `json:"lost,omitempty"`
	Resync *uint32 `json:"resync,omitempty"`
}

// UserStatsSink is an optional Core capability: old transports or backends
// do not negotiate the message and keep the existing connection protocol.
type UserStatsSink interface {
	ReportRemoteUserStats(EdgeInstanceRef, UserStatsUp)
}

// ValidPingMetric accepts actual zero measurements, but not non-finite or
// negative client-reported ping means/variances.
func ValidPingMetric(v float32) bool {
	return v >= 0 && !math.IsInf(float64(v), 0)
}

// Sanitized checks the Edge-provided fields again at the Core trust boundary.
func (s UserStatsSnapshot) Sanitized() UserStatsSnapshot {
	for _, field := range [...]**float32{&s.UDPPingAvg, &s.UDPPingVar, &s.TCPPingAvg, &s.TCPPingVar} {
		if *field != nil && !ValidPingMetric(**field) {
			*field = nil
		}
	}
	s.Release = boundedStatsText(s.Release, 100)
	s.OS = boundedStatsText(s.OS, 40)
	s.OSVersion = boundedStatsText(s.OSVersion, 60)
	if len(s.CeltVersions) > 32 {
		s.CeltVersions = nil
	}
	return s
}

func boundedStatsText(text string, limit int) string {
	if len(text) > limit || !utf8.ValidString(text) || strings.ContainsFunc(text, unicode.IsControl) {
		return ""
	}
	return text
}
