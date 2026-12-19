package channel

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"sync"

	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/dchote/go-mumble-server/pkg/mumble"
	"gorm.io/gorm"
)

// rootChannelID is fixed at 0 by the Mumble protocol.
const rootChannelID uint32 = 0

// Manager maintains the channel tree state.
type Manager struct {
	mu                     sync.RWMutex
	db                     *gorm.DB
	serverID               uint
	tree                   map[uint32]*channelNode
	authorizationListeners []func()
}

type channelNode struct {
	*mumble.Channel
	Children    []*channelNode
	storedLinks []uint32 // actual persisted links, excluding the live temporary overlay
}

// NewManager creates a ChannelManager for a virtual server.
func NewManager(db *gorm.DB, serverID uint) *Manager {
	m := &Manager{
		db:       db,
		serverID: serverID,
		tree:     make(map[uint32]*channelNode),
	}
	m.load()
	return m
}

// Reload re-reads permanent channels and retains live temporary channels whose
// parents still exist. Readers see either the old tree or the complete new tree.
func (m *Manager) Reload() {
	defer m.notifyAuthorizationChange()
	m.load()
}

func (m *Manager) load() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := EnsureRoot(m.db, m.serverID); err != nil {
		slog.Error("cannot load channel root", "server_id", m.serverID, "error", err)
		return
	}
	var rows []models.Channel
	if err := m.db.Where("server_id = ? AND is_temporary = 0", m.serverID).Find(&rows).Error; err != nil {
		slog.Error("cannot load channel tree", "server_id", m.serverID, "error", err)
		return
	}
	var root *channelNode
	children := make(map[uint32][]*channelNode)
	for _, c := range rows {
		if c.ID > math.MaxUint32 || (c.ParentID != nil && *c.ParentID > math.MaxUint32) {
			slog.Error("channel or parent exceeds protocol ID range", "server_id", m.serverID, "channel_id", c.ID)
			continue
		}
		n := &channelNode{
			Channel: &mumble.Channel{
				ID:          uint32(c.ID),
				ParentID:    ptrToUint32(c.ParentID),
				Name:        c.Name,
				Description: c.Description,
				Position:    c.Position,
				MaxUsers:    c.MaxUsers,
				InheritACL:  c.InheritACL,
			},
			storedLinks: c.Links,
		}
		if n.ID == rootChannelID {
			root = n
		} else if c.ParentID != nil {
			children[n.ParentID] = append(children[n.ParentID], n)
		}
	}
	if root == nil {
		slog.Error("channel root is missing", "server_id", m.serverID)
		return
	}

	// Only rooted channels are usable. In particular, never promote or expose
	// a permanent child of a legacy temporary channel skipped by the query.
	tree := make(map[uint32]*channelNode, len(rows))
	var add func(*channelNode)
	add = func(n *channelNode) {
		tree[n.ID] = n
		n.Children = children[n.ID]
		for _, child := range n.Children {
			add(child)
		}
	}
	add(root)
	for id, old := range m.tree {
		if parent := tree[old.ParentID]; old.IsTemporary && parent != nil && !parent.IsTemporary && tree[id] == nil {
			temp := &channelNode{Channel: cloneChannel(old.Channel)}
			tree[id] = temp
			parent.Children = append(parent.Children, temp)
		}
	}

	// Normalize legacy one-sided permanent links for clients and authorization.
	// Keep the raw persisted values so a later mutation can repair the rows.
	adjacent := make(map[uint32]map[uint32]bool)
	addEdge := func(from, to uint32) {
		if adjacent[from] == nil {
			adjacent[from] = make(map[uint32]bool)
		}
		adjacent[from][to] = true
	}
	for id, n := range tree {
		links := n.storedLinks
		if n.IsTemporary {
			links = n.Links
		}
		for _, linkedID := range links {
			if other := tree[linkedID]; linkedID != id && other != nil && (n.IsTemporary || !other.IsTemporary) {
				addEdge(id, linkedID)
				addEdge(linkedID, id)
			}
		}
	}
	for id, n := range tree {
		n.Links = sortedLinkIDs(adjacent[id])
		sortChildren(n)
	}
	m.tree = tree
}

