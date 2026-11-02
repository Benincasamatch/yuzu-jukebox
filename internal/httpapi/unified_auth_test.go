package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/youwenqwq/yuzu-jukebox/internal/auth"
)

func TestUnifiedAuthMapsLocalAdminRoles(t *testing.T) {
	admin := true
	permissionLevel := 0
	verifierServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("gateway")
		if err != nil || cookie.Value != "valid" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{
			"id": 1, "username": "local-admin", "name": "Local Admin", "is_admin": admin,
			"permission_level": permissionLevel,
		}})
	}))
	defer verifierServer.Close()

	manager := auth.NewManager("", nil)
	s := &Server{
		authm: manager,
		unified: auth.NewUnifiedAuthValidator(
			verifierServer.URL, "https://102.yuna.team/UnifiedAuth/", "gateway",
		),
	}

	login := func() struct {
		Identity auth.Identity `json:"identity"`
		Token    string        `json:"session_token"`
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/unified", nil)
		req.AddCookie(&http.Cookie{Name: "gateway", Value: "valid"})
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var result struct {
			Identity auth.Identity `json:"identity"`
			Token    string        `json:"session_token"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}

	got := login()
	if got.Identity.Kind != "unified" || got.Identity.Name != "local-admin" ||
		!got.Identity.HasRole(auth.RoleRoomAdmin) ||
		!got.Identity.HasRole(auth.RoleMediaAdmin) || !got.Identity.HasRole(auth.RoleSysAdmin) {
		t.Fatalf("admin identity = %#v", got.Identity)
	}
	if current, err := manager.Session(got.Token); err != nil || current.ID != got.Identity.ID {
		t.Fatalf("issued session identity = %#v, err = %v", current, err)
	}

	admin = false
	permissionLevel = 1
	levelOne := login()
	if levelOne.Identity.ID != got.Identity.ID || levelOne.Identity.HasRole(auth.RoleRoomAdmin) ||
		!levelOne.Identity.HasRole(auth.RoleMediaAdmin) || levelOne.Identity.HasRole(auth.RoleSysAdmin) {
		t.Fatalf("level-one identity = %#v", levelOne.Identity)
	}

	permissionLevel = 2
	regular := login()
	if regular.Identity.ID != got.Identity.ID || regular.Identity.HasRole(auth.RoleRoomAdmin) ||
		regular.Identity.HasRole(auth.RoleMediaAdmin) || regular.Identity.HasRole(auth.RoleSysAdmin) {
		t.Fatalf("regular identity = %#v", regular.Identity)
	}
}

func TestUnifiedAuthConfigAndMissingCookie(t *testing.T) {
	s := &Server{
		authm: auth.NewManager("", nil),
		unified: auth.NewUnifiedAuthValidator(
			"http://127.0.0.1:1/auth/unified/me",
			"https://102.yuna.team/UnifiedAuth/",
			"gateway",
		),
	}

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/unified/config", nil))
	if rec.Code != http.StatusOK || !json.Valid(rec.Body.Bytes()) {
		t.Fatalf("config status = %d, body = %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/unified", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing cookie status = %d, body = %s", rec.Code, rec.Body.String())
	}
}
