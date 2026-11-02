package httpapi

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/youwenqwq/yuzu-jukebox/internal/auth"
)

func TestBrowserAuthFlow(t *testing.T) {
	verifier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("gateway")
		if err != nil || cookie.Value != "valid" {
			w.WriteHeader(401)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{
			"id": 5, "username": "alice", "name": "Alice", "is_admin": false, "permission_level": 1,
		}})
	}))
	defer verifier.Close()
	s := &Server{authm: auth.NewManager("", nil), unified: auth.NewUnifiedAuthValidator(verifier.URL, "https://102.yuna.team/UnifiedAuth/", "gateway")}
	if err := s.ConfigureBrowserAuth("https://music.102.yuna.team"); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	pkce := browserRandom()
	digest := sha256.Sum256([]byte(pkce))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])
	state := browserRandom()
	start := func(provider string) (*httptest.ResponseRecorder, string, *http.Cookie) {
		r := httptest.NewRequest("GET", "/api/v1/auth/browser/start?"+url.Values{"provider": {provider}, "state": {state}, "code_challenge": {challenge}}.Encode(), nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 302 {
			t.Fatalf("start: %d %s", w.Code, w.Body.String())
		}
		u, _ := url.Parse(w.Header().Get("Location"))
		callback, _ := url.Parse(u.Query().Get("next"))
		if callback.Host != "music.102.yuna.team" {
			t.Fatalf("callback host: %s", callback)
		}
		if provider == "sso" && u.Path != "/UnifiedAuth/zitadel" {
			t.Fatalf("sso entry: %s", u)
		}
		return w, callback.Query().Get("flow"), w.Result().Cookies()[0]
	}
	_, flow, csrf := start("local")
	callback := func(method, flow string, cookie, gateway bool, csrfValue string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/v1/auth/browser/callback?flow="+flow, strings.NewReader(url.Values{"csrf": {csrfValue}}.Encode()))
		if method == "POST" {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if cookie {
			r.AddCookie(csrf)
		}
		if gateway {
			r.AddCookie(&http.Cookie{Name: "gateway", Value: "valid"})
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := callback("GET", flow, false, true, ""); w.Code != 403 {
		t.Fatalf("missing browser cookie: %d", w.Code)
	}
	if w := callback("GET", flow, true, false, ""); w.Code != 401 {
		t.Fatalf("missing auth cookie: %d", w.Code)
	}
	if w := callback("GET", flow, true, true, ""); w.Code != 200 ||
		!strings.Contains(w.Body.String(), "alice") || strings.Contains(w.Body.String(), "Alice") {
		t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
	}
	if w := callback("POST", flow, true, true, "wrong"); w.Code != 403 {
		t.Fatalf("csrf: %d", w.Code)
	}
	w := callback("POST", flow, true, true, csrf.Value)
	if w.Code != 200 || strings.Contains(w.Body.String(), "session_token") {
		t.Fatalf("return: %d %s", w.Code, w.Body.String())
	}
	code := regexp.MustCompile(`code=([A-Za-z0-9_-]+)`).FindStringSubmatch(w.Body.String())[1]
	if w := callback("POST", flow, true, true, csrf.Value); w.Code != 400 {
		t.Fatalf("callback replay: %d", w.Code)
	}
	exchange := func(code, verifier string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"code": code, "code_verifier": verifier})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/auth/browser/exchange", strings.NewReader(string(body))))
		return w
	}
	if w := exchange(code, browserRandom()); w.Code != 401 {
		t.Fatalf("wrong PKCE: %d", w.Code)
	}
	var success atomic.Int32
	successBody := make(chan []byte, 1)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result := exchange(code, pkce)
			if result.Code == 200 {
				success.Add(1)
				successBody <- result.Body.Bytes()
			}
		}()
	}
	wg.Wait()
	if success.Load() != 1 {
		t.Fatalf("concurrent redemption successes: %d", success.Load())
	}
	var issued struct {
		Identity auth.Identity `json:"identity"`
		Token    string        `json:"session_token"`
	}
	if err := json.Unmarshal(<-successBody, &issued); err != nil {
		t.Fatal(err)
	}
	if id, err := s.authm.Session(issued.Token); err != nil || id.ID != issued.Identity.ID ||
		id.Name != "alice" || issued.Identity.Name != "alice" || id.Kind != "unified" ||
		id.HasRole(auth.RoleRoomAdmin) || !id.HasRole(auth.RoleMediaAdmin) || id.HasRole(auth.RoleSysAdmin) {
		t.Fatalf("issued session: %#v, %v", id, err)
	}
	if w := exchange(code, pkce); w.Code != 401 {
		t.Fatalf("exchange replay: %d", w.Code)
	}
	expiredCode := browserRandom()
	s.browserAuth.codes[sha256.Sum256([]byte(expiredCode))] = browserAuthEntry{challenge: challenge, expires: time.Now().Add(-time.Second)}
	if w := exchange(expiredCode, pkce); w.Code != 401 {
		t.Fatalf("expired code: %d", w.Code)
	}
	_, flow, csrf = start("sso")
	s.browserAuth.Lock()
	entry := s.browserAuth.flows[flow]
	entry.expires = time.Now().Add(-time.Second)
	s.browserAuth.flows[flow] = entry
	s.browserAuth.Unlock()
	if w := callback("GET", flow, true, true, ""); w.Code != 400 {
		t.Fatalf("expired flow: %d", w.Code)
	}
}

func TestBrowserAuthValidation(t *testing.T) {
	s := &Server{}
	for _, origin := range []string{"http://music.example", "https://a:b@music.example", "https://music.example/path", "https://music.example?foo=1"} {
		if s.ConfigureBrowserAuth(origin) == nil {
			t.Fatalf("accepted origin %s", origin)
		}
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/auth/browser/start", nil))
	if w.Code != 404 {
		t.Fatalf("disabled: %d", w.Code)
	}
}
