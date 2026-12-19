package mumble

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/dchote/go-mumble-server/internal/acl"
	"github.com/dchote/go-mumble-server/internal/cluster"
	"github.com/dchote/go-mumble-server/internal/database/models"
	pkgmumble "github.com/dchote/go-mumble-server/pkg/mumble"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol"
	"github.com/dchote/go-mumble-server/pkg/mumble/protocol/messages"
	"gorm.io/gorm"
)

const (
	maxNativeACLBytes     = 128 << 10
	maxNativeACLRows      = 1024
	maxNativeACLIDs       = 2048
	maxNativeACLRevisions = 1024
	nativeACLRevisionTTL  = 10 * time.Minute
)

var (
	errNativeACLInvalid = errors.New("Invalid ACL change")
	errNativeACLStale   = errors.New("ACL changed since it was opened; query the channel again")
	errNativeACLREST    = errors.New("This ACL cannot be safely edited in Mumble; use REST or the Web manager")
	errNativeACLLockout = errors.New("This change would remove your Write access to both the channel and the root")
)

type nativeACLKey struct {
	ref       cluster.SessionRef
	channelID uint32
}

type nativeACLRevision struct {
	digest  [sha256.Size]byte
	queried time.Time
}

// ACLStorageStatus reports whether ACL bootstrap completed successfully.
func (s *Server) ACLStorageStatus() error { return s.aclStorageErr }

// ReadChannelACL is the REST bridge to the live tree. Temporary channels have
// an empty local rule list; their runtime owner grant is never a stored rule.
func (s *Server) ReadChannelACL(ctx context.Context, serverID uint, channelID uint32) (acl.LocalChannelACL, error) {
	s.channelTxn.Lock()
	defer s.channelTxn.Unlock()
	ch, inherit, ok := s.chans.GetChannelWithMeta(channelID)
	if serverID != s.chans.ServerID() || !ok {
		return acl.LocalChannelACL{}, acl.ErrChannelNotFound
	}
	if ch.IsTemporary {
		return acl.LocalChannelACL{InheritACLs: inherit}, nil
	}
	return acl.ReadChannelACL(ctx, s.db, serverID, channelID)
}

// ReplaceChannelACL is the REST bridge. REST RBAC is independent of native ACL
// permissions; both use the same transaction and publication path.
func (s *Server) ReplaceChannelACL(ctx context.Context, serverID uint, channelID uint32, update acl.ChannelACLUpdate) error {
	s.channelTxn.Lock()
	defer s.channelTxn.Unlock()
	if serverID != s.chans.ServerID() {
		return acl.ErrChannelNotFound
	}
	return s.replaceChannelACLLocked(ctx, channelID, update, nil)
}

func (s *Server) replaceChannelACLLocked(ctx context.Context, channelID uint32, update acl.ChannelACLUpdate, validate func(*gorm.DB) error) error {
	ch, ok := s.chans.GetChannel(channelID)
	if !ok {
		return acl.ErrChannelNotFound
	}
	if ch.IsTemporary {
		return acl.ErrTemporaryChannelACL
	}
	if err := s.acl.PublishChannelPolicy(func() error {
		if err := acl.ReplaceChannelACL(ctx, s.db, s.chans.ServerID(), channelID, update, validate); err != nil {
			return err
		}
		if update.InheritACLs != nil {
			s.chans.PublishInheritACL(channelID, *update.InheritACLs)
		}
		return nil
	}); err != nil {
		return err
	}
	s.NotifyChannelACLChanged()
	return nil
}

// NotifyChannelACLChanged queues refreshed client permissions and state only
// after the store and live inheritance state have both been published.
func (s *Server) NotifyChannelACLChanged() {
	s.flushChannelPermissions()
	s.RefreshSuppressStates()
	s.RefreshEnterStates()
}

func (s *Server) nativeACLEditorLocked(key nativeACLKey) (acl.Subject, bool) {
	if !s.registry.Active(key.ref) {
		return acl.Subject{}, false
	}
	u, ok := s.users.SnapshotRef(key.ref)
	if !ok {
		return acl.Subject{}, false
	}
	subject := acl.SubjectOf(u)
	return subject, s.acl.CheckCurrent(subject, key.channelID, pkgmumble.PermissionWrite) ||
		s.acl.CheckCurrent(subject, s.chans.RootID(), pkgmumble.PermissionWrite)
}

