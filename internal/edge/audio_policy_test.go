package edge

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/internal/config"
	"github.com/dchote/go-mumble-server/pkg/mumble/audio"
)

func TestAudioPolicyIgnoresWrongSessionRevisionAndLink(t *testing.T) {
	current, currentPeer := net.Pipe()
	defer current.Close()
	defer currentPeer.Close()
	stale, stalePeer := net.Pipe()
	defer stale.Close()
	defer stalePeer.Close()
	client := &RemoteCoreClient{conn: current, audioPolicyV1: true}
	er := NewEdgeRuntime(&config.Config{}, client)
	newRef := cluster.SessionRef{SessionID: 7, Generation: 11}
	oldRef := cluster.SessionRef{SessionID: 7, Generation: 10}
	er.bySession[newRef] = 1
	er.sessions[1] = coreSession{sessionID: newRef.SessionID, generation: newRef.Generation}
	check := func(revision uint64, force bool) {
		t.Helper()
		s := er.sessions[1]
		if s.audioRevision != revision || er.forceAudioTunnel(s) != force {
			t.Fatalf("revision=%d policy force=%t, want %d/%t", s.audioRevision, er.forceAudioTunnel(s), revision, force)
		}
	}
	apply := func(conn net.Conn, ref cluster.SessionRef, revision uint64, force bool) {
		t.Helper()
		update := cluster.AudioPolicyUpdate{Sessions: []cluster.SessionAudioPolicy{{Session: ref, Revision: revision, ForceTunnel: force}}}
		body, err := json.Marshal(update)
		if err != nil {
			t.Fatal(err)
		}
		if err := client.receiveAudioPolicies(conn, cluster.WireEnvelope{Type: cluster.WireAudioPolicy, Data: body}); err != nil {
			t.Fatal(err)
		}
	}
	check(0, true)
	apply(current, oldRef, 95, false)
	apply(stale, newRef, 99, false)
	check(0, true)
	apply(current, newRef, 50, false)
	check(50, false)
	apply(current, newRef, 60, true)
	apply(current, newRef, 55, false)
	check(60, true)
	apply(current, newRef, 70, false)
	check(70, false)
}

func TestAudioProbeSnapshotExpiryAndOldCoreBehavior(t *testing.T) {
	current, peer := net.Pipe()
	defer current.Close()
	defer peer.Close()
	client := &RemoteCoreClient{
		conn: current, audioPolicyV1: true,
		cfg:         RemoteCoreClientConfig{HeartbeatTimeout: time.Second},
		audioInfo:   &cluster.AudioServerInfo{UserCount: 2, MaxUsers: 31, MaxBandwidth: 64000},
		audioInfoAt: time.Now().Add(-2 * time.Second),
	}
	er := NewEdgeRuntime(&config.Config{MaxUsers: 91, MaxBandwidth: 120000}, client)
	probe := []byte{1, 8, 42, 16, 1}
	if reply, handled := ServerListPingReply(probe, er.audioProbeInfo); !handled || reply != nil {
		t.Fatalf("expired extended public probe leaked data: %x", reply)
	}
	if got := AuthenticatedPingReply(audio.WireProtobuf, probe, er.audioProbeInfo); !bytes.Equal(got, []byte{1, 8, 42}) {
		t.Fatalf("expired authenticated probe did not preserve timestamp: %x", got)
	}
	body := json.RawMessage(`{"server_info":{"user_count":3,"max_users":29,"max_bandwidth":48000}}`)
	if err := client.receiveAudioHeartbeat(current, cluster.WireEnvelope{Type: cluster.WireHeartbeat, Data: body}); err != nil {
		t.Fatal(err)
	}
	if info, ok := er.audioProbeInfo(); !ok || info.UserCount != 3 || info.MaxUsers != 29 || info.MaxBandwidth != 48000 {
		t.Fatalf("Core heartbeat snapshot=%+v, fresh=%t", info, ok)
	}
	client.audioPolicyV1 = false // old Core Ack accepted only control/voice
	if er.forceAudioTunnel(coreSession{}) {
		t.Fatal("old Core required a policy it cannot send")
	}
	if info, ok := er.audioProbeInfo(); !ok || info.MaxUsers != 91 || info.MaxBandwidth != 120000 {
		t.Fatalf("older Core probe lost compatible fallback: %+v, ok=%t", info, ok)
	}
}

type audioTestBackend struct {
	wireTestBackend
	connected chan cluster.VoiceTransport
}

