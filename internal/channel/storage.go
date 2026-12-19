package channel

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/dchote/go-mumble-server/internal/database/models"
	"gorm.io/gorm"
)

// PrepareRuntime initializes durable ID allocation and retires legacy persisted
// temporary channels. EnsureRoot must run first. Never silently reparent a live
// permanent descendant: doing so could change its inherited permissions.
func PrepareRuntime(db *gorm.DB, serverID uint) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := syncChannelIDFloor(tx); err != nil {
			return err
		}
		var descendant uint
		err := tx.Raw(`WITH RECURSIVE temporary_tree(id) AS (
			SELECT id FROM channels WHERE server_id = ? AND is_temporary = 1
			UNION
			SELECT c.id FROM channels AS c JOIN temporary_tree AS p ON c.parent_id = p.id WHERE c.server_id = ?
		)
		SELECT c.id FROM channels AS c JOIN temporary_tree AS t ON c.id = t.id
		WHERE c.is_temporary = 0 AND c.deleted_at IS NULL ORDER BY c.id LIMIT 1`, serverID, serverID).Row().Scan(&descendant)
		if err == nil {
			return fmt.Errorf("server %d permanent channel %d descends from a historical temporary channel; back up and repair the hierarchy offline", serverID, descendant)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		const temporaryScope = "server_id = ? AND is_temporary = 1"
		var temporaryIDs []uint
		if err := tx.Unscoped().Model(&models.Channel{}).Where(temporaryScope, serverID).Pluck("id", &temporaryIDs).Error; err != nil {
			return err
		}
		if len(temporaryIDs) == 0 {
			return nil
		}
		retired := make(map[uint]bool, len(temporaryIDs))
		for _, id := range temporaryIDs {
			retired[id] = true
		}
		// Include tombstones both as targets and as rows containing legacy links.
		var linked []models.Channel
		if err := tx.Unscoped().Select("id", "links").Where("server_id = ? AND is_temporary = 0 AND links IS NOT NULL", serverID).Find(&linked).Error; err != nil {
			return err
		}
		for _, row := range linked {
			n := len(row.Links)
			links := slices.DeleteFunc(row.Links, func(id uint32) bool { return retired[uint(id)] })
			if len(links) != n {
				if err := tx.Unscoped().Model(&models.Channel{}).Where("id = ? AND server_id = ?", row.ID, serverID).UpdateColumn("links", links).Error; err != nil {
					return err
				}
			}
		}
		if err := tx.Unscoped().Model(&models.Channel{}).
			Where(temporaryScope+" AND links IS NOT '[]'", serverID).UpdateColumn("links", models.Uint32Slice(nil)).Error; err != nil {
			return err
		}
		const associated = "server_id = ? AND channel_id IN (SELECT id FROM channels WHERE " + temporaryScope + ")"
		if err := tx.Where(associated, serverID, serverID).Delete(&models.ChannelACL{}).Error; err != nil {
			return err
		}
		if err := tx.Where(associated, serverID, serverID).Delete(&models.ChannelGroup{}).Error; err != nil {
			return err
		}
		return tx.Where(temporaryScope, serverID).Delete(&models.Channel{}).Error
	})
}

// A singleton is global, like the channels primary key. Keep it independent of
// SQLite's sequence so schema rebuilds cannot forget IDs reserved for live-only
// channels. The first write takes the SQLite writer lock before reading the floor.
func syncChannelIDFloor(tx *gorm.DB) error {
	if err := tx.Exec(`CREATE TABLE IF NOT EXISTS channel_id_allocator (
		singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
		high_water INTEGER NOT NULL CHECK (typeof(high_water) = 'integer' AND high_water >= 0)
	)`).Error; err != nil {
		return err
	}
	return tx.Exec(`INSERT INTO channel_id_allocator (singleton, high_water)
		VALUES (1, MAX(0, COALESCE((SELECT MAX(id) FROM channels), 0),
			COALESCE((SELECT MAX(seq) FROM sqlite_sequence WHERE name = 'channels'), 0)))
		ON CONFLICT (singleton) DO UPDATE SET high_water = MAX(high_water, excluded.high_water)`).Error
}

func reserveChannelID(tx *gorm.DB) (uint32, error) {
	if err := syncChannelIDFloor(tx); err != nil {
		return 0, err
	}
	var id uint32
	err := tx.Raw(`UPDATE channel_id_allocator SET high_water = high_water + 1
		WHERE singleton = 1 AND high_water < ? RETURNING high_water`, int64(math.MaxUint32)).Row().Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("channel ID space exhausted")
	}
	return id, err
}

func (m *Manager) persistMutation(id uint32, fields map[string]any, links map[uint32][]uint32, remove bool) error {
	if len(fields) == 0 && len(links) == 0 && !remove {
		return nil // temporary-only mutation
	}
	return m.db.Transaction(func(tx *gorm.DB) error {
		channels := func(id uint32) *gorm.DB {
			return tx.Model(&models.Channel{}).Where("id = ? AND server_id = ?", id, m.serverID)
		}
		if len(fields) > 0 {
			if err := oneChannelRow(channels(id).Updates(fields)); err != nil {
				return err
			}
		}
		for channelID, neighbors := range links {
			if err := oneChannelRow(channels(channelID).Update("links", models.Uint32Slice(neighbors))); err != nil {
				return err
			}
		}
		if remove {
			return oneChannelRow(channels(id).Delete(&models.Channel{}))
		}
		return nil
	})
}

func oneChannelRow(result *gorm.DB) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	return nil
}