// nativeACLPathLocked returns target-first topology plus every local policy on
// that path. ACL and group inheritance use different cutoffs within this view.
func (s *Server) nativeACLPathLocked(ctx context.Context, channelID uint32) ([]acl.ChannelACLView, [sha256.Size]byte, error) {
	var revision [sha256.Size]byte
	chain := s.chans.AncestorChain(channelID)
	if len(chain) == 0 || chain[len(chain)-1] != s.chans.RootID() {
		return nil, revision, acl.ErrChannelNotFound
	}
	path := make([]acl.ChannelACLNode, 0, len(chain))
	for _, id := range chain {
		ch, inherit, ok := s.chans.GetChannelWithMeta(id)
		if !ok {
			return nil, revision, acl.ErrChannelNotFound
		}
		path = append(path, acl.ChannelACLNode{ChannelID: id, InheritACLs: inherit, Temporary: ch.IsTemporary})
	}
	view, err := acl.ReadChannelACLPath(ctx, s.db, s.chans.ServerID(), path)
	if err != nil {
		return nil, revision, err
	}
	// Include unpublished REST-only columns and ancestry in the revision, not
	// just the native projection, so a change hidden from that UI still counts.
	content, err := json.Marshal(view)
	if err != nil {
		return nil, revision, err
	}
	return view, sha256.Sum256(content), nil
}

func (s *Server) rememberNativeACLQueryLocked(key nativeACLKey, digest [sha256.Size]byte) {
	if s.nativeACLRevisions == nil {
		s.nativeACLRevisions = make(map[nativeACLKey]nativeACLRevision)
	}
	if _, exists := s.nativeACLRevisions[key]; !exists && len(s.nativeACLRevisions) >= maxNativeACLRevisions {
		var oldest nativeACLKey
		var at time.Time
		for k, stamp := range s.nativeACLRevisions {
			if at.IsZero() || stamp.queried.Before(at) {
				oldest, at = k, stamp.queried
			}
		}
		delete(s.nativeACLRevisions, oldest)
	}
	s.nativeACLRevisions[key] = nativeACLRevision{digest: digest, queried: time.Now()}
}

func (s *Server) hasNativeACLRevisionLocked(key nativeACLKey, digest [sha256.Size]byte) bool {
	stamp, ok := s.nativeACLRevisions[key]
	return ok && stamp.digest == digest && time.Since(stamp.queried) <= nativeACLRevisionTTL
}

func (s *Server) handleACL(_ protocol.MessageType, payload []byte, c Peer) error {
	var request messages.ACL
	if len(payload) > maxNativeACLBytes || request.Unmarshal(payload) != nil {
		return nil // don't disconnect the Edge for bad client input
	}
	key := nativeACLKey{ref: cluster.SessionRef{SessionID: c.SessionID(), Generation: c.SessionGeneration()}, channelID: request.ChannelID}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.handleNativeACL(ctx, key, request, c); err != nil {
		if errors.Is(err, acl.ErrChannelNotFound) {
			return nil
		}
		reason := "ACL request could not be applied"
		for _, known := range []error{errNativeACLInvalid, errNativeACLStale, errNativeACLREST, errNativeACLLockout, acl.ErrTemporaryChannelACL} {
			if errors.Is(err, known) {
				reason = known.Error()
				break
			}
		}
		_ = c.WriteMessage(protocol.MessagePermissionDenied, &messages.PermissionDenied{
			ChannelID: key.channelID, Permission: uint32(pkgmumble.PermissionWrite), Type: messages.DenyPermission, Reason: reason,
		})
	}
	return nil
}

