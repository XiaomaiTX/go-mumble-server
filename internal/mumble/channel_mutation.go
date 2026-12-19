package mumble

import (
	"errors"
	"slices"

	"github.com/dchote/go-mumble-server/internal/acl"
	"github.com/dchote/go-mumble-server/internal/channel"
	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/pkg/mumble"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/messages"
)

type channelRejection struct {
	kind   messages.DenyType
	reason string
}

func (e *channelRejection) Error() string { return e.reason }

var (
	errChannelUnknown         = &channelRejection{messages.DenyPermission, "Channel not found"}
	errChannelTemporaryParent = &channelRejection{messages.DenyTemporaryChannel, "A temporary channel cannot have children"}
	errChannelName            = &channelRejection{messages.DenyChannelName, "Invalid or duplicate channel name"}
	errChannelCount           = &channelRejection{messages.DenyChannelCountLimit, "Channel count limit reached"}
	errChannelDepth           = &channelRejection{messages.DenyNestingLimit, "Channel nesting limit reached"}
	errChannelCommit          = &channelRejection{messages.DenyPermission, "Channel change could not be applied"}
)

// ListChannels returns the published Core tree including live temporary nodes.
func (s *Server) ListChannels() []*mumble.Channel {
	s.channelTxn.Lock()
	defer s.channelTxn.Unlock()
	return s.chans.GetTree()
}

func (s *Server) CreatePermanentChannel(parent uint32, name, description string, position int32, maxUsers uint32) (*mumble.Channel, error) {
	s.channelTxn.Lock()
	defer s.channelTxn.Unlock()
	return s.createChannelLocked(parent, name, description, position, maxUsers, nil)
}

func (s *Server) UpdateManagedChannel(id uint32, opts channel.UpdateOpts) error {
	s.channelTxn.Lock()
	defer s.channelTxn.Unlock()
	return s.updateChannelLocked(id, opts)
}

func (s *Server) DeleteManagedChannel(id uint32) error {
	s.channelTxn.Lock()
	defer s.channelTxn.Unlock()
	return s.removeChannelLocked(id, false)
}

func (s *Server) createChannelLocked(parent uint32, name, description string, position int32, maxUsers uint32, creator *mumble.User) (*mumble.Channel, error) {
	p, exists := s.chans.GetChannel(parent)
	if !exists {
		return nil, errChannelUnknown
	}
	if p.IsTemporary {
		return nil, errChannelTemporaryParent
	}
	if name == "" {
		return nil, errChannelName
	}
	tree := s.chans.GetTree()
	for _, candidate := range tree {
		if candidate.ID != s.chans.RootID() && candidate.ParentID == parent && candidate.Name == name {
			return nil, errChannelName
		}
	}
	if s.cfg.ChannelCount > 0 && len(tree) >= s.cfg.ChannelCount {
		return nil, errChannelCount
	}
	if s.cfg.ChannelDepth > 0 && len(s.chans.AncestorChain(parent)) > s.cfg.ChannelDepth {
		return nil, errChannelDepth
	}
	var creatorRef cluster.SessionRef
	if creator != nil {
		creatorRef = refForUser(*creator)
		if !s.registry.Active(creatorRef) || (creator.UserID == 0 && creator.CertHash == "") {
			return nil, &channelRejection{messages.DenyMissingCertificate, "A stable account or client certificate is required"}
		}
	}
	ch := s.chans.Create(parent, name, description, position, creator != nil, maxUsers)
	if ch == nil {
		return nil, errChannelCommit
	}
	if creator == nil {
		s.BroadcastChannelState(ch)
		return ch, nil
	}

	s.acl.SetTemporaryOwner(ch.ID, acl.TemporaryOwner{UserID: creator.UserID, Certificate: creator.CertHash, External: creator.ExternalIdentity})
	if !s.aclCheck(acl.SubjectOf(*creator), ch.ID, mumble.PermissionEnter) {
		_, _ = s.chans.RemoveWithLinks(ch.ID)
		return nil, errChannelCommit
	}
	state, ok := s.moveMemberLocked(*creator, ch.ID)
	if !ok {
		_, _ = s.chans.RemoveWithLinks(ch.ID)
		return nil, errChannelCommit
	}
	// Send the channel before announcing any user in it.
	s.BroadcastChannelState(ch)
	s.publishMoveLocked(creatorRef, creator.ChannelID, state)
	return ch, nil
}

func refForUser(u mumble.User) cluster.SessionRef {
	return cluster.SessionRef{SessionID: u.SessionID, Generation: u.SessionGeneration}
}

