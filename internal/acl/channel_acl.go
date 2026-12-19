package acl

import (
	"context"
	"errors"

	"github.com/dchote/go-mumble-server/internal/database"
	"github.com/dchote/go-mumble-server/internal/database/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var (
	ErrChannelNotFound     = errors.New("channel not found")
	ErrTemporaryChannelACL = errors.New("temporary channel ACLs are read-only")
)

// LocalChannelACL contains only the stored rules defined at one channel. The
// native query layers inherited entries on top; the REST API edits local rules.
type LocalChannelACL struct {
	InheritACLs bool
	Groups      []models.ChannelGroup
	ACLs        []models.ChannelACL
}

// ChannelACLUpdate replaces the channel's local groups/rules. A nil InheritACLs
// preserves the current setting (REST partial metadata compatibility).
type ChannelACLUpdate struct {
	InheritACLs *bool
	Groups      []models.ChannelGroup
	ACLs        []models.ChannelACL
}

// ReadChannelACL loads one durable ACL snapshot. The Core additionally handles
// live temporary nodes which, deliberately, do not have a SQLite row.
func ReadChannelACL(ctx context.Context, db *gorm.DB, serverID uint, channelID uint32) (view LocalChannelACL, err error) {
	err = quietACLDB(ctx, db).Transaction(func(tx *gorm.DB) error {
		var row models.Channel
		if err := tx.Select("inherit_acl").Where("server_id = ? AND id = ?", serverID, channelID).Take(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrChannelNotFound
			}
			return err
		}
		view, err = readLocalChannelACL(tx, serverID, channelID, row.InheritACL)
		return err
	})
	return view, err
}

func quietACLDB(ctx context.Context, db *gorm.DB) *gorm.DB {
	// ACL selectors may contain credentials; do not interpolate them in logs.
	return db.WithContext(ctx).Session(&gorm.Session{Logger: db.Logger.LogMode(logger.Silent)})
}

func readLocalChannelACL(tx *gorm.DB, serverID uint, channelID uint32, inherit bool) (LocalChannelACL, error) {
	view := LocalChannelACL{InheritACLs: inherit}
	if err := tx.Where("server_id = ? AND channel_id = ?", serverID, channelID).Order("id").Find(&view.Groups).Error; err != nil {
		return LocalChannelACL{}, err
	}
	if err := tx.Where("server_id = ? AND channel_id = ?", serverID, channelID).Order("priority, id").Find(&view.ACLs).Error; err != nil {
		return LocalChannelACL{}, err
	}
	return view, nil
}

// ChannelACLNode specifies topology and runtime inherit state independently
// from policy rows, so the native query can include temporary and parent nodes.
type ChannelACLNode struct {
	ChannelID   uint32
	InheritACLs bool
	Temporary   bool
}

type ChannelACLView struct {
	ChannelID uint32
	Temporary bool
	LocalChannelACL
}

// ReadChannelACLPath reads the supplied path in a consistent SQLite snapshot,
// preserving input order and skipping the deliberately unpersisted temp nodes.
// The Core owns the topology lock while preparing and loading this path.
func ReadChannelACLPath(ctx context.Context, db *gorm.DB, serverID uint, path []ChannelACLNode) ([]ChannelACLView, error) {
	views := make([]ChannelACLView, 0, len(path))
	err := quietACLDB(ctx, db).Transaction(func(tx *gorm.DB) error {
		for _, node := range path {
			view := LocalChannelACL{InheritACLs: node.InheritACLs}
			if !node.Temporary {
				var err error
				view, err = readLocalChannelACL(tx, serverID, node.ChannelID, node.InheritACLs)
				if err != nil {
					return err
				}
			}
			views = append(views, ChannelACLView{ChannelID: node.ChannelID, Temporary: node.Temporary, LocalChannelACL: view})
		}
		return nil
	})
	return views, err
}

// ReplaceChannelACL is the sole durable writer for native and REST editing.
// validate sees the candidate rows, before commit (including reservation and
// inherit_acls); it must be side-effect-free and safe to retry on SQLite busy.
func ReplaceChannelACL(ctx context.Context, db *gorm.DB, serverID uint, channelID uint32, update ChannelACLUpdate, validate func(*gorm.DB) error) error {
	return database.ReserveFutureRegisteredUserIDs(ctx, db, serverID, referencedLocalIDs(update), func(tx *gorm.DB) error {
		var channel models.Channel
		scope := func(tx *gorm.DB) *gorm.DB { return tx.Where("server_id = ? AND id = ?", serverID, channelID) }
		if err := scope(tx).Select("id", "is_temporary").Take(&channel).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrChannelNotFound
			}
			return err
		}
		if channel.IsTemporary {
			return ErrTemporaryChannelACL
		}
		if update.InheritACLs != nil {
			if err := scope(tx.Model(&models.Channel{})).Update("inherit_acl", *update.InheritACLs).Error; err != nil {
				return err
			}
		}
		if err := tx.Where("server_id = ? AND channel_id = ?", serverID, channelID).Delete(&models.ChannelGroup{}).Error; err != nil {
			return err
		}
		if err := tx.Where("server_id = ? AND channel_id = ?", serverID, channelID).Delete(&models.ChannelACL{}).Error; err != nil {
			return err
		}
		for _, group := range update.Groups {
			if group.Name == "" { // preserve the existing REST behavior
				continue
			}
			group.ServerID, group.ChannelID = serverID, uint(channelID)
			if err := CreateGroup(tx, &group); err != nil {
				return err
			}
		}
		for _, entry := range update.ACLs {
			entry.ServerID, entry.ChannelID = serverID, uint(channelID)
			if err := CreateACL(tx, &entry); err != nil {
				return err
			}
		}
		if channelID == 0 {
			if _, err := markRootACLInitialized(tx, serverID); err != nil {
				return err
			}
		}
		if validate != nil {
			return validate(tx)
		}
		return nil
	})
}

func referencedLocalIDs(update ChannelACLUpdate) []uint32 {
	var ids []uint32
	for _, group := range update.Groups {
		if group.Name != "" {
			ids = append(ids, group.AddUserIDs...)
			ids = append(ids, group.RemoveUserIDs...)
		}
	}
	for _, entry := range update.ACLs {
		if entry.UserID != nil && *entry.UserID > 0 {
			ids = append(ids, uint32(*entry.UserID))
		}
	}
	return ids
}

func markRootACLInitialized(tx *gorm.DB, serverID uint) (bool, error) {
	if err := tx.Exec(`CREATE TABLE IF NOT EXISTS root_acl_initializations (server_id INTEGER PRIMARY KEY)`).Error; err != nil {
		return false, err
	}
	result := tx.Exec(`INSERT INTO root_acl_initializations (server_id) VALUES (?) ON CONFLICT (server_id) DO NOTHING`, serverID)
	return result.RowsAffected != 0, result.Error
}