func (s *Server) handleNativeACL(ctx context.Context, key nativeACLKey, request messages.ACL, c Peer) error {
	if len(request.ACLs)+len(request.Groups) > maxNativeACLRows {
		return errNativeACLInvalid
	}
	s.channelTxn.Lock()
	if _, found := s.chans.GetChannel(key.channelID); !found {
		s.channelTxn.Unlock()
		return acl.ErrChannelNotFound
	}
	if _, allowed := s.nativeACLEditorLocked(key); !allowed {
		s.channelTxn.Unlock()
		return errNativeACLInvalid
	}
	path, revision, err := s.nativeACLPathLocked(ctx, key.channelID)
	s.channelTxn.Unlock()
	if err != nil {
		return err
	}
	response, ids, lossless, priorityBase := projectNativeACL(path)
	if request.Query {
		return s.replyNativeACL(ctx, c, key, path[0].Temporary, revision, response, ids)
	}
	if path[0].Temporary {
		return acl.ErrTemporaryChannelACL
	}
	if !lossless {
		return errNativeACLREST
	}
	s.channelTxn.Lock()
	current := s.hasNativeACLRevisionLocked(key, revision)
	s.channelTxn.Unlock()
	if !current {
		return errNativeACLStale
	}
	update, candidateIDs, err := parseNativeACLUpdate(request, priorityBase)
	if err != nil {
		return err
	}
	ids = nativeACLUniqueIDs(append(ids, candidateIDs...))
	if len(ids) > maxNativeACLIDs {
		return errNativeACLREST
	}
	pairs, err := s.findNativeACLIdentities(ctx, ids)
	if err != nil || len(pairs.IDs) != len(ids) {
		return errNativeACLREST
	}

	// Keep the same lock order as account admission. The directory (possibly
	// external HTTP) ran above without holding either Core mutation lock.
	s.registrationMu.Lock()
	defer s.registrationMu.Unlock()
	s.channelTxn.Lock()
	defer s.channelTxn.Unlock()
	subject, allowed := s.nativeACLEditorLocked(key)
	if !allowed {
		return errNativeACLInvalid
	}
	_, currentRevision, err := s.nativeACLPathLocked(ctx, key.channelID)
	if err != nil {
		return err
	}
	if currentRevision != revision || !s.hasNativeACLRevisionLocked(key, revision) {
		return errNativeACLStale
	}
	err = s.replaceChannelACLLocked(ctx, key.channelID, update, func(tx *gorm.DB) error {
		if !s.registry.Active(key.ref) {
			return errNativeACLInvalid
		}
		if s.authority != nil && !s.authority.External() {
			// Recheck underneath the SQLite write lock: a concurrent account
			// change may have completed since the out-of-lock directory call.
			for batch := range slices.Chunk(ids, 128) {
				var count int64
				if err := tx.Model(&models.RegisteredUser{}).Where("server_id = ? AND user_id IN ?", s.chans.ServerID(), batch).Count(&count).Error; err != nil {
					return err
				}
				if count != int64(len(batch)) {
					return errNativeACLREST
				}
			}
		}
		keepsWrite, err := s.acl.CandidateAllowsWrite(tx, subject, key.channelID, update.InheritACLs)
		if err == nil && !keepsWrite {
			return errNativeACLLockout
		}
		return err
	})
	if err == nil {
		delete(s.nativeACLRevisions, key)
	}
	return err
}

func (s *Server) replyNativeACL(ctx context.Context, c Peer, key nativeACLKey, temporary bool, revision [sha256.Size]byte, response *messages.ACL, ids []uint32) error {
	if len(response.ACLs)+len(response.Groups) > maxNativeACLRows || len(ids) > maxNativeACLIDs {
		return errNativeACLREST
	}
	pairs, _ := s.findNativeACLIdentities(ctx, ids)
	s.channelTxn.Lock()
	defer s.channelTxn.Unlock()
	if _, allowed := s.nativeACLEditorLocked(key); !allowed {
		return errNativeACLInvalid
	}
	data, err := response.Marshal()
	if err != nil || len(data) > maxNativeACLBytes {
		return errNativeACLREST
	}
	_, current, err := s.nativeACLPathLocked(ctx, key.channelID)
	if err != nil {
		return err
	}
	if current != revision {
		return errNativeACLStale
	}
	if c.WriteMessage(protocol.MessageACL, response) == nil {
		if !temporary {
			s.rememberNativeACLQueryLocked(key, revision)
		}
		if pairs != nil && len(pairs.IDs) != 0 {
			_ = c.WriteMessage(protocol.MessageQueryUsers, pairs)
		}
	}
	return nil
}

func (s *Server) findNativeACLIdentities(ctx context.Context, ids []uint32) (*messages.QueryUsers, error) {
	pairs := &messages.QueryUsers{}
	for batch := range slices.Chunk(ids, 128) {
		part, err := s.queryNativeIdentities(ctx, batch, nil)
		if err != nil {
			return nil, err
		}
		if part == nil || len(part.IDs) != len(part.Names) {
			return nil, errNativeACLREST
		}
		for i, id := range part.IDs {
			if slices.Contains(batch, id) && !slices.Contains(pairs.IDs, id) && part.Names[i] != "" {
				pairs.IDs = append(pairs.IDs, id)
				pairs.Names = append(pairs.Names, part.Names[i])
			}
		}
	}
	return pairs, nil
}

