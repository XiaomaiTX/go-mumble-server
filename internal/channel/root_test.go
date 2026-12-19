package channel

import (
	"strings"
	"testing"

	"github.com/dchote/go-mumble-server/internal/database/models"
)

func TestEnsureRootRejectsHistoricalSlotEvenIfDeleted(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		db := newTestDB(t)
		if err := db.Exec("INSERT INTO channels(id, server_id, name) VALUES (0, 42, 'Historical')").Error; err != nil {
			t.Fatal(err)
		}
		if deleted {
			if err := db.Where("id = 0").Delete(&models.Channel{}).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := EnsureRoot(db, 1); err == nil || !strings.Contains(err.Error(), "owned by server 42") {
			t.Fatalf("expected root conflict, got %v", err)
		}
		var root models.Channel
		if err := db.Unscoped().Where("id = 0").Take(&root).Error; err != nil || root.ServerID != 42 || root.DeletedAt.Valid != deleted {
			t.Fatalf("historical root changed: %+v, %v", root, err)
		}
	}
}

func TestEnsureRootRollsBackLegacyMigrationOnFailedChildUpdate(t *testing.T) {
	db := newTestDB(t)
	for _, statement := range []string{
		"INSERT INTO channels(id, server_id, name) VALUES (7, 1, 'Root')",
		"INSERT INTO channels(id, server_id, parent_id, name) VALUES (8, 1, 7, 'Child')",
		"CREATE TRIGGER child_update_test BEFORE UPDATE OF parent_id ON channels BEGIN SELECT RAISE(ABORT, 'child write failure'); END",
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := EnsureRoot(db, 1); err == nil || !strings.Contains(err.Error(), "child write failure") {
		t.Fatalf("migration did not surface update failure: %v", err)
	}
	var rows []models.Channel
	if err := db.Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ID != 7 || rows[1].ID != 8 || rows[1].ParentID == nil || *rows[1].ParentID != 7 {
		t.Fatalf("migration partially committed: %+v", rows)
	}
}