func (s *Server) moveMemberLocked(u mumble.User, dest uint32) (*messages.UserState, bool) {
	state := &messages.UserState{Session: u.SessionID, ChannelID: dest, SetFields: messages.UserStateSetSession | messages.UserStateSetChannelID}
	// Check location-dependent selectors after membership changes, matching the
	// normal UserState move path. Do not hold the user manager lock while evaluating.
	ref := refForUser(u)
	moved, ok := s.users.UpdateUserRef(ref, func(live *mumble.User) { live.ChannelID = dest })
	if !ok {
		return nil, false
	}
	maySpeak := s.maySpeak(acl.SubjectOf(moved), dest)
	_, ok = s.users.UpdateUserRef(ref, func(live *mumble.User) {
		priority, suppress := applyChannelEnterEffects(live, maySpeak)
		if priority {
			state.SetFields |= messages.UserStateSetPrioritySpeaker
		}
		if suppress {
			state.Suppress = live.Suppress
			state.SetFields |= messages.UserStateSetSuppress
		}
	})
	return state, ok
}

func (s *Server) publishMoveLocked(ref cluster.SessionRef, oldID uint32, state *messages.UserState) {
	perms := s.aclPermissionsForRef(ref, state.ChannelID)
	_ = s.control.Send(ref, cluster.ControlMessage{Type: protocol.MessagePermissionQuery, Message: &messages.PermissionQuery{ChannelID: state.ChannelID, Permissions: perms}})
	s.Broadcast(0, protocol.MessageUserState, state)
	s.RefreshEnterStatesFor(ref.SessionID)
	s.UpdateChannelCrypto(state.ChannelID)
	s.UpdateChannelCrypto(oldID)
	s.cleanEmptyTemporaryLocked(oldID)
}

func (s *Server) aclPermissionsForRef(ref cluster.SessionRef, id uint32) uint32 {
	if u, ok := s.users.SnapshotRef(ref); ok {
		return uint32(s.aclPermissions(acl.SubjectOf(u), id))
	}
	return 0
}

// detachCoreSession changes membership before inspecting the old channel, so
// the last occupant is never counted by a stale physical-close callback.
func (s *Server) detachCoreSession(ref cluster.SessionRef, notify bool) (mumble.User, bool) {
	s.channelTxn.Lock()
	defer s.channelTxn.Unlock()
	announced := s.UnregisterConn(ref)
	u, removed := s.users.RemoveIfGeneration(ref.SessionID, ref.Generation)
	if notify && announced {
		s.Broadcast(ref.SessionID, protocol.MessageUserRemove, &messages.UserRemove{Session: ref.SessionID})
	}
	if removed {
		s.UpdateChannelCrypto(u.ChannelID)
		s.cleanEmptyTemporaryLocked(u.ChannelID)
	}
	return u, removed
}

func (s *Server) cleanEmptyTemporaryLocked(id uint32) {
	if ch, ok := s.chans.GetChannel(id); ok && ch.IsTemporary && s.users.CountInChannel(id) == 0 {
		_ = s.removeChannelLocked(id, true)
	}
}

func (s *Server) removeChannelLocked(id uint32, onlyEmpty bool) error {
	ch, exists := s.chans.GetChannel(id)
	if !exists {
		return errChannelUnknown
	}
	if id == s.chans.RootID() || len(s.chans.SubtreeIDs(id)) != 1 || (onlyEmpty && s.users.CountInChannel(id) != 0) {
		return errChannelCommit
	}
	neighbors, ok := s.chans.RemoveWithLinks(id)
	if !ok {
		return errChannelCommit
	}
	for _, u := range s.users.SnapshotByChannel(id) {
		if state, moved := s.moveMemberLocked(u, ch.ParentID); moved {
			ref := refForUser(u)
			_ = s.control.Send(ref, cluster.ControlMessage{Type: protocol.MessagePermissionQuery, Message: &messages.PermissionQuery{ChannelID: ch.ParentID, Permissions: s.aclPermissionsForRef(ref, ch.ParentID)}})
			s.Broadcast(0, protocol.MessageUserState, state)
			s.RefreshEnterStatesFor(u.SessionID)
		}
	}
	for _, sid := range s.listeners.RemoveChannel(id) {
		s.Broadcast(0, protocol.MessageUserState, &messages.UserState{Session: sid, SetFields: messages.UserStateSetSession, ListeningChannelRemove: []uint32{id}})
	}
	for _, neighbor := range neighbors {
		s.Broadcast(0, protocol.MessageChannelState, &messages.ChannelState{ChannelID: neighbor, LinksRemove: []uint32{id}})
	}
	s.BroadcastChannelRemove(id)
	s.UpdateChannelCrypto(id)
	s.UpdateChannelCrypto(ch.ParentID)
	s.RefreshAudioPolicy()
	return nil
}

