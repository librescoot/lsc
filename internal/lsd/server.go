// Package lsd implements the Librescoot Daemon web server: a small HTTP
// front end over the Redis interfaces the Librescoot services already expose.
//
// The daemon is deliberately boring: net/http, an embedded single-page UI and
// one Redis connection. It runs on the MDB and binds the usb0 management
// address (192.168.7.1), plus the WireGuard address when configured.
package lsd

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"librescoot/lsc/internal/redis"
	"librescoot/lsc/internal/schema"
)

//go:embed static
var staticFiles embed.FS

// Options configures the daemon.
type Options struct {
	Version     string
	DataDir     string
	Token       string
	SunshineURL string
	// Shell enables the command console. It only takes effect together with
	// Token: an unauthenticated root shell is never served.
	Shell bool
	// AllowedHosts are extra Host header names (without port) accepted besides
	// the listener addresses and loopback.
	AllowedHosts []string
}

// Server holds the daemon state.
type Server struct {
	version     string
	dataDir     string
	token       string
	sunshineURL string
	shell       bool
	hosts       map[string]bool
	shells      *shellRegistry
	pairingRun  func(context.Context, string) (pairingStatus, error)
	wgAddress   func(iface string) string

	mu       sync.RWMutex
	rdb      *redis.Client
	schema   *schema.Schema
	stopping bool

	hub        *hub
	doneCh     chan struct{}
	httpServer *http.Server
}

// New creates a Server. Redis is attached later via SetRedis.
func New(opts Options) (*Server, error) {
	if opts.DataDir == "" {
		opts.DataDir = "/data"
	}
	if opts.SunshineURL == "" {
		opts.SunshineURL = defaultSunshineURL
	}
	u, err := url.Parse(opts.SunshineURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid Sunshine URL %q", opts.SunshineURL)
	}
	s := &Server{
		version:     opts.Version,
		dataDir:     opts.DataDir,
		token:       opts.Token,
		sunshineURL: strings.TrimRight(opts.SunshineURL, "/"),
		shell:       opts.Shell && opts.Token != "",
		hosts:       map[string]bool{},
		shells:      newShellRegistry(),
		doneCh:      make(chan struct{}),
		hub:         newHub(),
		wgAddress:   wireGuardIPv4,
	}
	for _, h := range opts.AllowedHosts {
		if h = strings.TrimSpace(h); h != "" {
			s.hosts[strings.ToLower(strings.Trim(h, "[]"))] = true
		}
	}
	return s, nil
}

// SetRedis attaches a connected Redis client and loads the settings schema.
func (s *Server) SetRedis(client *redis.Client) error {
	s.mu.Lock()
	s.rdb = client
	s.mu.Unlock()
	if err := s.reloadSchema(); err != nil {
		// Not fatal: settings editing degrades, everything else works.
		log.Printf("Settings schema not available yet: %v", err)
	}
	return nil
}

// reloadSchema re-reads settings:schema from Redis.
func (s *Server) reloadSchema() error {
	client := s.getRedis()
	if client == nil {
		return errors.New("redis not connected")
	}
	raw, err := client.Get("settings:schema")
	if err != nil {
		return fmt.Errorf("read settings:schema: %w", err)
	}
	sch, err := schema.Parse([]byte(raw))
	if err != nil {
		return fmt.Errorf("parse settings:schema: %w", err)
	}
	s.mu.Lock()
	s.schema = sch
	s.mu.Unlock()
	return nil
}

// getRedis returns the current client, or nil when not connected.
func (s *Server) getRedis() *redis.Client {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rdb
}

// getSchema returns the cached settings schema, or nil.
func (s *Server) getSchema() *schema.Schema {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.schema
}

// ListenAndServe binds addr and serves until Shutdown.
func (s *Server) ListenAndServe(addr string) error {
	return s.ListenAndServeOn(addr, "")
}

