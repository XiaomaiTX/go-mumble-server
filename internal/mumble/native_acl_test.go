package mumble

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/dchote/go-mumble-server/internal/acl"
	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/internal/database/models"
	pkgmumble "github.com/dchote/go-mumble-server/pkg/mumble"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/messages"
)

type aclRecordingPeer struct {
	ref  cluster.SessionRef
	seen []cluster.ControlMessage
}

func (p *aclRecordingPeer) SessionID() uint32         { return p.ref.SessionID }
func (p *aclRecordingPeer) SessionGeneration() uint64 { return p.ref.Generation }
func (p *aclRecordingPeer) WriteMessage(typ protocol.MessageType, msg messages.Message) error {
	p.seen = append(p.seen, cluster.ControlMessage{Type: typ, Message: msg})
	return nil
}

func captureACL(t *testing.T, s *Server, p *aclRecordingPeer, request messages.ACL) []cluster.ControlMessage {
	t.Helper()
	p.seen = nil
	data, err := request.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.handleACL(protocol.MessageACL, data, p); err != nil {
		t.Fatalf("unexpected link error: %v", err)
	}
	return p.seen
}

func requireACLDenied(t *testing.T, delivered []cluster.ControlMessage, reason string) {
	t.Helper()
	if len(delivered) != 1 || delivered[0].Type != protocol.MessagePermissionDenied || !strings.Contains(delivered[0].Message.(*messages.PermissionDenied).Reason, reason) {
		t.Fatalf("wrong ACL rejection for %q: %+v", reason, delivered)
	}
}

func nativeRule(group string, grant, deny pkgmumble.Permission) messages.ACLEntry {
	// Desktop does not set inherited in edits. The default true must not
	// discard this otherwise-local rule. Apply flags default true too.
	return messages.ACLEntry{Group: &group, Grant: uint32(grant), Deny: uint32(deny)}
}

func TestNativeACLQueryMurmurInheritanceOrderAndGroups(t *testing.T) {
	id := int32(9)
	path := []acl.ChannelACLView{
		{ChannelID: 3, LocalChannelACL: acl.LocalChannelACL{InheritACLs: false,
			ACLs:   []models.ChannelACL{{ApplyHere: true, UserID: &id}},
			Groups: []models.ChannelGroup{{Name: "raid", Inherit: false, Inheritable: true, AddUserIDs: []uint32{5}, RemoveUserIDs: []uint32{4}}}}},
		{ChannelID: 2, LocalChannelACL: acl.LocalChannelACL{InheritACLs: true,
			ACLs:   []models.ChannelACL{{GroupName: "local-only"}, {ApplySubs: true, GroupName: "parent"}},
			Groups: []models.ChannelGroup{{Name: "raid", Inherit: true, Inheritable: true, RemoveUserIDs: []uint32{1}, AddUserIDs: []uint32{4}}}}},
		{ChannelID: 1, LocalChannelACL: acl.LocalChannelACL{InheritACLs: false,
			ACLs:   []models.ChannelACL{{ApplySubs: true, GroupName: "boundary"}},
			Groups: []models.ChannelGroup{{Name: "raid", Inherit: true, Inheritable: true, AddUserIDs: []uint32{2}}}}},
		{ChannelID: 0, LocalChannelACL: acl.LocalChannelACL{InheritACLs: true,
			ACLs:   []models.ChannelACL{{ApplySubs: true, GroupName: "beyond-cutoff"}},
			Groups: []models.ChannelGroup{{Name: "raid", Inherit: true, Inheritable: true, AddUserIDs: []uint32{1, 3}}}}},
	}
	m, ids, editable, base := projectNativeACL(path)
	if !editable || base != 0 || m.InheritACLs || !m.HasInheritACLs || len(m.ACLs) != 3 {
		t.Fatalf("incorrect ACL view: %+v, editable %v, base %d", m, editable, base)
	}
	if *m.ACLs[0].Group != "boundary" || *m.ACLs[1].Group != "parent" || !m.ACLs[0].Inherited || !m.ACLs[1].Inherited ||
		m.ACLs[2].Inherited || !m.ACLs[2].HasInherited || *m.ACLs[2].UserID != 9 {
		t.Fatalf("unexpected local/inherited rules: %+v", m.ACLs)
	}
	if !slices.Equal(ids, []uint32{2, 3, 4, 5, 9}) || len(m.Groups) != 1 {
		t.Fatalf("incorrect ID pairs requested: %v groups=%+v", ids, m.Groups)
	}
	g := m.Groups[0]
	if !g.Inherited || g.Inherit || !slices.Equal(g.Add, []uint32{5}) || !slices.Equal(g.Remove, []uint32{4}) ||
		!slices.Equal(g.InheritedMembers, []uint32{2, 3, 4}) {
		t.Fatalf("lost local override or ancestor group members: %+v", g)
	}
}

