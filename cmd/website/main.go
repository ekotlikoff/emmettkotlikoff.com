package main

import (
	"bytes"
	"crypto/tls"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ekotlikoff/gochess/pkg/chessserver"
	"github.com/ekotlikoff/gofit/pkg/fitserver"
	"github.com/ekotlikoff/gopoker/pkg/pokerserver"
)

//go:generate bash ./../../bin/get_version.sh
//go:embed version.txt
var version string
var env string = os.Getenv("ENV")

const (
	maxRequestBodyBytes     = 1 << 20 // 1 MiB
	maxAuthRequestBodyBytes = 4096    // 4 KiB
	canonicalProdHost       = "emmettkotlikoff.com"

	rootCSP = "default-src 'self'; " +
		"style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data:; " +
		"frame-src 'self' https://player.vimeo.com; " +
		"frame-ancestors 'self'; " +
		"base-uri 'self'; " +
		"form-action 'self'; " +
		"object-src 'none'"

	appCSP = "default-src 'self'; " +
		"script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval' https://cdn.jsdelivr.net; " +
		"style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data: https://images.chesscomfiles.com; " +
		"connect-src 'self' ws: wss:; " +
		"frame-ancestors 'self'; " +
		"base-uri 'self'; " +
		"form-action 'self'; " +
		"object-src 'none'"
)

var validFitUsername = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

type Configuration struct {
	Quiet        bool
	TLS          bool
	RedirectHTTP bool
	CertFile     string
	KeyFile      string
}

var (
	//go:embed local.json
	localConfig []byte
	//go:embed prod.json
	prodConfig []byte
	//go:embed static
	webStaticFS embed.FS
)

func main() {
	config, err := loadConfig(env)
	if err != nil {
		log.Fatalf("failed to load configuration: %v", err)
	}
	if os.Getenv("REDIRECT_HTTP") == "true" {
		config.RedirectHTTP = true
	}
	if config.Quiet {
		log.SetOutput(io.Discard)
	}
	go chessserver.RunServer()
	go fitserver.RunServer()
	go pokerserver.RunServer()

	chessGatewayURL, err := url.Parse("http://127.0.0.1:" + strconv.Itoa(8000))
	if err != nil {
		log.Fatalf("invalid chess gateway URL: %v", err)
	}
	fitGatewayURL, err := url.Parse("http://127.0.0.1:" + strconv.Itoa(8003))
	if err != nil {
		log.Fatalf("invalid fit gateway URL: %v", err)
	}
	pokerGatewayURL, err := url.Parse("http://127.0.0.1:" + strconv.Itoa(8005))
	if err != nil {
		log.Fatalf("invalid poker gateway URL: %v", err)
	}

	staticFS, err := fs.Sub(webStaticFS, "static")
	if err != nil {
		log.Fatalf("failed to load static filesystem: %v", err)
	}

	handler := newRouter(staticFS, chessGatewayURL, fitGatewayURL, pokerGatewayURL, config.TLS)

	if config.TLS {
		if config.RedirectHTTP {
			go serveHTTPRedirect()
		}
		server := &http.Server{
			Addr:              ":" + strconv.Itoa(443),
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       60 * time.Second,
			MaxHeaderBytes:    1 << 20,
			TLSConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
		}
		err = server.ListenAndServeTLS(config.CertFile, config.KeyFile)
	} else {
		port := 80
		if raw := os.Getenv("HTTP_PORT"); raw != "" {
			if p, parseErr := strconv.Atoi(raw); parseErr == nil && p > 0 && p <= 65535 {
				port = p
			}
		}
		server := &http.Server{
			Addr:              ":" + strconv.Itoa(port),
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       60 * time.Second,
			MaxHeaderBytes:    1 << 20,
		}
		err = server.ListenAndServe()
	}
	if err != nil {
		log.Fatal(err)
	}
}