func stateUpdateOptions(cs messages.ChannelState) channel.UpdateOpts {
	var opts channel.UpdateOpts
	if cs.Has(messages.ChannelStateSetName) {
		opts.Name = &cs.Name
	}
	if cs.Has(messages.ChannelStateSetDescription) {
		opts.Description = &cs.Description
	}
	if cs.Has(messages.ChannelStateSetPosition) {
		opts.Position = &cs.Position
	}
	if cs.Has(messages.ChannelStateSetMaxUsers) {
		opts.MaxUsers = &cs.MaxUsers
	}
	if cs.HasParent {
		opts.Parent = &cs.Parent
	}
	if len(cs.Links) != 0 {
		opts.Links = cs.Links
	}
	opts.LinksAdd, opts.LinksRemove = cs.LinksAdd, cs.LinksRemove
	return opts
}

func requestedLinks(previous []uint32, opts channel.UpdateOpts) []uint32 {
	if opts.Links != nil {
		previous = opts.Links
	}
	ids := append(slices.Clone(previous), opts.LinksAdd...)
	ids = slices.DeleteFunc(ids, func(id uint32) bool { return slices.Contains(opts.LinksRemove, id) })
	slices.Sort(ids)
	return slices.Compact(ids)
}

func (s *Server) updateChannelLocked(id uint32, opts channel.UpdateOpts) error {
	before, exists := s.chans.GetChannel(id)
	if !exists {
		return errChannelUnknown
	}
	if opts.Name != nil && *opts.Name == "" {
		return errChannelName
	}
	if opts.Parent != nil && *opts.Parent == before.ParentID && id != s.chans.RootID() {
		opts.Parent = nil
	}
	oldLinks := make(map[uint32][]uint32)
	if opts.Links != nil || len(opts.LinksAdd)+len(opts.LinksRemove) > 0 {
		for _, ch := range s.chans.GetTree() {
			oldLinks[ch.ID] = ch.Links
		}
	}
	changed, ok := s.chans.Apply(id, opts)
	if !ok {
		return errChannelCommit
	}
	if opts.Parent != nil {
		s.RefreshSuppressStates()
		s.RefreshEnterStates()
		s.flushChannelPermissions()
	}
	if len(changed) != 0 {
		s.RefreshAudioPolicy()
	}
	state := &messages.ChannelState{ChannelID: id}
	if opts.Parent != nil {
		state.Parent, state.HasParent = *opts.Parent, true
	}
	if opts.Name != nil {
		state.Name, state.SetFields = *opts.Name, state.SetFields|messages.ChannelStateSetName
	}
	if opts.Description != nil {
		state.Description, state.SetFields = *opts.Description, state.SetFields|messages.ChannelStateSetDescription
	}
	if opts.Position != nil {
		state.Position, state.SetFields = *opts.Position, state.SetFields|messages.ChannelStateSetPosition
	}
	if opts.MaxUsers != nil {
		state.MaxUsers, state.SetFields = *opts.MaxUsers, state.SetFields|messages.ChannelStateSetMaxUsers
	}
	for _, cid := range changed {
		if ch, found := s.chans.GetChannel(cid); found {
			delta := &messages.ChannelState{ChannelID: cid}
			if cid == id {
				delta = state
			}
			for _, lid := range ch.Links {
				if !slices.Contains(oldLinks[cid], lid) {
					delta.LinksAdd = append(delta.LinksAdd, lid)
				}
			}
			for _, lid := range oldLinks[cid] {
				if !slices.Contains(ch.Links, lid) {
					delta.LinksRemove = append(delta.LinksRemove, lid)
				}
			}
			if cid != id {
				s.Broadcast(0, protocol.MessageChannelState, delta)
			}
		}
	}
	if state.HasParent || state.SetFields != 0 || len(state.LinksAdd)+len(state.LinksRemove) != 0 {
		s.Broadcast(0, protocol.MessageChannelState, state)
	}
	return nil
}

func (s *Server) flushChannelPermissions() {
	for _, snap := range s.registry.Sessions() {
		if !deliverableState(snap.State) {
			continue
		}
		if u, ok := s.users.SnapshotRef(snap.Ref); ok {
			_ = s.control.Send(snap.Ref, cluster.ControlMessage{Type: protocol.MessagePermissionQuery, Message: &messages.PermissionQuery{ChannelID: u.ChannelID, Flush: true, Permissions: uint32(s.aclPermissions(acl.SubjectOf(u), u.ChannelID))}})
		}
	}
}

