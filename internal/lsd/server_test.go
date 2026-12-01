package lsd

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSameOrigin(t *testing.T) {
	mk := func(hdr map[string]string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "http://192.168.7.1:8090/api/control", strings.NewReader("{}"))
		r.Host = "192.168.7.1:8090"
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		return r
	}
	tests := []struct {
		name string
		hdr  map[string]string
		want bool
	}{
		{"no headers (curl)", nil, true},
		{"same origin", map[string]string{"Origin": "http://192.168.7.1:8090", "Sec-Fetch-Site": "same-origin"}, true},
		{"same origin, no fetch metadata", map[string]string{"Origin": "http://192.168.7.1:8090"}, true},
		{"cross site", map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}, false},
		{"cross site, no fetch metadata", map[string]string{"Origin": "https://evil.example"}, false},
		{"opaque origin", map[string]string{"Origin": "null"}, false},
	}
	for _, tt := range tests {
		if got := sameOrigin(mk(tt.hdr)); got != tt.want {
			t.Errorf("%s: sameOrigin = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestGuardBlocksCrossOriginWrites(t *testing.T) {
	s := &Server{}
	called := false
	h := s.guard(func(w http.ResponseWriter, r *http.Request) { called = true })

	r := httptest.NewRequest(http.MethodPost, "/api/control", strings.NewReader("{}"))
	r.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	h(w, r)
	if called || w.Code != http.StatusForbidden {
		t.Errorf("cross-origin POST: called=%v code=%d", called, w.Code)
	}

	r = httptest.NewRequest(http.MethodGet, "/api/status", nil)
	r.Header.Set("Origin", "https://evil.example")
	w = httptest.NewRecorder()
	h(w, r)
	if !called {
		t.Error("cross-origin GET must pass (no CORS headers are sent, the browser blocks the read)")
	}
}

// usbRequest builds a request as it arrives on the usb0 listener.
func usbRequest(method, host, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = host
	local := &net.TCPAddr{IP: net.ParseIP("192.168.7.1"), Port: 8090}
	return r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, local))
}

func TestHostAllowlist(t *testing.T) {
	s, err := New(Options{AllowedHosts: []string{"deep-blue"}})
	if err != nil {
		t.Fatal(err)
	}
	h := s.routes()
	tests := []struct {
		host string
		want int
	}{
		{"192.168.7.1:8090", http.StatusOK},
		{"localhost:8090", http.StatusOK},
		{"127.0.0.1:9000", http.StatusOK},
		{"[::1]:8090", http.StatusOK},
		{"deep-blue:8090", http.StatusOK},
		{"DEEP-BLUE:8090", http.StatusOK},
		{"rebind.evil.example:8090", http.StatusMisdirectedRequest},
		{"192.168.7.1.nip.io:8090", http.StatusMisdirectedRequest},
		{"192.168.7.1:8091", http.StatusMisdirectedRequest},
		{"10.7.0.4:8090", http.StatusMisdirectedRequest},
		{"", http.StatusMisdirectedRequest},
	}
	for _, tt := range tests {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, usbRequest(http.MethodGet, tt.host, "/api/info", ""))
		if w.Code != tt.want {
			t.Errorf("Host %q: status %d, want %d", tt.host, w.Code, tt.want)
		}
	}
}

// A rebinding page is same-origin with itself, so Origin matches Host; the
// Host check has to stop it before the command reaches Redis.
func TestRebindingUnlockRejected(t *testing.T) {
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	r := usbRequest(http.MethodPost, "rebind.evil.example:8090", "/api/control", `{"action":"unlock"}`)
	r.Header.Set("Origin", "http://rebind.evil.example:8090")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, r)
	if w.Code != http.StatusMisdirectedRequest {
		t.Errorf("rebinding unlock: status %d, want %d", w.Code, http.StatusMisdirectedRequest)
	}
}

func TestShellRequiresToken(t *testing.T) {
	post := func(s *Server, auth string) int {
		r := usbRequest(http.MethodPost, "192.168.7.1:8090", "/api/shell", `{"cmd":"true","cwd":"/tmp","id":"t"}`)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Lsd-Shell", "1")
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, r)
		return w.Code
	}

	open, err := New(Options{Shell: true})
	if err != nil {
		t.Fatal(err)
	}
	if code := post(open, ""); code != http.StatusForbidden {
		t.Errorf("shell without a token configured: status %d, want %d", code, http.StatusForbidden)
	}

	locked, err := New(Options{Shell: true, Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if code := post(locked, ""); code != http.StatusUnauthorized {
		t.Errorf("shell without credentials: status %d, want %d", code, http.StatusUnauthorized)
	}
	if code := post(locked, "secret"); code != http.StatusOK {
		t.Errorf("shell with the token: status %d, want %d", code, http.StatusOK)
	}
}
