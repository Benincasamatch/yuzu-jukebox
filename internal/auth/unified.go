package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const defaultUnifiedCookieName = "yuna_unified_auth"

var ErrUnifiedSession = errors.New("unified authentication session is invalid")

// UnifiedAuthClaims is the identity asserted by the local 102 authentication
// service after it has verified its signed, HttpOnly cross-subdomain cookie.
type UnifiedAuthClaims struct {
	Subject         string
	Username        string
	IsAdmin         bool
	PermissionLevel int
}

// UnifiedAuthValidator delegates cookie validation to the existing 102
// authentication service. Yuzu never parses or shares the gateway signing key.
type UnifiedAuthValidator struct {
	verifyURL  string
	loginURL   string
	cookieName string
	hc         *http.Client
}

func NewUnifiedAuthValidator(verifyURL, loginURL, cookieName string) *UnifiedAuthValidator {
	if strings.TrimSpace(cookieName) == "" {
		cookieName = defaultUnifiedCookieName
	}
	return &UnifiedAuthValidator{
		verifyURL:  strings.TrimSpace(verifyURL),
		loginURL:   strings.TrimSpace(loginURL),
		cookieName: strings.TrimSpace(cookieName),
		hc: &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (v *UnifiedAuthValidator) CookieName() string { return v.cookieName }
func (v *UnifiedAuthValidator) LoginURL() string   { return v.loginURL }

// Validate asks the local gateway to validate one cookie and returns its
// authenticated account snapshot. Redirects are deliberately not followed so
// the cookie can never be forwarded away from the configured verifier.
func (v *UnifiedAuthValidator) Validate(ctx context.Context, cookieValue string) (UnifiedAuthClaims, error) {
	if strings.TrimSpace(cookieValue) == "" {
		return UnifiedAuthClaims{}, ErrUnifiedSession
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.verifyURL, nil)
	if err != nil {
		return UnifiedAuthClaims{}, fmt.Errorf("unified auth request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.AddCookie(&http.Cookie{Name: v.cookieName, Value: cookieValue})
	resp, err := v.hc.Do(req)
	if err != nil {
		return UnifiedAuthClaims{}, fmt.Errorf("unified auth request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return UnifiedAuthClaims{}, ErrUnifiedSession
	}
	if resp.StatusCode != http.StatusOK {
		return UnifiedAuthClaims{}, fmt.Errorf("unified auth verifier: %s", resp.Status)
	}

	var body struct {
		User struct {
			ID              any    `json:"id"`
			Username        string `json:"username"`
			IsAdmin         bool   `json:"is_admin"`
			PermissionLevel int    `json:"permission_level"`
		} `json:"user"`
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 64<<10))
	decoder.UseNumber()
	if err := decoder.Decode(&body); err != nil {
		return UnifiedAuthClaims{}, fmt.Errorf("unified auth response: %w", err)
	}
	var subject string
	switch id := body.User.ID.(type) {
	case string:
		subject = strings.TrimSpace(id)
	case json.Number:
		subject = string(id)
	}
	username := strings.TrimSpace(body.User.Username)
	if subject == "" || username == "" || len(subject) > 128 || len(username) > 256 {
		return UnifiedAuthClaims{}, fmt.Errorf("%w: incomplete profile", ErrUnifiedSession)
	}
	return UnifiedAuthClaims{
		Subject: subject, Username: username, IsAdmin: body.User.IsAdmin,
		PermissionLevel: body.User.PermissionLevel,
	}, nil
}

// UnifiedRoles maps the trusted account snapshot to Yuzu roles. Local admins
// keep every administrative role; permission level 1 is deliberately narrower
// and receives only media_admin so it can import and manage playlists/media
// without gaining Room or system control-plane administration.
func UnifiedRoles(claims UnifiedAuthClaims) []string {
	roles := []string{RoleListener, RoleRequester}
	if claims.IsAdmin {
		return append(roles, RoleRoomAdmin, RoleMediaAdmin, RoleSysAdmin)
	}
	if claims.PermissionLevel == 1 {
		roles = append(roles, RoleMediaAdmin)
	}
	return roles
}

// UnifiedIdentity builds a stable Yuzu Principal from a 102 local account.
func UnifiedIdentity(claims UnifiedAuthClaims, roles []string) Identity {
	sum := sha256.Sum256([]byte("102-unified:" + claims.Subject))
	return Identity{
		ID:    "u102_" + hex.EncodeToString(sum[:])[:12],
		Name:  claims.Username,
		Kind:  "unified",
		Roles: roles,
	}
}
