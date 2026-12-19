package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dchote/go-mumble-server/internal/auth"
	"github.com/dchote/go-mumble-server/internal/database"
	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
)

func registrationHandlerDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "api.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func registrationRequest(r http.Handler, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w
}

func TestRegisteredUserRESTKeepsWireIDsAndDeleteCommitHook(t *testing.T) {
	db := registrationHandlerDB(t)
	h := NewRegisteredUserHandler(db)
	store := database.NewRegisteredUserStore(db, 1)
	// Keep the SQLite row key and stable ID demonstrably different.
	if err := db.Create(&models.RegisteredUser{ServerID: 2, UserID: 282, Name: "historical"}).Error; err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Get("/servers/{id}/registered-users", h.List)
	r.Post("/servers/{id}/registered-users", h.Create)
	r.Patch("/servers/{id}/registered-users/{userId}", h.Update)
	r.Delete("/servers/{id}/registered-users/{userId}", h.Delete)
	const collection = "/servers/1/registered-users"
	create := registrationRequest(r, http.MethodPost, collection, `{"name":"local","password":"test-password","email":"a@example.com"}`)
	if create.Code != http.StatusCreated {
		t.Fatalf("create HTTP %d: %s", create.Code, create.Body)
	}
	var created map[string]any
	if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil || len(created) != 4 || created["id"] != float64(2) || created["user_id"] != float64(1) || created["name"] != "local" || created["email"] != "a@example.com" {
		t.Fatalf("REST create keys %v err %v", created, err)
	}
	active, err := store.LookupActiveByName(context.Background(), "local")
	if err != nil || !auth.CompareArgon2id(active.PasswordHash, "test-password") {
		t.Fatalf("password was not stored as a usable hash: %v", err)
	}
	duplicate := registrationRequest(r, http.MethodPost, collection, `{"name":"local","password":"replacement"}`)
	if duplicate.Code != http.StatusConflict || !strings.Contains(duplicate.Body.String(), `"code":"registered_user_name_in_use"`) {
		t.Fatalf("duplicate create HTTP %d: %s", duplicate.Code, duplicate.Body)
	}
	var updates int
	h.OnUpdate = func(ctx context.Context, userID uint32, changes database.RegisteredUserUpdate, persist func() error) error {
		updates++
		if userID != 1 || changes.Name == nil || *changes.Name != "renamed" || changes.PasswordHash != nil {
			t.Fatal("REST PATCH did not provide the stable ID and explicit mutation to Core")
		}
		return persist()
	}
	patch := registrationRequest(r, http.MethodPatch, collection+"/1", `{"name":"renamed","password":"","email":""}`)
	h.OnUpdate = nil
	if patch.Code != http.StatusNoContent || updates != 1 {
		t.Fatalf("update by stable ID HTTP %d: %s", patch.Code, patch.Body)
	}
	list := registrationRequest(r, http.MethodGet, collection, ``)
	var listed []map[string]any
	if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil || len(listed) != 1 || len(listed[0]) != 5 || listed[0]["name"] != "renamed" || listed[0]["email"] != "" || listed[0]["id"] != float64(2) {
		t.Fatalf("REST list HTTP %d: %s (decode %v)", list.Code, list.Body, err)
	}
	var calls int
	h.OnDelete = func(ctx context.Context, userID uint32, persist func() error) error {
		calls++
		if userID != 1 {
			t.Fatalf("hook got row ID instead of stable ID: %d", userID)
		}
		_, err := store.LookupActiveByID(ctx, userID)
		if (calls == 1 && err != nil) || (calls > 1 && !errors.Is(err, gorm.ErrRecordNotFound)) {
			t.Fatalf("hook was called outside persistence boundary: %v", err)
		}
		if err := persist(); err != nil {
			return err
		}
		if _, err := store.LookupActiveByID(ctx, userID); !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("hook's persist did not complete transaction: %v", err)
		}
		return nil
	}
	for range 2 {
		deleted := registrationRequest(r, http.MethodDelete, collection+"/1", ``)
		if deleted.Code != http.StatusNoContent || deleted.Body.Len() != 0 {
			t.Fatalf("delete HTTP %d: %s", deleted.Code, deleted.Body)
		}
	}
	invalid := registrationRequest(r, http.MethodDelete, collection+"/0", ``)
	if calls != 2 || invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid/delete callback calls %d HTTP %d", calls, invalid.Code)
	}
	missing := registrationRequest(r, http.MethodPatch, collection+"/1", `{}`)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("patch deleted account HTTP %d: %s", missing.Code, missing.Body)
	}
	if err := db.Exec(`UPDATE registered_user_id_allocators SET high_water = 2147483647 WHERE server_id = 1`).Error; err != nil {
		t.Fatal(err)
	}
	exhausted := registrationRequest(r, http.MethodPost, collection, `{"name":"new","password":"test-password"}`)
	if exhausted.Code != http.StatusConflict || !strings.Contains(exhausted.Body.String(), `"code":"registered_user_id_exhausted"`) {
		t.Fatalf("exhaustion HTTP %d: %s", exhausted.Code, exhausted.Body)
	}
}