func sortChildren(parent *channelNode) {
	sort.Slice(parent.Children, func(i, j int) bool {
		a, b := parent.Children[i], parent.Children[j]
		if a.Position != b.Position {
			return a.Position < b.Position
		}
		return a.ID < b.ID
	})
}

// EnsureRoot validates or initializes the globally unique protocol root (ID 0).
// It never takes a root slot from historical servers, even if it was soft deleted.
func EnsureRoot(db *gorm.DB, serverID uint) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var slot models.Channel
		err := tx.Unscoped().Where("id = ?", rootChannelID).Take(&slot).Error
		if err == nil {
			if slot.ServerID != serverID || slot.DeletedAt.Valid || slot.ParentID != nil || slot.IsTemporary {
				return fmt.Errorf("channel ID 0 is not a usable root for server %d (owned by server %d); back up and repair the database offline", serverID, slot.ServerID)
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		var roots []models.Channel
		if err := tx.Where("server_id = ? AND parent_id IS NULL", serverID).Limit(2).Find(&roots).Error; err != nil {
			return err
		}
		switch len(roots) {
		case 0:
			var count int64
			if err := tx.Model(&models.Channel{}).Where("server_id = ?", serverID).Count(&count).Error; err != nil {
				return err
			}
			if count != 0 {
				return fmt.Errorf("server %d has channels but no root; back up and repair the database offline", serverID)
			}
			// A GORM Create treats a zero primary key as auto-assigned.
			return tx.Exec(`INSERT INTO channels (id, server_id, parent_id, name, position, inherit_acl, links, created_at, updated_at)
				VALUES (0, ?, NULL, 'Root', 0, 1, '[]', unixepoch(), unixepoch())`, serverID).Error
		case 1:
			if roots[0].IsTemporary {
				return fmt.Errorf("server %d has a temporary root; back up and repair the database offline", serverID)
			}
		default:
			return fmt.Errorf("server %d has multiple legacy roots; back up and repair the database offline", serverID)
		}

		oldID := roots[0].ID
		if err := tx.Exec(`INSERT INTO channels (id, server_id, parent_id, name, description, position, max_users, is_temporary, inherit_acl, links, created_at, updated_at)
			SELECT 0, server_id, parent_id, name, description, position, max_users, is_temporary, inherit_acl, links, created_at, updated_at FROM channels WHERE id = ? AND server_id = ?`, oldID, serverID).Error; err != nil {
			return err
		}
		for _, query := range []string{
			"UPDATE channels SET parent_id = 0 WHERE server_id = ? AND parent_id = ?",
			"UPDATE channel_acls SET channel_id = 0 WHERE server_id = ? AND channel_id = ?",
			"UPDATE channel_groups SET channel_id = 0 WHERE server_id = ? AND channel_id = ?",
		} {
			if err := tx.Exec(query, serverID, oldID).Error; err != nil {
				return err
			}
		}
		var linked []models.Channel
		if err := tx.Where("server_id = ? AND id <> ? AND links IS NOT NULL", serverID, oldID).Find(&linked).Error; err != nil {
			return err
		}
		for _, ch := range linked {
			changed := false
			for i, id := range ch.Links {
				if uint(id) == oldID {
					ch.Links[i], changed = rootChannelID, true
				}
			}
			if changed {
				if err := tx.Model(&models.Channel{}).Where("id = ? AND server_id = ?", ch.ID, serverID).UpdateColumn("links", ch.Links).Error; err != nil {
					return err
				}
			}
		}
		return tx.Exec("DELETE FROM channels WHERE id = ? AND server_id = ?", oldID, serverID).Error
	})
}

func ptrToUint32(p *uint) uint32 {
	if p == nil {
		return 0
	}
	return uint32(*p)
}

