package acl

import (
	"context"
	"errors"
	"testing"

	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/dchote/go-mumble-server/pkg/mumble"
	"gorm.io/gorm"
)

func TestACLPolicyCommitAndMemoryPublication(t *testing.T) {
	e, chans, db, _ := newTestEvaluator(t)
	child := mustCreate(t, chans, 0, "policy")
	seedACL(t, e, db, 0, mumble.PermissionMuteDeafen, true)
	if !e.Check(SubjectForUserID(8), child.ID, mumble.PermissionMuteDeafen) {
		t.Fatal("expected inherited permission to warm the cache")
	}
	inherit := false
	update := ChannelACLUpdate{InheritACLs: &inherit}
	failure := errors.New("validation rollback")
	persist := func(validate func(*gorm.DB) error) error {
		return e.PublishChannelPolicy(func() error {
			if err := ReplaceChannelACL(context.Background(), db, 1, child.ID, update, validate); err != nil {
				return err
			}
			chans.PublishInheritACL(child.ID, inherit)
			return nil
		})
	}
	if err := persist(func(*gorm.DB) error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("failed transaction returned %v", err)
	}
	if _, value, _ := chans.GetChannelWithMeta(child.ID); !value || !e.Check(SubjectForUserID(8), child.ID, mumble.PermissionMuteDeafen) {
		t.Fatal("uncommitted inheritance became visible")
	}
	if err := persist(nil); err != nil {
		t.Fatal(err)
	}
	if _, value, _ := chans.GetChannelWithMeta(child.ID); value || e.Check(SubjectForUserID(8), child.ID, mumble.PermissionMuteDeafen) {
		t.Fatal("committed ACL not reflected in the live tree and cache")
	}
	// Simulate reconstructing the runtime tree on restart.
	chans.Reload()
	if _, value, _ := chans.GetChannelWithMeta(child.ID); value || e.Check(SubjectForUserID(8), child.ID, mumble.PermissionMuteDeafen) {
		t.Fatal("committed inheritance did not survive reload")
	}
}

func TestACLRootFirstSeedRollsBackMarker(t *testing.T) {
	_, _, db, _ := newTestEvaluator(t)
	if err := db.Exec(`CREATE TRIGGER fail_root_acl_initialization BEFORE INSERT ON channel_acls
		WHEN NEW.priority = 2 BEGIN SELECT RAISE(ABORT, 'fixture failed'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if err := EnsureDefaultRootACLs(db, 1); err == nil {
		t.Fatal("injected seed error was ignored")
	}
	var count int64
	if err := db.Model(&models.ChannelACL{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("seed left partial ACLs: %d %v", count, err)
	}
	if err := db.Exec(`DROP TRIGGER fail_root_acl_initialization`).Error; err != nil {
		t.Fatal(err)
	}
	if err := EnsureDefaultRootACLs(db, 1); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&models.ChannelACL{}).Count(&count).Error; err != nil || count != 3 {
		t.Fatalf("failed seed left a stale marker: %d %v", count, err)
	}
}
