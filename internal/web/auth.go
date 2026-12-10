package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "heraldo_session"
	flashCookie   = "heraldo_flash"
	sessionLife   = 30 * 24 * time.Hour
)

type session struct {
	User    string `json:"u"`
	Expires int64  `json:"e"`
	Nonce   string `json:"n"`
}

func (s *Server) sign(b []byte) string {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write(b)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) setSession(w http.ResponseWriter, user string) {
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	sess := session{User: user, Expires: time.Now().Add(sessionLife).Unix(), Nonce: hex.EncodeToString(nonce)}
	payload, _ := json.Marshal(sess)
	enc := base64.RawURLEncoding.EncodeToString(payload)
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: enc + "." + s.sign([]byte(enc)), Path: "/",
		MaxAge: int(sessionLife.Seconds()), HttpOnly: true, Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true,
		Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode})
}

// currentSession returns the signed-in session, if any.
func (s *Server) currentSession(r *http.Request) (session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return session{}, false
	}
	enc, sig, ok := strings.Cut(c.Value, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(s.sign([]byte(enc)))) {
		return session{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return session{}, false
	}
	var sess session
	if json.Unmarshal(raw, &sess) != nil || time.Now().Unix() > sess.Expires || sess.User != s.cfg.DashboardUser {
		return session{}, false
	}
	return sess, true
}

// csrfToken is tied to the session, so a form from another site cannot post.
func (s *Server) csrfToken(sess session) string {
	return s.sign([]byte("csrf:" + sess.Nonce))
}

func (s *Server) checkCSRF(r *http.Request, sess session) bool {
	got := r.Header.Get("X-CSRF-Token")
	if got == "" {
		got = r.PostFormValue("csrf")
	}
	return got != "" && hmac.Equal([]byte(got), []byte(s.csrfToken(sess)))
}

func credentialsMatch(user, pass, wantUser, wantPass string) bool {
	hu := sha256.Sum256([]byte(user))
	hwu := sha256.Sum256([]byte(wantUser))
	hp := sha256.Sum256([]byte(pass))
	hwp := sha256.Sum256([]byte(wantPass))
	u := subtle.ConstantTimeCompare(hu[:], hwu[:])
	p := subtle.ConstantTimeCompare(hp[:], hwp[:])
	return u&p == 1
}

// limiter slows down password guessing without locking anyone out for long:
// each wrong password doubles the wait for that address (1s, 2s, 4s… up to
// 1 minute). A correct login clears it. Behind Docker, many visitors can share
// one address, which is why this delays rather than blocks.
type limiter struct {
	mu   sync.Mutex
	next map[string]attempt
}

type attempt struct {
	fails int
	until time.Time
}

const maxWait = time.Minute

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (l *limiter) wait(ip string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.next[ip]
	if !ok {
		return 0
	}
	d := time.Until(a.until)
	if d <= 0 && time.Since(a.until) > time.Hour {
		delete(l.next, ip) // forget old failures
	}
	if d < 0 {
		return 0
	}
	return d
}

func (l *limiter) fail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, old := range l.next { // forget failures older than an hour
		if time.Since(old.until) > time.Hour {
			delete(l.next, k)
		}
	}
	a := l.next[ip]
	a.fails++
	d := time.Second << min(a.fails-1, 6)
	if d > maxWait {
		d = maxWait
	}
	a.until = time.Now().Add(d)
	l.next[ip] = a
}

func (l *limiter) reset(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.next, ip)
}

// ---- flash messages ----

type flash struct {
	Kind string `json:"k"` // "ok" or "err"
	Text string `json:"t"`
}

func (s *Server) setFlash(w http.ResponseWriter, kind, text string) {
	b, _ := json.Marshal(flash{Kind: kind, Text: text})
	enc := base64.RawURLEncoding.EncodeToString(b)
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: enc + "." + s.sign([]byte(enc)), Path: "/", MaxAge: 60,
		HttpOnly: true, Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode})
}

func (s *Server) takeFlash(w http.ResponseWriter, r *http.Request) *flash {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return nil
	}
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: "", Path: "/", MaxAge: -1})
	enc, sig, ok := strings.Cut(c.Value, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(s.sign([]byte(enc)))) {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return nil
	}
	var f flash
	if json.Unmarshal(raw, &f) != nil {
		return nil
	}
	return &f
}
