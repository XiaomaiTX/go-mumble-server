package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/mattn/go-sqlite3"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var (
	ErrRegisteredUserStoreBusy     = errors.New("registered user store busy")
	ErrRegisteredUserIDExhausted   = errors.New("registered user ID space exhausted")
	ErrRegisteredUserInvalidID     = errors.New("invalid registered user ID")
	ErrRegisteredUserInvalidName   = errors.New("invalid registered user name")
	ErrRegisteredUserNameInUse     = errors.New("registered user name already in use")
	ErrRegisteredUserNameAmbiguous = errors.New("registered user name matches multiple active records")
	ErrRegisteredUserDuplicateEdit = errors.New("registered user edited more than once in one request")
)

// RegisteredUserStore is the local (not external or Web) registration directory.
// Use the server-scoped instance for both REST mutations and Core authentication.
// The database must have been migrated by Open before the store is used.
type RegisteredUserStore struct {
	db       *gorm.DB
	serverID uint
}

func NewRegisteredUserStore(db *gorm.DB, serverID uint) *RegisteredUserStore {
	return &RegisteredUserStore{db: db, serverID: serverID}
}

// LookupActiveByName matches exactly and never returns soft-deleted credentials.
// Only zero matches produce gorm.ErrRecordNotFound; duplicate live names fail
// closed rather than selecting one of the records arbitrarily.
func (s *RegisteredUserStore) LookupActiveByName(ctx context.Context, exactName string) (models.RegisteredUser, error) {
	var rows []models.RegisteredUser
	if err := s.active(s.db.WithContext(ctx)).Where("name COLLATE BINARY = ?", exactName).Limit(2).Find(&rows).Error; err != nil {
		return models.RegisteredUser{}, err
	}
	return oneRegisteredUser(rows, ErrRegisteredUserNameAmbiguous)
}

func (s *RegisteredUserStore) LookupActiveByID(ctx context.Context, id uint32) (models.RegisteredUser, error) {
	if id == 0 || id > maxRegisteredUserID {
		return models.RegisteredUser{}, ErrRegisteredUserInvalidID
	}
	return s.findActiveByID(s.db.WithContext(ctx), id)
}

func (s *RegisteredUserStore) findActiveByID(db *gorm.DB, id uint32) (models.RegisteredUser, error) {
	var rows []models.RegisteredUser
	if err := s.active(db).Where("user_id = ?", id).Limit(2).Find(&rows).Error; err != nil {
		return models.RegisteredUser{}, err
	}
	return oneRegisteredUser(rows, ErrRegisteredUserMigrationConflict)
}

func oneRegisteredUser(rows []models.RegisteredUser, ambiguous error) (models.RegisteredUser, error) {
	switch {
	case len(rows) == 0:
		return models.RegisteredUser{}, gorm.ErrRecordNotFound
	case len(rows) > 1:
		return models.RegisteredUser{}, ambiguous
	case rows[0].UserID <= 0:
		return models.RegisteredUser{}, ErrRegisteredUserInvalidID
	default:
		return rows[0], nil
	}
}

func (s *RegisteredUserStore) List(ctx context.Context) ([]models.RegisteredUser, error) {
	var rows []models.RegisteredUser
	err := s.active(s.db.WithContext(ctx)).Select("id", "server_id", "user_id", "name", "email", "last_channel_id", "last_active").Order("id").Find(&rows).Error
	return rows, err
}

// Create accepts already hashed credentials. The caller never selects the
// protocol ID or the SQLite row ID. Both allocation and insertion commit once.
func (s *RegisteredUserStore) Create(ctx context.Context, user models.RegisteredUser) (models.RegisteredUser, error) {
	if user.Name == "" {
		return models.RegisteredUser{}, ErrRegisteredUserInvalidName
	}
	var created models.RegisteredUser
	err := s.write(ctx, func(tx *gorm.DB) error {
		if err := s.checkName(tx, user.Name, 0); err != nil {
			return err
		}
		highWater, err := registeredUserHighWater(tx, s.serverID)
		if err != nil {
			return err
		}
		id, err := nextUnreservedRegisteredUserID(tx, s.serverID, highWater)
		if err != nil {
			return err
		}
		if err := tx.Exec("UPDATE registered_user_id_allocators SET high_water = ? WHERE server_id = ?", id, s.serverID).Error; err != nil {
			return err
		}
		created = models.RegisteredUser{
			ServerID: s.serverID, UserID: int32(id), Name: user.Name, Email: user.Email,
			PasswordHash: user.PasswordHash, CertHash: user.CertHash,
		}
		return tx.Create(&created).Error
	})
	if err != nil {
		return models.RegisteredUser{}, err
	}
	return created, nil
}

