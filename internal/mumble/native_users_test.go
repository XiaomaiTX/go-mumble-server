package mumble

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/dchote/go-mumble-server/internal/acl"
	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/internal/database"
	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/dchote/go-mumble-server/internal/identity"
	pkgmumble "github.com/dchote/go-mumble-server/pkg/mumble"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/messages"
	"gorm.io/gorm"
)

type nativeRecordedPeer struct {
	ref     cluster.SessionRef
	replies []cluster.ControlMessage
}

func (p *nativeRecordedPeer) SessionID() uint32         { return p.ref.SessionID }
func (p *nativeRecordedPeer) SessionGeneration() uint64 { return p.ref.Generation }
func (p *nativeRecordedPeer) WriteMessage(kind protocol.MessageType, msg messages.Message) error {
	p.replies = append(p.replies, cluster.ControlMessage{Type: kind, Message: msg})
	return nil
}

func createNativeTestRegistration(t *testing.T, s *Server, name string) models.RegisteredUser {
	t.Helper()
	row, err := s.registeredUsers.Create(context.Background(), models.RegisteredUser{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func grantNativeTestPermission(t *testing.T, s *Server, channel, id uint32, perm pkgmumble.Permission) {
	t.Helper()
	uid := int32(id)
	if err := acl.CreateACL(s.db, &models.ChannelACL{ServerID: s.chans.ServerID(), ChannelID: uint(channel), UserID: &uid, ApplyHere: true, Grant: uint32(perm)}); err != nil {
		t.Fatal(err)
	}
	s.invalidateACLCache()
}

func nativeTestPayload(t *testing.T, msg messages.Message) []byte {
	t.Helper()
	payload, err := msg.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestNativeQueryUsersPairsAndProtectsDirectory(t *testing.T) {
	s := newACLTestServer(t)
	root := s.chans.RootID()
	child := s.chans.Create(root, "Editor room", "", 0, false, 0)
	actor := &pkgmumble.User{Name: "editor", UserID: 55, ChannelID: root}
	actorRef := connectRemoteTestUser(t, s, actor, nil)
	p := &nativeRecordedPeer{ref: actorRef}
	alpha := createNativeTestRegistration(t, s, "Alpha")
	createNativeTestRegistration(t, s, "ALPHA")
	beta := createNativeTestRegistration(t, s, "Béta")
	retired := createNativeTestRegistration(t, s, "Retired")
	if err := s.registeredUsers.Unregister(context.Background(), uint32(retired.UserID)); err != nil {
		t.Fatal(err)
	}
	guest := &pkgmumble.User{Name: "Retired", ChannelID: root}
	connectRemoteTestUser(t, s, guest, nil)
	web := models.User{Username: "WebUser"}
	if err := s.db.Create(&web).Error; err != nil {
		t.Fatal(err)
	}
	webID := acl.MakeAPIUserID(web.ID)
	payload := nativeTestPayload(t, &messages.QueryUsers{
		IDs:   []uint32{0, uint32(alpha.UserID), uint32(retired.UserID), webID},
		Names: []string{"retired", "alpha", "BÉTA", "webuser", "unknown"},
	})
	if err := s.handleQueryUsers(protocol.MessageQueryUsers, payload, p); err != nil || len(p.replies) != 0 {
		t.Fatalf("unauthorized QueryUsers should be silent, got %v and %v", p.replies, err)
	}
	grantNativeTestPermission(t, s, child.ID, actor.UserID, pkgmumble.PermissionWrite)
	if err := s.handleQueryUsers(protocol.MessageQueryUsers, payload, p); err != nil || len(p.replies) != 1 {
		t.Fatalf("child Write should permit directory lookup, got %v and %v", p.replies, err)
	}
	got := p.replies[0].Message.(*messages.QueryUsers)
	if !reflect.DeepEqual(got.IDs, []uint32{uint32(alpha.UserID), uint32(beta.UserID)}) || !reflect.DeepEqual(got.Names, []string{"Alpha", "Béta"}) {
		t.Fatalf("canonical pairs = %+v", got)
	}
	if got, err := s.authority.Resolve(context.Background(), identity.ResolveRequest{UserIDs: []uint32{webID}}); err != nil || len(got) != 1 || got[0].UserID != webID {
		t.Fatalf("native-only high-bit filtering changed internal directory: %v, %v", got, err)
	}
	oversized := nativeTestPayload(t, &messages.QueryUsers{IDs: make([]uint32, maxNativeIdentityLookup+1)})
	for _, invalid := range [][]byte{oversized, {0x12, 0x7f}} {
		if err := s.handleQueryUsers(protocol.MessageQueryUsers, invalid, p); err != nil || len(p.replies) != 1 {
			t.Fatalf("invalid request got extra response: %v, %v", p.replies, err)
		}
	}
}

type nativeExternalDirectoryStub struct {
	items []identity.Identity
	err   error
}

func (d nativeExternalDirectoryStub) External() bool { return true }
func (d nativeExternalDirectoryStub) Authenticate(context.Context, identity.AuthenticateRequest) (identity.AuthenticateResult, error) {
	return identity.AuthenticateResult{}, d.err
}
func (d nativeExternalDirectoryStub) Resolve(context.Context, identity.ResolveRequest) ([]identity.Identity, error) {
	return d.items, d.err
}

func TestNativeIdentityExternalOnlyAndNeverExposesDormantRegistrations(t *testing.T) {
	s := newACLTestServer(t)
	actor := &pkgmumble.User{Name: "external editor", UserID: 55, ExternalIdentity: true}
	p := &nativeRecordedPeer{ref: connectRemoteTestUser(t, s, actor, nil)}
	grantNativeTestPermission(t, s, s.chans.RootID(), actor.UserID, pkgmumble.PermissionWrite)
	local := createNativeTestRegistration(t, s, "Local")
	s.authority = nativeExternalDirectoryStub{items: []identity.Identity{
		{UserID: 500, Name: "External", Eligible: true},
		{UserID: 0x80000012, Name: "High bit", Eligible: true},
	}}
	payload := nativeTestPayload(t, &messages.QueryUsers{Names: []string{"external", "High bit", "local"}})
	if err := s.handleQueryUsers(protocol.MessageQueryUsers, payload, p); err != nil || len(p.replies) != 1 {
		t.Fatalf("external QueryUsers response: %v %v", p.replies, err)
	}
	if got := p.replies[0].Message.(*messages.QueryUsers); !reflect.DeepEqual(got.IDs, []uint32{500}) || !reflect.DeepEqual(got.Names, []string{"External"}) {
		t.Fatalf("mixed scope identities: %+v", got)
	}
	s.authority = nativeExternalDirectoryStub{err: errors.New("provider outage")}
	if err := s.handleQueryUsers(protocol.MessageQueryUsers, payload, p); err != nil || len(p.replies) != 2 {
		t.Fatalf("failed external QueryUsers response: %v %v", p.replies, err)
	}
	if got := p.replies[1].Message.(*messages.QueryUsers); len(got.IDs) != 0 || len(got.Names) != 0 {
		t.Fatalf("external outage leaked dormant local data: %+v", got)
	}
	for _, payload := range [][]byte{nil, nativeTestPayload(t, &messages.UserList{Users: []messages.UserListUser{{UserID: uint32(local.UserID)}}})} {
		before := len(p.replies)
		if err := s.handleUserList(protocol.MessageUserList, payload, p); err != nil || len(p.replies) != before+1 || p.replies[before].Type != protocol.MessagePermissionDenied {
			t.Fatalf("external native UserList should be denied: %v %v", p.replies, err)
		}
	}
	if _, err := s.registeredUsers.LookupActiveByID(context.Background(), uint32(local.UserID)); err != nil {
		t.Fatalf("native external session altered dormant local data: %v", err)
	}
}

func TestNativeUserListRemoteEditAndLocalRenameDelta(t *testing.T) {
	s := newACLTestServer(t)
	ctx := context.Background()
	root := s.chans.RootID()
	actor := &pkgmumble.User{Name: "editor", UserID: 55, ChannelID: root}
	actorSink := &recordingSink{}
	actorRef := connectRemoteTestUser(t, s, actor, actorSink)
	first := createNativeTestRegistration(t, s, "Original")
	second := createNativeTestRegistration(t, s, "Retiring")
	historyChannel := s.chans.Create(root, "Previously visited", "", 0, false, 0)
	lastActive := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	if err := s.db.Model(&second).Updates(map[string]any{"last_active": lastActive, "last_channel_id": historyChannel.ID}).Error; err != nil {
		t.Fatal(err)
	}
	victim := &pkgmumble.User{Name: second.Name, UserID: uint32(second.UserID), ChannelID: root}
	victimRef := connectRemoteTestUser(t, s, victim, &recordingSink{})
	local := &pkgmumble.User{Name: first.Name, UserID: uint32(first.UserID), ChannelID: root}
	_, localWire := connectTestUser(t, s, local)
	p := &nativeRecordedPeer{ref: actorRef}
	edit := &messages.UserList{Users: []messages.UserListUser{
		{UserID: uint32(first.UserID), Name: "Renamed", LastSeen: "never trust this", LastChannel: 666},
		{UserID: uint32(second.UserID)},
	}}
	if err := s.handleUserList(protocol.MessageUserList, nil, p); err != nil || len(p.replies) != 1 || p.replies[0].Type != protocol.MessagePermissionDenied {
		t.Fatalf("UserList query without Register = %v %v", p.replies, err)
	}
	grantNativeTestPermission(t, s, root, actor.UserID, pkgmumble.PermissionRegister)
	if err := s.handleUserList(protocol.MessageUserList, nil, p); err != nil || len(p.replies) != 2 || p.replies[1].Type != protocol.MessageUserList {
		t.Fatalf("authorized UserList response = %v %v", p.replies, err)
	}
	if got := p.replies[1].Message.(*messages.UserList); len(got.Users) != 2 || got.Users[0].LastSeen != "" || got.Users[0].HasLastChannel ||
		got.Users[1].LastSeen != lastActive.Format(time.RFC3339) || got.Users[1].LastChannel != historyChannel.ID {
		t.Fatalf("list did not distinguish unavailable from known history: %+v", got.Users)
	}
	invalid := &messages.UserList{Users: []messages.UserListUser{{UserID: uint32(first.UserID), HasName: true}, {UserID: uint32(second.UserID)}}}
	if err := s.handleUserList(protocol.MessageUserList, nativeTestPayload(t, invalid), p); err != nil || len(p.replies) != 3 || p.replies[2].Message.(*messages.PermissionDenied).Type != messages.DenyUserName {
		t.Fatalf("explicit empty name should not unregister: %v %v", p.replies, err)
	}
	if !s.registry.Active(victimRef) {
		t.Fatal("failed edit partially retired another identity")
	}
	remote := cluster.EdgeInstanceRef{EdgeID: fakeRemoteEdge, Generation: 1}
	if err := s.ControlRemote(ctx, remote, cluster.ControlWire{Session: actorRef, MessageType: uint16(protocol.MessageUserList), Payload: nativeTestPayload(t, edit)}); err != nil {
		t.Fatal(err)
	}
	stored, err := s.registeredUsers.LookupActiveByName(ctx, "Renamed")
	if err != nil || stored.UserID != first.UserID || stored.LastChannelID != 0 || stored.LastActive != nil {
		t.Fatalf("rename/history persistence mismatch: %v ID=%d", err, stored.UserID)
	}
	if got, ok := s.users.SnapshotByName("Renamed"); !ok || got.SessionGeneration != local.SessionGeneration {
		t.Fatalf("online name index not updated for same generation: %+v", got)
	}
	if _, err := s.registeredUsers.LookupActiveByID(ctx, uint32(second.UserID)); !errors.Is(err, gorm.ErrRecordNotFound) || s.registry.Active(victimRef) {
		t.Fatalf("native unregister did not revoke remote identity: %v", err)
	}
	// The Local client observes the remote native rename as a minimal delta;
	// notification of the removed user may precede it in the same FIFO.
	for range 2 {
		kind, payload := readMessage(t, localWire)
		if kind != protocol.MessageUserState {
			continue
		}
		var delta messages.UserState
		if err := delta.Unmarshal(payload); err != nil || delta.Session != local.SessionID || delta.Actor != actor.SessionID || delta.Name != "Renamed" || delta.SetFields != messages.UserStateSetSession|messages.UserStateSetName|messages.UserStateSetActor {
			t.Fatalf("invalid rename delta %+v / %v", delta, err)
		}
		return
	}
	t.Fatal("no local rename delta")
}

func TestRegistrationRenameDoesNotAnnounceSyncingIdentity(t *testing.T) {
	s := newACLTestServer(t)
	row := createNativeTestRegistration(t, s, "Syncing")
	ctx := context.Background()
	observer := &pkgmumble.User{Name: "observer"}
	observerSink := &recordingSink{}
	connectRemoteTestUser(t, s, observer, observerSink)
	joining := &pkgmumble.User{Name: row.Name, UserID: uint32(row.UserID)}
	_, localWire, ref := connectSyncingTestUser(t, s, joining)
	name := "Renamed during sync"
	changes := database.RegisteredUserUpdate{Name: &name}
	if err := s.UpdateLocalUser(ctx, uint32(row.UserID), changes, func() error {
		return s.registeredUsers.Update(ctx, uint32(row.UserID), changes)
	}); err != nil {
		t.Fatal(err)
	}
	if snap, ok := s.registry.Snapshot(ref); ok && snap.State != cluster.StateClosing {
		t.Fatalf("stale syncing generation survived rename: %+v", snap)
	}
	// The not-yet-announced transport can receive its close message, but it
	// must not create a roster entry on any other user's client.
	if err := localWire.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	kind, _, err := protocol.ReadPacket(localWire)
	if err == nil && kind != protocol.MessageUserRemove {
		t.Fatalf("unexpected message to canceled session: %v", kind)
	}
	for _, msg := range observerSink.delivered() {
		if msg.Type == protocol.MessageUserState || msg.Type == protocol.MessageUserRemove {
			t.Fatalf("observer got ghost rename/remove: %+v", msg)
		}
	}
}

func TestRESTRegistrationRenameCoreHookRejectsLiveNameConflict(t *testing.T) {
	s := newACLTestServer(t)
	row := createNativeTestRegistration(t, s, "Old")
	ctx := context.Background()
	owner := &pkgmumble.User{Name: row.Name, UserID: uint32(row.UserID)}
	ownerRef := connectRemoteTestUser(t, s, owner, &recordingSink{})
	guest := &pkgmumble.User{Name: "Guest"}
	connectRemoteTestUser(t, s, guest, nil)
	name := guest.Name
	persist := func() error {
		return s.registeredUsers.Update(ctx, uint32(row.UserID), database.RegisteredUserUpdate{Name: &name})
	}
	if err := s.UpdateLocalUser(ctx, uint32(row.UserID), database.RegisteredUserUpdate{Name: &name}, persist); !errors.Is(err, database.ErrRegisteredUserNameInUse) {
		t.Fatalf("overlapped live name unexpectedly renamed: %v", err)
	}
	if original, err := s.registeredUsers.LookupActiveByID(ctx, uint32(row.UserID)); err != nil || original.Name != "Old" {
		t.Fatalf("conflict changed persisted name: %q %v", original.Name, err)
	}
	name = "New"
	if err := s.UpdateLocalUser(ctx, uint32(row.UserID), database.RegisteredUserUpdate{Name: &name}, persist); err != nil {
		t.Fatal(err)
	}
	if updated, ok := s.users.SnapshotRef(ownerRef); !ok || updated.Name != name {
		t.Fatalf("REST rename lost remote generation: %+v", updated)
	}
	// Keep the fake connection alive without waiting on any physical socket.
	if !s.registry.Active(ownerRef) {
		t.Fatal("ordinary REST rename should not disconnect an active generation")
	}
}