func denyChannelChange(c Peer, id uint32, perm mumble.Permission, err error) {
	deny := &messages.PermissionDenied{ChannelID: id, Type: messages.DenyPermission, Permission: uint32(perm)}
	if err != nil {
		var failure *channelRejection
		if errors.As(err, &failure) {
			deny.Type, deny.Reason = failure.kind, failure.reason
		}
	}
	_ = c.WriteMessage(protocol.MessagePermissionDenied, deny)
}

func (s *Server) handleChannelState(_ protocol.MessageType, payload []byte, c Peer) error {
	var cs messages.ChannelState
	if err := cs.Unmarshal(payload); err != nil {
		return nil // malformed client commands must not disconnect a whole Edge
	}
	s.channelTxn.Lock()
	defer s.channelTxn.Unlock()
	if !s.peerActive(c) {
		return nil
	}
	u, found := s.users.SnapshotRef(cluster.SessionRef{SessionID: c.SessionID(), Generation: c.SessionGeneration()})
	if !found {
		return nil
	}
	subject := acl.SubjectOf(u)
	if cs.OmitChannelID {
		if !cs.HasParent || !cs.Has(messages.ChannelStateSetName) {
			return nil
		}
		perm := mumble.PermissionMakeChannel
		var creator *mumble.User
		if cs.Temporary {
			perm, creator = mumble.PermissionMakeTempChannel, &u
		}
		if !s.aclCheck(subject, cs.Parent, perm) {
			denyChannelChange(c, cs.Parent, perm, nil)
			return nil
		}
		if _, err := s.createChannelLocked(cs.Parent, cs.Name, cs.Description, cs.Position, cs.MaxUsers, creator); err != nil {
			denyChannelChange(c, cs.Parent, perm, err)
		}
		return nil
	}
	ch, exists := s.chans.GetChannel(cs.ChannelID)
	if !exists {
		return nil
	}
	opts := stateUpdateOptions(cs)
	if opts.Parent != nil && ch.ID != s.chans.RootID() && *opts.Parent == ch.ParentID {
		opts.Parent = nil
	}
	if opts.Name != nil || opts.Description != nil || opts.Position != nil || opts.MaxUsers != nil || opts.Parent != nil {
		if !s.aclCheck(subject, ch.ID, mumble.PermissionWrite) || (ch.ID == s.chans.RootID() && (opts.Name != nil || opts.Parent != nil)) {
			denyChannelChange(c, ch.ID, mumble.PermissionWrite, nil)
			return nil
		}
	}
	if opts.Parent != nil {
		perm := mumble.PermissionMakeChannel
		if ch.IsTemporary {
			perm = mumble.PermissionMakeTempChannel
		}
		if !s.aclCheck(subject, *opts.Parent, perm) {
			denyChannelChange(c, *opts.Parent, perm, nil)
			return nil
		}
		opts.MaxDepth = s.cfg.ChannelDepth
	}
	if opts.Links != nil || len(opts.LinksAdd)+len(opts.LinksRemove) != 0 {
		desired := requestedLinks(ch.Links, opts)
		for _, id := range desired {
			if !slices.Contains(ch.Links, id) && (id == ch.ID || !s.aclCheck(subject, ch.ID, mumble.PermissionLinkChannel) || !s.aclCheck(subject, id, mumble.PermissionLinkChannel)) {
				denyChannelChange(c, ch.ID, mumble.PermissionLinkChannel, nil)
				return nil
			}
		}
		for _, id := range ch.Links {
			if !slices.Contains(desired, id) && !s.aclCheck(subject, ch.ID, mumble.PermissionLinkChannel) && !s.aclCheck(subject, id, mumble.PermissionLinkChannel) {
				denyChannelChange(c, ch.ID, mumble.PermissionLinkChannel, nil)
				return nil
			}
		}
	}
	if err := s.updateChannelLocked(ch.ID, opts); err != nil {
		denyChannelChange(c, ch.ID, mumble.PermissionWrite, err)
	}
	return nil
}

func (s *Server) handleChannelRemove(_ protocol.MessageType, payload []byte, c Peer) error {
	var request messages.ChannelRemove
	if err := request.Unmarshal(payload); err != nil {
		return nil
	}
	s.channelTxn.Lock()
	defer s.channelTxn.Unlock()
	if !s.peerActive(c) {
		return nil
	}
	u, found := s.users.SnapshotRef(cluster.SessionRef{SessionID: c.SessionID(), Generation: c.SessionGeneration()})
	if !found {
		return nil
	}
	if !s.aclCheck(acl.SubjectOf(u), request.ChannelID, mumble.PermissionWrite) {
		denyChannelChange(c, request.ChannelID, mumble.PermissionWrite, nil)
		return nil
	}
	if err := s.removeChannelLocked(request.ChannelID, false); err != nil {
		denyChannelChange(c, request.ChannelID, mumble.PermissionWrite, err)
	}
	return nil
}