// RegisteredUserUpdate changes only specified editable fields. Hash generation
// is deliberately left to the caller, outside the SQLite writer lock.
type RegisteredUserUpdate struct {
	Name         *string
	PasswordHash *string
	Email        *string
}

func (s *RegisteredUserStore) Update(ctx context.Context, id uint32, changes RegisteredUserUpdate) error {
	if id == 0 || id > maxRegisteredUserID {
		return ErrRegisteredUserInvalidID
	}
	if changes.Name != nil && *changes.Name == "" {
		return ErrRegisteredUserInvalidName
	}
	return s.write(ctx, func(tx *gorm.DB) error {
		current, err := s.findActiveByID(tx.Select("id", "user_id", "name"), id)
		if err != nil {
			return err
		}
		updates := make(map[string]interface{}, 3)
		if changes.Name != nil && *changes.Name != current.Name {
			if err := s.checkName(tx, *changes.Name, current.ID); err != nil {
				return err
			}
			updates["name"] = *changes.Name
		}
		if changes.PasswordHash != nil {
			updates["password_hash"] = *changes.PasswordHash
		}
		if changes.Email != nil {
			updates["email"] = *changes.Email
		}
		if len(updates) == 0 {
			return nil
		}
		return s.active(tx).Where("id = ?", current.ID).Updates(updates).Error
	})
}

// RegisteredUserEdit changes the name of an active account, or soft-deletes it
// when Name is nil. It cannot create or reassign a stable ID.
type RegisteredUserEdit struct {
	UserID uint32
	Name   *string
}