// projectNativeACL follows Murmur v1.5.915: ACL rules propagate only if
// ApplySubs, stopping at an ancestor with inheritance off. The target's own
// checkbox does not hide prospective inherited rules from the native editor.
func projectNativeACL(path []acl.ChannelACLView) (*messages.ACL, []uint32, bool, int) {
	target := path[0]
	response := &messages.ACL{ChannelID: target.ChannelID, InheritACLs: target.InheritACLs, HasInheritACLs: true}
	lossless, base := true, 0
	if len(target.ACLs) != 0 && target.ACLs[0].Priority == 1 {
		base = 1 // default seeded rules are 1-based; the Web editor uses 0-based
	}
	last := 0
	for i := 1; i < len(path); i++ {
		last = i
		if !path[i].InheritACLs {
			break
		}
	}
	var ids []uint32
	for i := last; i >= 0; i-- {
		for position, a := range path[i].ACLs {
			if i != 0 && !a.ApplySubs {
				continue
			}
			if i == 0 && a.Priority != base+position {
				lossless = false
			}
			if !nativeACLRepresentable(a) {
				lossless = false
				continue // never expose AccessToken or synthesize a partial rule
			}
			entry := messages.ACLEntry{ApplyHere: a.ApplyHere, ApplySubs: a.ApplySubs, Inherited: i != 0,
				HasApplyHere: true, HasApplySubs: true, HasInherited: true, Grant: a.Grant, Deny: a.Deny, HasGrant: true, HasDeny: true}
			if a.UserID != nil {
				id := uint32(*a.UserID)
				entry.UserID = &id
				ids = append(ids, id)
			} else {
				entry.Group = &a.GroupName
			}
			response.ACLs = append(response.ACLs, entry)
		}
	}
	groups, groupIDs, groupsLossless := projectNativeACLGroups(path)
	response.Groups = groups
	return response, nativeACLUniqueIDs(append(ids, groupIDs...)), lossless && groupsLossless, base
}

func nativeACLRepresentable(a models.ChannelACL) bool {
	if a.AccessToken != "" || a.EvalHere || a.Invert || (a.Grant|a.Deny)&^uint32(pkgmumble.PermissionAll) != 0 {
		return false
	}
	if a.UserID != nil {
		return *a.UserID > 0 && a.GroupName == ""
	}
	return validNativeACLName(a.GroupName)
}

func validNativeACLName(name string) bool {
	return len(name) != 0 && len(name) <= 255 && utf8.ValidString(name)
}

func projectNativeACLGroups(path []acl.ChannelACLView) ([]messages.ACLGroup, []uint32, bool) {
	var result []messages.ACLGroup
	var ids []uint32
	lossless := true
	rows := make([]map[string]models.ChannelGroup, len(path))
	names := make(map[string]bool)
	for i := len(path) - 1; i >= 0; i-- {
		local := make(map[string]models.ChannelGroup)
		for _, g := range path[i].Groups {
			if _, duplicate := local[g.Name]; duplicate || !validNativeACLName(g.Name) {
				lossless = false
				continue
			}
			local[g.Name] = g
			names[g.Name] = g.Inheritable || i == 0
		}
		rows[i] = local
	}
	var ordered []string
	for name, show := range names {
		if show {
			ordered = append(ordered, name)
		}
	}
	slices.Sort(ordered)
	for _, name := range ordered {
		entry := messages.ACLGroup{Name: name, Inherit: true, Inheritable: true, HasInherited: true, HasInherit: true, HasInheritable: true}
		for i := range rows[1:] {
			ancestor := i + 1
			if g, ok := rows[ancestor][name]; ok {
				// Murmur getGroup(parent, ...): the immediate parent's own
				// group is visible even if it is not itself inheritable.
				if ancestor == 1 || g.Inheritable {
					entry.Inherited = g.Inheritable
					entry.InheritedMembers = inheritedNativeACLGroup(rows, ancestor, name)
				}
				break
			}
		}
		if local, ok := rows[0][name]; ok {
			entry.Inherit, entry.Inheritable = local.Inherit, local.Inheritable
			entry.Add, entry.Remove = representableNativeACLIDs(local.AddUserIDs), representableNativeACLIDs(local.RemoveUserIDs)
			if len(entry.Add) != len(local.AddUserIDs) || len(entry.Remove) != len(local.RemoveUserIDs) ||
				len(nativeACLUniqueIDs(slices.Clone(entry.Add))) != len(entry.Add) || len(nativeACLUniqueIDs(slices.Clone(entry.Remove))) != len(entry.Remove) ||
				(entry.Inherited && local.Inherit && local.Inheritable && len(entry.Add)+len(entry.Remove) == 0) {
				// Desktop omits an empty inheriting local definition when it
				// presents identically to a group inherited without an override.
				lossless = false
			}
		}
		representableInherited := representableNativeACLIDs(entry.InheritedMembers)
		if len(representableInherited) != len(entry.InheritedMembers) {
			lossless = false
		}
		entry.InheritedMembers = representableInherited
		ids = append(ids, entry.Add...)
		ids = append(ids, entry.Remove...)
		ids = append(ids, entry.InheritedMembers...)
		result = append(result, entry)
	}
	return result, ids, lossless
}

