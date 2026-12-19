package mumble

import (
	"context"
	"testing"

	"github.com/dchote/go-mumble-server/internal/auth"
	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/dchote/go-mumble-server/internal/identity"
	"github.com/dchote/go-mumble-server/pkg/mumble"
)

type closedRegistrationSink struct {
	recordingSink
	closed bool
}

func (s *closedRegistrationSink) Close() error { s.closed = true; return nil }

func TestUnregisterPreventsRemoteActivationAndOldCredentials(t *testing.T) {
	s := newACLTestServer(t)
	ctx := context.Background()
	hash, err := auth.HashArgon2id("old password")
	if err != nil {
		t.Fatal(err)
	}
	row, err := s.registeredUsers.Create(ctx, models.RegisteredUser{Name: "account", PasswordHash: hash, CertHash: "certificate"})
	if err != nil {
		t.Fatal(err)
	}
	instance := cluster.EdgeInstanceRef{EdgeID: "registration-edge", Generation: 1}
	if err := s.registry.RegisterEdge(instance.EdgeID, instance.Generation); err != nil {
		t.Fatal(err)
	}
	id := uint32(row.UserID)
	pending := s.AuthenticateRemote(ctx, instance, cluster.AuthRequest{ConnectionID: 1, Username: row.Name, CertHash: row.CertHash})
	if pending.Rejected || !pending.Session.Valid() {
		t.Fatalf("active registration was not admitted for sync: %v", pending)
	}
	if err := s.UnregisterLocalUser(ctx, id, func() error { return s.registeredUsers.Unregister(ctx, id) }); err != nil {
		t.Fatal(err)
	}
	sink := &closedRegistrationSink{}
	if err := s.TransportReadyRemote(ctx, instance, cluster.SessionEvent{Session: pending.Session}, sink); err == nil || !sink.closed || s.registry.Active(pending.Session) {
		t.Fatalf("pending generation activated after unregister: err=%v closed=%v", err, sink.closed)
	}
	if _, _, err := s.admitUser(ctx, mumble.User{UserID: id, Name: row.Name}, cluster.LocalEdgeID, nil); err == nil {
		t.Fatal("a pre-revocation authentication result was admitted locally")
	}
	for _, req := range []identity.AuthenticateRequest{{Username: row.Name, Password: "old password"}, {Username: row.Name, CertificateHash: row.CertHash}} {
		result, err := s.authority.Authenticate(ctx, req)
		if err != nil || result.Decision != identity.DecisionAllow || result.Identity.UserID != 0 {
			t.Fatalf("old credentials must not lead to registered identity: result=%v err=%v", result, err)
		}
	}
	newRow, err := s.registeredUsers.Create(ctx, models.RegisteredUser{Name: row.Name, CertHash: "new certificate"})
	if err != nil || newRow.UserID <= row.UserID {
		t.Fatalf("same name reused retired stable ID: %v, %v", newRow.UserID, err)
	}
	result, err := s.authority.Authenticate(ctx, identity.AuthenticateRequest{Username: row.Name, CertificateHash: row.CertHash})
	if err != nil || result.Decision != identity.DecisionDeny {
		t.Fatalf("old certificate recognized for new account: %v, %v", result, err)
	}
}
