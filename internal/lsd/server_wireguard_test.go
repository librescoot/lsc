package lsd

import (
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// TestWireGuardListenerRequiresToken serves the primary listener on 127.0.0.2
// and pretends the WireGuard interface has 127.0.0.1, on the same port.
func TestWireGuardListenerRequiresToken(t *testing.T) {
	for _, token := range []string{"", "secret"} {
		t.Run("token="+token, func(t *testing.T) {
			s, err := New(Options{Token: token})
			if err != nil {
				t.Fatal(err)
			}
			s.wgAddress = func(string) string { return "127.0.0.1" }
			t.Cleanup(s.Shutdown)

			reserved, err := net.Listen("tcp", "127.0.0.2:0")
			if err != nil {
				t.Skipf("127.0.0.2 not bindable: %v", err)
			}
			primary := reserved.Addr().String()
			_, port, _ := net.SplitHostPort(primary)
			_ = reserved.Close()
			wg := net.JoinHostPort("127.0.0.1", port)

			go func() { _ = s.ListenAndServeOn(primary, "wg0") }()
			waitForListener(t, primary, true)

			if token == "" {
				if code := getInfo(t, primary, ""); code != http.StatusOK {
					t.Fatalf("primary without token: status %d, want 200", code)
				}
				time.Sleep(100 * time.Millisecond)
				if conn, err := net.Dial("tcp", wg); err == nil {
					_ = conn.Close()
					t.Fatal("WireGuard listener started without a token")
				}
				return
			}
			waitForListener(t, wg, true)
			if code := getInfo(t, wg, ""); code != http.StatusUnauthorized {
				t.Fatalf("WireGuard without bearer: status %d, want 401", code)
			}
			if code := getInfo(t, wg, token); code != http.StatusOK {
				t.Fatalf("WireGuard with bearer: status %d, want 200", code)
			}
		})
	}
}

func getInfo(t *testing.T, addr, token string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/api/info", nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestFirstGlobalIPv4(t *testing.T) {
	addresses := []net.Addr{
		&net.IPNet{IP: net.ParseIP("::1"), Mask: net.CIDRMask(128, 128)},
		&net.IPNet{IP: net.ParseIP("169.254.1.2"), Mask: net.CIDRMask(16, 32)},
		&net.IPNet{IP: net.ParseIP("10.7.0.4"), Mask: net.CIDRMask(16, 32)},
	}
	if got := firstGlobalIPv4(addresses); got != "10.7.0.4" {
		t.Fatalf("firstGlobalIPv4 = %q, want 10.7.0.4", got)
	}
	if got := firstGlobalIPv4(addresses[:2]); got != "" {
		t.Fatalf("firstGlobalIPv4 without a usable address = %q", got)
	}
}

func TestWireGuardListenerFollowsAddress(t *testing.T) {
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: s.routes()}
	s.httpServer = srv
	t.Cleanup(s.Shutdown)

	reserved, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := reserved.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	_ = reserved.Close()

	var ip atomic.Value
	ip.Store("127.0.0.1")
	go s.followAddress(srv, port, func() string { return ip.Load().(string) }, 10*time.Millisecond)
	waitForListener(t, addr, true)
	ip.Store("")
	waitForListener(t, addr, false)
	ip.Store("127.0.0.1")
	waitForListener(t, addr, true)
}

func waitForListener(t *testing.T, addr string, available bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if conn != nil {
			_ = conn.Close()
		}
		if (err == nil) == available {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("listener %s available = %v, want %v", addr, !available, available)
}
