package httpapi

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/youwenqwq/yuzu-jukebox/internal/auth"
)

const browserCallbackPath = "/api/v1/auth/browser/callback"

type browserAuthEntry struct {
	challenge, state, csrf string
	expires                time.Time
	identity               auth.Identity
}

// Pending logins are short-lived and process-local; restarting requires retrying.
// Codes are stored by digest, bounded, consumed atomically, and PKCE-bound.
type browserAuthStore struct {
	sync.Mutex
	publicURL string
	flows     map[string]browserAuthEntry
	codes     map[[32]byte]browserAuthEntry
}

func (s *Server) ConfigureBrowserAuth(publicURL string) error {
	if publicURL == "" {
		return nil
	}
	u, err := url.Parse(publicURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return errors.New("unified_auth.public_url must be an HTTPS origin")
	}
	s.browserAuth.publicURL = strings.TrimRight(publicURL, "/")
	s.browserAuth.flows = make(map[string]browserAuthEntry)
	s.browserAuth.codes = make(map[[32]byte]browserAuthEntry)
	return nil
}

func browserRandom() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func browserToken(value string) bool {
	b, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil && len(b) == 32 && base64.RawURLEncoding.EncodeToString(b) == value
}

func (s *Server) browserReady(w http.ResponseWriter) bool {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if s.unified == nil || s.browserAuth.publicURL == "" {
		writeErr(w, http.StatusNotFound, "not_found", "browser login not enabled")
		return false
	}
	return true
}

func (s *browserAuthStore) prune(now time.Time) {
	for k, v := range s.flows {
		if !now.Before(v.expires) {
			delete(s.flows, k)
		}
	}
	for k, v := range s.codes {
		if !now.Before(v.expires) {
			delete(s.codes, k)
		}
	}
}

func (s *Server) browserAuthStart(w http.ResponseWriter, r *http.Request) {
	if !s.browserReady(w) {
		return
	}
	q := r.URL.Query()
	challenge, state, provider := q.Get("code_challenge"), q.Get("state"), q.Get("provider")
	if !browserToken(challenge) || !browserToken(state) || (provider != "sso" && provider != "local") {
		writeErr(w, 400, "bad_request", "invalid browser login request")
		return
	}
	flow, csrf := browserRandom(), browserRandom()
	now := time.Now()
	s.browserAuth.Lock()
	s.browserAuth.prune(now)
	if len(s.browserAuth.flows)+len(s.browserAuth.codes) >= 1000 {
		s.browserAuth.Unlock()
		writeErr(w, 429, "rate_limited", "too many pending logins")
		return
	}
	s.browserAuth.flows[flow] = browserAuthEntry{challenge: challenge, state: state, csrf: csrf, expires: now.Add(10 * time.Minute)}
	s.browserAuth.Unlock()
	// The gateway only redirects to its HTTPS domain family, never to an app scheme.
	login, err := url.Parse(s.unified.LoginURL())
	if err != nil || login.Scheme != "https" || login.Host == "" {
		writeErr(w, 500, "internal", "invalid gateway URL")
		return
	}
	if provider == "sso" {
		login.Path = strings.TrimRight(login.Path, "/") + "/zitadel"
	}
	params := login.Query()
	params.Set("next", s.browserAuth.publicURL+browserCallbackPath+"?flow="+flow)
	login.RawQuery = params.Encode()
	http.SetCookie(w, &http.Cookie{Name: "yuzu_browser_" + flow, Value: csrf,
		Path: browserCallbackPath, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 600})
	http.Redirect(w, r, login.String(), http.StatusFound)
}

var browserConfirmPage = template.Must(template.New("confirm").Parse(`<!doctype html><html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>登录 Yuzu Jukebox</title><body style="background:#121212;color:#eee;font:18px sans-serif;padding:32px"><h1>返回 App 完成登录</h1><p>即将以 {{.Name}} 登录 Yuzu Jukebox App。</p><p>仅在你刚刚从 App 发起登录时继续。</p><form method="post" action="/api/v1/auth/browser/callback"><input type="hidden" name="flow" value="{{.Flow}}"><input type="hidden" name="csrf" value="{{.CSRF}}"><button style="font:inherit;padding:12px 24px">确认并返回 App</button></form></body></html>`))

