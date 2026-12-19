package app

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dchote/go-mumble-server/internal/acl"
	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/internal/config"
	"github.com/dchote/go-mumble-server/internal/database"
	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/dchote/go-mumble-server/internal/edge"
	pm "github.com/dchote/go-mumble-server/pkg/mumble"
	"github.com/dchote/go-mumble-server/pkg/mumble/crypto"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/messages"
)

func TestCoreAndRemoteEdgeMumbleLogin(t *testing.T) {
	identity := distributedTestIdentity(t, "edge-a")
	coreCfg, _ := config.Load("")
	coreCfg.Mode = config.ModeCore
	coreCfg.Host = "127.0.0.1"
	coreCfg.MumblePort = freePort(t)
	coreCfg.RESTPort = freePort(t)
	coreCfg.DatabasePath = filepath.Join(t.TempDir(), "core.sqlite")
	coreCfg.EdgeListenAddr = net.JoinHostPort("127.0.0.1", itoa(freePort(t)))
	coreCfg.EdgeTLSCertPath = identity.serverCert
	coreCfg.EdgeTLSKeyPath = identity.serverKey
	coreCfg.EdgeClientCAPath = identity.ca
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	coreApp, err := Build(ctx, coreCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = coreApp.Run(ctx) }()
	t.Cleanup(func() { _ = coreApp.Shutdown(context.Background()) })
	edgeCfg, _ := config.Load("")
	edgeCfg.Mode = config.ModeEdge
	edgeCfg.Host = "127.0.0.1"
	edgeCfg.MumblePort = freePort(t)
	edgeCfg.CoreAddress = coreCfg.EdgeListenAddr
	edgeCfg.EdgeID = "edge-a"
	edgeCfg.CoreCACertPath = identity.ca
	edgeCfg.EdgeClientCertPath = identity.edgeCert
	edgeCfg.EdgeClientKeyPath = identity.edgeKey
	edgeCfg.CoreServerName = "core.test"
	edgeCfg.EdgeReconnectMin = 10 * time.Millisecond
	edgeCfg.EdgeReconnectMax = 20 * time.Millisecond
	edgeApp, err := Build(ctx, edgeCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = edgeApp.Run(ctx) }()
	t.Cleanup(func() { _ = edgeApp.Shutdown(context.Background()) })
	remote := edgeApp.RemoteCore.(*edge.RemoteCoreClient)
	deadline := time.Now().Add(4 * time.Second)
	for !remote.EdgeInstance().Valid() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !remote.EdgeInstance().Valid() {
		t.Fatal("edge did not register with Core")
	}
	client, err := tls.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(edgeCfg.MumblePort)), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	kind, _, err := protocol.ReadPacket(client)
	if err != nil || kind != protocol.MessageVersion {
		t.Fatalf("banner kind=%d err=%v", kind, err)
	}
	if err = protocol.WriteMessage(client, protocol.MessageVersion, &messages.Version{VersionV2: edge.ProtocolVersionV2, Release: "integration"}); err != nil {
		t.Fatal(err)
	}
	if err = protocol.WriteMessage(client, protocol.MessageAuthenticate, &messages.Authenticate{Username: "remote-user", Opus: true}); err != nil {
		t.Fatal(err)
	}
	var session uint32
	configured := false
	channels := 0
	users := 0
	for session == 0 || !configured {
		kind, payload, readErr := protocol.ReadPacket(client)
		if readErr != nil {
			t.Fatal(readErr)
		}
		switch kind {
		case protocol.MessageReject:
			var reject messages.Reject
			_ = reject.Unmarshal(payload)
			t.Fatalf("rejected: %s", reject.Reason)
		case protocol.MessageChannelState:
			channels++
		case protocol.MessageUserState:
			users++
		case protocol.MessageServerSync:
			var sync messages.ServerSync
			if err = sync.Unmarshal(payload); err != nil {
				t.Fatal(err)
			}
			session = sync.Session
		case protocol.MessageServerConfig:
			configured = true
		}
	}
	if channels == 0 || users == 0 {
		t.Fatalf("incomplete remote sync: channels=%d users=%d", channels, users)
	}
	if _, ok := coreApp.Server.Mumble().UserManager().Snapshot(session); !ok {
		t.Fatal("remote session missing from authoritative Core")
	}
	deadline = time.Now().Add(time.Second)
	var ref cluster.SessionRef
	var ok bool
	for time.Now().Before(deadline) {
		ref, ok = coreApp.Server.Mumble().Registry().Ref(session)
		if ok && coreApp.Server.Mumble().Registry().Active(ref) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !ok || !coreApp.Server.Mumble().Registry().Active(ref) {
		t.Fatal("remote session was not committed Active")
	}
}

