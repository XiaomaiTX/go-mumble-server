package mumble

import (
	"bytes"
	"context"
	"math"
	"net"
	"testing"
	"time"

	"github.com/dchote/go-mumble-server/internal/acl"
	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/internal/connection"
	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/dchote/go-mumble-server/pkg/mumble"
	"github.com/dchote/go-mumble-server/pkg/mumble/crypto"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/messages"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/wire"
)

func statsPtr[T any](v T) *T { return &v }

type statsPeer struct {
	ref  cluster.SessionRef
	kind protocol.MessageType
	out  []byte
}

func (p *statsPeer) SessionID() uint32         { return p.ref.SessionID }
func (p *statsPeer) SessionGeneration() uint64 { return p.ref.Generation }
func (p *statsPeer) WriteMessage(kind protocol.MessageType, m messages.Message) error {
	p.kind = kind
	var err error
	p.out, err = m.Marshal()
	return err
}

func statsQuery(t *testing.T, s *Server, actor cluster.SessionRef, req *messages.UserStats) *statsPeer {
	t.Helper()
	payload, err := req.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	p := &statsPeer{ref: actor}
	if err := s.handleUserStats(protocol.MessageUserStats, payload, p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestUserStatsVisibilityAndNoCertificateBytes(t *testing.T) {
	s := newACLTestServer(t)
	room := s.chans.Create(0, "participant room", "", 0, false, 0)
	if room == nil {
		t.Fatal("create test channel")
	}
	add := func(name string, id, cid uint32, deny mumble.Permission, grant mumble.Permission) cluster.SessionRef {
		t.Helper()
		if deny != 0 || grant != 0 {
			targetChannel := uint(0)
			if deny != 0 {
				targetChannel = uint(room.ID)
			}
			if err := acl.CreateACL(s.db, &models.ChannelACL{
				ServerID: 1, ChannelID: targetChannel, Priority: 999, ApplyHere: true,
				UserID: statsPtr(int32(id)), Deny: uint32(deny), Grant: uint32(grant),
			}); err != nil {
				t.Fatal(err)
			}
		}
		return connectRemoteTestUser(t, s, &mumble.User{Name: name, UserID: id, ChannelID: cid}, nil)
	}

	target := &mumble.User{Name: "target", ChannelID: room.ID, ClientVersion: 0x0001000503930000, Address: "192.0.2.7", CertHash: "must-not-leave-core"}
	targetRef := connectRemoteTestUser(t, s, target, nil)
	same := add("same", 1, room.ID, 0, 0)
	other := add("other", 2, 0, 0, 0)
	denied := add("denied", 3, 0, mumble.PermissionEnter, 0)
	deniedSame := add("denied-same", 4, room.ID, mumble.PermissionEnter, 0)
	rootBan := add("root-ban", 5, 0, 0, mumble.PermissionBan)
	s.invalidateACLCache()
	sample := cluster.UserStatsSnapshot{
		TCPPackets: statsPtr(uint32(9)), TCPPingAvg: statsPtr(float32(0)),
		UDPPingVar: statsPtr(float32(math.NaN())), TCPPingVar: statsPtr(float32(-2)),
		FromClient: &cluster.UserStatsPacketCounters{Good: statsPtr(uint32(8)), Lost: statsPtr(uint32(0))},
		FromServer: &cluster.UserStatsPacketCounters{Late: statsPtr(uint32(3))},
		Bandwidth:  statsPtr(uint32(12500)), IdleSecs: statsPtr(uint32(0)),
		Release: "test desktop", OS: "test OS", OSVersion: "test release", CeltVersions: []int32{-42}, Opus: statsPtr(false),
	}
	s.ReportRemoteUserStats(cluster.EdgeInstanceRef{EdgeID: fakeRemoteEdge, Generation: 1}, cluster.UserStatsUp{Session: targetRef, Sample: sample})

	for _, row := range []struct {
		name      string
		actor     cluster.SessionRef
		statsOnly bool
		local     bool
		details   bool
		denied    bool
	}{
		{"self", targetRef, false, true, true, false}, {"self-stats-only", targetRef, true, true, false, false},
		{"root-ban", rootBan, false, true, true, false}, {"root-ban-stats-only", rootBan, true, true, false, false},
		{"same", same, false, true, false, false}, {"same-stats-only", same, true, true, false, false},
		{"other-enter", other, false, false, false, false}, {"other-denied", denied, false, false, false, true},
		{"same-denied", deniedSame, false, false, false, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			p := statsQuery(t, s, row.actor, &messages.UserStats{Session: targetRef.SessionID, StatsOnly: row.statsOnly, Address: []byte("forged")})
			if row.denied {
				var d messages.PermissionDenied
				if p.kind != protocol.MessagePermissionDenied || d.Unmarshal(p.out) != nil || d.Type != messages.DenyPermission || d.Permission != uint32(mumble.PermissionEnter) || d.ChannelID != room.ID || d.Session != row.actor.SessionID {
					t.Fatalf("wrong permission refusal: %v %+v", p.kind, d)
				}
				return
			}
			var got messages.UserStats
			if p.kind != protocol.MessageUserStats || got.Unmarshal(p.out) != nil {
				t.Fatalf("bad reply: type=%v wire=%x", p.kind, p.out)
			}
			if got.Session != targetRef.SessionID || !got.Has(messages.UserStatsSetOnlineSecs) || got.TCPPackets != 9 || !got.Has(messages.UserStatsSetTCPPingAvg) || got.TCPPingAvg != 0 || got.Has(messages.UserStatsSetUDPPingVar|messages.UserStatsSetTCPPingVar|messages.UserStatsSetUDPPackets) {
				t.Fatalf("basic measurements/zero presence: %+v", got)
			}
			if got.Has(messages.UserStatsSetStatsOnly) {
				t.Fatalf("query field was echoed: %+v", got)
			}
			if row.local {
				if got.FromClient == nil || got.FromClient.Good != 8 || got.FromClient.SetFields != messages.UserStatsCounterGood|messages.UserStatsCounterLost || got.FromServer == nil || got.FromServer.Late != 3 || got.Bandwidth != 12500 || !got.Has(messages.UserStatsSetIdleSecs) {
					t.Fatalf("local measurements missing: %+v", got)
				}
			} else if got.FromClient != nil || got.FromServer != nil || got.Has(messages.UserStatsSetBandwidth|messages.UserStatsSetIdleSecs) {
				t.Fatalf("local-only metrics leaked: %+v", got)
			}
			if row.details {
				if got.Version == nil || got.Version.Release != "test desktop" || got.Version.VersionV2 != target.ClientVersion || got.Version.VersionV1 != 0x0105ff || !bytes.Equal(got.Address, net.ParseIP("192.0.2.7").To16()) || !got.Has(messages.UserStatsSetStrongCertificate) || got.StrongCertificate || !got.Has(messages.UserStatsSetOpus) || got.Opus || len(got.CeltVersions) != 1 {
					t.Fatalf("authorized details missing: %+v", got)
				}
			} else if got.Version != nil || got.Address != nil || got.CeltVersions != nil || got.Has(messages.UserStatsSetStrongCertificate|messages.UserStatsSetOpus) {
				t.Fatalf("details leaked: %+v", got)
			}
			for body := p.out; len(body) != 0; {
				field, wt, n, err := wire.ReadTag(body)
				if err != nil || field == 3 || field == 20 {
					t.Fatalf("unexpected certificate or rolling wire tag: payload=%x", p.out)
				}
				body = body[n:]
				skip, err := wire.SkipField(body, wt)
				if err != nil {
					t.Fatal(err)
				}
				body = body[skip:]
			}
		})
	}
}

func TestUserStatsGenerationOwnerAndMissingSamples(t *testing.T) {
	s := newACLTestServer(t)
	old := &mumble.User{Name: "old"}
	oldRef := connectRemoteTestUser(t, s, old, nil)
	owner := cluster.EdgeInstanceRef{EdgeID: fakeRemoteEdge, Generation: 1}
	wrongOwner := cluster.EdgeInstanceRef{EdgeID: fakeRemoteEdge, Generation: 2}
	badRef := cluster.SessionRef{SessionID: oldRef.SessionID, Generation: oldRef.Generation + 1}
	sample := cluster.UserStatsSnapshot{TCPPingAvg: statsPtr(float32(23.25))}
	s.ReportRemoteUserStats(wrongOwner, cluster.UserStatsUp{Session: oldRef, Sample: sample})
	s.ReportRemoteUserStats(owner, cluster.UserStatsUp{Session: badRef, Sample: sample})
	p := statsQuery(t, s, oldRef, &messages.UserStats{})
	var unset messages.UserStats
	if p.kind != protocol.MessageUserStats || unset.Unmarshal(p.out) != nil || unset.Session != oldRef.SessionID || !unset.Has(messages.UserStatsSetOnlineSecs) || unset.Has(messages.UserStatsSetTCPPingAvg|messages.UserStatsSetIdleSecs|messages.UserStatsSetBandwidth) {
		t.Fatalf("missing sample misrepresented: %+v", unset)
	}
	for _, req := range []*messages.UserStats{{SetFields: messages.UserStatsSetSession}, {Session: oldRef.SessionID + 10000}} {
		if p := statsQuery(t, s, oldRef, req); p.out != nil {
			t.Fatal("explicit zero or nonexistent target must not reply")
		}
	}
	p = &statsPeer{ref: oldRef}
	if err := s.handleUserStats(protocol.MessageUserStats, []byte{8, 0x80}, p); err != nil || p.out != nil {
		t.Fatalf("bad payload affected control link: %v, %x", err, p.out)
	}

	s.ReportRemoteUserStats(owner, cluster.UserStatsUp{Session: oldRef, Sample: sample})
	if live, _ := s.users.SnapshotRef(oldRef); live.Ping != 23.25 {
		t.Fatalf("REST ping didn't get exact remote sample: %v", live.Ping)
	}
	s.userStats.mu.Lock()
	s.userStats.byRef[oldRef] = userStatsEntry{at: time.Now().Add(-2 * userStatsFreshFor), sample: sample}
	s.userStats.mu.Unlock()
	p = statsQuery(t, s, oldRef, &messages.UserStats{})
	var expired messages.UserStats
	if err := expired.Unmarshal(p.out); err != nil || expired.Has(messages.UserStatsSetTCPPingAvg) {
		t.Fatalf("expired sample returned: %+v, %v", expired, err)
	}
	s.DisconnectRemote(owner, cluster.SessionEvent{Session: oldRef})
	newRef := connectRemoteTestUser(t, s, &mumble.User{Name: "successor"}, nil)
	if newRef.SessionID != oldRef.SessionID || newRef.Generation == oldRef.Generation {
		t.Fatalf("fixture did not reuse session: %v -> %v", oldRef, newRef)
	}
	s.ReportRemoteUserStats(owner, cluster.UserStatsUp{Session: oldRef, Sample: sample})
	s.userStats.mu.RLock()
	_, oldSample := s.userStats.byRef[oldRef]
	_, newSample := s.userStats.byRef[newRef]
	s.userStats.mu.RUnlock()
	if oldSample || newSample {
		t.Fatalf("retired sample kept or written to successor: old=%v new=%v", oldSample, newSample)
	}
}

func TestUserStatsLocalPongFeedsCore(t *testing.T) {
	s := newACLTestServer(t)
	u, ok := s.users.Add(mumble.User{Name: "local stats", Address: "2001:db8::12", CertHash: "private-hash", CertificateVerified: true})
	if !ok {
		t.Fatal("add local stats fixture")
	}
	client, raw := net.Pipe()
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(3 * time.Second))
	c := connection.New(raw, crypto.NewCryptState(crypto.ModeLegacy), nil)
	defer c.Close()
	c.SetSessionID(u.SessionID)
	c.SetSessionGeneration(u.SessionGeneration)
	NewLocalEdge(s).SetupConn(c)
	c.SetUserStatsVersion("fixture", "test-os", "")
	c.SetUserStatsCodecs(true, nil)
	c.SetActive()
	s.RegisterConn(u.SessionID, c)
	go func() { _ = c.Run(context.Background(), protocol.HandlerTable{}) }()
	ping := &messages.Ping{Timestamp: 115, TCPPingAvg: 23.5, TCPPackets: 6, Good: 3}
	if err := protocol.WriteMessage(client, protocol.MessagePing, ping); err != nil {
		t.Fatal(err)
	}
	kind, body, err := protocol.ReadPacket(client)
	var pong messages.Ping
	if err != nil || kind != protocol.MessagePing || pong.Unmarshal(body) != nil || pong.Timestamp != ping.Timestamp {
		t.Fatalf("missing local Ping reply: %v %x (%v)", kind, body, err)
	}
	ref := userRef(&u)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		p := statsQuery(t, s, ref, &messages.UserStats{})
		var got messages.UserStats
		if err := got.Unmarshal(p.out); err != nil {
			t.Fatal(err)
		}
		if !got.Has(messages.UserStatsSetTCPPingAvg) {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		if got.TCPPingAvg != 23.5 || got.TCPPackets != 6 || !got.StrongCertificate || got.Version == nil || got.Version.OS != "test-os" || !got.Opus || len(got.Address) != 16 || bytes.Contains(p.out, []byte(u.CertHash)) {
			t.Fatalf("Local Edge diagnostics did not survive Core filtering: %+v", got)
		}
		if live, ok := s.users.SnapshotRef(ref); !ok || live.Ping != 23.5 {
			t.Fatalf("Local Edge metrics missing from REST ping: %+v", live)
		}
		return
	}
	t.Fatal("Local Edge never exported measured Ping")
}