// ListenAndServeOn serves the management address and, if named and a token is
// configured, the WireGuard interface's IPv4 address. Both listeners come and
// go independently.
func (s *Server) ListenAndServeOn(addr, wgInterface string) error {
	if wgInterface != "" && s.token == "" {
		// Every WireGuard peer could otherwise unlock the scooter.
		log.Printf("Not listening on %s: the WireGuard listener requires -token", wgInterface)
		wgInterface = ""
	}
	var wgPort string
	if wgInterface != "" {
		var err error
		_, wgPort, err = net.SplitHostPort(addr)
		if err != nil {
			return err
		}
	}
	srv := &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	s.mu.Lock()
	s.httpServer = srv
	stopping := s.stopping
	s.mu.Unlock()
	if stopping {
		return nil
	}
	go s.runStreamBridge()
	go s.runPairingBridge()
	if wgInterface != "" {
		go s.serveWireGuard(srv, wgInterface, wgPort)
	}

	var ln net.Listener
	logged := false
	for {
		var err error
		ln, err = net.Listen("tcp", addr)
		if err == nil {
			break
		}
		if !logged {
			log.Printf("Cannot bind %s yet (%v); retrying every 5s", addr, err)
			logged = true
		}
		select {
		case <-s.doneCh:
			return nil
		case <-time.After(5 * time.Second):
		}
	}
	select {
	case <-s.doneCh:
		_ = ln.Close()
		return nil
	default:
	}
	log.Printf("Listening on http://%s", ln.Addr())
	err := srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// serveWireGuard follows an interface whose address may appear after boot or
// change on reconfiguration without exposing the HTTP server on other links.
func (s *Server) serveWireGuard(srv *http.Server, iface, port string) {
	s.followAddress(srv, port, func() string { return s.wgAddress(iface) }, 5*time.Second)
}

func (s *Server) followAddress(srv *http.Server, port string, address func() string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var ln net.Listener
	current := ""
	ended := make(chan net.Listener, 1)
	for {
		ip := address()
		if ip != current || (ip != "" && ln == nil) {
			if ln != nil {
				_ = ln.Close()
				ln = nil
			}
			current = ip
			if ip != "" {
				addr := net.JoinHostPort(ip, port)
				var err error
				ln, err = net.Listen("tcp", addr)
				if err != nil {
					log.Printf("Cannot bind WireGuard address %s yet: %v", addr, err)
					ln = nil
				} else {
					log.Printf("Listening on http://%s (WireGuard)", addr)
					go func(listener net.Listener) {
						if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
							log.Printf("WireGuard listener: %v", err)
						}
						select {
						case ended <- listener:
						default:
						}
					}(ln)
				}
			}
		}
		select {
		case <-s.doneCh:
			if ln != nil {
				_ = ln.Close()
			}
			return
		case stopped := <-ended:
			if stopped == ln {
				ln = nil
			}
		case <-ticker.C:
		}
	}
}

func wireGuardIPv4(name string) string {
	iface, err := net.InterfaceByName(name)
	if err != nil || iface.Flags&net.FlagUp == 0 {
		return ""
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return ""
	}
	return firstGlobalIPv4(addrs)
}

func firstGlobalIPv4(addrs []net.Addr) string {
	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok {
			if ip := ipNet.IP.To4(); ip != nil && ip.IsGlobalUnicast() {
				return ip.String()
			}
		}
	}
	return ""
}

// Shutdown stops the HTTP server and closes Redis. Safe to call twice.
func (s *Server) Shutdown() {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return
	}
	s.stopping = true
	client := s.rdb
	srv := s.httpServer
	s.mu.Unlock()

	close(s.doneCh)
	s.hub.close()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
	if client != nil {
		_ = client.Close()
	}
}

// routes builds the handler tree.
func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	// The UI routes itself with #hash fragments, so every non-API path is
	// the same document and no SPA fallback is needed.
	if sub, err := fs.Sub(staticFiles, "static"); err == nil {
		mux.Handle("/static/", http.StripPrefix("/static/", s.cacheable(http.FileServer(http.FS(sub)))))
		if indexHTML, e := staticFiles.ReadFile("static/index.html"); e == nil {
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
				_, _ = w.Write(indexHTML)
			})
		}
	}

	api := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, s.auth(s.guard(h)))
	}

	api("/api/info", s.handleInfo)
	api("/api/status", s.handleStatus)
	api("/api/stream", s.handleStream)
	api("/api/faults", s.handleFaults)
	api("/api/events", s.handleEvents)

	api("/api/settings/schema", s.handleSettingsSchema)
	api("/api/settings", s.handleSettings)
	api("/api/settings/set", s.handleSettingsSet)

	api("/api/control", s.handleControl)

	api("/api/files", s.handleFiles)
	api("/api/files/mkdir", s.handleFilesMkdir)
	api("/files/", s.handleFileDownload)

	api("/api/services", s.handleServices)
	api("/api/services/action", s.handleServiceAction)

	api("/api/updates", s.handleUpdates)
	api("/api/updates/upload", s.handleUpdatesUpload)
	api("/api/updates/action", s.handleUpdatesAction)
	api("/api/system/logs", s.handleLogBundles)
	api("/api/system/journal", s.handleJournal)

	api("/api/navigation", s.handleNavigation)
	api("/api/navigation/plan", s.handleNavigationPlan)
	api("/api/navigation/locations", s.handleLocations)

	api("/api/keycards", s.handleKeycards)
	api("/api/keycards/command", s.handleKeycardCommand)

	api("/api/shell", s.handleShell)
	api("/api/shell/signal", s.handleShellSignal)

	api("/api/cloud", s.handleCloudStatus)
	api("/api/cloud/pairing", s.handleCloudPairing)
	api("/api/cloud/bootstrap", s.handleCloudBootstrap)
	api("/api/cloud/config", s.handleCloudConfig)

	return s.checkHost(s.logRequests(mux))
}

