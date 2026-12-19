package handler

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/dchote/go-mumble-server/internal/channel"
	"github.com/dchote/go-mumble-server/internal/database"
	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/go-chi/chi/v5"
)

func TestACLPUTReservesIDsInSameTransactionAndNeverReleasesThem(t *testing.T) {
	db := registrationHandlerDB(t)
	channel.NewManager(db, 1) // seed the existing root whose policy is being changed
	store := database.NewRegisteredUserStore(db, 1)
	var changed int
	h := NewACLHandler(db, func(uint) { changed++ })
	r := chi.NewRouter()
	r.Put("/servers/{id}/channels/{channelId}/acl", h.Put)
	const path = "/servers/1/channels/0/acl"
	mustPut := func(body string) {
		t.Helper()
		w := registrationRequest(r, http.MethodPut, path, body)
		if w.Code != http.StatusNoContent {
			t.Fatalf("PUT HTTP %d: %s", w.Code, w.Body)
		}
	}
	mustPut(`{"groups":[{"name":"future","add_user_ids":[2,2147483648],"remove_user_ids":[3]},{"name":"","add_user_ids":[4]}],"acls":[{"user_id":1},{"user_id":2147483647},{"user_id":-7}]}`)
	if err := db.Exec(`CREATE TRIGGER reject_test_acl BEFORE INSERT ON channel_acls
		WHEN NEW.user_id = 4 BEGIN SELECT RAISE(ABORT, 'test rollback'); END`).Error; err != nil {
		t.Fatal(err)
	}
	failed := registrationRequest(r, http.MethodPut, path, `{"acls":[{"user_id":4}]}`)
	if failed.Code != http.StatusInternalServerError || changed != 1 {
		t.Fatalf("failed PUT HTTP %d changes %d: %s", failed.Code, changed, failed.Body)
	}
	var count int64
	if err := db.Model(&models.ChannelACL{}).Where("server_id = 1").Count(&count).Error; err != nil || count != 3 {
		t.Fatalf("failed PUT changed old ACL (%d): %v", count, err)
	}
	mustPut(`{"groups":[],"acls":[]}`)
	for _, id := range []int32{4, 5} {
		row, err := store.Create(context.Background(), models.RegisteredUser{Name: fmt.Sprintf("after-%d", id)})
		if err != nil || row.UserID != id {
			t.Fatalf("allocation after ACL replacement ID %d error %v; want %d", row.UserID, err, id)
		}
	}
}
