package channel

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/dchote/go-mumble-server/pkg/mumble"
	"gorm.io/gorm"
)

func TestChannelIDReservationUsesHistoricalFloorAndSurvivesRestart(t *testing.T) {
	db := newTestDB(t)
	if err := EnsureRoot(db, 1); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO channels(id, server_id, name, deleted_at) VALUES (21, 42, 'old', CURRENT_TIMESTAMP)`).Error; err != nil {
		t.Fatal(err)
	}
	// The historical row exceeds SQLite's sequence (e.g. after a schema rebuild).
	setChannelSequence(t, db, 10)
	if err := PrepareRuntime(db, 1); err != nil {
		t.Fatal(err)
	}
	m := NewManager(db, 1)
	first := mustCreateRuntimeChannel(t, m, 0, "first", true)
	if first.ID != 22 {
		t.Fatalf("first ID = %d, want 22 above historical tombstone", first.ID)
	}
	if !m.Remove(first.ID) {
		t.Fatal("remove first temporary channel")
	}
	// The SQLite sequence can exceed the historical MAX(id) when an old row
	// was hard deleted. The allocator never assigns one of those old IDs.
	setChannelSequence(t, db, 30)
	permanent := mustCreateRuntimeChannel(t, m, 0, "permanent", false)
	temp := mustCreateRuntimeChannel(t, m, 0, "temp", true)
	if permanent.ID != 31 || temp.ID != 32 {
		t.Fatalf("IDs = %d, %d, want 31, 32 above SQLite sequence", permanent.ID, temp.ID)
	}
	var count int64
	if err := db.Unscoped().Model(&models.Channel{}).Where("id IN ?", []uint32{first.ID, temp.ID}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("temporary channels left %d persisted rows, err=%v", count, err)
	}
	setChannelSequence(t, db, 0)
	m = NewManager(db, 1)
	if _, ok := m.GetChannel(temp.ID); ok {
		t.Fatal("temporary channel survived restart")
	}
	if next := mustCreateRuntimeChannel(t, m, 0, "after restart", false); next.ID != 33 {
		t.Fatalf("post-restart channel ID = %d, want 33 above previous temporary ID", next.ID)
	}
}

func TestPrepareRuntimeRetiresLegacyTemporaryRowsAndTheirReferences(t *testing.T) {
	db := newTestDB(t)
	if err := EnsureRoot(db, 1); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		`INSERT INTO channels(id, server_id, parent_id, name, links) VALUES (11, 1, 0, 'keep', '[12,13,14]'), (12, 1, 0, 'peer', '[11]')`,
		`INSERT INTO channels(id, server_id, parent_id, name, links, is_temporary, deleted_at) VALUES
			(13, 1, 0, 'active temp', '[11]', 1, NULL), (14, 1, 13, 'old temp', '[11]', 1, CURRENT_TIMESTAMP),
			(15, 42, NULL, 'historical server', '[13]', 1, NULL)`,
		`INSERT INTO channel_acls(server_id, channel_id, group_name) VALUES (1,13,'retire'), (1,14,'retire'), (1,11,'keep'), (42,15,'historical')`,
		`INSERT INTO channel_groups(server_id, channel_id, name) VALUES (1,13,'retire'), (1,14,'retire'), (1,11,'keep'), (42,15,'historical')`,
	} {
		if err := db.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	m := NewManager(db, 1)
	if _, ok := m.GetChannel(13); ok {
		t.Fatal("manager loaded a historical temporary channel before preflight")
	}
	if got := m.LinkedChannelIDs(11); !slices.Equal(got, []uint32{11, 12}) {
		t.Fatalf("runtime links contain retired IDs: %v", got)
	}
	for range 2 { // migration is safe on repeated startup
		if err := PrepareRuntime(db, 1); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []uint32{13, 14} {
		row := runtimeChannelRow(t, db, id)
		if !row.DeletedAt.Valid || len(row.Links) != 0 {
			t.Fatalf("legacy temp %d not retired: %+v", id, row)
		}
	}
	if links := runtimeChannelRow(t, db, 11).Links; !slices.Equal(links, []uint32{12}) {
		t.Fatalf("permanent persisted links = %v, want [12]", links)
	}
	if row := runtimeChannelRow(t, db, 15); row.DeletedAt.Valid || !slices.Equal(row.Links, []uint32{13}) {
		t.Fatalf("historical other-server row changed: %+v", row)
	}
	for _, model := range []any{&models.ChannelACL{}, &models.ChannelGroup{}} {
		var active, history int64
		if err := db.Model(model).Count(&active).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Unscoped().Model(model).Count(&history).Error; err != nil {
			t.Fatal(err)
		}
		if active != 2 || history != 4 {
			t.Fatalf("%T live=%d total=%d, want 2/4", model, active, history)
		}
	}
}

func TestPrepareRuntimeRefusesLivePermanentDescendantThroughTombstones(t *testing.T) {
	db := newTestDB(t)
	if err := EnsureRoot(db, 1); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO channels(id, server_id, parent_id, name, is_temporary, links, deleted_at) VALUES
		(11, 1, 0, 'tombstoned temp', 1, '[14]', CURRENT_TIMESTAMP),
		(12, 1, 11, 'tombstoned intermediate', 0, '[]', CURRENT_TIMESTAMP),
		(13, 1, 12, 'live permanent child', 0, '[]', NULL),
		(14, 1, 0, 'other live temp', 1, '[11]', NULL)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := PrepareRuntime(db, 1); err == nil || !strings.Contains(err.Error(), "permanent channel 13") {
		t.Fatalf("preflight result = %v, want actionable descendant error", err)
	}
	if row := runtimeChannelRow(t, db, 14); row.DeletedAt.Valid || !slices.Equal(row.Links, []uint32{11}) {
		t.Fatalf("preflight partially modified temp channel: %+v", row)
	}
	if _, ok := NewManager(db, 1).GetChannel(13); ok {
		t.Fatal("permanent orphan without rooted ancestry is usable")
	}
}

func TestTemporaryLinksStayInMemoryAndRemovalClearsBacklinks(t *testing.T) {
	db := newTestDB(t)
	m := NewManager(db, 1)
	a := mustCreateRuntimeChannel(t, m, 0, "a", false)
	b := mustCreateRuntimeChannel(t, m, 0, "b", false)
	temp := mustCreateRuntimeChannel(t, m, 0, "temp", true)
	other := mustCreateRuntimeChannel(t, m, 0, "other temp", true)
	if !temp.InheritACL || m.Create(temp.ID, "invalid child", "", 0, false, 0) != nil || m.Create(temp.ID, "invalid temp child", "", 0, true, 0) != nil {
		t.Fatal("temporary inheritance or child restriction broken")
	}
	if changed, ok := m.Apply(a.ID, UpdateOpts{Links: []uint32{b.ID, temp.ID}}); !ok || !slices.Equal(changed, []uint32{a.ID, b.ID, temp.ID}) {
		t.Fatalf("apply links = %v, %t", changed, ok)
	}
	if _, ok := m.Apply(temp.ID, UpdateOpts{LinksAdd: []uint32{other.ID, b.ID}}); !ok {
		t.Fatal("add temporary links")
	}
	m.Reload()
	if got := m.ConnectedChannelIDs(temp.ID); !slices.Equal(got, []uint32{a.ID, b.ID, temp.ID, other.ID}) {
		t.Fatalf("reload lost runtime-only overlay: %v", got)
	}
	if changed, ok := m.RemoveWithLinks(temp.ID); !ok || !slices.Equal(changed, []uint32{a.ID, b.ID, other.ID}) {
		t.Fatalf("remove temp links = %v, %t", changed, ok)
	}
	if got := m.ConnectedChannelIDs(other.ID); !slices.Equal(got, []uint32{other.ID}) {
		t.Fatalf("temporary backlinks remain: %v", got)
	}
	if links := runtimeChannelRow(t, db, a.ID).Links; !slices.Equal(links, []uint32{b.ID}) {
		t.Fatalf("temporary links leaked into persisted links: %v", links)
	}
	if changed, ok := m.RemoveWithLinks(a.ID); !ok || !slices.Equal(changed, []uint32{b.ID}) {
		t.Fatalf("remove permanent links = %v, %t", changed, ok)
	}
	if row := runtimeChannelRow(t, db, a.ID); !row.DeletedAt.Valid || len(row.Links) != 0 {
		t.Fatalf("removed permanent row not tombstoned and isolated: %+v", row)
	}
	if got := runtimeChannelRow(t, db, b.ID).Links; len(got) != 0 {
		t.Fatalf("permanent persisted backlink remains: %v", got)
	}
}

func TestApplyRejectsInvalidTreeAndLinkMutationsAtomically(t *testing.T) {
	db := newTestDB(t)
	m := NewManager(db, 1)
	left := mustCreateRuntimeChannel(t, m, 0, "left", false)
	branch := mustCreateRuntimeChannel(t, m, left.ID, "branch", false)
	leaf := mustCreateRuntimeChannel(t, m, branch.ID, "leaf", false)
	right := mustCreateRuntimeChannel(t, m, 0, "right", false)
	existing := mustCreateRuntimeChannel(t, m, right.ID, "branch", false)
	temp := mustCreateRuntimeChannel(t, m, 0, "temp", true)
	missing := temp.ID + 1
	newName, empty, position, asTemp := "renamed", "", int32(-1), true
	initialDescription, initialMax, zeroMax := "old description", uint32(12), uint32(0)
	if !m.Update(branch.ID, UpdateOpts{Description: &initialDescription, MaxUsers: &initialMax}) {
		t.Fatal("seed metadata with non-default values")
	}
	for _, tc := range []struct {
		name string
		id   uint32
		opts UpdateOpts
	}{
		{"root cannot move", 0, UpdateOpts{Parent: &right.ID}},
		{"descendant cycle", branch.ID, UpdateOpts{Parent: &leaf.ID}},
		{"self cycle", branch.ID, UpdateOpts{Parent: &branch.ID}},
		{"missing parent", branch.ID, UpdateOpts{Parent: &missing}},
		{"temporary parent", branch.ID, UpdateOpts{Parent: &temp.ID}},
		{"duplicate sibling", branch.ID, UpdateOpts{Parent: &right.ID}},
		{"subtree exceeds depth", branch.ID, UpdateOpts{Parent: &right.ID, Name: &newName, MaxDepth: 2}},
		{"empty rename", branch.ID, UpdateOpts{Name: &empty}},
		{"change type", branch.ID, UpdateOpts{Temporary: &asTemp}},
		{"invalid link makes metadata invalid too", branch.ID, UpdateOpts{Position: &position, Links: []uint32{missing}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if changed, ok := m.Apply(tc.id, tc.opts); ok || len(changed) != 0 {
				t.Fatalf("Apply unexpectedly succeeded: changed=%v", changed)
			}
		})
	}
	if changed, ok := m.Apply(branch.ID, UpdateOpts{
		Parent: &right.ID, Name: &newName, Position: &position, MaxDepth: 3,
		Description: &empty, MaxUsers: &zeroMax, Links: []uint32{temp.ID},
	}); !ok || !slices.Equal(changed, []uint32{branch.ID, temp.ID}) {
		t.Fatalf("Apply valid move = %v, %t", changed, ok)
	}
	if ancestry := m.AncestorChain(leaf.ID); !slices.Equal(ancestry, []uint32{leaf.ID, branch.ID, right.ID, 0}) {
		t.Fatalf("invalid ancestry after move: %v", ancestry)
	}
	assertTreeOrder(t, m, []uint32{0, left.ID, right.ID, branch.ID, leaf.ID, existing.ID, temp.ID})
	zero := int32(0)
	if !m.Update(branch.ID, UpdateOpts{Position: &zero}) {
		t.Fatal("reset position")
	}
	// Same position: order by ID, even though branch was attached last.
	assertTreeOrder(t, m, []uint32{0, left.ID, right.ID, branch.ID, leaf.ID, existing.ID, temp.ID})
	assertTreeOrder(t, NewManager(db, 1), []uint32{0, left.ID, right.ID, branch.ID, leaf.ID, existing.ID})
	if row := runtimeChannelRow(t, db, branch.ID); row.ParentID == nil || *row.ParentID != uint(right.ID) || row.Name != newName ||
		row.Description != "" || row.MaxUsers != 0 || row.Position != 0 || len(row.Links) != 0 {
		t.Fatalf("unexpected durable reparent state: %+v", row)
	}
}

func TestChannelWritesRollBackOnSQLiteFailure(t *testing.T) {
	db := newTestDB(t)
	m := NewManager(db, 1)
	a := mustCreateRuntimeChannel(t, m, 0, "a", false)
	b := mustCreateRuntimeChannel(t, m, 0, "b", false)
	if err := db.Exec(fmt.Sprintf(`CREATE TRIGGER blocked_link BEFORE UPDATE OF links ON channels WHEN OLD.id = %d
		BEGIN SELECT RAISE(ABORT, 'injected link error'); END`, b.ID)).Error; err != nil {
		t.Fatal(err)
	}
	name := "new name"
	if _, ok := m.Apply(a.ID, UpdateOpts{Name: &name, Parent: &b.ID, Links: []uint32{b.ID}}); ok {
		t.Fatal("Apply committed despite backlink update failure")
	}
	if live, ok := m.GetChannel(a.ID); !ok || live.Name != a.Name || live.ParentID != 0 || len(live.Links) != 0 {
		t.Fatalf("failed Apply modified memory: %+v", live)
	}
	if row := runtimeChannelRow(t, db, a.ID); row.Name != a.Name || row.ParentID == nil || *row.ParentID != 0 || len(row.Links) != 0 {
		t.Fatalf("failed Apply partially committed database: %+v", row)
	}
	if err := db.Exec(`DROP TRIGGER blocked_link`).Error; err != nil {
		t.Fatal(err)
	}
	if _, ok := m.UpdateLinks(a.ID, []uint32{b.ID}); !ok {
		t.Fatal("prepare durable link")
	}
	if err := db.Exec(fmt.Sprintf(`CREATE TRIGGER blocked_remove BEFORE UPDATE OF deleted_at ON channels WHEN OLD.id = %d
		BEGIN SELECT RAISE(ABORT, 'injected remove error'); END`, a.ID)).Error; err != nil {
		t.Fatal(err)
	}
	if _, ok := m.RemoveWithLinks(a.ID); ok {
		t.Fatal("Remove committed despite tombstone failure")
	}
	if links := runtimeChannelRow(t, db, b.ID).Links; !slices.Equal(links, []uint32{a.ID}) {
		t.Fatalf("failed Remove modified persisted backlink: %v", links)
	}
	if got := m.ConnectedChannelIDs(a.ID); !slices.Equal(got, []uint32{a.ID, b.ID}) {
		t.Fatalf("failed Remove modified memory: %v", got)
	}
	if err := db.Exec(`CREATE TRIGGER skip_create BEFORE INSERT ON channels WHEN NEW.name = 'skip'
		BEGIN SELECT RAISE(IGNORE); END`).Error; err != nil {
		t.Fatal(err)
	}
	if ch := m.Create(0, "skip", "", 0, false, 0); ch != nil {
		t.Fatalf("Create published a channel SQLite did not insert: %+v", ch)
	}
	assertTreeOrder(t, m, []uint32{0, a.ID, b.ID})
}

func setChannelSequence(t *testing.T, db *gorm.DB, seq int) {
	t.Helper()
	if got := db.Exec(`UPDATE sqlite_sequence SET seq = ? WHERE name = 'channels'`, seq); got.Error != nil || got.RowsAffected != 1 {
		t.Fatalf("set SQLite channel sequence: rows=%d err=%v", got.RowsAffected, got.Error)
	}
}

func mustCreateRuntimeChannel(t *testing.T, m *Manager, parent uint32, name string, temporary bool) *mumble.Channel {
	t.Helper()
	ch := m.Create(parent, name, "", 0, temporary, 0)
	if ch == nil {
		t.Fatalf("could not create channel %q under %d", name, parent)
	}
	return ch
}

func runtimeChannelRow(t *testing.T, db *gorm.DB, id uint32) models.Channel {
	t.Helper()
	var row models.Channel
	if err := db.Unscoped().Where("id = ?", id).Take(&row).Error; err != nil {
		t.Fatalf("read persisted row %d: %v", id, err)
	}
	return row
}

func assertTreeOrder(t *testing.T, m *Manager, want []uint32) {
	t.Helper()
	var ids []uint32
	for _, ch := range m.GetTree() {
		ids = append(ids, ch.ID)
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("tree order = %v, want %v", ids, want)
	}
}