func newRouter(staticFS fs.FS, chessTarget, fitTarget, pokerTarget *url.URL, tlsEnabled bool) http.Handler {
	chessGatewayProxy := newReverseProxy(chessTarget, tlsEnabled)
	fitGatewayProxy := newReverseProxy(fitTarget, tlsEnabled)
	pokerGatewayProxy := newReverseProxy(pokerTarget, tlsEnabled)

	mux := http.NewServeMux()
	mux.Handle("/", securityHeadersMiddleware(tlsEnabled, rootCSP, http.FileServer(http.FS(staticFS))))
	mux.Handle("/info", securityHeadersMiddleware(tlsEnabled, rootCSP, http.HandlerFunc(handleInfo)))
	mux.Handle("/chess/", securityHeadersMiddleware(tlsEnabled, appCSP,
		blockInternalPathsMiddleware("/chess", maxBodyMiddleware(chessGatewayProxy))))
	mux.Handle("/fit/", securityHeadersMiddleware(tlsEnabled, appCSP,
		blockInternalPathsMiddleware("/fit", fitAuthValidationMiddleware(maxBodyMiddleware(fitGatewayProxy)))))
	mux.Handle("/poker/", securityHeadersMiddleware(tlsEnabled, appCSP,
		blockInternalPathsMiddleware("/poker", maxBodyMiddleware(pokerGatewayProxy))))
	return mux
}

func newReverseProxy(target *url.URL, tlsEnabled bool) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			// Rewrite automatically strips untrusted inbound X-Forwarded-* headers
			// before SetXForwarded populates them from the direct peer.
			// Preserve the inbound Host so upstream same-origin checks (e.g. WebSocket) match.
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
		},
		ModifyResponse: func(res *http.Response) error {
			hardenResponseCookies(res, tlsEnabled)
			return nil
		},
	}
}

func hardenResponseCookies(res *http.Response, tlsEnabled bool) {
	rawCookies := res.Header.Values("Set-Cookie")
	if len(rawCookies) == 0 {
		return
	}
	parsed := (&http.Response{Header: http.Header{"Set-Cookie": rawCookies}}).Cookies()
	res.Header.Del("Set-Cookie")
	for _, c := range parsed {
		c.HttpOnly = true
		if c.SameSite == 0 || c.SameSite == http.SameSiteDefaultMode {
			c.SameSite = http.SameSiteLaxMode
		}
		if tlsEnabled {
			c.Secure = true
		}
		res.Header.Add("Set-Cookie", c.String())
	}
}

func securityHeadersMiddleware(tlsEnabled bool, csp string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if csp != "" {
			h.Set("Content-Security-Policy", csp)
		}
		if tlsEnabled {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

func blockInternalPathsMiddleware(basePath string, next http.Handler) http.Handler {
	metricsPath := basePath + "/metrics"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cleaned := path.Clean(r.URL.Path)
		if cleaned == metricsPath || strings.HasPrefix(cleaned, metricsPath+"/") {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// fitAuthValidationMiddleware mitigates path traversal in gofit's file-backed
// auth store by enforcing a strict username allowlist before proxying.
func fitAuthValidationMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cleaned := path.Clean(r.URL.Path)
		if r.Method == http.MethodPost && (cleaned == "/fit/register" || cleaned == "/fit/session") {
			r.Body = http.MaxBytesReader(w, r.Body, maxAuthRequestBodyBytes)
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "invalid request body", http.StatusBadRequest)
				return
			}
			var payload struct {
				Username string `json:"username"`
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				http.Error(w, "invalid JSON payload", http.StatusBadRequest)
				return
			}
			if !validFitUsername.MatchString(payload.Username) {
				http.Error(w, "invalid username", http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
		}
		next.ServeHTTP(w, r)
	})
}

func maxBodyMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") && r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

func serveHTTPRedirect() {
	redirectServer := &http.Server{
		Addr:              ":" + strconv.Itoa(80),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    1 << 16,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			target := &url.URL{
				Scheme:   "https",
				Host:     canonicalProdHost,
				Path:     r.URL.Path,
				RawQuery: r.URL.RawQuery,
			}
			http.Redirect(w, r, target.String(), http.StatusPermanentRedirect)
		}),
	}
	if err := redirectServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Printf("HTTP redirect server stopped: %v", err)
	}
}

func handleInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if _, err := w.Write([]byte(version)); err != nil {
		log.Printf("handleInfo write error: %v", err)
	}
}

func loadConfig(environment string) (Configuration, error) {
	configuration := Configuration{}
	config := localConfig
	if environment == "prod" {
		config = prodConfig
	}
	if err := json.Unmarshal(config, &configuration); err != nil {
		return Configuration{}, fmt.Errorf("unmarshal %q config: %w", environment, err)
	}
	return configuration, nil
}

