package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/dchote/go-mumble-server/internal/acl"
	"github.com/dchote/go-mumble-server/internal/channel"
	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/go-chi/chi/v5"
)

func TestACLRESTInheritPresenceAndRootSeed(t *testing.T) {
	db := registrationHandlerDB(t)
	channel.NewManager(db, 1)
	if err := acl.EnsureDefaultRootACLs(db, 1); err != nil {
		t.Fatal(err)
	}
	h := NewACLHandler(db, nil)
	r := chi.NewRouter()
	r.Get("/servers/{id}/channels/{channelId}/acl", h.Get)
	r.Put("/servers/{id}/channels/{channelId}/acl", h.Put)
	const root = "/servers/1/channels/0/acl"
	var view ACLResponse
	read := func() {
		t.Helper()
		w := registrationRequest(r, http.MethodGet, root, "")
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &view) != nil {
			t.Fatalf("root ACL response: HTTP %d %s", w.Code, w.Body)
		}
	}
	read()
	if !view.InheritACLs || len(view.ACLs) == 0 {
		t.Fatalf("initial ACL %+v", view)
	}
	for _, body := range []string{`{"inherit_acls":false,"groups":[],"acls":[]}`, `{"groups":[],"acls":[]}`} {
		if w := registrationRequest(r, http.MethodPut, root, body); w.Code != http.StatusNoContent {
			t.Fatalf("PUT HTTP %d: %s", w.Code, w.Body)
		}
		read()
		if view.InheritACLs || len(view.ACLs)+len(view.Groups) != 0 {
			t.Fatalf("updated view changed presence or was not empty: %+v", view)
		}
	}
	if err := acl.EnsureDefaultRootACLs(db, 1); err != nil {
		t.Fatal(err)
	}
	read()
	if len(view.ACLs)+len(view.Groups) != 0 || view.InheritACLs {
		t.Fatalf("explicitly empty ACL was reseeded: %+v", view)
	}
	if w := registrationRequest(r, http.MethodPut, "/servers/1/channels/42/acl", `{}`); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "channel_not_found") {
		t.Fatalf("missing channel response: HTTP %d %s", w.Code, w.Body)
	}
}

func TestACLRESTRejectsLegacyTemporaryRow(t *testing.T) {
	db := registrationHandlerDB(t)
	if err := db.Create(&models.Channel{ID: 90, ServerID: 1, Name: "old temporary", IsTemporary: true}).Error; err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Put("/servers/{id}/channels/{channelId}/acl", NewACLHandler(db, nil).Put)
	w := registrationRequest(r, http.MethodPut, "/servers/1/channels/90/acl", `{"inherit_acls":false,"acls":[{"group_name":"all"}]}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "temporary_channel_acl_readonly") {
		t.Fatalf("temporary write response: HTTP %d %s", w.Code, w.Body)
	}
	var rows int64
	if err := db.Model(&models.ChannelACL{}).Where("channel_id = 90").Count(&rows).Error; err != nil || rows != 0 {
		t.Fatalf("temporary write persisted ACL: rows=%d err=%v", rows, err)
	}
}