func itoa(v int) string { return new(big.Int).SetInt64(int64(v)).String() }

type distributedIdentity struct {
	ca, serverCert, serverKey, edgeCert, edgeKey, secondEdgeCert, secondEdgeKey string
}

func distributedTestIdentity(t *testing.T, edgeID string) distributedIdentity {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caT := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "distributed-test-ca"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	caDER, _ := x509.CreateCertificate(rand.Reader, caT, caT, &caKey.PublicKey, caKey)
	issue := func(serial int64, cn string, dns []string, usage x509.ExtKeyUsage) ([]byte, []byte) {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: cn}, DNSNames: dns, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}}
		der, _ := x509.CreateCertificate(rand.Reader, tmpl, caT, &key.PublicKey, caKey)
		keyDER, _ := x509.MarshalECPrivateKey(key)
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	}
	serverCert, serverKey := issue(2, "core.test", []string{"core.test"}, x509.ExtKeyUsageServerAuth)
	edgeCert, edgeKey := issue(3, edgeID, []string{edgeID}, x509.ExtKeyUsageClientAuth)
	secondEdgeCert, secondEdgeKey := issue(4, "edge-b", []string{"edge-b"}, x509.ExtKeyUsageClientAuth)
	id := distributedIdentity{}
	files := map[*string]struct {
		name string
		data []byte
	}{&id.ca: {"ca.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})}, &id.serverCert: {"server.crt", serverCert}, &id.serverKey: {"server.key", serverKey}, &id.edgeCert: {"edge.crt", edgeCert}, &id.edgeKey: {"edge.key", edgeKey}, &id.secondEdgeCert: {"edge-b.crt", secondEdgeCert}, &id.secondEdgeKey: {"edge-b.key", secondEdgeKey}}
	for target, f := range files {
		*target = filepath.Join(dir, f.name)
		if err := os.WriteFile(*target, f.data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// The automated peer uses literal Mumble UDP audio fields; it does not reuse
// the server encoder to construct the expected result or claim desktop-client
// playback validation.
func TestAudioWireAcrossTopologies(t *testing.T) {
	for _, topology := range []struct {
		name   string
		mode   config.RuntimeMode
		remote bool
	}{
		{"standalone", config.ModeStandalone, false},
		{"core-local", config.ModeCore, false},
		{"two-edges", config.ModeCore, true},
	} {
		t.Run(topology.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			id := distributedTestIdentity(t, "edge-a")
			cfg, err := config.Load("")
			if err != nil {
				t.Fatal(err)
			}
			cfg.Mode = topology.mode
			cfg.Host, cfg.MumblePort, cfg.RESTPort = "127.0.0.1", freePort(t), freePort(t)
			cfg.DatabasePath = filepath.Join(t.TempDir(), "voice.sqlite")
			cfg.EdgeListenAddr = net.JoinHostPort(cfg.Host, itoa(freePort(t)))
			cfg.EdgeTLSCertPath, cfg.EdgeTLSKeyPath, cfg.EdgeClientCAPath = id.serverCert, id.serverKey, id.ca
			cfg.MaxUsers, cfg.MaxBandwidth = 31, 64000
			db, err := database.Open(cfg.DatabasePath)
			if err != nil {
				t.Fatal(err)
			}
			if err := config.EnsureServerConfig(db, 1, cfg); err != nil {
				t.Fatal(err)
			}
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
			cfg.EdgeHeartbeatInterval, cfg.EdgeHeartbeatTimeout = 25*time.Millisecond, 2*time.Second
			core := runAudioApp(t, ctx, cfg)
			ms := core.Server.Mumble()
			room := ms.ChanManager().Create(0, "linked room", "", 0, false, 0)
			if room == nil {
				t.Fatal("create linked room")
			}
			ports := []int{cfg.MumblePort, cfg.MumblePort}
			if topology.remote {
				for i, item := range []struct{ name, cert, key string }{{"edge-a", id.edgeCert, id.edgeKey}, {"edge-b", id.secondEdgeCert, id.secondEdgeKey}} {
					edgeCfg, err := config.Load("")
					if err != nil {
						t.Fatal(err)
					}
					edgeCfg.Mode, edgeCfg.Host, edgeCfg.MumblePort = config.ModeEdge, "127.0.0.1", freePort(t)
					edgeCfg.CoreAddress, edgeCfg.EdgeID, edgeCfg.CoreServerName = cfg.EdgeListenAddr, item.name, "core.test"
					edgeCfg.CoreCACertPath, edgeCfg.EdgeClientCertPath, edgeCfg.EdgeClientKeyPath = id.ca, item.cert, item.key
					edgeCfg.MaxUsers, edgeCfg.MaxBandwidth = 91, 120000 // intentionally different from Core
					edgeCfg.EdgeHeartbeatInterval, edgeCfg.EdgeHeartbeatTimeout = 25*time.Millisecond, 2*time.Second
					edgeCfg.EdgeReconnectMin, edgeCfg.EdgeReconnectMax = 5*time.Millisecond, 20*time.Millisecond
					r := runAudioApp(t, ctx, edgeCfg).RemoteCore.(*edge.RemoteCoreClient)
					waitAudioState(t, "Edge register", func() bool { return r.EdgeInstance().Valid() })
					ports[i] = edgeCfg.MumblePort
					assertAudioServerProbe(t, ports[i], 0, 31, 64000) // HelloAck snapshot
				}
			}

			a := connectAudioPeer(t, ports[0], "voice-old", false, false)
			b := connectAudioPeer(t, ports[1], "voice-modern", true, false)
			waitAudioState(t, "both clients active", func() bool { return ms.Registry().ActiveCount() == 2 })
			// Use explicit UDP probes to learn routable endpoints, then validate
			// update from Core's heartbeat rather than either Edge's local count.
			a.waitPing(t, false, 2)
			b.waitPing(t, true, 2)
			for _, port := range ports {
				assertAudioServerProbe(t, port, 2, 31, 64000)
			}
			a.sendUDP(t, upstreamAudio(false, 0))
			b.expectUDP(t, downstreamAudio(true, a.sid, 0, true, false))
			b.sendUDP(t, upstreamAudio(true, 0))
			a.expectUDP(t, downstreamAudio(false, b.sid, 0, true, false))

			// A fresh peer sends tunneled audio without having learned a UDP
			// endpoint. Responses to it must also use its original wire mode.
			tcpOnly := connectAudioPeer(t, ports[1], "voice-tcp-only", true, false)
			waitAudioState(t, "TCP peer active", func() bool { return ms.Registry().ActiveCount() == 3 })
			a.sendUDP(t, upstreamAudio(false, 0))
			b.expectUDP(t, downstreamAudio(true, a.sid, 0, true, false))
			tcpOnly.expectTCP(t, downstreamAudio(true, a.sid, 0, true, false))
			// Split-owned ingress also accepts the same modern payload on TCP.
			tcpOnly.sendTCP(t, protocol.MessageUDPTunnel, upstreamAudio(true, 0))
			a.expectUDP(t, downstreamAudio(false, tcpOnly.sid, 0, true, false))
			b.expectUDP(t, downstreamAudio(true, tcpOnly.sid, 0, true, false))
			_ = tcpOnly.tcp.Close()
			waitAudioState(t, "TCP peer left", func() bool { return ms.Registry().ActiveCount() == 2 })

			// Rebinding must move downstream UDP to the new client socket.
			a.rebindUDP(t)
			a.waitPing(t, false, 2)
			b.sendUDP(t, upstreamAudio(true, 0))
			a.expectUDP(t, downstreamAudio(false, b.sid, 0, true, false))

			// Mixed crypto suppresses probes and routes both already UDP-bound
			// clients over TCP; reconnecting as homogeneous restores UDP.
			lite := connectAudioPeer(t, ports[1], "voice-lite", true, true)
			waitAudioState(t, "mixed crypto active", func() bool { return ms.ChannelCryptoMode(0) == "mixed" })
			a.waitSuppressed(t)
			b.waitSuppressed(t)
			a.sendTCP(t, protocol.MessageUDPTunnel, upstreamAudio(false, 0))
			b.expectTCP(t, downstreamAudio(true, a.sid, 0, true, false))
			b.sendTCP(t, protocol.MessageUDPTunnel, upstreamAudio(true, 0))
			a.expectTCP(t, downstreamAudio(false, b.sid, 0, true, false))
			_ = lite.tcp.Close()
			waitAudioState(t, "Lite peer left", func() bool { return ms.Registry().ActiveCount() == 2 })
			a.waitPing(t, false, 2)
			b.waitPing(t, true, 2)

			// Across edges, preserve position for equal contexts and strip for
			// a different one; Whisper still reaches its explicitly named peer.
			b.sendMessage(t, protocol.MessageUserState, &messages.UserState{PluginContext: []byte("other"), SetFields: messages.UserStateSetPluginContext})
			waitAudioState(t, "Core received plugin context", func() bool {
				u, ok := ms.UserManager().Snapshot(b.sid)
				return ok && string(u.PluginContext) == "other"
			})
			a.sendMessage(t, protocol.MessageVoiceTarget, &messages.VoiceTarget{ID: 1, Targets: []messages.VoiceTargetTarget{{Session: []uint32{b.sid}}}})
			a.sendTCP(t, protocol.MessageUDPTunnel, upstreamAudio(false, 1))
			b.expectUDP(t, downstreamAudio(true, a.sid, 2, false, false))

			// Move the listener away, and verify its volume and context on the
			// wire, rather than asserting only that registration succeeded.
			b.sendMessage(t, protocol.MessageUserState, &messages.UserState{ChannelID: room.ID, SetFields: messages.UserStateSetChannelID})
			b.sendMessage(t, protocol.MessageUserState, &messages.UserState{
				ListeningChannelAdd:       []uint32{0},
				ListeningVolumeAdjustment: []messages.VolumeAdjustment{{ListeningChannel: 0, VolumeAdjustment: .5}},
			})
			b.readTCP(t, func(typ protocol.MessageType, payload []byte) bool {
				var us messages.UserState
				return typ == protocol.MessageUserState && us.Unmarshal(payload) == nil && len(us.ListeningVolumeAdjustment) == 1
			})
			a.sendUDP(t, upstreamAudio(false, 0))
			b.expectUDP(t, downstreamAudio(true, a.sid, 3, false, true))
			b.sendMessage(t, protocol.MessageUserState, &messages.UserState{ListeningChannelRemove: []uint32{0}})
			b.readTCP(t, func(typ protocol.MessageType, payload []byte) bool {
				var us messages.UserState
				return typ == protocol.MessageUserState && us.Unmarshal(payload) == nil && len(us.ListeningChannelRemove) == 1
			})

			// Change links via the Core's same post-commit hook used by channel
			// handlers. Verify routing and denial on the linked destination.
			if _, ok := ms.ChanManager().UpdateLinks(0, []uint32{room.ID}); !ok {
				t.Fatal("link channels")
			}
			ms.RefreshAudioPolicy()
			a.sendUDP(t, upstreamAudio(false, 0))
			b.expectUDP(t, downstreamAudio(true, a.sid, 0, false, false))
			if err = acl.CreateACL(core.DB, &models.ChannelACL{ServerID: 1, ChannelID: uint(room.ID), ApplyHere: true, GroupName: "all", Deny: uint32(pm.PermissionSpeak | pm.PermissionWhisper)}); err != nil {
				t.Fatal(err)
			}
			ms.ACLEvaluator().InvalidateCache()
			a.sendTCP(t, protocol.MessageUDPTunnel, upstreamAudio(false, 0))
			a.sendTCP(t, protocol.MessageUDPTunnel, upstreamAudio(false, 1))
			if got, err := b.readUDP(time.Now().Add(100 * time.Millisecond)); !isAudioTimeout(err) {
				t.Fatalf("ACL-denied UDP voice: %x, error=%v", got, err)
			}
			b.expectNoTunneledVoice(t)

			// Re-authentication must not pick up the previous endpoint/policy.
			before, _ := ms.Registry().Ref(b.sid)
			_ = b.tcp.Close()
			waitAudioState(t, "previous generation disconnected", func() bool { return !ms.Registry().Active(before) })
			reconnected := connectAudioPeer(t, ports[1], "voice-modern", true, false)
			waitAudioState(t, "new generation active", func() bool {
				after, ok := ms.Registry().Ref(reconnected.sid)
				return ok && after != before && ms.Registry().Active(after)
			})
			reconnected.waitPing(t, true, 2)
		})
	}
}

func runAudioApp(t *testing.T, ctx context.Context, cfg *config.Config) *App {
	t.Helper()
	app, err := Build(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- app.Run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		shutdownCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		if err := app.Shutdown(shutdownCtx); err != nil {
			t.Errorf("shutdown: %v", err)
		}
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("runtime: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("runtime shutdown timed out")
		}
	})
	return app
}

func waitAudioState(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func assertAudioServerProbe(t *testing.T, port, users, maxUsers, bandwidth int) {
	t.Helper()
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
	u, err := net.DialUDP("udp4", nil, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	var req [12]byte
	binary.BigEndian.PutUint64(req[4:], 0x0102030405060708)
	want := binary.BigEndian.AppendUint32(nil, 0x010500)
	want = append(want, req[4:]...)
	want = binary.BigEndian.AppendUint32(want, uint32(users))
	want = binary.BigEndian.AppendUint32(want, uint32(maxUsers))
	want = binary.BigEndian.AppendUint32(want, uint32(bandwidth))
	modernReq := []byte{1, 8, 42, 16, 1}
	modernWant := binary.AppendUvarint([]byte{1, 8, 42, 0x18}, 1<<48|5<<32)
	modernWant = binary.AppendUvarint(append(modernWant, 0x20), uint64(users))
	modernWant = binary.AppendUvarint(append(modernWant, 0x28), uint64(maxUsers))
	modernWant = binary.AppendUvarint(append(modernWant, 0x30), uint64(bandwidth))
	for _, probe := range []struct{ req, want []byte }{{req[:], want}, {modernReq, modernWant}} {
		buf := make([]byte, 128)
		waitAudioState(t, "Core server-list metadata", func() bool {
			if _, e := u.Write(probe.req); e != nil {
				t.Fatal(e)
			}
			_ = u.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
			n, e := u.Read(buf)
			return e == nil && bytes.Equal(buf[:n], probe.want)
		})
	}
}

type automatedAudioPeer struct {
	tcp    net.Conn
	udp    *net.UDPConn
	port   int
	sid    uint32
	modern bool
	crypt  *crypto.CryptState
}

func connectAudioPeer(t *testing.T, port int, name string, modern, lite bool) *automatedAudioPeer {
	t.Helper()
	// Each test owns ephemeral TLS certificates/listeners; the Core↔Edge
	// links still validate both mTLS certificates.
	tcp, err := tls.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(port)), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcp.Close() })
	p := &automatedAudioPeer{tcp: tcp, port: port, modern: modern}
	p.rebindUDP(t)
	_ = tcp.SetReadDeadline(time.Now().Add(3 * time.Second))
	kind, data, err := protocol.ReadPacket(tcp)
	var banner messages.Version
	if err != nil || kind != protocol.MessageVersion || banner.Unmarshal(data) != nil || banner.VersionV1 != 0x010500 || banner.VersionV2 != 1<<48|5<<32 {
		t.Fatalf("invalid banner: kind=%v version=%x/%x err=%v", kind, banner.VersionV1, banner.VersionV2, err)
	}
	v := &messages.Version{VersionV1: 1<<16 | 4<<8 | 230}
	if modern {
		v = &messages.Version{VersionV2: 1<<48 | 5<<32 | 915<<16}
	}
	if lite {
		v.CryptoModes = 1
	}
	p.sendMessage(t, protocol.MessageVersion, v)
	p.sendMessage(t, protocol.MessageAuthenticate, &messages.Authenticate{Username: name, Opus: true})
	p.readTCP(t, func(kind protocol.MessageType, data []byte) bool {
		switch kind {
		case protocol.MessageCryptSetup:
			var setup messages.CryptSetup
			if err := setup.Unmarshal(data); err != nil {
				t.Fatal(err)
			}
			mode := crypto.ModeLegacy
			if lite {
				mode = crypto.ModeLite
			}
			p.crypt = crypto.NewCryptState(mode)
			if err := p.crypt.SetKey(setup.Key, setup.ClientNonce, setup.ServerNonce); err != nil {
				t.Fatal(err)
			}
		case protocol.MessageServerSync:
			var sync messages.ServerSync
			if err := sync.Unmarshal(data); err != nil {
				t.Fatal(err)
			}
			p.sid = sync.Session
		case protocol.MessageServerConfig:
			if p.crypt == nil || p.sid == 0 {
				t.Fatal("incomplete audio session setup")
			}
			return true
		}
		return false
	})
	return p
}

func (p *automatedAudioPeer) rebindUDP(t *testing.T) {
	t.Helper()
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p.port}
	u, err := net.DialUDP("udp4", nil, addr)
	if err != nil {
		t.Fatal(err)
	}
	if p.udp != nil {
		_ = p.udp.Close()
	}
	p.udp = u
	t.Cleanup(func() { _ = u.Close() })
}

