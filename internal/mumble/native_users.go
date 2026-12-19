package mumble

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dchote/go-mumble-server/internal/acl"
	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/internal/database"
	"github.com/dchote/go-mumble-server/internal/identity"
	pkgmumble "github.com/dchote/go-mumble-server/pkg/mumble"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/messages"
)

const (
	maxNativeIdentityLookup = 128
	maxNativeNameBytes      = 255
)

var errNativeRegisterDenied = errors.New("native registered-user management is not available to this session")

// foldDirectoryName is Unicode simple case folding. The representative for
// each rune is stable across all variants, including e.g. Greek sigma forms.
func foldDirectoryName(name string) string {
	return strings.Map(func(r rune) rune {
		min := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if next < min {
				min = next
			}
		}
		return min
	}, name)
}

func addFoldedIdentity(index map[string]identity.Identity, key string, item identity.Identity) {
	if prev, already := index[key]; !already {
		index[key] = item
	} else if prev.UserID != item.UserID || prev.Name != item.Name {
		// Keep an ineligible entry as a permanent ambiguity marker for this batch.
		index[key] = identity.Identity{}
	}
}

func nativeDirectoryID(id uint32) bool { return id > 0 && id <= math.MaxInt32 }

// queryNativeIdentities is shared by the standalone QueryUsers handler and the
// ACL editor. Callers authorize before looking up identities. ID and name
// lookups are separate: an explicit ID hit must not turn an ambiguous folded
// name from the same input message into a name hit.
func (s *Server) queryNativeIdentities(ctx context.Context, ids []uint32, names []string) (*messages.QueryUsers, error) {
	if err := s.IdentityAuthorityStatus(); err != nil {
		return nil, err
	}
	out := &messages.QueryUsers{}
	appendItem := func(item identity.Identity) {
		if item.Eligible && nativeDirectoryID(item.UserID) && item.Name != "" && utf8.ValidString(item.Name) {
			out.IDs = append(out.IDs, item.UserID)
			out.Names = append(out.Names, item.Name)
		}
	}
	byID := make([]uint32, 0, len(ids))
	for _, id := range ids {
		if nativeDirectoryID(id) {
			byID = append(byID, id)
		}
	}
	if len(byID) > 0 {
		matches, err := s.authority.Resolve(ctx, identity.ResolveRequest{UserIDs: byID})
		if err != nil {
			return nil, err
		}
		index := make(map[uint32]identity.Identity, len(matches))
		for _, item := range matches {
			if !item.Eligible || item.Name == "" || !nativeDirectoryID(item.UserID) {
				continue
			}
			if prev, found := index[item.UserID]; !found {
				index[item.UserID] = item
			} else if prev.Name != item.Name {
				index[item.UserID] = identity.Identity{}
			}
		}
		for _, id := range byID {
			appendItem(index[id])
		}
	}
	if len(names) > 0 {
		matches, err := s.authority.Resolve(ctx, identity.ResolveRequest{Names: names})
		if err != nil {
			return nil, err
		}
		index := make(map[string]identity.Identity, len(matches))
		for _, item := range matches {
			if item.Eligible && item.UserID != 0 && item.Name != "" {
				// Count a synthetic or high-bit identity as a collision, but
				// never expose it to the native UI. Desktop treats it as signed.
				addFoldedIdentity(index, foldDirectoryName(item.Name), item)
			}
		}
		for _, name := range names {
			appendItem(index[foldDirectoryName(name)])
		}
	}
	return out, nil
}

func nativePeerRef(c Peer) cluster.SessionRef {
	return cluster.SessionRef{SessionID: c.SessionID(), Generation: c.SessionGeneration()}
}

