package main

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func newTestRouter(t *testing.T, tlsEnabled bool) http.Handler {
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
	t.Cleanup(chessBackend.Close)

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
	t.Cleanup(fitBackend.Close)

	pokerBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/poker/login" {
			http.SetCookie(w, &http.Cookie{
				Name:  "poker_session_token",
				Value: "test-poker-token",
			})
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("X-Seen-Host", r.Host)
		w.Header().Set("X-Seen-XFF", r.Header.Get("X-Forwarded-For"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("poker-ok:" + r.URL.Path))
	}))
	t.Cleanup(pokerBackend.Close)

	chessURL, err := url.Parse(chessBackend.URL)
	if err != nil {
		t.Fatalf("parse chess URL: %v", err)
	}
	fitURL, err := url.Parse(fitBackend.URL)
	if err != nil {
		t.Fatalf("parse fit URL: %v", err)
	}
	pokerURL, err := url.Parse(pokerBackend.URL)
	if err != nil {
		t.Fatalf("parse poker URL: %v", err)
	}
	staticFS, err := fs.Sub(webStaticFS, "static")
	if err != nil {
		t.Fatalf("sub static FS: %v", err)
	}
	return newRouter(staticFS, chessURL, fitURL, pokerURL, tlsEnabled)
}

func TestSecurityHeaders(t *testing.T) {
	handler := newTestRouter(t, true)

	for _, p := range []string{"/", "/poker.html"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("path %s: expected 200, got %d", p, rec.Code)
		}
		expectedHeaders := map[string]string{
			"X-Content-Type-Options":    "nosniff",
			"X-Frame-Options":           "SAMEORIGIN",
			"Referrer-Policy":           "strict-origin-when-cross-origin",
			"Strict-Transport-Security": "max-age=31536000; includeSubDomains",
		}
		for k, want := range expectedHeaders {
			if got := rec.Header().Get(k); got != want {
				t.Errorf("path %s header %s: want %q, got %q", p, k, want, got)
			}
		}
		if csp := rec.Header().Get("Content-Security-Policy"); csp == "" {
			t.Errorf("path %s: expected Content-Security-Policy header to be set", p)
		}
	}
}

func TestMetricsEndpointsBlocked(t *testing.T) {
	handler := newTestRouter(t, true)

	for _, p := range []string{"/chess/metrics", "/chess/metrics/", "/fit/metrics", "/fit/metrics/", "/poker/metrics", "/poker/metrics/"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("path %s: expected 404, got %d", p, rec.Code)
		}
	}
}

func TestFitAuthUsernameValidation(t *testing.T) {
	handler := newTestRouter(t, true)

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
	handler := newTestRouter(t, true)

	for _, endpoint := range []string{"/chess/session", "/poker/login"} {
		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"username":"alice"}`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		cookies := rec.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("%s: expected 1 cookie, got %d", endpoint, len(cookies))
		}
		c := cookies[0]
		if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode {
			t.Errorf("%s cookie not hardened: HttpOnly=%v Secure=%v SameSite=%v", endpoint, c.HttpOnly, c.Secure, c.SameSite)
		}
	}

	// Verify spoofed X-Forwarded-For is stripped and Host is preserved
	for _, p := range []string{"/chess/index.html", "/poker/index.html"} {
		req2 := httptest.NewRequest(http.MethodGet, p, nil)
		req2.Host = "emmettkotlikoff.com"
		req2.RemoteAddr = "203.0.113.10:12345"
		req2.Header.Set("X-Forwarded-For", "1.2.3.4")
		rec2 := httptest.NewRecorder()
		handler.ServeHTTP(rec2, req2)

		if got := rec2.Header().Get("X-Seen-Host"); got != "emmettkotlikoff.com" {
			t.Errorf("%s: expected preserved Host emmettkotlikoff.com, got %q", p, got)
		}
		if got := rec2.Header().Get("X-Seen-XFF"); got != "203.0.113.10" {
			t.Errorf("%s: expected stripped XFF 203.0.113.10, got %q", p, got)
		}
	}
}

func TestHandleInfoMethodRestriction(t *testing.T) {
	handler := newTestRouter(t, false)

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