func (p *automatedAudioPeer) readTCP(t *testing.T, match func(protocol.MessageType, []byte) bool) {
	t.Helper()
	_ = p.tcp.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		kind, data, err := protocol.ReadPacket(p.tcp)
		if err != nil {
			t.Fatal(err)
		}
		if kind == protocol.MessageReject || kind == protocol.MessagePermissionDenied {
			t.Fatalf("unexpected control rejection %v: %x", kind, data)
		}
		if match(kind, data) {
			return
		}
	}
}

func (p *automatedAudioPeer) sendMessage(t *testing.T, kind protocol.MessageType, msg messages.Message) {
	t.Helper()
	data, err := msg.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	p.sendTCP(t, kind, data)
}

func (p *automatedAudioPeer) sendTCP(t *testing.T, kind protocol.MessageType, data []byte) {
	t.Helper()
	if err := protocol.WritePacket(p.tcp, kind, data); err != nil {
		t.Fatal(err)
	}
}

func (p *automatedAudioPeer) sendUDP(t *testing.T, data []byte) {
	t.Helper()
	enc := make([]byte, len(data)+p.crypt.Overhead())
	if err := p.crypt.Encrypt(enc, data); err != nil {
		t.Fatal(err)
	}
	if _, err := p.udp.Write(enc); err != nil {
		t.Fatal(err)
	}
}