func (s *Server) canQueryNativeUsers(ref cluster.SessionRef) bool {
	if !s.registry.Active(ref) || s.chans == nil {
		return false
	}
	u, ok := s.users.SnapshotRef(ref)
	if !ok {
		return false
	}
	subject := acl.SubjectOf(u)
	for _, ch := range s.chans.GetTree() {
		if s.aclCheck(subject, ch.ID, pkgmumble.PermissionWrite) {
			return true
		}
	}
	return false
}

func (s *Server) queryUsersForPeer(payload []byte, c Peer) {
	ref := nativePeerRef(c)
	if len(payload) > maxNativeIdentityLookup*(maxNativeNameBytes+10) || !s.canQueryNativeUsers(ref) {
		return
	}
	var req messages.QueryUsers
	if err := req.Unmarshal(payload); err != nil || len(req.IDs)+len(req.Names) > maxNativeIdentityLookup {
		return
	}
	for _, name := range req.Names {
		if len(name) > maxNativeNameBytes || !utf8.ValidString(name) {
			return
		}
	}
	resp, err := s.queryNativeIdentities(context.Background(), req.IDs, req.Names)
	if !s.canQueryNativeUsers(ref) {
		return // the requester could have disconnected or lost Write during lookup
	}
	if err != nil {
		resp = &messages.QueryUsers{} // provider errors never authorize a fallback
	}
	_ = c.WriteMessage(protocol.MessageQueryUsers, resp)
}

func (s *Server) canManageNativeUsers(ref cluster.SessionRef) bool {
	if !s.registry.Active(ref) || s.chans == nil || s.IdentityAuthorityStatus() != nil || s.authority.External() {
		return false
	}
	u, ok := s.users.SnapshotRef(ref)
	return ok && s.aclCheck(acl.SubjectOf(u), s.chans.RootID(), pkgmumble.PermissionRegister)
}

func (s *Server) manageUsersForPeer(payload []byte, c Peer) {
	ref := nativePeerRef(c)
	if !s.registry.Active(ref) {
		return
	}
	if !s.canManageNativeUsers(ref) {
		s.denyNativeUserList(c, errNativeRegisterDenied)
		return
	}
	var req messages.UserList
	if err := req.Unmarshal(payload); err != nil {
		s.denyNativeUserList(c, err)
		return
	}
	ctx := context.Background()
	if len(req.Users) == 0 {
		rows, err := s.registeredUsers.List(ctx)
		if err != nil || !s.canManageNativeUsers(ref) {
			return
		}
		resp := &messages.UserList{}
		for _, row := range rows {
			if row.UserID <= 0 {
				continue
			}
			entry := messages.UserListUser{UserID: uint32(row.UserID), Name: row.Name, HasName: true}
			if row.LastActive != nil && !row.LastActive.IsZero() {
				entry.LastSeen = row.LastActive.UTC().Format(time.RFC3339)
			}
			if row.LastChannelID != 0 {
				if _, exists := s.chans.GetChannel(row.LastChannelID); exists {
					entry.LastChannel = row.LastChannelID
				}
			}
			resp.Users = append(resp.Users, entry)
		}
		_ = c.WriteMessage(protocol.MessageUserList, resp)
		return
	}
	edits := make([]database.RegisteredUserEdit, 0, len(req.Users))
	for _, entry := range req.Users {
		if !nativeDirectoryID(entry.UserID) {
			s.denyNativeUserList(c, database.ErrRegisteredUserInvalidID)
			return
		}
		edit := database.RegisteredUserEdit{UserID: entry.UserID}
		if entry.HasName {
			name := strings.TrimSpace(entry.Name)
			if name == "" || len(name) > maxNativeNameBytes || !utf8.ValidString(name) || strings.EqualFold(name, pkgmumble.SuperUserName) || strings.ContainsFunc(name, unicode.IsControl) {
				s.denyNativeUserList(c, database.ErrRegisteredUserInvalidName)
				return
			}
			edit.Name = &name
		}
		// LastSeen and LastChannel are returned by desktop editors on update;
		// they describe server-observed history, never client-authoritative data.
		edits = append(edits, edit)
	}
	if err := s.mutateNativeRegistrations(ref, edits, func() error { return s.registeredUsers.EditBatch(ctx, edits) }); err != nil {
		s.denyNativeUserList(c, err)
	}
}

