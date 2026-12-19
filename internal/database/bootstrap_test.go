package database

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/dchote/go-mumble-server/internal/database/models"
)

func TestEnsureDefaultVirtualServerRestoresOnlyTombstone(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "bootstrap.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ensure := func() {
		t.Helper()
		if err := EnsureDefaultVirtualServer(db, "Default", "127.0.0.1", 64738, 100, "default"); err != nil {
			t.Fatal(err)
		}
	}
	ensure()
	original := models.VirtualServer{ID: DefaultVirtualServerID}
	if err := db.Model(&original).Updates(map[string]any{
		"name": "Existing", "host": "::1", "port": 65125, "max_users": 35, "welcome_text": "Existing welcome",
		"password": "test password", "cert_pem": "test certificate", "key_pem": "test key",
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&original).Error; err != nil {
		t.Fatal(err)
	}
	historic := models.VirtualServer{ID: 41, Name: "Historical", Host: "127.0.0.1", Port: 65041, MaxUsers: 5}
	if err := db.Create(&historic).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&original).Error; err != nil {
		t.Fatal(err)
	}
	original.DeletedAt.Valid = false
	for range 2 {
		ensure()
		var got models.VirtualServer
		if err := db.First(&got, DefaultVirtualServerID).Error; err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.CreatedAt, original.CreatedAt) || !got.UpdatedAt.Equal(original.UpdatedAt) ||
			got.Name != original.Name || got.Host != original.Host || got.Port != original.Port ||
			got.MaxUsers != original.MaxUsers || got.WelcomeText != original.WelcomeText ||
			got.CertPEM != original.CertPEM || got.KeyPEM != original.KeyPEM || got.Password != original.Password {
			t.Fatal("restoring the default server changed settings or credentials")
		}
		var history models.VirtualServer
		if err := db.First(&history, historic.ID).Error; err != nil || history.Name != historic.Name || history.Port != historic.Port {
			t.Fatalf("historical row changed: %v", err)
		}
	}
}