// cloneChannel returns a private copy. Update mutates the stored channels in
// place under the write lock, so handing a caller the stored pointer would let it
// read a channel that is being rewritten after the read lock is gone.
func cloneChannel(ch *mumble.Channel) *mumble.Channel {
	if ch == nil {
		return nil
	}
	out := *ch
	out.Links = append([]uint32(nil), ch.Links...)
	return &out
}

// GetChannel returns a copy of a channel by ID.
func (m *Manager) GetChannel(id uint32) (*mumble.Channel, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n, ok := m.tree[id]
	if !ok {
		return nil, false
	}
	return cloneChannel(n.Channel), true
}

// GetTree returns copies of every channel, depth-first from root, so a parent
// always precedes its children. Clients rely on that order while they build their
// own tree: Mumla's protocol library dereferences the parent as soon as a
// ChannelState names one (humla ModelHandler.messageChannelState) and dies on an
// unknown parent, so channels must never be announced out of order.
//
// A tree with no channel 0 is broken rather than merely unrooted — load and
// EnsureRoot guarantee root is 0 — and is reported as empty. Guessing a root from
// ParentID == 0 would pick a direct child of root just as readily as root itself.
func (m *Manager) GetTree() []*mumble.Channel {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []*mumble.Channel
	var walk func(n *channelNode)
	walk = func(n *channelNode) {
		if n == nil {
			return
		}
		out = append(out, cloneChannel(n.Channel))
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(m.tree[rootChannelID])
	return out
}

// RootID returns the root channel ID (0 per Mumble spec).
func (m *Manager) RootID() uint32 {
	return rootChannelID
}

// ServerID returns the virtual server ID.
func (m *Manager) ServerID() uint {
	return m.serverID
}

// AncestorChain returns channel IDs from the given channel up to root (inclusive).
// First element is the channel, last is root.
func (m *Manager) AncestorChain(channelID uint32) []uint32 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var chain []uint32
	seen := make(map[uint32]bool)
	cid := channelID
	for {
		n, ok := m.tree[cid]
		if !ok || seen[cid] {
			break
		}
		seen[cid] = true
		chain = append(chain, cid)
		// Root is its own terminator: it lives at ID 0 and reports ParentID 0,
		// which is also what every direct child of root reports, so the walk has
		// to stop on the node rather than on the parent value.
		if cid == rootChannelID {
			break
		}
		cid = n.ParentID
	}
	return chain
}

// GetChannelWithMeta returns a copy of the channel and its InheritACL. ok is
// false if not found.
func (m *Manager) GetChannelWithMeta(channelID uint32) (ch *mumble.Channel, inheritACL bool, ok bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n, ok := m.tree[channelID]
	if !ok {
		return nil, false, false
	}
	return cloneChannel(n.Channel), n.InheritACL, true
}

// PublishInheritACL applies the already committed ACL transaction to the live
// tree. The caller owns the Core channel mutation lock and invalidates the ACL
// evaluator as part of the same publication. No storage is touched here.
func (m *Manager) PublishInheritACL(channelID uint32, inherit bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n := m.tree[channelID]; n != nil && !n.IsTemporary {
		n.InheritACL = inherit
	}
}

// Create creates a new channel. Returns the channel or nil on error.
func (m *Manager) Create(parentID uint32, name string, description string, position int32, temporary bool, maxUsers uint32) (created *mumble.Channel) {
	defer func() {
		if created != nil {
			m.notifyAuthorizationChange()
		}
	}()
	m.mu.Lock()
	defer m.mu.Unlock()
	parent := m.tree[parentID]
	if parent == nil || parent.IsTemporary || name == "" || siblingNamed(parent, nil, name) {
		return nil
	}
	ch := &mumble.Channel{
		ParentID:    parentID,
		Name:        name,
		Description: description,
		Position:    position,
		MaxUsers:    maxUsers,
		IsTemporary: temporary,
		InheritACL:  true,
	}
	if err := m.db.Transaction(func(tx *gorm.DB) error {
		id, err := reserveChannelID(tx)
		if err != nil {
			return err
		}
		ch.ID = id
		if temporary {
			return nil // reserve the ID, but never store the channel itself
		}
		return oneChannelRow(tx.Create(&models.Channel{
			ID: uint(id), ServerID: m.serverID, ParentID: ptrUint(parentID), Name: name,
			Description: description, Position: position, MaxUsers: maxUsers, InheritACL: true,
		}))
	}); err != nil {
		slog.Error("cannot create channel", "server_id", m.serverID, "error", err)
		return nil
	}
	n := &channelNode{Channel: ch}
	m.tree[ch.ID] = n
	parent.Children = append(parent.Children, n)
	sortChildren(parent)
	return cloneChannel(ch)
}