func TestNativeACLRejectsLockoutAndStaleRevision(t *testing.T) {
	s := newACLTestServer(t)
	ctx := context.Background()
	child := s.chans.Create(0, "managed", "", 0, false, 0)
	account, err := s.registeredUsers.Create(ctx, models.RegisteredUser{Name: "manager"})
	if err != nil {
		t.Fatal(err)
	}
	id := uint32(account.UserID)
	if err := s.ReplaceChannelACL(ctx, 1, child.ID, acl.ChannelACLUpdate{
		Groups: []models.ChannelGroup{{Name: "keepers", Inherit: true, Inheritable: true, AddUserIDs: []uint32{id}}},
		ACLs:   []models.ChannelACL{{GroupName: "keepers", ApplyHere: true, Grant: uint32(pkgmumble.PermissionWrite)}},
	}); err != nil {
		t.Fatal(err)
	}
	manager := &pkgmumble.User{Name: account.Name, ChannelID: child.ID, UserID: id}
	p := &aclRecordingPeer{ref: connectRemoteTestUser(t, s, manager, nil)}
	query := messages.ACL{ChannelID: child.ID, Query: true}
	request := messages.ACL{ChannelID: child.ID, HasInheritACLs: true,
		ACLs: []messages.ACLEntry{nativeRule("keepers", pkgmumble.PermissionWrite, 0)}}
	requireACLDenied(t, captureACL(t, s, p, request), "query the channel again")
	got := captureACL(t, s, p, query)
	if len(got) != 2 || got[0].Type != protocol.MessageACL || got[1].Type != protocol.MessageQueryUsers {
		t.Fatalf("no group identity pair on query: %+v", got)
	}
	users := got[1].Message.(*messages.QueryUsers)
	if !slices.Equal(users.IDs, []uint32{id}) || !slices.Equal(users.Names, []string{account.Name}) {
		t.Fatalf("incorrect canonical group pairing: %+v", users)
	}
	requireACLDenied(t, captureACL(t, s, p, request), "remove your Write")
	old, err := s.ReadChannelACL(ctx, 1, child.ID)
	if err != nil || !old.InheritACLs || len(old.Groups) != 1 ||
		!s.acl.CheckCurrent(acl.SubjectOf(*manager), child.ID, pkgmumble.PermissionWrite) {
		t.Fatalf("lockout did not fully roll back: %+v err=%v", old, err)
	}
	// A REST write to an ancestor changes the native view; an old save cannot
	// silently apply over it, even though the target-local rows are unchanged.
	if err := s.ReplaceChannelACL(ctx, 1, 0, acl.ChannelACLUpdate{ACLs: []models.ChannelACL{{GroupName: "all", ApplyHere: true, ApplySubs: true, Grant: uint32(pkgmumble.PermissionEnter)}}}); err != nil {
		t.Fatal(err)
	}
	request.Groups = []messages.ACLGroup{{Name: "keepers", Add: []uint32{id}}}
	requireACLDenied(t, captureACL(t, s, p, request), "query the channel again")
	captureACL(t, s, p, query)
	if seen := captureACL(t, s, p, request); len(seen) != 0 {
		t.Fatalf("valid candidate denied: %+v", seen)
	}
	_, inherit, _ := s.chans.GetChannelWithMeta(child.ID)
	updated, err := s.ReadChannelACL(ctx, 1, child.ID)
	if err != nil || inherit || updated.InheritACLs || len(updated.Groups) != 1 || !updated.Groups[0].Inheritable {
		t.Fatalf("commit did not publish proto defaults and explicit false: %+v runtime=%v err=%v", updated, inherit, err)
	}
	requireACLDenied(t, captureACL(t, s, p, request), "query the channel again")
}

