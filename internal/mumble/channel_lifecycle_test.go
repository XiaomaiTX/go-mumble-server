package mumble

import (
	"context"
	"testing"
	"time"

	"github.com/dchote/go-mumble-server/internal/acl"
	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/internal/database/models"
	pm "github.com/dchote/go-mumble-server/pkg/mumble"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/messages"
)

func TestNativeTemporaryChannelTracksMembershipAndRemoteDeparture(t *testing.T) {
	s := newACLTestServer(t)
	observer := &pm.User{Name: "observer"}
	observerConn, observerSide := connectTestUser(t, s, observer)
	creator, ok := s.users.Add(pm.User{Name: "registered", UserID: 7})
	if !ok {
		t.Fatal("could not add creator")
	}
	creatorRef := refForUser(creator)
	instance := cluster.EdgeInstanceRef{EdgeID: fakeRemoteEdge, Generation: 1}
	if err := s.registry.RegisterEdge(instance.EdgeID, instance.Generation); err != nil {
		t.Fatal(err)
	}
	if err := s.registry.Bind(creatorRef, instance.EdgeID); err != nil {
		t.Fatal(err)
	}
	if err := s.control.BeginSync(creatorRef, &recordingSink{}, controlDeferredLimit); err != nil {
		t.Fatal(err)
	}
	if err := s.control.CommitSyncAndAnnounce(context.Background(), creatorRef, func() {}); err != nil {
		t.Fatal(err)
	}
	payload, err := (&messages.ChannelState{OmitChannelID: true, HasParent: true, Temporary: true, Name: "Temporary"}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ControlRemote(context.Background(), instance, cluster.ControlWire{Session: creatorRef, MessageType: uint16(protocol.MessageChannelState), Payload: payload}); err != nil {
		t.Fatal(err)
	}
	kind, payload := readMessage(t, observerSide)
	var created messages.ChannelState
	if kind != protocol.MessageChannelState || created.Unmarshal(payload) != nil || created.ChannelID == 0 || !created.Temporary {
		t.Fatalf("expected temporary create before member move: kind=%v msg=%+v", kind, created)
	}
	kind, payload = readMessage(t, observerSide)
	var moved messages.UserState
	if kind != protocol.MessageUserState || moved.Unmarshal(payload) != nil || moved.Session != creatorRef.SessionID || moved.ChannelID != created.ChannelID {
		t.Fatalf("expected creator to enter: kind=%v msg=%+v", kind, moved)
	}
	live, ok := s.users.SnapshotRef(creatorRef)
	if !ok || !s.aclCheck(acl.SubjectOf(live), created.ChannelID, pm.PermissionWrite) || s.aclCheck(acl.SubjectOf(live), 0, pm.PermissionWrite) || s.aclCheck(acl.SubjectOf(*observer), created.ChannelID, pm.PermissionWrite) {
		t.Fatal("creator ownership did not remain local to the temporary channel")
	}
	var count int64
	if err := s.db.Unscoped().Model(&models.Channel{}).Where("id = ?", created.ChannelID).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("temporary channel persisted, count=%d err=%v", count, err)
	}

	listenTo(t, s, observerConn, []uint32{created.ChannelID}, nil)
	readMessage(t, observerSide) // listener's successful delta
	s.EdgeDisconnected(instance)
	for _, want := range []protocol.MessageType{protocol.MessageUserRemove, protocol.MessageUserState, protocol.MessageChannelRemove} {
		got, data := readMessage(t, observerSide)
		if got != want {
			t.Fatalf("cleanup ordering: got %v want %v", got, want)
		}
		if got == protocol.MessageChannelRemove {
			var remove messages.ChannelRemove
			if err := remove.Unmarshal(data); err != nil || remove.ChannelID != created.ChannelID {
				t.Fatalf("remove %v: %v", remove, err)
			}
		}
	}
	if _, ok := s.chans.GetChannel(created.ChannelID); ok || s.listeners.IsListening(observer.SessionID, created.ChannelID) {
		t.Fatal("empty temporary channel or its listener survived the Edge loss")
	}
	s.DisconnectRemote(instance, cluster.SessionEvent{Session: creatorRef})
	_ = observerSide.SetReadDeadline(time.Now().Add(30 * time.Millisecond))
	if message, _, err := protocol.ReadPacket(observerSide); err == nil {
		t.Fatalf("duplicate cleanup announced %v", message)
	}
}