func siblingNamed(parent, self *channelNode, name string) bool {
	for _, sibling := range parent.Children {
		if sibling != self && sibling.Name == name {
			return true
		}
	}
	return false
}

func ptrUint(v uint32) *uint { u := uint(v); return &u }

// UpdateOpts holds optional channel updates (nil = don't change).
type UpdateOpts struct {
	Name        *string
	Description *string
	Position    *int32
	MaxUsers    *uint32
	Temporary   *bool    // validates the existing type; a channel cannot change type
	Parent      *uint32  // root is ID 0; nil leaves the parent unchanged
	MaxDepth    int      // positive values limit reparenting, counting root as depth 0
	Links       []uint32 // if non-nil, replace before applying link deltas
	LinksAdd    []uint32
	LinksRemove []uint32
}

// Update is a compatibility wrapper for Apply.
func (m *Manager) Update(id uint32, opts UpdateOpts) bool {
	_, ok := m.Apply(id, opts)
	return ok
}

// Apply validates and commits metadata, reparenting, and link edits together.
// Callers authorize the complete change before calling it. It returns the IDs
// of channels whose live link lists changed, in ascending order.
func (m *Manager) Apply(id uint32, opts UpdateOpts) (changedLinks []uint32, ok bool) {
	defer func() {
		if ok {
			m.notifyAuthorizationChange()
		}
	}()
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.tree[id]
	if n == nil || (opts.Temporary != nil && *opts.Temporary != n.IsTemporary) {
		return nil, false
	}

	next := *n.Channel
	fields := make(map[string]any)
	if opts.Name != nil {
		if *opts.Name == "" {
			return nil, false
		}
		next.Name = *opts.Name
		if next.Name != n.Name {
			fields["name"] = next.Name
		}
	}
	if opts.Description != nil && *opts.Description != n.Description {
		next.Description = *opts.Description
		fields["description"] = next.Description
	}
	if opts.Position != nil && *opts.Position != n.Position {
		next.Position = *opts.Position
		fields["position"] = next.Position
	}
	if opts.MaxUsers != nil && *opts.MaxUsers != n.MaxUsers {
		next.MaxUsers = *opts.MaxUsers
		fields["max_users"] = next.MaxUsers
	}
	if opts.Parent != nil {
		if id == rootChannelID {
			return nil, false
		}
		next.ParentID = *opts.Parent
	}
	moved := next.ParentID != n.ParentID
	parent := m.tree[next.ParentID]
	if moved {
		if !m.canReparent(n, parent, opts.MaxDepth) {
			return nil, false
		}
		fields["parent_id"] = next.ParentID
	}
	if id != rootChannelID && (moved || next.Name != n.Name) && siblingNamed(parent, n, next.Name) {
		return nil, false
	}
	links, valid := m.planLinkChange(id, opts)
	if !valid {
		return nil, false
	}
	storedLinks := m.planStoredLinks(id, links)
	if n.IsTemporary {
		fields = nil
	}
	if err := m.persistMutation(id, fields, storedLinks, false); err != nil {
		slog.Error("cannot update channel", "channel_id", id, "error", err)
		return nil, false
	}

	oldParent, oldPosition := n.ParentID, n.Position
	*n.Channel = next
	if moved {
		detachChild(m.tree[oldParent], n)
		parent.Children = append(parent.Children, n)
	}
	if id != rootChannelID && (moved || next.Position != oldPosition) {
		sortChildren(parent)
	}
	return m.publishLinks(links, storedLinks), true
}

