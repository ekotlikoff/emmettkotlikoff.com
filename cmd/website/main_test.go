package main

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func newTestRouter(t *testing.T, tlsEnabled bool) (http.Handler, *httptest.Server, *httptest.Server) {
	t.Helper()
	chessBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chess/session" {
			http.SetCookie(w, &http.Cookie{
				Name:  "session_token",
				Value: "test-chess-token",
			})
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("X-Seen-Host", r.Host)
		w.Header().Set("X-Seen-XFF", r.Header.Get("X-Forwarded-For"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("chess-ok:" + r.URL.Path))
	}))
	fitBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fit/session" {
			http.SetCookie(w, &http.Cookie{
				Name:  "session_token",
				Value: "test-fit-token",
			})
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("fit-ok:" + r.URL.Path))
	}))

	chessURL, err := url.Parse(chessBackend.URL)
	if err != nil {
		t.Fatalf("parse chess URL: %v", err)
	}
	fitURL, err := url.Parse(fitBackend.URL)
	if err != nil {
		t.Fatalf("parse fit URL: %v", err)
	}
	staticFS, err := fs.Sub(webStaticFS, "static")
	if err != nil {
		t.Fatalf("sub static FS: %v", err)
	}
	return newRouter(staticFS, chessURL, fitURL, tlsEnabled), chessBackend, fitBackend
}

func TestSecurityHeaders(t *testing.T) {
	handler, chessSrv, fitSrv := newTestRouter(t, true)
	defer chessSrv.Close()
	defer fitSrv.Close()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	expectedHeaders := map[string]string{
		"X-Content-Type-Options":    "nosniff",
		"X-Frame-Options":           "SAMEORIGIN",
		"Referrer-Policy":           "strict-origin-when-cross-origin",
		"Strict-Transport-Security": "max-age=31536000; includeSubDomains",
	}
	for k, want := range expectedHeaders {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("header %s: want %q, got %q", k, want, got)
		}
	}
	if csp := rec.Header().Get("Content-Security-Policy"); csp == "" {
		t.Errorf("expected Content-Security-Policy header to be set")
	}
}

func TestMetricsEndpointsBlocked(t *testing.T) {
	handler, chessSrv, fitSrv := newTestRouter(t, true)
	defer chessSrv.Close()
	defer fitSrv.Close()

	for _, p := range []string{"/chess/metrics", "/chess/metrics/", "/fit/metrics", "/fit/metrics/"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("path %s: expected 404, got %d", p, rec.Code)
		}
	}
}

func TestFitAuthUsernameValidation(t *testing.T) {
	handler, chessSrv, fitSrv := newTestRouter(t, true)
	defer chessSrv.Close()
	defer fitSrv.Close()

	badPayloads := []string{
		`{"username":"../../bin/website","password":"secret"}`,
		`{"username":"../etc/passwd","password":"secret"}`,
		`{"username":"a/b","password":"secret"}`,
		`{"username":"a\\b","password":"secret"}`,
		`{"username":"","password":"secret"}`,
		`{"username":"user with spaces","password":"secret"}`,
		`not-json`,
	}
	for _, endpoint := range []string{"/fit/register", "/fit/session"} {
		for _, payload := range badPayloads {
			req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(payload))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s with %s: expected 400, got %d", endpoint, payload, rec.Code)
			}
		}

		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"username":"valid_user-1","password":"secret"}`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("%s with valid username: expected 200, got %d", endpoint, rec.Code)
		}
	}
}

func TestCookieHardeningAndXFFStripping(t *testing.T) {
	handler, chessSrv, fitSrv := newTestRouter(t, true)
	defer chessSrv.Close()
	defer fitSrv.Close()

	req := httptest.NewRequest(http.MethodPost, "/chess/session", strings.NewReader(`{"username":"alice"}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected 1 cookie, got %d", len(cookies))
	}
	c := cookies[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode {
		t.Errorf("cookie not hardened: HttpOnly=%v Secure=%v SameSite=%v", c.HttpOnly, c.Secure, c.SameSite)
	}

	// Verify spoofed X-Forwarded-For is stripped and Host is preserved
	req2 := httptest.NewRequest(http.MethodGet, "/chess/index.html", nil)
	req2.Host = "emmettkotlikoff.com"
	req2.RemoteAddr = "203.0.113.10:12345"
	req2.Header.Set("X-Forwarded-For", "1.2.3.4")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	if got := rec2.Header().Get("X-Seen-Host"); got != "emmettkotlikoff.com" {
		t.Errorf("expected preserved Host emmettkotlikoff.com, got %q", got)
	}
	if got := rec2.Header().Get("X-Seen-XFF"); got != "203.0.113.10" {
		t.Errorf("expected stripped XFF 203.0.113.10, got %q", got)
	}
}

func TestHandleInfoMethodRestriction(t *testing.T) {
	handler, chessSrv, fitSrv := newTestRouter(t, false)
	defer chessSrv.Close()
	defer fitSrv.Close()

	req := httptest.NewRequest(http.MethodPost, "/info", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405 for POST /info, got %d", rec.Code)
	}

	reqGet := httptest.NewRequest(http.MethodGet, "/info", nil)
	recGet := httptest.NewRecorder()
	handler.ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusOK {
		t.Errorf("expected 200 for GET /info, got %d", recGet.Code)
	}
	if ct := recGet.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("expected text/plain content type, got %q", ct)
	}
}

func TestLoadConfig(t *testing.T) {
	prodCfg, err := loadConfig("prod")
	if err != nil {
		t.Fatalf("loadConfig(prod) failed: %v", err)
	}
	if !prodCfg.TLS {
		t.Errorf("expected prod config to enable TLS")
	}

	localCfg, err := loadConfig("local")
	if err != nil {
		t.Fatalf("loadConfig(local) failed: %v", err)
	}
	if localCfg.TLS {
		t.Errorf("expected local config to disable TLS")
	}
}
