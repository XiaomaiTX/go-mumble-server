package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"github.com/dchote/go-mumble-server/internal/database/models"
	"gorm.io/gorm"
)

const maxRegisteredUserID = math.MaxInt32

// ErrRegisteredUserMigrationConflict indicates ambiguous or invalid existing
// data in the active instance. No IDs or references are rewritten for it.
var ErrRegisteredUserMigrationConflict = errors.New("registered user migration conflict")

func migrateRegisteredUserIDs(db *gorm.DB) error {
	return retryRegisteredUserWrite(context.Background(), db, func(tx *gorm.DB) error {
		if err := tx.Exec(`CREATE TABLE IF NOT EXISTS registered_user_id_allocators (
			server_id INTEGER PRIMARY KEY,
			high_water INTEGER NOT NULL CHECK (typeof(high_water) = 'integer' AND high_water BETWEEN 0 AND 2147483647)
		)`).Error; err != nil {
			return err
		}
		if err := tx.Exec(`CREATE TABLE IF NOT EXISTS registered_user_id_reservations (
			server_id INTEGER NOT NULL,
			user_id INTEGER NOT NULL CHECK (typeof(user_id) = 'integer' AND user_id BETWEEN 1 AND 2147483647),
			PRIMARY KEY (server_id, user_id)
		) WITHOUT ROWID`).Error; err != nil {
			return err
		}
		if err := lockRegisteredUserIDs(tx, DefaultVirtualServerID); err != nil {
			return err
		}
		if err := preflightRegisteredUserIDs(tx); err != nil {
			return err
		}
		// The single active instance is the only scope with enforced uniqueness;
		// historical instances and their conflicts are preserved unchanged.
		if err := tx.Exec(fmt.Sprintf(`CREATE UNIQUE INDEX IF NOT EXISTS uidx_registered_users_active_instance_user_id
			ON registered_users (server_id, user_id) WHERE server_id = %d AND deleted_at IS NULL`, DefaultVirtualServerID)).Error; err != nil {
			return err
		}
		// The cursor reconciles against tombstones as well as active rows; the
		// unique partial index alone cannot serve that lookup. A separate
		// nonunique name index permits existing ambiguities but makes exact
		// lookup cheap on the authentication path.
		if err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_registered_users_server_user_id
			ON registered_users (server_id, user_id)`).Error; err != nil {
			return err
		}
		if err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_registered_users_active_server_name
			ON registered_users (server_id, name COLLATE BINARY) WHERE deleted_at IS NULL`).Error; err != nil {
			return err
		}
		highWater, err := registeredUserHighWater(tx, DefaultVirtualServerID)
		if err != nil {
			return err
		}
		return reserveLegacyRegisteredUserIDs(tx, highWater)
	})
}

func preflightRegisteredUserIDs(tx *gorm.DB) error {
	var rowID int64
	err := tx.Raw(`SELECT id FROM registered_users
		WHERE server_id = ? AND deleted_at IS NULL AND (typeof(user_id) != 'integer' OR user_id NOT BETWEEN 1 AND ?)
		ORDER BY id LIMIT 1`, DefaultVirtualServerID, maxRegisteredUserID).Row().Scan(&rowID)
	if err == nil {
		return fmt.Errorf("%w: server %d active row %d has an out-of-range or noninteger user_id", ErrRegisteredUserMigrationConflict, DefaultVirtualServerID, rowID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var userID, total, active int64
	err = tx.Raw(`SELECT user_id, COUNT(*), COUNT(CASE WHEN deleted_at IS NULL THEN 1 END) AS active_count
		FROM registered_users WHERE server_id = ? GROUP BY user_id
		HAVING COUNT(*) > 1 AND active_count > 0 ORDER BY user_id LIMIT 1`, DefaultVirtualServerID).Row().Scan(&userID, &total, &active)
	if err == nil {
		return fmt.Errorf("%w: server %d user_id %d has %d active row(s) and %d tombstone(s); resolve identity ownership offline", ErrRegisteredUserMigrationConflict, DefaultVirtualServerID, userID, active, total-active)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func reserveLegacyRegisteredUserIDs(tx *gorm.DB, highWater int64) error {
	// Any valid active or tombstoned local ID is at or below highWater. Doing
	// ACLs in SQL preserves full-width SQLite numbers without narrowing them.
	if err := tx.Exec(`INSERT INTO registered_user_id_reservations (server_id, user_id)
		SELECT server_id, user_id FROM channel_acls
		WHERE server_id = ? AND deleted_at IS NULL AND typeof(user_id) = 'integer' AND user_id > ? AND user_id <= ?
		ON CONFLICT (server_id, user_id) DO NOTHING`, DefaultVirtualServerID, highWater, maxRegisteredUserID).Error; err != nil {
		return err
	}
	// This is the same representation used by ACL evaluation. Do not omit
	// add/remove entries or silently ignore malformed persisted group data.
	var groups []models.ChannelGroup
	return tx.Select("id", "add_user_ids", "remove_user_ids").Where("server_id = ?", DefaultVirtualServerID).
		FindInBatches(&groups, 128, func(batch *gorm.DB, _ int) error {
			var ids []uint32
			for _, group := range groups {
				ids = append(ids, group.AddUserIDs...)
				ids = append(ids, group.RemoveUserIDs...)
			}
			return reserveRegisteredUserIDs(batch.Session(&gorm.Session{NewDB: true}), DefaultVirtualServerID, highWater, ids)
		}).Error
}
