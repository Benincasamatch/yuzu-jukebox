package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUnifiedAuthValidator(t *testing.T) {
	verifier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("gateway")
		if err != nil || cookie.Value != "signed-session" {
			http.Error(w, "missing cookie", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"user":{"id":7,"username":"alice","name":"Alice","is_admin":true,"permission_level":1}}`))
	}))
	defer verifier.Close()

	v := NewUnifiedAuthValidator(verifier.URL, "https://102.yuna.team/UnifiedAuth/", "gateway")
	claims, err := v.Validate(context.Background(), "signed-session")
	if err != nil {
		t.Fatal(err)
	}
	if claims.Subject != "7" || claims.Username != "alice" ||
		!claims.IsAdmin || claims.PermissionLevel != 1 {
		t.Fatalf("claims = %#v", claims)
	}
	identity := UnifiedIdentity(claims, []string{RoleListener, RoleRequester, RoleRoomAdmin})
	if identity.Kind != "unified" || identity.Name != "alice" || identity.ID == "" || !identity.HasRole(RoleRoomAdmin) {
		t.Fatalf("identity = %#v", identity)
	}
}

func TestUnifiedAuthValidatorRequiresDatabaseUsername(t *testing.T) {
	verifier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"user":{"id":7,"username":" ","name":"Alice"}}`))
	}))
	defer verifier.Close()

	v := NewUnifiedAuthValidator(verifier.URL, "", "gateway")
	if _, err := v.Validate(context.Background(), "signed-session"); !errors.Is(err, ErrUnifiedSession) {
		t.Fatalf("missing username error = %v", err)
	}
}

func TestUnifiedRoles(t *testing.T) {
	tests := []struct {
		name   string
		claims UnifiedAuthClaims
		want   []string
	}{
		{
			name:   "regular",
			claims: UnifiedAuthClaims{PermissionLevel: 2},
			want:   []string{RoleListener, RoleRequester},
		},
		{
			name:   "permission level one",
			claims: UnifiedAuthClaims{PermissionLevel: 1},
			want:   []string{RoleListener, RoleRequester, RoleMediaAdmin},
		},
		{
			name:   "local admin",
			claims: UnifiedAuthClaims{IsAdmin: true},
			want:   []string{RoleListener, RoleRequester, RoleRoomAdmin, RoleMediaAdmin, RoleSysAdmin},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := UnifiedRoles(test.claims)
			if len(got) != len(test.want) {
				t.Fatalf("roles = %v, want %v", got, test.want)
			}
			for i := range test.want {
				if got[i] != test.want[i] {
					t.Fatalf("roles = %v, want %v", got, test.want)
				}
			}
		})
	}
}

func TestUnifiedAuthValidatorRejectsMissingOrExpiredSession(t *testing.T) {
	verifier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired", http.StatusUnauthorized)
	}))
	defer verifier.Close()

	v := NewUnifiedAuthValidator(verifier.URL, "", "")
	if _, err := v.Validate(context.Background(), ""); !errors.Is(err, ErrUnifiedSession) {
		t.Fatalf("missing cookie error = %v", err)
	}
	if _, err := v.Validate(context.Background(), "expired"); !errors.Is(err, ErrUnifiedSession) {
		t.Fatalf("expired cookie error = %v", err)
	}
}