func inheritedNativeACLGroup(path []map[string]models.ChannelGroup, start int, name string) []uint32 {
	var stack []models.ChannelGroup
	for i := start; i < len(path); i++ {
		if g, ok := path[i][name]; ok {
			if i != start && !g.Inheritable {
				break
			}
			stack = append(stack, g)
			if !g.Inherit {
				break
			}
		}
	}
	members := make(map[uint32]bool)
	for i := len(stack) - 1; i >= 0; i-- {
		for _, id := range stack[i].AddUserIDs {
			members[id] = true
		}
		for _, id := range stack[i].RemoveUserIDs {
			delete(members, id)
		}
	}
	var ids []uint32
	for id := range members {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func representableNativeACLIDs(ids []uint32) []uint32 {
	return slices.DeleteFunc(slices.Clone(ids), func(id uint32) bool { return id == 0 || id > math.MaxInt32 })
}

func nativeACLUniqueIDs(ids []uint32) []uint32 {
	slices.Sort(ids)
	return slices.Compact(ids)
}

func parseNativeACLUpdate(request messages.ACL, priorityBase int) (acl.ChannelACLUpdate, []uint32, error) {
	update := acl.ChannelACLUpdate{InheritACLs: &request.InheritACLs}
	var ids []uint32
	names := make(map[string]bool, len(request.Groups))
	for _, group := range request.Groups {
		if names[group.Name] || !validNativeACLName(group.Name) {
			return update, nil, errNativeACLInvalid
		}
		names[group.Name] = true
		// Inherited membership itself is read-only, but a group may both
		// inherit and contain local add/remove overrides.
		if group.HasInherited && group.Inherited && !group.HasInherit && !group.HasInheritable && len(group.Add)+len(group.Remove) == 0 {
			continue
		}
		add, remove := representableNativeACLIDs(group.Add), representableNativeACLIDs(group.Remove)
		if len(add) != len(group.Add) || len(remove) != len(group.Remove) || len(ids)+len(add)+len(remove) > maxNativeACLIDs {
			return update, nil, errNativeACLREST
		}
		ids = append(ids, add...)
		ids = append(ids, remove...)
		update.Groups = append(update.Groups, models.ChannelGroup{Name: group.Name, Inherit: group.Inherit,
			Inheritable: group.Inheritable, AddUserIDs: nativeACLUniqueIDs(add), RemoveUserIDs: nativeACLUniqueIDs(remove)})
	}
	for _, entry := range request.ACLs {
		if (entry.HasInherited && entry.Inherited) || (entry.UserID == nil) == (entry.Group == nil) ||
			(entry.Grant|entry.Deny)&^uint32(pkgmumble.PermissionAll) != 0 {
			return update, nil, errNativeACLInvalid
		}
		row := models.ChannelACL{Priority: priorityBase + len(update.ACLs), ApplyHere: entry.ApplyHere,
			ApplySubs: entry.ApplySubs, Grant: entry.Grant, Deny: entry.Deny}
		if entry.UserID != nil {
			if *entry.UserID == 0 || *entry.UserID > math.MaxInt32 {
				return update, nil, errNativeACLREST
			}
			id := int32(*entry.UserID)
			row.UserID = &id
			ids = append(ids, *entry.UserID)
		} else {
			if !validNativeACLName(*entry.Group) {
				return update, nil, errNativeACLInvalid
			}
			row.GroupName = *entry.Group
		}
		update.ACLs = append(update.ACLs, row)
	}
	return update, ids, nil
}