func TestNativeACLProtectsRESTOnlyAndUnresolvedRules(t *testing.T) {
	highID, unresolved := int32(-7), int32(9000)
	for _, tc := range []struct {
		name        string
		row         models.ChannelACL
		wantVisible bool
	}{
		{"redact-token", models.ChannelACL{GroupName: "all", AccessToken: "rest-only-secret", Grant: uint32(pkgmumble.PermissionEnter)}, false},
		{"high-id", models.ChannelACL{UserID: &highID}, false},
		{"unresolved", models.ChannelACL{UserID: &unresolved}, true},
		{"rest-priority", models.ChannelACL{GroupName: "all", Priority: 100}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newACLTestServer(t)
			ch := s.chans.Create(0, "managed", "", 0, false, 0)
			tc.row.ApplyHere = true
			if err := s.ReplaceChannelACL(context.Background(), 1, ch.ID, acl.ChannelACLUpdate{ACLs: []models.ChannelACL{tc.row}}); err != nil {
				t.Fatal(err)
			}
			p := &aclRecordingPeer{ref: connectRemoteTestUser(t, s, &pkgmumble.User{Name: "root-editor", IsSuperUser: true}, nil)}
			msgs := captureACL(t, s, p, messages.ACL{ChannelID: ch.ID, Query: true})
			if len(msgs) != 1 || msgs[0].Type != protocol.MessageACL {
				t.Fatalf("query should return projected ACL, got %+v", msgs)
			}
			msg := msgs[0].Message.(*messages.ACL)
			localSeen := slices.ContainsFunc(msg.ACLs, func(a messages.ACLEntry) bool { return a.HasInherited && !a.Inherited })
			payload, _ := msg.Marshal()
			if localSeen != tc.wantVisible || bytes.Contains(payload, []byte("rest-only-secret")) {
				t.Fatalf("unexpected native projection: visible=%v want=%v", localSeen, tc.wantVisible)
			}
			requireACLDenied(t, captureACL(t, s, p, messages.ACL{ChannelID: ch.ID}), "use REST or the Web manager")
			stored, err := s.ReadChannelACL(context.Background(), 1, ch.ID)
			if err != nil || len(stored.ACLs) != 1 || stored.ACLs[0].Priority != tc.row.Priority || stored.ACLs[0].AccessToken != tc.row.AccessToken {
				t.Fatalf("rule changed on rejected save: %+v %v", stored, err)
			}
		})
	}
}

func TestNativeACLAllowsRootWriterAndDeniesUnprivilegedLocal(t *testing.T) {
	s := newACLTestServer(t)
	ctx := context.Background()
	ch := s.chans.Create(0, "managed", "", 0, false, 0)
	account, err := s.registeredUsers.Create(ctx, models.RegisteredUser{Name: "root-manager"})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ReplaceChannelACL(ctx, 1, 0, acl.ChannelACLUpdate{ACLs: []models.ChannelACL{{UserID: &account.UserID, ApplyHere: true, Grant: uint32(pkgmumble.PermissionWrite)}}}); err != nil {
		t.Fatal(err)
	}
	if err = s.ReplaceChannelACL(ctx, 1, ch.ID, acl.ChannelACLUpdate{ACLs: []models.ChannelACL{{GroupName: "all", ApplyHere: true, Deny: uint32(pkgmumble.PermissionWrite)}}}); err != nil {
		t.Fatal(err)
	}
	admin := &pkgmumble.User{Name: account.Name, UserID: uint32(account.UserID)}
	adminConn, adminWire := connectTestUser(t, s, admin)
	visitorConn, visitorWire := connectTestUser(t, s, &pkgmumble.User{Name: "visitor"})
	if s.acl.CheckCurrent(acl.SubjectOf(*admin), ch.ID, pkgmumble.PermissionWrite) {
		t.Fatal("fixture root-manager also has target Write")
	}
	q, _ := (&messages.ACL{ChannelID: ch.ID, Query: true}).Marshal()
	if err := s.CoreIngressHandler()(protocol.MessageACL, q, visitorConn); err != nil {
		t.Fatal(err)
	}
	if typ, _ := readMessage(t, visitorWire); typ != protocol.MessagePermissionDenied {
		t.Fatalf("unprivileged client received a message of type %v instead of PermissionDenied", typ)
	}
	if err := s.CoreIngressHandler()(protocol.MessageACL, q, adminConn); err != nil {
		t.Fatal(err)
	}
	if typ, _ := readMessage(t, adminWire); typ != protocol.MessageACL {
		t.Fatalf("authorized root fallback did not receive ACL; got %v", typ)
	}
	change, _ := (&messages.ACL{ChannelID: ch.ID, InheritACLs: true,
		ACLs: []messages.ACLEntry{nativeRule("all", 0, pkgmumble.PermissionWrite|pkgmumble.PermissionSpeak)}}).Marshal()
	if err := s.CoreIngressHandler()(protocol.MessageACL, change, adminConn); err != nil {
		t.Fatal(err)
	}
	if typ, _ := readMessage(t, adminWire); typ != protocol.MessagePermissionQuery {
		t.Fatalf("accepted write did not send a PermissionQuery flush; got %v", typ)
	}
	if s.acl.CheckCurrent(acl.SubjectOf(*admin), ch.ID, pkgmumble.PermissionWrite) ||
		!s.acl.CheckCurrent(acl.SubjectOf(*admin), 0, pkgmumble.PermissionWrite) {
		t.Fatal("save created implicit local privileges or lost the root privilege")
	}
}

