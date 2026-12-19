package database

import (
	"gorm.io/gorm"
)

// DefaultVirtualServerID is the only logical server started by the Core.
const DefaultVirtualServerID uint = 1

// EnsureDefaultVirtualServer seeds the active server or restores its existing
// row. The upsert preserves settings, certificates and related child rows.
func EnsureDefaultVirtualServer(db *gorm.DB, name, host string, port, maxUsers int, welcomeText string) error {
	return db.Exec(`INSERT INTO virtual_servers (id, name, host, port, max_users, welcome_text, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT(id) DO UPDATE SET deleted_at = NULL WHERE virtual_servers.deleted_at IS NOT NULL`,
		DefaultVirtualServerID, name, host, port, maxUsers, welcomeText).Error
}