// cacheable adds validators to the embedded assets. Files in an embed.FS
// carry no modification time, so without this browsers would either refetch
// everything or, worse, keep a stale UI across a firmware update. The ETag
// is a digest of the embedded files: any change to the UI invalidates every
// asset at once, including between dev builds that share a version string.
func (s *Server) cacheable(next http.Handler) http.Handler {
	etag := `"` + staticDigest() + `"`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}

// staticDigest hashes every embedded asset in path order.
func staticDigest() string {
	h := sha256.New()
	_ = fs.WalkDir(staticFiles, "static", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := staticFiles.ReadFile(path)
		if err != nil {
			return err
		}
		h.Write([]byte(path))
		h.Write(b)
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// handleInfo answers GET /api/info with daemon metadata.
func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"version":      s.version,
		"data-dir":     s.dataDir,
		"sunshine-url": s.sunshineURL,
		"auth":         s.token != "",
		"shell":        s.shell,
		"redis-ok":     s.getRedis() != nil,
	})
}

// statusWriter records the response code for the request log.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (sw *statusWriter) WriteHeader(code int) {
	sw.code = code
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *statusWriter) Flush() {
	if f, ok := sw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// logRequests emits one journal line per request that changes something or
// fails. Successful reads are not logged: the dashboard reads constantly,
// and a journal that scrolls at one line per second hides everything else.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/stream") {
			next.ServeHTTP(w, r)
			return
		}
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(sw, r)
		if r.Method == http.MethodGet && sw.code < 400 {
			return
		}
		log.Printf("%s %s %s %d (%s)", r.RemoteAddr, r.Method, r.URL.Path, sw.code, time.Since(start).Round(time.Millisecond))
	})
}

// checkHost rejects requests whose Host header does not name this daemon. A
// DNS-rebinding page resolves its own hostname to 192.168.7.1 or the wg0
// address and then talks to lsd as same-origin; its Host header still carries
// the attacker's name, which is what this catches.
func (s *Server) checkHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.hostAllowed(r) {
			log.Printf("%s %s %s rejected: unknown Host %q", r.RemoteAddr, r.Method, r.URL.Path, r.Host)
			writeErr(w, http.StatusMisdirectedRequest, "unknown host")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// hostAllowed accepts the address of the listener the request arrived on,
// loopback names at any port (SSH tunnels), and the configured names.
func (s *Server) hostAllowed(r *http.Request) bool {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		host, port = r.Host, "80"
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if s.hosts[host] || host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	local, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	return ok && ip.Equal(local.IP) && port == strconv.Itoa(local.Port)
}

// auth enforces the optional bearer token.
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.token != "" {
			got := ""
			if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
				got = strings.TrimPrefix(h, "Bearer ")
			} else {
				got = r.URL.Query().Get("token")
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="lsd"`)
				writeErr(w, http.StatusUnauthorized, "unauthorized")
				return
			}
		}
		next(w, r)
	}
}

// guard rejects state-changing requests that did not originate from this
// page. A laptop on usb0 has lsd at a fixed, guessable address, so any site
// open in another tab could otherwise POST an unlock. Browsers attach Origin
// (and Sec-Fetch-Site) to cross-site requests; tools like curl send neither
// and pass.
func (s *Server) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if !sameOrigin(r) {
				writeErr(w, http.StatusForbidden, "cross-origin request rejected")
				return
			}
		}
		next(w, r)
	}
}

// sameOrigin reports whether the request's Origin (if any) names this host.
// checkHost has already validated r.Host, so a matching Origin is allowed too.
func sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" || origin == "null" {
		return origin == ""
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// writeJSON is the standard JSON success response.
func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// writeErr is the standard JSON error response.
func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// readJSON decodes a small JSON request body into v.
func readJSON(w http.ResponseWriter, r *http.Request, v interface{}) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "bad JSON: "+err.Error())
		return false
	}
	return true
}

func (s *Server) isStopping() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.stopping
}

// done reports whether the server is shutting down.
func (s *Server) done() <-chan struct{} {
	return s.doneCh
}

// method ensures a handler only answers one HTTP method.
func method(w http.ResponseWriter, r *http.Request, want string) bool {
	if r.Method != want {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return false
	}
	return true
}
