package rest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dchote/go-mumble-server/internal/config"
	"github.com/dchote/go-mumble-server/internal/database"
	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/dchote/go-mumble-server/internal/handler"
	"github.com/dchote/go-mumble-server/internal/httputil"
	"github.com/dchote/go-mumble-server/internal/mumble"
)

func TestManagedChannelEndpointsUseLiveTemporaryTree(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "channel-http.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	cfg := &config.Config{JWTIssuer: "voice", JWTAudience: "voice-api", JWTExpiryDays: 1}
	jwt := mustCreateAPIToken(t, db, cfg, "admin", models.RoleAdmin)
	core := mumble.NewServer(cfg, db, database.DefaultVirtualServerID, nil)
	temporary := core.ChanManager().Create(0, "Runtime", "old", 3, true, 5)
	if temporary == nil {
		t.Fatal("create runtime fixture")
	}
	r := RouterWithMumbleAndIdentity(db, cfg, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, CoreHooks{Channels: core, ACL: core})
	do := func(method, suffix, body string, want int, code string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/servers/1/channels"+suffix, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+jwt)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d, %s", method, suffix, w.Code, want, w.Body)
		}
		if code != "" {
			var envelope httputil.ErrorEnvelope
			if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || envelope.Code != code {
				t.Fatalf("want error %s, got %s (%v)", code, w.Body, err)
			}
		}
		return w
	}
	w := do(http.MethodGet, "", "", 200, "")
	var tree []handler.ChannelNode
	if err := json.Unmarshal(w.Body.Bytes(), &tree); err != nil || len(tree) != 1 || len(tree[0].Children) != 1 || !tree[0].Children[0].IsTemporary {
		t.Fatalf("runtime channel absent from REST tree: %s (%v)", w.Body, err)
	}
	suffix := fmt.Sprintf("/%d", temporary.ID)
	do(http.MethodPost, "", `{"name":"forbidden","is_temporary":true}`, 409, "temporary_channel_native_only")
	do(http.MethodPatch, suffix, `{"is_temporary":false,"name":"invalid"}`, 409, "channel_type_immutable")
	do(http.MethodPut, suffix+"/acl", `{"groups":[],"acls":[]}`, 409, "temporary_channel_acl_readonly")
	do(http.MethodPatch, suffix, `{"is_temporary":true,"description":"","position":0,"max_users":0}`, 204, "")
	ch, ok := core.ChanManager().GetChannel(temporary.ID)
	if !ok || ch.Name != temporary.Name || ch.Description != "" || ch.Position != 0 || ch.MaxUsers != 0 {
		t.Fatalf("zero metadata patch misapplied: %+v", ch)
	}
	do(http.MethodDelete, suffix, "", 204, "")
	if _, ok := core.ChanManager().GetChannel(temporary.ID); ok {
		t.Fatal("temporary node survived REST deletion")
	}
}