func (s *Server) denyNativeUserList(c Peer, err error) {
	msg := &messages.PermissionDenied{Type: messages.DenyPermission, Reason: "Could not manage registered users"}
	switch {
	case errors.Is(err, errNativeRegisterDenied):
		msg.Permission = uint32(pkgmumble.PermissionRegister)
		msg.Reason = "Registered-user management is not available"
	case errors.Is(err, database.ErrRegisteredUserInvalidName), errors.Is(err, database.ErrRegisteredUserNameInUse):
		msg.Type = messages.DenyUserName
		msg.Reason = "Invalid or already used registered user name"
	}
	_ = c.WriteMessage(protocol.MessagePermissionDenied, msg)
}

// UpdateLocalUser is the REST transaction bridge. Editing the dormant local
// table in external mode cannot change an external session, even at the same ID.
func (s *Server) UpdateLocalUser(_ context.Context, userID uint32, changes database.RegisteredUserUpdate, persist func() error) error {
	if changes.Name == nil || s.authority == nil || s.authority.External() {
		return persist()
	}
	return s.mutateNativeRegistrations(cluster.SessionRef{}, []database.RegisteredUserEdit{{UserID: userID, Name: changes.Name}}, persist)
}

func (s *Server) mutateNativeRegistrations(actor cluster.SessionRef, edits []database.RegisteredUserEdit, persist func() error) error {
	var closing map[cluster.SessionRef]*messages.UserRemove
	err := func() error {
		s.registrationMu.Lock()
		defer s.registrationMu.Unlock()
		if actor.Valid() && !s.canManageNativeUsers(actor) {
			return errNativeRegisterDenied
		}
		var removed []uint32
		renamed := make(map[uint32]string)
		for _, edit := range edits {
			if edit.Name == nil {
				removed = append(removed, edit.UserID)
				continue
			}
			if u, live := s.users.SnapshotByName(*edit.Name); live && (!isLocalRegistration(u) || u.UserID != edit.UserID) {
				return database.ErrRegisteredUserNameInUse
			}
			renamed[edit.UserID] = *edit.Name
		}
		if err := persist(); err != nil {
			return err
		}
		closing = s.beginRegistrationKicks(removed)
		for _, u := range s.users.SnapshotAll() {
			name, changed := renamed[u.UserID]
			if !changed || name == u.Name || !isLocalRegistration(u) {
				continue
			}
			ref := cluster.SessionRef{SessionID: u.SessionID, Generation: u.SessionGeneration}
			needsClose := false
			_ = s.registry.WithSession(ref, func() error {
				if !s.registry.Active(ref) {
					// Initial snapshots may already name this not-yet-announced
					// session. Cancel its join rather than broadcast a ghost rename.
					needsClose = true
					return nil
				}
				_, published := s.users.UpdateIdentityRefAndPublish(ref, func(live *pkgmumble.User) {
					live.Name = name
				}, func(updated pkgmumble.User) {
					delta := &messages.UserState{Session: updated.SessionID, Name: updated.Name, SetFields: messages.UserStateSetSession | messages.UserStateSetName}
					if actor.Valid() && s.registry.Active(actor) {
						delta.Actor = actor.SessionID
						delta.SetFields |= messages.UserStateSetActor
					}
					s.Broadcast(0, protocol.MessageUserState, delta)
				})
				needsClose = !published
				return nil
			})
			if needsClose {
				if remove, ok := s.beginKick(ref, "Registered account renamed; please reconnect"); ok {
					closing[ref] = remove
				}
			}
		}
		return nil
	}()
	for ref, remove := range closing {
		go s.finishKick(ref, remove)
	}
	return err
}
