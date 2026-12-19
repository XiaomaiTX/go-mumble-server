package edge

import (
	"context"
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/dchote/go-mumble-server/internal/cluster"
	ma "github.com/dchote/go-mumble-server/pkg/mumble/audio"
)

func TestUserStatsMailboxCoalescesAndPrioritizesControl(t *testing.T) {
	client, err := NewRemoteCoreClientWithConfig(RemoteCoreClientConfig{Address: "localhost:1", QueueSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	_ = b.SetReadDeadline(time.Now().Add(2 * time.Second))
	first := cluster.SessionRef{SessionID: 3, Generation: 7}
	second := cluster.SessionRef{SessionID: 4, Generation: 8}
	client.conn, client.userStatsV1 = a, true
	client.sessions[12], client.sessions[14] = first, second
	initial, latest := uint32(5), uint32(8)
	client.queueUserStats(12, first, cluster.UserStatsSnapshot{TCPPackets: &initial})
	client.queueUserStats(12, first, cluster.UserStatsSnapshot{TCPPackets: &latest})
	client.queueUserStats(14, second, cluster.UserStatsSnapshot{TCPPackets: &initial})
	if got := len(client.userStatsOut.pending); got != 1 {
		t.Fatalf("backpressure did not bound mailbox: %d", got)
	}
	if err := client.send(cluster.WireHeartbeat, 0, nil, false); err != nil {
		t.Fatalf("telemetry prevented a heartbeat: %v", err)
	}
	done := make(chan struct{})
	finished := make(chan error, 1)
	go func() { finished <- client.writeLoop(a, done) }()
	defer func() {
		close(done)
		_ = a.Close()
		<-finished
	}()
	env, err := cluster.ReadWire(b)
	if err != nil || env.Type != cluster.WireHeartbeat {
		t.Fatalf("telemetry preceded pending control: %v %v", env.Type, err)
	}
	env, err = cluster.ReadWire(b)
	if err != nil || env.Type != cluster.WireUserStatsUp {
		t.Fatalf("telemetry missing: %v %v", env.Type, err)
	}
	var up cluster.UserStatsUp
	if err := cluster.DecodeWire(env, &up); err != nil || up.Session != first || up.ConnectionID != 12 || up.Sample.TCPPackets == nil || *up.Sample.TCPPackets != latest {
		t.Fatalf("expected latest sample for exact ref: %+v %v", up, err)
	}
}

type statsWireBackend struct {
	*wireTestBackend
	reports chan cluster.UserStatsUp
}

func (b *statsWireBackend) ReportRemoteUserStats(_ cluster.EdgeInstanceRef, up cluster.UserStatsUp) {
	b.reports <- up
}

func TestUserStatsNegotiatesBothDirectionsAndRejectsWrongConnection(t *testing.T) {
	for _, mode := range []string{"both", "old-core", "old-edge"} {
		t.Run(mode, func(t *testing.T) {
			serverTLS, clientTLS := wireTLS(t, "edge-a")
			registry := cluster.NewRegistry()
			old := &wireTestBackend{registry: registry, ready: make(chan struct{}), voice: make(chan cluster.VoiceUp, 1)}
			stats := &statsWireBackend{wireTestBackend: old, reports: make(chan cluster.UserStatsUp, 2)}
			var backend cluster.RemoteEdgeBackend = stats
			if mode == "old-core" {
				backend = old
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			core := cluster.NewRemoteEdgeServerWithConfig(registry, backend, cluster.RemoteEdgeServerConfig{
				ListenAddr: "127.0.0.1:0", TLSConfig: serverTLS,
			})
			defer core.Close()
			go func() { _ = core.Start(ctx) }()
			for core.Addr() == nil {
				select {
				case <-ctx.Done():
					t.Fatal("Core didn't listen")
				case <-time.After(time.Millisecond):
				}
			}
			if mode == "old-edge" {
				emulateOldStatsEdge(t, ctx, core.Addr(), clientTLS)
				select {
				case got := <-stats.reports:
					t.Fatalf("accepted a non-negotiated telemetry frame: %+v", got)
				default:
				}
				return
			}
			client, err := NewRemoteCoreClientWithConfig(RemoteCoreClientConfig{
				Address: core.Addr().String(), TLSConfig: clientTLS, EdgeID: "edge-a",
			})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			go func() { _ = client.Start(ctx) }()
			for !client.EdgeInstance().Valid() {
				select {
				case <-ctx.Done():
					t.Fatal("Edge didn't connect")
				case <-time.After(time.Millisecond):
				}
			}
			res, err := client.Authenticate(ctx, AuthForward{ConnID: 7, Username: "u"})
			if err != nil || res.Rejected {
				t.Fatalf("authenticate failed: %+v %v", res, err)
			}
			ref := cluster.SessionRef{SessionID: res.SessionID, Generation: res.Generation}
			if mode == "both" {
				if err := client.send(cluster.WireUserStatsUp, 0, cluster.UserStatsUp{ConnectionID: 9, Session: ref}, false); err != nil {
					t.Fatal(err)
				}
			}
			zero := uint32(0)
			client.queueUserStats(7, ref, cluster.UserStatsSnapshot{TCPPackets: &zero})
			if mode == "both" {
				select {
				case up := <-stats.reports:
					if up.ConnectionID != 7 || up.Session != ref || up.Sample.TCPPackets == nil || *up.Sample.TCPPackets != 0 {
						t.Fatalf("wrong connection was accepted, or zero omitted: %+v", up)
					}
				case <-ctx.Done():
					t.Fatal("negotiated stats didn't reach Core")
				}
			} else {
				client.mu.RLock()
				negotiated, queued := client.userStatsV1, len(client.userStatsOut.pending)
				client.mu.RUnlock()
				if negotiated || queued != 0 {
					t.Fatal("new Edge tried to publish stats to old Core")
				}
			}
			if err := client.VoiceUp(ctx, ref, ma.Frame{OpusData: []byte{1}}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-old.voice:
			case <-ctx.Done():
				t.Fatal("old or invalid telemetry prevented normal data")
			}
		})
	}
}

func emulateOldStatsEdge(t *testing.T, ctx context.Context, addr net.Addr, cfg *tls.Config) {
	t.Helper()
	conn, err := (&tls.Dialer{Config: cfg}).DialContext(ctx, "tcp", addr.String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	write := func(kind cluster.WireType, value any) {
		t.Helper()
		if err := cluster.WriteWire(conn, kind, 1, value); err != nil {
			t.Fatal(err)
		}
	}
	read := func(kind cluster.WireType, dst any) {
		t.Helper()
		env, err := cluster.ReadWire(conn)
		if err != nil || env.Type != kind || cluster.DecodeWire(env, dst) != nil {
			t.Fatalf("expected %s; got %v %v", kind, env.Type, err)
		}
	}
	write(cluster.WireHello, cluster.Hello{Version: cluster.ProtocolVersion{Major: cluster.WireMajor}, EdgeID: "edge-a", Capabilities: []string{"control", "voice"}})
	var ack cluster.HelloAck
	read(cluster.WireHelloAck, &ack)
	if cluster.HasCapability(ack.Capabilities, cluster.CapabilityUserStatsV1) {
		t.Fatal("Core advertised stats support to legacy Edge")
	}
	write(cluster.WireAuthRequest, cluster.AuthRequest{ConnectionID: 1, Username: "test"})
	var res cluster.AuthResponse
	read(cluster.WireAuthResult, &res)
	if res.Rejected || !res.Session.Valid() {
		t.Fatalf("legacy Edge login failed: %+v", res)
	}
	write(cluster.WireUserStatsUp, cluster.UserStatsUp{ConnectionID: 1, Session: res.Session})
	write(cluster.WireAuthRequest, cluster.AuthRequest{ConnectionID: 2, Username: "test"})
	read(cluster.WireAuthResult, &res)
	if res.Rejected {
		t.Fatalf("non-negotiated stats frame interrupted control: %+v", res)
	}
}
