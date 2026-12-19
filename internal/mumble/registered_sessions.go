package mumble

import (
	"context"
	"errors"

	"github.com/dchote/go-mumble-server/internal/acl"
	"github.com/dchote/go-mumble-server/internal/cluster"
	pkgmumble "github.com/dchote/go-mumble-server/pkg/mumble"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/messages"
)

var errSessionCapacity = errors.New("session capacity exhausted or name in use")

func isLocalRegistration(u pkgmumble.User) bool {
	return !u.ExternalIdentity && u.UserID != 0 && !acl.IsAPIUserID(u.UserID)
}

// admitUser finalizes both Local and Remote authentication. A local account
// may have been unregistered while credentials were being checked. Serializing
// the second check with revocation makes every admitted generation revocable.
func (s *Server) admitUser(ctx context.Context, u pkgmumble.User, edgeID cluster.EdgeID, bindTransport func(pkgmumble.User, cluster.SessionRef) error) (pkgmumble.User, cluster.SessionRef, error) {
	// All admissions participate in the name-index guard: a guest or Web
	// identity must not take a canonical rename target between its online
	// collision check and the database commit. Authentication I/O came before
	// this gate; only the final local-identity database check is done here.
	s.registrationMu.Lock()
	defer s.registrationMu.Unlock()
	if isLocalRegistration(u) {
		current, err := s.registeredUsers.LookupActiveByID(ctx, u.UserID)
		if err != nil || current.Name != u.Name {
			return pkgmumble.User{}, cluster.SessionRef{}, errors.New("registered identity changed before session admission")
		}
	}
	s.channelTxn.Lock()
	defer s.channelTxn.Unlock()
	u.ChannelID = s.joinChannelFor(u.UserID)
	stored, ok := s.users.Add(u)
	if !ok {
		return pkgmumble.User{}, cluster.SessionRef{}, errSessionCapacity
	}
	ref := cluster.SessionRef{SessionID: stored.SessionID, Generation: stored.SessionGeneration}
	if err := s.registry.Bind(ref, edgeID); err != nil {
		s.users.RemoveIfGeneration(ref.SessionID, ref.Generation)
		return pkgmumble.User{}, cluster.SessionRef{}, err
	}
	if bindTransport != nil {
		if err := bindTransport(stored, ref); err != nil {
			_ = s.registry.Unbind(ref)
			s.users.RemoveIfGeneration(ref.SessionID, ref.Generation)
			return pkgmumble.User{}, cluster.SessionRef{}, err
		}
	}
	return stored, ref, nil
}

// UnregisterLocalUser is the REST bridge to the authoritative session registry.
// Mark every affected session Closing before releasing the admission gate; the
// bounded control write and physical disconnect must not hold that gate.
func (s *Server) UnregisterLocalUser(_ context.Context, userID uint32, persist func() error) error {
	s.registrationMu.Lock()
	if err := persist(); err != nil {
		s.registrationMu.Unlock()
		return err
	}
	closing := s.beginRegistrationKicks([]uint32{userID})
	s.registrationMu.Unlock()
	for ref, remove := range closing {
		go s.finishKick(ref, remove)
	}
	return nil
}

// beginRegistrationKicks requires registrationMu. It only marks and enqueues
// peer notifications; it never waits for physical connection writes.
func (s *Server) beginRegistrationKicks(userIDs []uint32) map[cluster.SessionRef]*messages.UserRemove {
	ids := make(map[uint32]struct{}, len(userIDs))
	for _, id := range userIDs {
		ids[id] = struct{}{}
	}
	closing := make(map[cluster.SessionRef]*messages.UserRemove)
	for _, u := range s.users.SnapshotAll() {
		if _, found := ids[u.UserID]; !found || !isLocalRegistration(u) {
			continue
		}
		ref := cluster.SessionRef{SessionID: u.SessionID, Generation: u.SessionGeneration}
		if remove, ok := s.beginKick(ref, "Registered account removed"); ok {
			closing[ref] = remove
		}
	}
	return closing
}