func (p *automatedAudioPeer) readUDP(deadline time.Time) ([]byte, error) {
	_ = p.udp.SetReadDeadline(deadline)
	var enc, plain [2048]byte
	n, err := p.udp.Read(enc[:])
	if err != nil {
		return nil, err
	}
	if err := p.crypt.Decrypt(plain[:], enc[:n]); err != nil {
		return nil, err
	}
	return plain[:n-p.crypt.Overhead()], nil
}

func (p *automatedAudioPeer) expectUDP(t *testing.T, want []byte) {
	t.Helper()
	got, err := p.readUDP(time.Now().Add(3 * time.Second))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("UDP voice got=%x want=%x err=%v", got, want, err)
	}
}

func (p *automatedAudioPeer) expectTCP(t *testing.T, want []byte) {
	t.Helper()
	p.readTCP(t, func(kind protocol.MessageType, data []byte) bool {
		if kind != protocol.MessageUDPTunnel {
			return false
		}
		if !bytes.Equal(data, want) {
			t.Fatalf("TCP audio got=%x want=%x", data, want)
		}
		return true
	})
}

func (p *automatedAudioPeer) expectNoTunneledVoice(t *testing.T) {
	t.Helper()
	_ = p.tcp.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	for {
		kind, data, err := protocol.ReadPacket(p.tcp)
		if isAudioTimeout(err) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if kind == protocol.MessageUDPTunnel {
			t.Fatalf("ACL-denied tunneled voice: %x", data)
		}
	}
}