var browserReturnPage = template.Must(template.New("return").Parse(`<!doctype html><html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>返回 Yuzu Jukebox</title><body style="background:#121212;color:#eee;font:18px sans-serif;padding:32px"><h1>认证已完成</h1><p><a style="color:#e8bc36" href="{{.}}">打开 App 完成登录</a></p><p>此链接两分钟内有效，只能使用一次。</p></body></html>`))

func (s *Server) browserAuthCallback(w http.ResponseWriter, r *http.Request) {
	if !s.browserReady(w) {
		return
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		writeErr(w, 400, "bad_request", "invalid callback")
		return
	}
	flow := r.Form.Get("flow")
	s.browserAuth.Lock()
	entry, ok := s.browserAuth.flows[flow]
	s.browserAuth.Unlock()
	if !ok || !time.Now().Before(entry.expires) {
		writeErr(w, 400, "bad_request", "login expired; retry from App")
		return
	}
	csrf, err := r.Cookie("yuzu_browser_" + flow)
	if err != nil || subtle.ConstantTimeCompare([]byte(csrf.Value), []byte(entry.csrf)) != 1 ||
		(r.Method == http.MethodPost && subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(entry.csrf)) != 1) {
		writeErr(w, 403, "forbidden", "login browser does not match")
		return
	}
	cookie, err := r.Cookie(s.unified.CookieName())
	if err != nil {
		writeErr(w, 401, "unauthorized", "gateway login required")
		return
	}
	claims, err := s.unified.Validate(r.Context(), cookie.Value)
	if err != nil {
		status, code := 502, "upstream_unavailable"
		if errors.Is(err, auth.ErrUnifiedSession) {
			status, code = 401, "unauthorized"
		}
		writeErr(w, status, code, "gateway verification failed")
		return
	}
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = browserConfirmPage.Execute(w, map[string]string{"Name": claims.Username, "Flow": flow, "CSRF": entry.csrf})
		return
	}
	entry.identity = auth.UnifiedIdentity(claims, auth.UnifiedRoles(claims))
	entry.expires = time.Now().Add(2 * time.Minute)
	code := browserRandom()
	s.browserAuth.Lock()
	_, ok = s.browserAuth.flows[flow]
	if ok {
		delete(s.browserAuth.flows, flow)
		s.browserAuth.codes[sha256.Sum256([]byte(code))] = entry
	}
	s.browserAuth.Unlock()
	if !ok {
		writeErr(w, 400, "bad_request", "login already completed")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "yuzu_browser_" + flow, Path: browserCallbackPath, Secure: true, HttpOnly: true, MaxAge: -1})
	callback := "yuzu-jukebox://login?" + url.Values{"code": {code}, "state": {entry.state}}.Encode()
	// Use a user-activated link: Android browsers can block automatic custom-scheme redirects.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = browserReturnPage.Execute(w, template.URL(callback)) // fixed scheme + encoded random values only
}

func (s *Server) browserAuthExchange(w http.ResponseWriter, r *http.Request) {
	if !s.browserReady(w) {
		return
	}
	var body struct {
		Code     string `json:"code"`
		Verifier string `json:"code_verifier"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&body) != nil || decoder.Decode(new(any)) != io.EOF || !browserToken(body.Code) || !browserToken(body.Verifier) {
		writeErr(w, 400, "bad_request", "invalid code exchange")
		return
	}
	hash := sha256.Sum256([]byte(body.Code))
	digest := sha256.Sum256([]byte(body.Verifier))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])
	s.browserAuth.Lock()
	entry, ok := s.browserAuth.codes[hash]
	valid := ok && time.Now().Before(entry.expires) && subtle.ConstantTimeCompare([]byte(challenge), []byte(entry.challenge)) == 1
	if valid {
		delete(s.browserAuth.codes, hash)
	}
	s.browserAuth.Unlock()
	if !valid {
		writeErr(w, 401, "unauthorized", "invalid or expired authorization code")
		return
	}
	token, err := s.authm.IssueAuthenticatedSession(entry.identity)
	if err != nil {
		writeErr(w, 500, "internal", "failed to issue session")
		return
	}
	auth.LogAdminGrant(entry.identity, "browser-auth", r.RemoteAddr)
	s.audit(r.Context(), entry.identity.ID, "auth.browser", "", nil)
	writeJSON(w, 200, map[string]any{"identity": entry.identity, "session_token": token})
}