func TestRemoteChannelMoveValidatesWholeSubtreeBeforeOtherChanges(t *testing.T) {
	s := newACLTestServer(t)
	s.cfg.ChannelDepth = 3
	a := s.chans.Create(0, "a", "unchanged", 4, false, 0)
	b := s.chans.Create(0, "b", "", 0, false, 0)
	c := s.chans.Create(a.ID, "c", "old", 8, false, 0)
	d := s.chans.Create(c.ID, "d", "", 0, false, 0)
	remote := connectRemoteTestUser(t, s, &pm.User{Name: "operator", IsSuperUser: true}, &recordingSink{})
	instance := cluster.EdgeInstanceRef{EdgeID: fakeRemoteEdge, Generation: 1}
	move := func(id, parent uint32) {
		t.Helper()
		payload, err := (&messages.ChannelState{ChannelID: id, Parent: parent, HasParent: true, SetFields: messages.ChannelStateSetDescription | messages.ChannelStateSetPosition}).Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ControlRemote(context.Background(), instance, cluster.ControlWire{Session: remote, MessageType: uint16(protocol.MessageChannelState), Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	move(a.ID, b.ID) // d would be at depth four.
	got, _ := s.chans.GetChannel(a.ID)
	if got.ParentID != 0 || got.Description != "unchanged" || got.Position != 4 {
		t.Fatalf("rejected move changed metadata: %+v", got)
	}
	move(c.ID, b.ID)
	got, _ = s.chans.GetChannel(c.ID)
	if got.ParentID != b.ID || got.Description != "" || got.Position != 0 {
		t.Fatalf("move and explicit zero metadata did not commit together: %+v", got)
	}
	move(c.ID, 0)
	s.chans.Reload()
	got, _ = s.chans.GetChannel(c.ID)
	child, _ := s.chans.GetChannel(d.ID)
	if got.ParentID != 0 || child.ParentID != c.ID {
		t.Fatalf("move to root or child membership lost on reload: %+v, %+v", got, child)
	}
}

func TestNativeChannelExplicitRootAndZeroMetadata(t *testing.T) {
	s := newACLTestServer(t)
	admin, client := connectTestUser(t, s, &pm.User{Name: "admin", IsSuperUser: true})
	payload, err := (&messages.ChannelState{ChannelID: 0, Description: "old", Position: 2, MaxUsers: 9}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.handleChannelState(protocol.MessageChannelState, payload, admin); err != nil {
		t.Fatal(err)
	}
	readChannelStateFor(t, client, 0)
	const zeros = messages.ChannelStateSetDescription | messages.ChannelStateSetPosition | messages.ChannelStateSetMaxUsers
	payload, err = (&messages.ChannelState{SetFields: zeros}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.handleChannelState(protocol.MessageChannelState, payload, admin); err != nil {
		t.Fatal(err)
	}
	cs := readChannelStateFor(t, client, 0)
	if cs.SetFields != zeros || cs.Description != "" || cs.Position != 0 || cs.MaxUsers != 0 || cs.OmitChannelID || cs.HasParent {
		t.Fatalf("wrong zero-field delta: %+v", cs)
	}
	if rows := s.chans.GetTree(); len(rows) != 1 || rows[0].Name != "Root" || rows[0].Description != "" || rows[0].Position != 0 || rows[0].MaxUsers != 0 {
		t.Fatalf("root update was not applied in place: %+v", rows)
	}
}
