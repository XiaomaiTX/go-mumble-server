package connection

import (
	"math"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/pkg/mumble/crypto"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/messages"
)

func TestUserStatsPingValidationAndCoalescing(t *testing.T) {
	for _, mode := range []crypto.Mode{crypto.ModeLegacy, crypto.ModeLite} {
		t.Run(map[crypto.Mode]string{crypto.ModeLegacy: "encrypted", crypto.ModeLite: "lite"}[mode], func(t *testing.T) {
			t.Parallel()
			remote, local := net.Pipe()
			defer remote.Close()
			c := New(local, crypto.NewCryptState(mode), nil)
			defer c.Close()
			reports := make(chan cluster.UserStatsSnapshot, 3)
			c.SetUserStatsVersion(strings.Repeat("x", 101), "Linux", "invalid\n")
			c.SetUserStatsCodecs(false, []int32{-5})
			c.SetUserStatsReporter(func(_ *Conn, m cluster.UserStatsSnapshot) { reports <- m })
			c.SetActive()
			sendPing := func(p messages.Ping) messages.Ping {
				t.Helper()
				b, err := p.Marshal()
				if err != nil {
					t.Fatal(err)
				}
				c.replyPing(b)
				select {
				case pong := <-c.writeCh:
					if pong.msgType != protocol.MessagePing {
						t.Fatalf("unexpected reply type %v", pong.msgType)
					}
					return *pong.msg.(*messages.Ping)
				default:
					t.Fatal("Ping reply blocked on metrics")
					return messages.Ping{}
				}
			}
			_ = sendPing(messages.Ping{Timestamp: 123, TCPPingAvg: 17})
			pong := sendPing(messages.Ping{
				Good: 6, UDPPingVar: float32(math.NaN()), UDPPingAvg: float32(math.Inf(1)), TCPPingVar: -2,
				SetFields: messages.PingSetTimestamp | messages.PingSetTCPPingAvg | messages.PingSetUDPPackets | messages.PingSetLate,
			})
			if pong.Timestamp != 0 || !pong.Has(messages.PingSetTimestamp) {
				t.Fatalf("explicit timestamp zero not echoed: %+v", pong)
			}
			select {
			case got := <-reports:
				if got.TCPPingAvg == nil || *got.TCPPingAvg != 0 || got.UDPPackets == nil || *got.UDPPackets != 0 || got.TCPPackets != nil || got.UDPPingAvg != nil || got.UDPPingVar != nil || got.TCPPingVar != nil {
					t.Fatalf("invalid or missing Ping presence: %+v", got)
				}
				if got.Release != "" || got.OS != "Linux" || got.OSVersion != "" || got.Opus == nil || *got.Opus || len(got.CeltVersions) != 1 || got.CeltVersions[0] != -5 {
					t.Fatalf("invalid or missing details: %+v", got)
				}
				if mode == crypto.ModeLite {
					if got.FromClient != nil || got.FromServer != nil {
						t.Fatal("Lite supplied crypto counters")
					}
				} else if got.FromClient == nil || got.FromClient.Good == nil || *got.FromClient.Good != 0 || got.FromServer == nil || got.FromServer.Good == nil || *got.FromServer.Good != 6 || got.FromServer.Late == nil || *got.FromServer.Late != 0 || got.FromServer.Lost != nil {
					t.Fatalf("crypto counter directions or presence wrong: %+v", got)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting on coalesced sample")
			}
		})
	}
}

func TestUserStatsMeasuredVoiceRateAndIdle(t *testing.T) {
	at := time.Now()
	s := userStatsCollector{activeAt: at, lastActivity: at.Add(time.Second)}
	s.voice[0] = voiceRateBucket{second: 0, bytes: 1050}
	s.voice[1] = voiceRateBucket{second: 1, bytes: 950}
	if got := s.snapshotLocked(at.Add(500 * time.Millisecond)); got.Bandwidth != nil {
		t.Fatal("undersampled rate should be omitted")
	}
	got := s.snapshotLocked(at.Add(2 * time.Second))
	if got.Bandwidth == nil || *got.Bandwidth != 1000 || got.IdleSecs == nil || *got.IdleSecs != 1 {
		t.Fatalf("voice rate bytes/s or idle time is wrong: %+v", got)
	}
	got = s.snapshotLocked(at.Add(7 * time.Second))
	if got.Bandwidth == nil || *got.Bandwidth != 0 || got.IdleSecs == nil || *got.IdleSecs != 6 {
		t.Fatalf("expired rate/idle time wrong: %+v", got)
	}
}