// canReparent checks the new ancestor chain and the resulting depth of the
// entire subtree, not just the moved channel. The manager lock is held.
func (m *Manager) canReparent(n, parent *channelNode, maxDepth int) bool {
	if parent == nil || parent.IsTemporary {
		return false
	}
	depth := 1
	for p := parent; ; p = m.tree[p.ParentID] {
		if p == n {
			return false
		}
		if p.ID == rootChannelID {
			break
		}
		depth++
	}
	return maxDepth <= 0 || subtreeFits(n, maxDepth-depth)
}

func subtreeFits(n *channelNode, remaining int) bool {
	if remaining < 0 {
		return false
	}
	for _, child := range n.Children {
		if !subtreeFits(child, remaining-1) {
			return false
		}
	}
	return true
}

func detachChild(parent, child *channelNode) {
	if i := slices.Index(parent.Children, child); i >= 0 {
		parent.Children = slices.Delete(parent.Children, i, i+1)
	}
}

// Remove removes a non-root leaf. Call RemoveWithLinks if peers need notifications.
func (m *Manager) Remove(id uint32) bool {
	_, ok := m.RemoveWithLinks(id)
	return ok
}

// RemoveWithLinks removes a non-root leaf and all its backlinks atomically.
// The result lists surviving channels whose runtime links changed.
func (m *Manager) RemoveWithLinks(id uint32) (changedLinks []uint32, ok bool) {
	defer func() {
		if ok {
			m.notifyAuthorizationChange()
		}
	}()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.removeLocked(id)
}

func (m *Manager) removeLocked(id uint32) ([]uint32, bool) {
	n := m.tree[id]
	if id == rootChannelID || n == nil || len(n.Children) > 0 {
		return nil, false
	}
	links := m.replaceLinks(id, nil)
	storedLinks := m.planStoredLinks(id, links)
	if err := m.persistMutation(id, nil, storedLinks, !n.IsTemporary); err != nil {
		slog.Error("cannot remove channel", "channel_id", id, "error", err)
		return nil, false
	}
	delete(links, id)
	delete(storedLinks, id)
	changed := m.publishLinks(links, storedLinks)
	detachChild(m.tree[n.ParentID], n)
	delete(m.tree, id)
	return changed, true
}

// LinkedChannelIDs returns the channel ID and its linked channel IDs.
func (m *Manager) LinkedChannelIDs(channelID uint32) []uint32 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n, ok := m.tree[channelID]
	if !ok {
		return nil
	}
	out := make([]uint32, 0, 1+len(n.Links))
	out = append(out, channelID)
	for _, lid := range n.Links {
		if m.tree[lid] != nil {
			out = append(out, lid)
		}
	}
	return out
}

// ConnectedChannelIDs returns a sorted snapshot of the complete undirected
// linked-channel component containing channelID.
func (m *Manager) ConnectedChannelIDs(channelID uint32) []uint32 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.tree[channelID]; !ok {
		return nil
	}
	seen := map[uint32]bool{channelID: true}
	queue := []uint32{channelID}
	for i := 0; i < len(queue); i++ {
		for _, linkedID := range m.tree[queue[i]].Links {
			if !seen[linkedID] {
				seen[linkedID] = true
				queue = append(queue, linkedID)
			}
		}
	}
	slices.Sort(queue)
	return queue
}

// UpdateLinks replaces channelID's direct links. Nil clears all links.
func (m *Manager) UpdateLinks(channelID uint32, desired []uint32) ([]uint32, bool) {
	if desired == nil {
		desired = []uint32{}
	}
	return m.Apply(channelID, UpdateOpts{Links: desired})
}