// EditBatch commits all edits under the same writer lock, or none. Every ID
// must be distinct and currently active. Rename targets must be free before
// the batch; this deliberately rejects swaps and delete/rename dependencies
// rather than letting the order on the wire change whether the batch succeeds.
func (s *RegisteredUserStore) EditBatch(ctx context.Context, edits []RegisteredUserEdit) error {
	if len(edits) == 0 {
		return nil
	}
	ids := make(map[uint32]bool, len(edits))
	for _, edit := range edits {
		if edit.UserID == 0 || edit.UserID > maxRegisteredUserID {
			return ErrRegisteredUserInvalidID
		}
		if ids[edit.UserID] {
			return ErrRegisteredUserDuplicateEdit
		}
		ids[edit.UserID] = true
		if edit.Name != nil && *edit.Name == "" {
			return ErrRegisteredUserInvalidName
		}
	}
	return s.write(ctx, func(tx *gorm.DB) error {
		rows := make([]models.RegisteredUser, len(edits))
		newNames := make(map[string]bool, len(edits))
		for i, edit := range edits {
			current, err := s.findActiveByID(tx.Select("id", "user_id", "name"), edit.UserID)
			if err != nil {
				return err
			}
			rows[i] = current
			if edit.Name == nil || *edit.Name == current.Name {
				continue
			}
			if newNames[*edit.Name] {
				return ErrRegisteredUserNameInUse
			}
			newNames[*edit.Name] = true
			if err := s.checkName(tx, *edit.Name, current.ID); err != nil {
				return err
			}
		}
		for i, edit := range edits {
			row := rows[i]
			active := s.active(tx).Where("id = ?", row.ID)
			if edit.Name == nil {
				if err := active.Delete(&models.RegisteredUser{}).Error; err != nil {
					return err
				}
			} else if *edit.Name != row.Name {
				if err := active.Update("name", *edit.Name).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Unregister retires a stable ID without changing ACL/group references. It is
// idempotent for a valid ID, including one already unregistered. The Core is
// responsible for synchronizing this commit with runtime session revocation.
func (s *RegisteredUserStore) Unregister(ctx context.Context, id uint32) error {
	if id == 0 || id > maxRegisteredUserID {
		return ErrRegisteredUserInvalidID
	}
	return s.write(ctx, func(tx *gorm.DB) error {
		return s.active(tx).Where("user_id = ?", id).Delete(&models.RegisteredUser{}).Error
	})
}

func (s *RegisteredUserStore) active(db *gorm.DB) *gorm.DB {
	return db.Model(&models.RegisteredUser{}).Where("server_id = ?", s.serverID)
}

func (s *RegisteredUserStore) checkName(tx *gorm.DB, exactName string, excludeRowID uint) error {
	var id uint
	err := s.active(tx).Where("name COLLATE BINARY = ? AND id <> ?", exactName, excludeRowID).
		Select("id").Limit(1).Row().Scan(&id)
	if err == nil {
		return ErrRegisteredUserNameInUse
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func (s *RegisteredUserStore) write(ctx context.Context, apply func(tx *gorm.DB) error) error {
	return retryRegisteredUserWrite(ctx, s.db, func(tx *gorm.DB) error {
		if err := lockRegisteredUserIDs(tx, s.serverID); err != nil {
			return err
		}
		return apply(tx)
	})
}

// ReserveFutureRegisteredUserIDs applies ACL/group writes and reserves their
// not-yet-allocated local IDs in the same SQLite writer transaction. apply must
// not publish changes until this method returns nil: it may run again on busy.
func ReserveFutureRegisteredUserIDs(ctx context.Context, db *gorm.DB, serverID uint, ids []uint32, apply func(tx *gorm.DB) error) error {
	return NewRegisteredUserStore(db, serverID).write(ctx, func(tx *gorm.DB) error {
		highWater, err := registeredUserHighWater(tx, serverID)
		if err != nil {
			return err
		}
		if err := reserveRegisteredUserIDs(tx, serverID, highWater, ids); err != nil {
			return err
		}
		return apply(tx)
	})
}

func lockRegisteredUserIDs(tx *gorm.DB, serverID uint) error {
	// First statement in every mutation: a write acquires SQLite's writer lock
	// before any snapshot is read. Reconcile upward with the unscoped rows in
	// case of a manual import, without forgetting earlier hard-deleted rows.
	return tx.Exec(`INSERT INTO registered_user_id_allocators (server_id, high_water)
		VALUES (?, COALESCE((SELECT MAX(user_id) FROM registered_users
			WHERE server_id = ? AND typeof(user_id) = 'integer' AND user_id BETWEEN 1 AND ?), 0))
		ON CONFLICT (server_id) DO UPDATE SET high_water = MAX(registered_user_id_allocators.high_water, excluded.high_water)`,
		serverID, serverID, maxRegisteredUserID).Error
}

func registeredUserHighWater(tx *gorm.DB, serverID uint) (int64, error) {
	var highWater int64
	err := tx.Raw("SELECT high_water FROM registered_user_id_allocators WHERE server_id = ?", serverID).Row().Scan(&highWater)
	return highWater, err
}

func nextUnreservedRegisteredUserID(tx *gorm.DB, serverID uint, highWater int64) (int64, error) {
	next := highWater + 1
	if next > maxRegisteredUserID {
		return 0, ErrRegisteredUserIDExhausted
	}
	rows, err := tx.Raw(`SELECT user_id FROM registered_user_id_reservations
		WHERE server_id = ? AND user_id >= ? ORDER BY user_id`, serverID, next).Rows()
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var reserved int64
		if err := rows.Scan(&reserved); err != nil {
			return 0, err
		}
		if reserved != next {
			break
		}
		next++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if next > maxRegisteredUserID {
		return 0, ErrRegisteredUserIDExhausted
	}
	return next, nil
}

func reserveRegisteredUserIDs(tx *gorm.DB, serverID uint, highWater int64, ids []uint32) error {
	seen := make(map[uint32]struct{}, len(ids))
	for _, id := range ids {
		if int64(id) <= highWater || id > maxRegisteredUserID {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		if err := tx.Exec(`INSERT INTO registered_user_id_reservations (server_id, user_id) VALUES (?, ?)
			ON CONFLICT (server_id, user_id) DO NOTHING`, serverID, id).Error; err != nil {
			return err
		}
	}
	return nil
}

func retryRegisteredUserWrite(ctx context.Context, db *gorm.DB, apply func(tx *gorm.DB) error) error {
	const attempts = 4
	for i := range attempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		// GORM's SQL logging can interpolate password hashes and ACL tokens.
		err := db.WithContext(ctx).Session(&gorm.Session{Logger: db.Logger.LogMode(logger.Silent)}).Connection(func(conn *gorm.DB) error {
			// go-sqlite3 otherwise waits up to 5s per attempt. Limit the busy
			// wait on just this pinned connection, not on unrelated operations.
			sqlConn := conn.Statement.ConnPool.(*sql.Conn)
			var previousTimeout int
			if err := sqlConn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&previousTimeout); err != nil {
				return err
			}
			defer func() {
				if _, err := sqlConn.ExecContext(context.Background(), fmt.Sprintf("PRAGMA busy_timeout = %d", previousTimeout)); err != nil {
					// Do not return a modified connection to the shared pool.
					_ = sqlConn.Raw(func(any) error { return driver.ErrBadConn })
				}
			}()
			if _, err := sqlConn.ExecContext(ctx, "PRAGMA busy_timeout = 100"); err != nil {
				return err
			}
			return conn.Transaction(apply)
		})
		var sqliteErr sqlite3.Error
		if !errors.As(err, &sqliteErr) || (sqliteErr.Code != sqlite3.ErrBusy && sqliteErr.Code != sqlite3.ErrLocked) {
			return err
		}
		if i+1 == attempts {
			return ErrRegisteredUserStoreBusy
		}
		timer := time.NewTimer(10 * time.Millisecond << i)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return ErrRegisteredUserStoreBusy
}
