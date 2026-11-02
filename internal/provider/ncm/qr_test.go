package ncm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestQRLoginPollStates(t *testing.T) {
	for _, tc := range []struct {
		code int
		want string
	}{
		{QRStatusExpired, "expired"},
		{QRStatusWaiting, "waiting"},
		{QRStatusScanned, "scanned"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/login/qr/check" || r.URL.Query().Get("key") != "test-key" {
					t.Errorf("unexpected QR request: %s", r.URL)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": tc.code, "message": "QR state"})
			}))
			defer srv.Close()
			p, _ := testProviderWithStore(t, srv)
			status, message, err := p.QRLoginPoll(context.Background(), "test-key")
			if err != nil || status != tc.want || message != "QR state" {
				t.Fatalf("QRLoginPoll = %q, %q, %v", status, message, err)
			}
		})
	}
}

func TestQRLoginPollAuthorizedPersistsCookie(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login/qr/check" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": QRStatusOK, "cookie": "MUSIC_U=qr-test; Path=/"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"code": 200, "account": map[string]any{"id": 42},
			"profile": map[string]any{"userId": 42, "nickname": "QR test"},
		}})
	}))
	p, st := testProviderWithStore(t, srv)
	status, _, err := p.QRLoginPoll(context.Background(), "test-key")
	if err != nil || status != "ok" {
		t.Fatalf("QRLoginPoll = %q, %v", status, err)
	}
	if payload, err := st.GetCredential(context.Background(), "ncm"); err != nil || payload != "MUSIC_U=qr-test" {
		t.Fatalf("stored credential = %q, %v", payload, err)
	}
}

func TestQRLoginPollRejectsFailures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		httpCode int
		body     string
	}{
		{"unknown code", 200, `{"code":500}`},
		{"missing cookie", 200, `{"code":803}`},
		{"invalid json", 200, `not-json`},
		{"http error", 502, `{"code":801}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.httpCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			p, _ := testProviderWithStore(t, srv)
			if _, _, err := p.QRLoginPoll(context.Background(), "test-key"); err == nil {
				t.Fatal("expected QR error")
			}
		})
	}
}
