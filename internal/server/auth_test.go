package server

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"afishk/internal/config"
)

func TestSessionLoginAndRotation(t *testing.T) {
	const origin = "https://fish.example"
	const password = "original-browser-password-for-test"
	cfg := config.Config{PublicOrigin: origin, TokenFile: filepath.Join(t.TempDir(), "token")}
	save := func(token string) {
		t.Helper()
		if err := os.WriteFile(cfg.TokenFile, []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
	}
	save(password)
	start := func() http.Handler {
		t.Helper()
		s, err := New(cfg, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s.Handler()
	}
	h := start()
	login := func(site, password string) *httptest.ResponseRecorder {
		body := url.Values{"password": {password}}
		r := httptest.NewRequest("POST", origin+"/login", strings.NewReader(body.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", site)
		r.SetBasicAuth("fish", "stale")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := login("https://other.example", password); w.Code != 403 {
		t.Fatal(w.Code)
	}
	// Old browsers can keep sending Basic credentials on every request after an upgrade.
	for i := 0; i < failureLimit+2; i++ {
		for path, want := range map[string]int{"/": 200, "/api/status": 401} {
			r := httptest.NewRequest("GET", origin+path, nil)
			pass := password
			if i%2 == 0 {
				pass = "stale"
			}
			r.SetBasicAuth("fish", pass)
			out := httptest.NewRecorder()
			h.ServeHTTP(out, r)
			if out.Code != want || out.Header().Get("WWW-Authenticate") != "" || len(out.Result().Cookies()) != 0 {
				t.Fatalf("cached Basic on %s: %d", path, out.Code)
			}
		}
	}
	w := login(origin, password)
	if w.Code != 303 {
		t.Fatal(w.Code)
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("missing session")
	}
	c := cookies[0]
	if c.MaxAge != 30*86400 || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || strings.Contains(c.Value, password) {
		t.Fatal("incorrect session attributes")
	}
	get := func(path string, cookie *http.Cookie, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", origin+path, nil)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: got %d, want %d", path, w.Code, status)
		}
		return w
	}
	if w := get("/health", nil, 200); strings.TrimSpace(w.Body.String()) != `{"status":"ok"}` {
		t.Fatal("unexpected health response")
	}
	get("/api/status", c, 200)
	h = start()
	get("/api/status", c, 200)
	expired := *c
	expired.Value = sessionValue(password, strconv.FormatInt(time.Now().Add(-time.Second).Unix(), 10))
	get("/api/status", &expired, 401)
	expired.Value = c.Value + "x"
	get("/api/status", &expired, 401)
	save(password + "-rotated")
	get("/api/status", c, 401)
	if login(origin, password).Code != 401 || login(origin, password+"-rotated").Code != 303 {
		t.Fatal("rotation not effective")
	}
}

func TestLockoutAndProxyTrust(t *testing.T) {
	const origin = "https://fish.example"
	const token = "single-user-password-for-testing"
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := New(config.Config{PublicOrigin: origin, TokenFile: p, TrustedProxies: []string{"10.0.0.0/8"}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	request := func(peer, chain, wantIP, user, pass string, status int) {
		t.Helper()
		r := httptest.NewRequest("POST", origin+"/login", strings.NewReader(url.Values{"password": {pass}, "username": {user}}.Encode()))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.RemoteAddr = peer
		r.Header.Set("X-Forwarded-For", chain)

		if ip := s.clientIP(r); ip != netip.MustParseAddr(wantIP) {
			t.Fatalf("got client %s, want %s", ip, wantIP)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("got %d, want %d", w.Code, status)
		}
		if status == 429 && w.Header().Get("Retry-After") == "" {
			t.Fatal("missing retry time")
		}
	}
	for i := 0; i < failureLimit; i++ {
		request("10.0.0.1:1234", "192.0.2.99, 192.0.2.7, 10.0.0.2", "192.0.2.7", strconv.Itoa(i), "wrong", 401)
	}
	request("10.0.0.1:1234", "192.0.2.7", "192.0.2.7", "different", token, 429)
	request("192.0.2.8:1234", "192.0.2.7", "192.0.2.8", "different", token, 303)
	request("10.0.0.1:1234", "invalid", "10.0.0.1", "test", token, 303)
	if ok, _ := s.auth.check(netip.MustParseAddr("192.0.2.7"), token, token, time.Now().Add(lockDuration)); !ok {
		t.Fatal("lockout did not expire")
	}
}