func (m *Manager) planLinkChange(id uint32, opts UpdateOpts) (map[uint32][]uint32, bool) {
	if opts.Links == nil && len(opts.LinksAdd) == 0 && len(opts.LinksRemove) == 0 {
		return nil, true
	}
	links := make(map[uint32]bool)
	if opts.Links == nil {
		for _, peer := range m.tree[id].Links {
			links[peer] = true
		}
	}
	for _, add := range [][]uint32{opts.Links, opts.LinksAdd} {
		for _, peer := range add {
			if peer == id || m.tree[peer] == nil {
				return nil, false
			}
			links[peer] = true
		}
	}
	for _, peer := range opts.LinksRemove {
		if peer == id || m.tree[peer] == nil {
			return nil, false
		}
		delete(links, peer)
	}
	return m.replaceLinks(id, links), true
}

// replaceLinks plans changes at all affected endpoints without mutating them.
func (m *Manager) replaceLinks(id uint32, desired map[uint32]bool) map[uint32][]uint32 {
	updated := map[uint32][]uint32{id: sortedLinkIDs(desired)}
	peers := make(map[uint32]bool)
	for _, peer := range m.tree[id].Links {
		peers[peer] = true
	}
	for peer := range desired {
		peers[peer] = true
	}
	for peer := range peers {
		links := make(map[uint32]bool)
		for _, neighbor := range m.tree[peer].Links {
			if neighbor != id {
				links[neighbor] = true
			}
		}
		if desired[peer] {
			links[id] = true
		}
		updated[peer] = sortedLinkIDs(links)
	}
	return updated
}

func (m *Manager) planStoredLinks(id uint32, links map[uint32][]uint32) map[uint32][]uint32 {
	if len(links) == 0 || m.tree[id].IsTemporary {
		return nil
	}
	updated := make(map[uint32][]uint32)
	for endpoint, peers := range links {
		n := m.tree[endpoint]
		if n.IsTemporary {
			continue
		}
		var stored []uint32
		for _, peer := range peers {
			if !m.tree[peer].IsTemporary {
				stored = append(stored, peer)
			}
		}
		if !slices.Equal(stored, n.storedLinks) {
			updated[endpoint] = stored
		}
	}
	return updated
}

func (m *Manager) publishLinks(links, storedLinks map[uint32][]uint32) []uint32 {
	for id, stored := range storedLinks {
		m.tree[id].storedLinks = stored
	}
	var changed []uint32
	for id, peers := range links {
		n := m.tree[id]
		if !slices.Equal(n.Links, peers) {
			n.Links = peers
			changed = append(changed, id)
		}
	}
	slices.Sort(changed)
	return changed
}

func sortedLinkIDs(set map[uint32]bool) []uint32 {
	out := make([]uint32, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// SubtreeIDs returns all channel IDs in the subtree rooted at id (including id).
func (m *Manager) SubtreeIDs(id uint32) []uint32 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []uint32
	var walk func(uint32)
	walk = func(cid uint32) {
		out = append(out, cid)
		if n := m.tree[cid]; n != nil {
			for _, ch := range n.Children {
				walk(ch.ID)
			}
		}
	}
	walk(id)
	return out
}

// CleanEmptyTempChannels removes unused temporary channels without broadcasts.
// Runtime callers can use RemoveWithLinks to notify other clients of changes.
func (m *Manager) CleanEmptyTempChannels(hasUsers func(channelID uint32) bool) {
	defer m.notifyAuthorizationChange()
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, n := range m.tree {
		if n.IsTemporary && !hasUsers(id) {
			m.removeLocked(id)
		}
	}
}

// AddAuthorizationListener 注册频道变更通知。
func (m *Manager) AddAuthorizationListener(notify func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.authorizationListeners = append(m.authorizationListeners, notify)
}
func (m *Manager) notifyAuthorizationChange() {
	m.mu.RLock()
	listeners := append([]func(){}, m.authorizationListeners...)
	m.mu.RUnlock()
	for _, notify := range listeners {
		notify()
	}
}
