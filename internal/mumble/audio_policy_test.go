package mumble

import (
	"context"
	"testing"

	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/pkg/mumble"
)

type capturedAudioPolicies struct{ sessions []cluster.SessionAudioPolicy }

func (c *capturedAudioPolicies) DeliverVoice(context.Context, cluster.VoiceBatch) error { return nil }
func (c *capturedAudioPolicies) PublishAudioPolicies(p []cluster.SessionAudioPolicy)    { c.sessions = p }

func TestCoreAudioPolicyTracksLinkedModesAndRevision(t *testing.T) {
	s := newVoiceTargetTestServer(t)
	bridge := s.chans.Create(0, "bridge", "", 0, false, 0)
	room := s.chans.Create(0, "room", "", 0, false, 0)
	if bridge == nil || room == nil {
		t.Fatal("create channels")
	}
	a := connectRemoteTestUser(t, s, &mumble.User{Name: "legacy", CryptoMode: "legacy"}, nil)
	b := connectRemoteTestUser(t, s, &mumble.User{Name: "lite", CryptoMode: "lite", ChannelID: room.ID}, nil)
	out := &capturedAudioPolicies{}
	s.dispatcher.RegisterVoiceTransport(fakeRemoteEdge, out)
	s.UpdateChannelCrypto(0)
	initial := s.audioPolicy.sessions[a].policy
	if initial.Revision == 0 || initial.ForceTunnel || len(out.sessions) != 2 {
		t.Fatalf("initial policy=%+v, published=%v", initial, out.sessions)
	}
	if _, ok := s.chans.UpdateLinks(0, []uint32{bridge.ID}); !ok {
		t.Fatal("link to bridge")
	}
	if _, ok := s.chans.UpdateLinks(bridge.ID, []uint32{0, room.ID}); !ok {
		t.Fatal("link bridge to room")
	}
	s.RefreshAudioPolicy()
	mixed := s.audioPolicy.sessions[a].policy
	if mixed.Revision <= initial.Revision || !mixed.ForceTunnel || !s.shouldForceAudioTunnel(b) {
		t.Fatalf("transitively linked channels not mixed: initial=%+v mixed=%+v", initial, mixed)
	}
	s.RefreshAudioPolicy()
	if got := s.audioPolicy.sessions[a].policy; got.Revision != mixed.Revision {
		t.Fatal("unchanged policy unexpectedly advanced its revision")
	}
	if _, ok := s.chans.UpdateLinks(bridge.ID, []uint32{0}); !ok {
		t.Fatal("separate room")
	}
	s.RefreshAudioPolicy()
	if separated := s.audioPolicy.sessions[a].policy; separated.Revision <= mixed.Revision || separated.ForceTunnel || s.shouldForceAudioTunnel(b) {
		t.Fatalf("removed link did not restore independent UDP: %+v", separated)
	}
	if s.AudioServerInfo().UserCount != 2 {
		t.Fatalf("Core did not count both active sessions: %+v", s.AudioServerInfo())
	}
}
