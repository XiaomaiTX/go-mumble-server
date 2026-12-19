package rest

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dchote/go-mumble-server/internal/auth"
	"github.com/dchote/go-mumble-server/internal/config"
	"github.com/dchote/go-mumble-server/internal/database"
	"github.com/dchote/go-mumble-server/internal/database/models"
	"github.com/dchote/go-mumble-server/internal/httputil"
	"github.com/dchote/go-mumble-server/internal/user"
	"github.com/dchote/go-mumble-server/pkg/mumble"
	"gorm.io/gorm"
)

func TestRouterRoleEnforcement(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "rest-security.sqlite")
	db, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql db: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	cfg := &config.Config{
		JWTIssuer:     "go-mumble-server",
		JWTAudience:   "go-mumble-server-api",
		JWTExpiryDays: 30,
	}

	adminToken := mustCreateAPIToken(t, db, cfg, "admin", models.RoleAdmin)
	userToken := mustCreateAPIToken(t, db, cfg, "readonly", models.RoleUser)
	if err := db.Create(&models.VirtualServer{ID: 2, Name: "historical", Port: 65500}).Error; err != nil {
		t.Fatal(err)
	}
	manager := user.NewManager(db, 10)
	if _, ok := manager.Add(mumble.User{Name: "online", Address: "192.0.2.3", CertHash: "private-identity"}); !ok {
		t.Fatal("add online user")
	}
	handler := RouterWithMumble(db, cfg, nil, &MumbleUserAdapter{Manager: manager}, nil, nil, nil, nil, nil, nil, nil)
	do := func(method, route, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1"+route, bytes.NewBufferString(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}
	check := func(rr *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		if rr.Code != status {
			t.Fatalf("expected %d, got %d (%s)", status, rr.Code, rr.Body)
		}
		if code != "" {
			var out httputil.ErrorEnvelope
			if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || out.Code != code {
				t.Fatalf("expected code %q, got %s (%v)", code, rr.Body, err)
			}
		}
	}

	// Reads must not resurrect or seed a server even when the router is used alone.
	rr := do("GET", "/servers", userToken, "")
	check(rr, 200, "")
	if strings.TrimSpace(rr.Body.String()) != "[]" {
		t.Fatalf("returned historical server or seeded a default: %s", rr.Body)
	}
	if err := database.EnsureDefaultVirtualServer(db, "Default", "127.0.0.1", 64738, 100, ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uint{1, 2} {
		if err := db.Create(&models.Channel{ServerID: id, Name: "Channel"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	rr = do("GET", "/servers", userToken, "")
	var list []models.VirtualServer
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || len(list) != 1 || list[0].ID != 1 {
		t.Fatalf("expected one active server: %s (%v)", rr.Body, err)
	}
	rr = do("GET", "/status", userToken, "")
	var counts struct{ Servers, Channels int }
	if err := json.Unmarshal(rr.Body.Bytes(), &counts); err != nil || counts.Servers != 1 || counts.Channels != 1 {
		t.Fatalf("expected active server and channel counts: %s (%v)", rr.Body, err)
	}
	rr = do("GET", "/servers/1/users", userToken, "")
	check(rr, 200, "")
	if !strings.Contains(rr.Body.String(), "online") || strings.Contains(rr.Body.String(), "192.0.2.3") || strings.Contains(rr.Body.String(), "certificate_hash") {
		t.Fatalf("unexpected readonly user list: %s", rr.Body)
	}
	rr = do("GET", "/servers/001/users", adminToken, "")
	check(rr, 200, "")
	if !strings.Contains(rr.Body.String(), "192.0.2.3") || !strings.Contains(rr.Body.String(), "private-identity") {
		t.Fatalf("admin lost access to online user details: %s", rr.Body)
	}

	for _, rt := range []struct {
		method, suffix string
		admin          bool
	}{
		{"GET", "", false}, {"GET", "/config", false}, {"GET", "/channels", false}, {"GET", "/users", false},
		{"PATCH", "", true}, {"DELETE", "", true}, {"PATCH", "/config", true},
		{"POST", "/channels", true}, {"PATCH", "/channels/1", true}, {"DELETE", "/channels/1", true},
		{"GET", "/channels/1/acl", true}, {"PUT", "/channels/1/acl", true},
		{"POST", "/users/1/kick", true}, {"POST", "/users/1/mute", true}, {"POST", "/users/1/ban", true},
		{"GET", "/bans", true}, {"POST", "/bans", true}, {"DELETE", "/bans/1", true},
		{"GET", "/registered-users", true}, {"POST", "/registered-users", true},
		{"PATCH", "/registered-users/1", true}, {"DELETE", "/registered-users/1", true},
	} {
		t.Run(rt.method+"_"+rt.suffix, func(t *testing.T) {
			for _, id := range []string{"2", "77", "4294967295"} {
				path := "/servers/" + id + rt.suffix
				check(do(rt.method, path, "", "invalid body"), 401, "")
				if rt.admin {
					check(do(rt.method, path, userToken, "invalid body"), 403, "")
				} else {
					check(do(rt.method, path, userToken, "invalid body"), 404, "server_not_found")
				}
				check(do(rt.method, path, adminToken, "invalid body"), 404, "server_not_found")
			}
			for _, id := range []string{"abc", "0", "-1", "+1", "4294967296"} {
				check(do(rt.method, "/servers/"+id+rt.suffix, adminToken, "invalid body"), 400, "invalid_server_id")
			}
		})
	}
	check(do("POST", "/servers", userToken, "{}"), 403, "")
	check(do("POST", "/servers", adminToken, "invalid body"), 409, "server_creation_disabled")
	check(do("DELETE", "/servers/1", adminToken, ""), 409, "default_server_protected")
	check(do("PATCH", "/servers/1", adminToken, `{"name":"Updated"}`), 200, "")
	var rows []models.VirtualServer
	if err := db.Unscoped().Order("id").Find(&rows).Error; err != nil || len(rows) != 2 || rows[0].DeletedAt.Valid || rows[0].Name != "Updated" || rows[1].Name != "historical" {
		t.Fatalf("database changed outside the active patch: %v, %v", rows, err)
	}
}

func mustCreateAPIToken(t *testing.T, db *gorm.DB, cfg *config.Config, username string, role models.Role) string {
	t.Helper()

	secret, err := auth.GenerateSecret()
	if err != nil {
		t.Fatalf("generate secret: %v", err)
	}
	u := models.User{
		Username:     username,
		PasswordHash: "unused",
		JWTSecret:    secret,
		Role:         role,
	}
	if err := db.Create(&u).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}

	token, err := auth.Sign(auth.Config{
		Issuer:     cfg.JWTIssuer,
		Audience:   cfg.JWTAudience,
		ExpiryDays: cfg.JWTExpiryDays,
	}, u.ID, u.Username, string(u.Role), u.TokenVersion, u.JWTSecret)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return token
}