func (p *automatedAudioPeer) pingRequest(extended bool) []byte {
	if !p.modern {
		return []byte{0x20, 42}
	}
	if extended {
		return []byte{1, 8, 42, 16, 1}
	}
	return []byte{1, 8, 42}
}

func (p *automatedAudioPeer) waitPing(t *testing.T, extended bool, active int) {
	t.Helper()
	want := p.pingRequest(false)
	if extended {
		want = binary.AppendUvarint(append(want, 0x18), 1<<48|5<<32)
		want = append(want, 0x20, byte(active), 0x28, 31, 0x30)
		want = binary.AppendUvarint(want, 64000)
	}
	waitAudioState(t, "encrypted Ping echo", func() bool {
		p.sendUDP(t, p.pingRequest(extended))
		got, err := p.readUDP(time.Now().Add(40 * time.Millisecond))
		if err != nil && !isAudioTimeout(err) {
			t.Fatal(err)
		}
		return err == nil && bytes.Equal(got, want)
	})
}

func (p *automatedAudioPeer) waitSuppressed(t *testing.T) {
	t.Helper()
	misses := 0
	waitAudioState(t, "encrypted Ping suppression", func() bool {
		p.sendUDP(t, p.pingRequest(false))
		_, err := p.readUDP(time.Now().Add(50 * time.Millisecond))
		if isAudioTimeout(err) {
			misses++
		} else if err == nil {
			misses = 0
		} else {
			t.Fatal(err)
		}
		return misses == 2
	})
}

func isAudioTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

var positionalGolden = []byte{0, 0, 0x80, 0x3f, 0, 0, 0, 0x40, 0, 0, 0x40, 0x40}

func upstreamAudio(modern bool, target byte) []byte {
	if !modern {
		return append([]byte{0x80 | target, 7, 0xa0, 2, 0xab, 0xcd}, positionalGolden...)
	}
	b := append([]byte{0, 0x08, target, 0x20, 7, 0x2a, 2, 0xab, 0xcd, 0x32, 12}, positionalGolden...)
	return append(b, 0x80, 1, 1)
}

func downstreamAudio(modern bool, sender uint32, context byte, position, halfVolume bool) []byte {
	if !modern {
		// At most a handful of test sessions; fits the one-byte Legacy varint.
		b := []byte{0x80 | context, byte(sender), 7, 0xa0, 2, 0xab, 0xcd}
		if position {
			b = append(b, positionalGolden...)
		}
		return b
	}
	b := binary.AppendUvarint([]byte{0, 0x10, context, 0x18}, uint64(sender))
	b = append(b, 0x20, 7, 0x2a, 2, 0xab, 0xcd)
	if position {
		b = append(append(b, 0x32, 12), positionalGolden...)
	}
	if halfVolume {
		b = append(b, 0x3d, 0, 0, 0, 0x3f)
	}
	return append(b, 0x80, 1, 1)
}
