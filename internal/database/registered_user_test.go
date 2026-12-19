package database

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/dchote/go-mumble-server/internal/database/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func registeredUserDB(t *testing.T, path string) *gorm.DB {
	t.Helper()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return closeRegisteredUserDBAtCleanup(t, db)
}

func legacyRegisteredUserDB(t *testing.T, path string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	closeRegisteredUserDBAtCleanup(t, db)
	if err := db.AutoMigrate(&models.RegisteredUser{}, &models.ChannelACL{}, &models.ChannelGroup{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func closeRegisteredUserDBAtCleanup(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func mustRegistrationSQL(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatal(err)
	}
}

func mustCreateRegistration(t *testing.T, store *RegisteredUserStore, name string, wantID int32) models.RegisteredUser {
	t.Helper()
	row, err := store.Create(context.Background(), models.RegisteredUser{Name: name})
	if err != nil || row.UserID != wantID {
		t.Fatalf("create %q: ID %d error %v; want %d", name, row.UserID, err, wantID)
	}
	return row
}

func TestRegisteredUserMigrationPreservesTombstonesAndReservesOnlyFutureReferences(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.sqlite")
	legacy := legacyRegisteredUserDB(t, path)
	mustRegistrationSQL(t, legacy, `INSERT INTO registered_users (server_id,user_id,name,deleted_at) VALUES
		(1,2,'live',NULL),(1,5,'old-1',CURRENT_TIMESTAMP),(1,5,'old-2',CURRENT_TIMESTAMP),
		(2,97,'history-1',NULL),(2,97,'history-2',NULL),(2,0,'history-invalid',NULL)`)
	mustRegistrationSQL(t, legacy, `INSERT INTO channel_acls (server_id,channel_id,user_id,deleted_at) VALUES
		(1,0,2,NULL),(1,0,5,NULL),(1,0,6,NULL),(1,0,-7,NULL),(1,0,11,CURRENT_TIMESTAMP),(2,0,8,NULL)`)
	// Include a future removal, widely separated high ID, reserved 0, and a
	// synthetic high-bit ID. No single far-away reference raises the cursor.
	mustRegistrationSQL(t, legacy, `INSERT INTO channel_groups (server_id,channel_id,name,add_user_ids,remove_user_ids) VALUES
		(1,0,'examples','[7,2147483647,0,2147483648]','[9]')`)
	db := registeredUserDB(t, path)
	var reservations []uint32
	if err := db.Table("registered_user_id_reservations").Where("server_id = 1").Order("user_id").Pluck("user_id", &reservations).Error; err != nil {
		t.Fatal(err)
	}
	if want := []uint32{6, 7, 9, math.MaxInt32}; !reflect.DeepEqual(reservations, want) {
		t.Fatalf("reserve %v, want %v", reservations, want)
	}
	var history int64
	if err := db.Model(&models.RegisteredUser{}).Where("server_id = 2").Count(&history).Error; err != nil || history != 3 {
		t.Fatalf("history count %d error %v", history, err)
	}
	if err := db.Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).Exec(`INSERT INTO registered_users (server_id,user_id,name) VALUES (1,2,'duplicate')`).Error; err == nil {
		t.Fatal("active scope's database uniqueness constraint missing")
	}
	store := NewRegisteredUserStore(db, DefaultVirtualServerID)
	mustCreateRegistration(t, store, "first", 8)
	row := mustCreateRegistration(t, store, "second", 10)
	if err := db.Unscoped().Delete(&row).Error; err != nil {
		t.Fatal(err)
	}
	reopened := registeredUserDB(t, path)
	mustCreateRegistration(t, NewRegisteredUserStore(reopened, DefaultVirtualServerID), "third", 11)
}

func TestRegisteredUserMigrationRejectsAmbiguousActiveIDs(t *testing.T) {
	cases := []struct {
		name, values string
	}{
		{"zero", "(1,0,'invalid',NULL)"},
		{"negative", "(1,-1,'invalid',NULL)"},
		{"overflow", "(1,2147483648,'invalid',NULL)"},
		{"noninteger", "(1,1.5,'invalid',NULL)"},
		{"two active", "(1,3,'first',NULL),(1,3,'second',NULL)"},
		{"active and tombstone", "(1,3,'first',CURRENT_TIMESTAMP),(1,3,'second',NULL)"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "legacy.sqlite")
			legacy := legacyRegisteredUserDB(t, path)
			mustRegistrationSQL(t, legacy, `INSERT INTO registered_users (server_id,user_id,name,deleted_at) VALUES `+tt.values)
			_, err := Open(path)
			if !errors.Is(err, ErrRegisteredUserMigrationConflict) {
				t.Fatalf("migration error %v", err)
			}
			var count int
			if err := legacy.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE name IN
				('registered_user_id_allocators','registered_user_id_reservations','uidx_registered_users_active_instance_user_id')`).Row().Scan(&count); err != nil || count != 0 {
				t.Fatalf("migration left %d partial objects, error %v", count, err)
			}
		})
	}
}

func TestRegisteredUserStoreLookupExcludesTombstonesAndRejectsAmbiguousNames(t *testing.T) {
	ctx := context.Background()
	db := registeredUserDB(t, filepath.Join(t.TempDir(), "users.sqlite"))
	store := NewRegisteredUserStore(db, 1)
	old, err := store.Create(ctx, models.RegisteredUser{Name: "Alice", PasswordHash: "old-hash", CertHash: "old-cert"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Unregister(ctx, uint32(old.UserID)); err != nil {
		t.Fatal(err)
	}
	if err := store.Unregister(ctx, uint32(old.UserID)); err != nil {
		t.Fatalf("idempotent unregister: %v", err)
	}
	if _, err := store.LookupActiveByName(ctx, "Alice"); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("tombstoned name error %v", err)
	}
	if _, err := store.LookupActiveByID(ctx, uint32(old.UserID)); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("tombstoned ID error %v", err)
	}
	row, err := store.Create(ctx, models.RegisteredUser{Name: "Alice", PasswordHash: "new-hash", CertHash: "new-cert"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.LookupActiveByName(ctx, "Alice")
	if err != nil || got.ID != row.ID || got.UserID <= old.UserID || got.PasswordHash != "new-hash" || got.CertHash != "new-cert" {
		t.Fatalf("lookup did not select the replacement: ID=%d error=%v", got.UserID, err)
	}
	if _, err := store.LookupActiveByName(ctx, "alice"); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("lookup not exact: %v", err)
	}
	mustRegistrationSQL(t, db, `INSERT INTO registered_users (server_id,user_id,name) VALUES (2,1,'Alice'),(1,3,'Alice')`)
	if _, err := store.LookupActiveByName(ctx, "Alice"); !errors.Is(err, ErrRegisteredUserNameAmbiguous) {
		t.Fatalf("ambiguous login did not fail closed: %v", err)
	}
	renamed := "Bob"
	if err := store.Update(ctx, 3, RegisteredUserUpdate{Name: &renamed}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LookupActiveByName(ctx, "Alice"); err != nil {
		t.Fatalf("rename did not resolve ambiguity: %v", err)
	}
	if _, err := store.Create(ctx, models.RegisteredUser{Name: "Alice"}); !errors.Is(err, ErrRegisteredUserNameInUse) {
		t.Fatalf("duplicate name create: %v", err)
	}
	alice := "Alice"
	if err := store.Update(ctx, 3, RegisteredUserUpdate{Name: &alice}); !errors.Is(err, ErrRegisteredUserNameInUse) {
		t.Fatalf("duplicate rename: %v", err)
	}
	sqlDB, _ := db.DB()
	_ = sqlDB.Close()
	if _, err := store.LookupActiveByName(ctx, "Missing"); err == nil || errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("closed database should not be a missing identity: %v", err)
	}
}

func TestRegisteredUserCreateSerializesAcrossSQLiteConnections(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "concurrent.sqlite")
	dbs := [2]*gorm.DB{registeredUserDB(t, path), registeredUserDB(t, path)}
	const n = 16
	type result struct {
		name string
		id   int32
		err  error
	}
	results := make(chan result, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			name := fmt.Sprintf("user-%d", i)
			if i%2 == 0 {
				name = "shared"
			}
			row, err := NewRegisteredUserStore(dbs[(i/2)%2], 1).Create(ctx, models.RegisteredUser{Name: name})
			results <- result{name, row.UserID, err}
		})
	}
	close(start)
	wg.Wait()
	close(results)
	used := make(map[int32]bool)
	for r := range results {
		if r.name == "shared" && errors.Is(r.err, ErrRegisteredUserNameInUse) {
			continue
		}
		if r.err != nil || used[r.id] || r.id < 1 || r.id > n/2+1 {
			t.Fatalf("creation failed or allocated an unexpected ID: %+v", r)
		}
		used[r.id] = true
	}
	if len(used) != n/2+1 {
		t.Fatalf("wanted %d created accounts, got %v", n/2+1, used)
	}
}

func TestRegisteredUserEditBatchIsAtomicAndDoesNotChangeIDReferences(t *testing.T) {
	ctx := context.Background()
	db := registeredUserDB(t, filepath.Join(t.TempDir(), "batch.sqlite"))
	store := NewRegisteredUserStore(db, 1)
	a := mustCreateRegistration(t, store, "old", 1)
	b := mustCreateRegistration(t, store, "retire", 2)
	mustRegistrationSQL(t, db, `INSERT INTO channel_acls (server_id,channel_id,user_id) VALUES (1,0,2)`)
	mustRegistrationSQL(t, db, `CREATE TRIGGER reject_test_retire BEFORE UPDATE OF deleted_at ON registered_users
		WHEN NEW.user_id = 2 BEGIN SELECT RAISE(ABORT, 'intentional'); END`)
	rename := "new"
	edits := []RegisteredUserEdit{{UserID: uint32(a.UserID), Name: &rename}, {UserID: uint32(b.UserID)}}
	if err := store.EditBatch(ctx, edits); err == nil {
		t.Fatal("second DB write should fail the batch")
	}
	if _, err := store.LookupActiveByName(ctx, "old"); err != nil {
		t.Fatalf("first DB write not rolled back: %v", err)
	}
	if err := store.EditBatch(ctx, []RegisteredUserEdit{{UserID: 1, Name: &rename}, {UserID: 1}}); !errors.Is(err, ErrRegisteredUserDuplicateEdit) {
		t.Fatalf("duplicate entry: %v", err)
	}
	mustRegistrationSQL(t, db, `DROP TRIGGER reject_test_retire`)
	if err := store.EditBatch(ctx, edits); err != nil {
		t.Fatal(err)
	}
	updated, err := store.LookupActiveByName(ctx, rename)
	if err != nil || updated.UserID != a.UserID {
		t.Fatalf("native rename changed stable ID: %+v, %v", updated, err)
	}
	if _, err := store.LookupActiveByID(ctx, uint32(b.UserID)); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("native unregister did not retire ID: %v", err)
	}
	var refs int64
	if err := db.Model(&models.ChannelACL{}).Where("server_id = 1 AND user_id = 2").Count(&refs).Error; err != nil || refs != 1 {
		t.Fatalf("native unregister changed old reference: %d, %v", refs, err)
	}
	mustCreateRegistration(t, store, "retire", 3)
}

func TestRegisteredUserWriterRollbackBusyAndExhaustion(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "writer.sqlite")
	db := registeredUserDB(t, path)
	store := NewRegisteredUserStore(db, 1)
	mustRegistrationSQL(t, db, `CREATE TRIGGER reject_test_user BEFORE INSERT ON registered_users
		WHEN NEW.name = 'reject' BEGIN SELECT RAISE(ABORT, 'intentional'); END`)
	if _, err := store.Create(ctx, models.RegisteredUser{Name: "reject"}); err == nil {
		t.Fatal("insert failure was not returned")
	}
	mustCreateRegistration(t, store, "first", 1)

	blocker := registeredUserDB(t, path)
	blockerSQL, _ := blocker.DB()
	blockerConn, err := blockerSQL.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blockerConn.Close()
	if _, err := blockerConn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer blockerConn.ExecContext(ctx, "ROLLBACK")
	limitedCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := store.Create(limitedCtx, models.RegisteredUser{Name: "blocked"}); !errors.Is(err, ErrRegisteredUserStoreBusy) {
		t.Fatalf("busy exhaustion should be bounded and stable: %v", err)
	}
	if _, err := blockerConn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	mustCreateRegistration(t, store, "second", 2)
	mustRegistrationSQL(t, db, `UPDATE registered_user_id_allocators SET high_water = ? WHERE server_id = 1`, math.MaxInt32-1)
	if err := ReserveFutureRegisteredUserIDs(ctx, db, 1, []uint32{math.MaxInt32}, func(*gorm.DB) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(ctx, models.RegisteredUser{Name: "exhausted"}); !errors.Is(err, ErrRegisteredUserIDExhausted) {
		t.Fatalf("ID exhaustion: %v", err)
	}
}