func TestNativeACLRemoteDispatchFlushAndMalformedIsolation(t *testing.T) {
	s := newACLTestServer(t)
	ch := s.chans.Create(0, "managed", "", 0, false, 0)
	sink := &recordingSink{}
	ref := connectRemoteTestUser(t, s, &pkgmumble.User{Name: "remote-editor", IsSuperUser: true}, sink)
	instance := cluster.EdgeInstanceRef{EdgeID: fakeRemoteEdge, Generation: 1}
	send := func(payload []byte) {
		t.Helper()
		if err := s.ControlRemote(context.Background(), instance, cluster.ControlWire{Session: ref, MessageType: uint16(protocol.MessageACL), Payload: payload}); err != nil {
			t.Fatalf("remote ACL caused Edge error: %v", err)
		}
	}
	send([]byte{0x08, 0x00, 0x1a, 0x00}) // group lacking required name
	q, _ := (&messages.ACL{ChannelID: ch.ID, Query: true}).Marshal()
	send(q)
	change, _ := (&messages.ACL{ChannelID: ch.ID, ACLs: []messages.ACLEntry{nativeRule("all", 0, pkgmumble.PermissionSpeak)}}).Marshal()
	send(change)
	waitForCondition(t, "ACL query and post-commit PermissionQuery flush", func() bool {
		got := sink.delivered()
		if len(got) < 2 || got[0].Type != protocol.MessageACL || got[1].Type != protocol.MessagePermissionQuery {
			return false
		}
		return got[1].Message.(*messages.PermissionQuery).Flush
	})
	if !s.registry.Active(ref) || s.acl.Check(acl.SubjectForUserID(0), ch.ID, pkgmumble.PermissionSpeak) {
		t.Fatal("the Edge session failed or committed deny did not apply")
	}
}

func TestNativeACLTemporaryAndSessionRevision(t *testing.T) {
	s := newACLTestServer(t)
	ch := s.chans.Create(0, "permanent", "", 0, false, 0)
	temp := s.chans.Create(0, "temporary", "", 0, true, 0)
	actor := &pkgmumble.User{Name: "root-editor", IsSuperUser: true}
	old := &aclRecordingPeer{ref: connectRemoteTestUser(t, s, actor, nil)}
	captureACL(t, s, old, messages.ACL{ChannelID: ch.ID, Query: true})
	captureACL(t, s, old, messages.ACL{ChannelID: temp.ID, Query: true})
	requireACLDenied(t, captureACL(t, s, old, messages.ACL{ChannelID: temp.ID}), "read-only")
	if err := s.ReplaceChannelACL(context.Background(), 1, temp.ID, acl.ChannelACLUpdate{}); err != acl.ErrTemporaryChannelACL {
		t.Fatalf("REST temporary policy error: %v", err)
	}
	s.detachCoreSession(old.ref, false)
	reused := &aclRecordingPeer{ref: connectRemoteTestUser(t, s, &pkgmumble.User{Name: "next-editor", IsSuperUser: true}, nil)}
	if reused.ref.SessionID != old.ref.SessionID || reused.ref.Generation == old.ref.Generation {
		t.Fatalf("fixture didn't recycle session ID: old=%v new=%v", old.ref, reused.ref)
	}
	requireACLDenied(t, captureACL(t, s, reused, messages.ACL{ChannelID: ch.ID}), "query the channel again")
}