func (b *audioTestBackend) EdgeConnected(_ cluster.EdgeInstanceRef, t cluster.VoiceTransport) {
	b.connected <- t
}
func (b *audioTestBackend) AudioServerInfo() cluster.AudioServerInfo {
	return cluster.AudioServerInfo{UserCount: 6, MaxUsers: 31, MaxBandwidth: 64000}
}

func TestNewCoreDoesNotSendAudioExtensionToOldEdge(t *testing.T) {
	serverTLS, clientTLS := wireTLS(t, "edge-a")
	backend := &audioTestBackend{connected: make(chan cluster.VoiceTransport, 1)}
	server := cluster.NewRemoteEdgeServerWithConfig(cluster.NewRegistry(), backend, cluster.RemoteEdgeServerConfig{
		ListenAddr: "127.0.0.1:0", TLSConfig: serverTLS, HeartbeatInterval: 10 * time.Millisecond, HeartbeatTimeout: time.Second,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer server.Close()
	go func() { _ = server.Start(ctx) }()
	for deadline := time.Now().Add(time.Second); server.Addr() == nil; {
		if time.Now().After(deadline) {
			t.Fatal("Core did not listen")
		}
		time.Sleep(time.Millisecond)
	}
	conn, err := tls.Dial("tcp", server.Addr().String(), clientTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if err := cluster.WriteWire(conn, cluster.WireHello, 1, cluster.Hello{
		Version: cluster.ProtocolVersion{Major: cluster.WireMajor}, EdgeID: "edge-a", Capabilities: []string{"control", "voice"},
	}); err != nil {
		t.Fatal(err)
	}
	env, err := cluster.ReadWire(conn)
	var ack cluster.HelloAck
	if err != nil || env.Type != cluster.WireHelloAck || cluster.DecodeWire(env, &ack) != nil || ack.Error != "" {
		t.Fatalf("old Edge rejected: %v %v", env.Type, err)
	}
	if ack.ServerInfo != nil || cluster.HasCapability(ack.Capabilities, cluster.CapabilityAudioPolicyV1) {
		t.Fatalf("unsolicited extension in Ack: %+v", ack)
	}
	transport := <-backend.connected
	transport.(cluster.AudioPolicyTransport).PublishAudioPolicies([]cluster.SessionAudioPolicy{{Session: cluster.SessionRef{SessionID: 1, Generation: 1}, Revision: 1}})
	env, err = cluster.ReadWire(conn)
	if err != nil || env.Type != cluster.WireHeartbeat || len(env.Data) != 0 {
		t.Fatalf("old Edge received new frame or Heartbeat payload: %+v err=%v", env, err)
	}
}

func TestNewEdgeNegotiatesWithOldCore(t *testing.T) {
	serverTLS, clientTLS := wireTLS(t, "edge-a")
	registry := cluster.NewRegistry()
	backend := &wireTestBackend{registry: registry}
	server := cluster.NewRemoteEdgeServerWithConfig(registry, backend, cluster.RemoteEdgeServerConfig{
		ListenAddr: "127.0.0.1:0", TLSConfig: serverTLS, HeartbeatInterval: 20 * time.Millisecond, HeartbeatTimeout: time.Second,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer server.Close()
	go func() { _ = server.Start(ctx) }()
	for deadline := time.Now().Add(time.Second); server.Addr() == nil; {
		if time.Now().After(deadline) {
			t.Fatal("Core did not listen")
		}
		time.Sleep(time.Millisecond)
	}
	client, err := NewRemoteCoreClientWithConfig(RemoteCoreClientConfig{Address: server.Addr().String(), TLSConfig: clientTLS, EdgeID: "edge-a", HeartbeatInterval: 20 * time.Millisecond, HeartbeatTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	er := NewEdgeRuntime(&config.Config{MaxUsers: 91, MaxBandwidth: 120000}, client)
	go func() { _ = client.Start(ctx) }()
	for deadline := time.Now().Add(time.Second); !client.EdgeInstance().Valid(); {
		if time.Now().After(deadline) {
			t.Fatal("Edge did not negotiate with old Core")
		}
		time.Sleep(time.Millisecond)
	}
	if info, ok := er.audioProbeInfo(); !ok || info.MaxUsers != 91 || info.MaxBandwidth != 120000 || er.forceAudioTunnel(coreSession{}) {
		t.Fatalf("old Core fallback info=%+v available=%t", info, ok)
	}
}
