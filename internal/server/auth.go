package server

import (
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sessionName  = "afishk_session"
	sessionTTL   = 30 * 24 * time.Hour
	failureLimit = 5
	lockDuration = 15 * time.Minute
)

func readToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(b))
	if len(token) < 24 {
		return "", errors.New("token_file must contain at least 24 characters")
	}
	return token, nil
}

// A signed expiration survives restarts. Replacing the token changes the signing key.
func sessionValue(token, expires string) string {
	mac := hmac.New(sha256.New, []byte(token))
	_, _ = fmt.Fprint(mac, "afishk/session/v1/", expires)
	return expires + "." + hex.EncodeToString(mac.Sum(nil))
}

func validSession(r *http.Request, token string, now time.Time) bool {
	cookie, err := r.Cookie(sessionName)
	if err != nil {
		return false
	}
	raw, _, ok := strings.Cut(cookie.Value, ".")
	expiry, err := strconv.ParseInt(raw, 10, 64)
	return ok && err == nil && expiry > now.Unix() && hmac.Equal([]byte(cookie.Value), []byte(sessionValue(token, raw)))
}

type failedLogin struct {
	count int
	until time.Time
}
type loginLimiter struct {
	mu       sync.Mutex
	failures map[netip.Addr]failedLogin
	sweep    time.Time
}

// Serialize the check and update so concurrent guesses share one budget.
func (l *loginLimiter) check(ip netip.Addr, password, token string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failures == nil {
		l.failures = make(map[netip.Addr]failedLogin)
	}
	if !now.Before(l.sweep) {
		for key, f := range l.failures {
			if !now.Before(f.until) {
				delete(l.failures, key)
			}
		}
		l.sweep = now.Add(time.Minute)
	}
	// Bound memory even when a broad proxy range admits many client addresses.
	if _, known := l.failures[ip]; !known && len(l.failures) >= 4096 {
		return false, l.sweep.Sub(now)
	}
	f := l.failures[ip]
	if !now.Before(f.until) {
		f = failedLogin{until: now.Add(lockDuration)}
	}
	if f.count >= failureLimit {
		return false, f.until.Sub(now)
	}
	if equal(password, token) {
		delete(l.failures, ip)
		return true, 0
	}
	f.count++
	if f.count == failureLimit {
		f.until = now.Add(lockDuration)
	}
	l.failures[ip] = f
	return false, 0
}

func (s *Server) trusted(ip netip.Addr) bool {
	for _, prefix := range s.proxies {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *Server) clientIP(r *http.Request) netip.Addr {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	direct := peer.Addr().Unmap()
	if s.Config.TLSCert != "" || !strings.HasPrefix(s.Config.PublicOrigin, "https://") || !s.trusted(direct) {
		return direct
	}
	chain := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	ip := direct
	for i := len(chain) - 1; i >= 0 && s.trusted(ip); i-- {
		addr, err := netip.ParseAddr(strings.TrimSpace(chain[i]))
		if err != nil {
			return direct
		}
		ip = addr.Unmap()
	}
	return ip
}

//go:embed login.html
var loginHTML string
var loginPage = template.Must(template.New("login").Parse(loginHTML))

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request, origin string) bool {
	token, err := readToken(s.Config.TokenFile)
	if err != nil {
		http.Error(w, "Authentication unavailable", http.StatusServiceUnavailable)
		return false
	}
	now := time.Now()
	form := r.URL.Path == "/login" && r.Method == "POST"
	if !form && validSession(r, token, now) {
		if r.Method == "GET" && r.URL.Path == "/login" {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return false
		}
		return true
	}
	message := ""
	status := http.StatusUnauthorized
	page := r.Method == "GET" && (r.URL.Path == "/" || r.URL.Path == "/login")
	if page {
		status = http.StatusOK
	}
	if form {
		if r.Header.Get("Origin") != origin || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "Wrong origin", http.StatusForbidden)
			return false
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Invalid login", http.StatusBadRequest)
			return false
		}
		ok, wait := s.auth.check(s.clientIP(r), r.PostForm.Get("password"), token, now)
		if ok {
			expires := now.Add(sessionTTL)
			http.SetCookie(w, &http.Cookie{Name: sessionName, Value: sessionValue(token, strconv.FormatInt(expires.Unix(), 10)), Path: "/", Expires: expires, MaxAge: int(sessionTTL.Seconds()), HttpOnly: true, Secure: strings.HasPrefix(origin, "https://"), SameSite: http.SameSiteStrictMode})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return false
		}
		message = "Incorrect browser password."
		if wait > 0 {
			status = http.StatusTooManyRequests
			w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
			message = "Too many attempts. Try again later."
		}
	}
	if form || page {
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_ = loginPage.Execute(w, message)
	} else {
		http.Error(w, http.StatusText(status), status)
	}
	return false
}
