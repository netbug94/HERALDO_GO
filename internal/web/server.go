// Package web serves Heraldo's single dashboard.
package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/netbug94/heraldo-go/internal/clock"
	"github.com/netbug94/heraldo-go/internal/config"
	"github.com/netbug94/heraldo-go/internal/google"
	"github.com/netbug94/heraldo-go/internal/logbuf"
	"github.com/netbug94/heraldo-go/internal/phone"
	"github.com/netbug94/heraldo-go/internal/reminders"
	"github.com/netbug94/heraldo-go/internal/settings"
	"github.com/netbug94/heraldo-go/internal/store"
	"github.com/netbug94/heraldo-go/internal/whatsapp"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

type Server struct {
	cfg    *config.Config
	st     *store.Store
	eng    *reminders.Engine
	wa     *whatsapp.Manager
	google *google.Client
	tz     *clock.Timezone
	log    *slog.Logger
	secret []byte
	pages  map[string]*template.Template
	limit  *limiter
	ctx    context.Context
	env    settings.Values // defaults from .env
	logs   *logbuf.Buffer
}

// New builds the dashboard. The session secret is created once and kept in
// the database, so logins survive restarts.
func New(ctx context.Context, cfg *config.Config, st *store.Store, eng *reminders.Engine, wa *whatsapp.Manager,
	g *google.Client, tz *clock.Timezone, env settings.Values, logs *logbuf.Buffer, log *slog.Logger) (*Server, error) {
	secret, ok, err := st.Get(ctx, "session_secret")
	if err != nil {
		return nil, err
	}
	if !ok {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		secret = hex.EncodeToString(b)
		if err := st.Set(ctx, "session_secret", secret); err != nil {
			return nil, err
		}
	}
	// The signing key includes the dashboard login, so changing the username
	// or password signs everyone out.
	key := sha256.Sum256([]byte(secret + "\x00" + cfg.DashboardUser + "\x00" + cfg.DashboardPassword))
	s := &Server{cfg: cfg, st: st, eng: eng, wa: wa, google: g, tz: tz, log: log, secret: key[:],
		limit: &limiter{next: map[string]attempt{}}, ctx: ctx, pages: map[string]*template.Template{}, env: env, logs: logs}

	funcs := template.FuncMap{
		"clock": func(t time.Time) string {
			if t.IsZero() {
				return "never"
			}
			return t.In(tz.Location()).Format("Jan 2, 15:04")
		},
		"ago": func(t time.Time) string {
			if t.IsZero() {
				return "never"
			}
			d := time.Since(t).Round(time.Minute)
			if d < time.Minute {
				return "just now"
			}
			return strings.TrimSuffix(d.String(), "0s") + " ago"
		},
	}
	for _, page := range []string{"login", "tasks", "connections", "settings", "logs", "callback"} {
		t, err := template.New("").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/"+page+".html")
		if err != nil {
			return nil, err
		}
		s.pages[page] = t
	}
	return s, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("GET /healthz/ready", s.ready)

	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.loginSubmit)
	mux.HandleFunc("GET /google/callback", s.googleCallback) // protected by the one-time state instead

	mux.Handle("POST /logout", s.authed(s.logout))
	mux.Handle("GET /{$}", s.authed(s.home))
	mux.Handle("GET /tasks", s.authed(s.tasksPage))
	mux.Handle("POST /tasks/sync", s.authed(s.syncNow))
	mux.Handle("GET /connections", s.authed(s.connectionsPage))
	mux.Handle("GET /api/status", s.authed(s.apiStatus))
	mux.Handle("GET /whatsapp/qr.png", s.authed(s.qrImage))
	mux.Handle("POST /whatsapp/link", s.authed(s.waLink))
	mux.Handle("POST /whatsapp/pair", s.authed(s.waPair))
	mux.Handle("POST /whatsapp/cancel", s.authed(s.waCancel))
	mux.Handle("POST /whatsapp/unlink", s.authed(s.waUnlink))
	mux.Handle("POST /whatsapp/reconnect", s.authed(s.waReconnect))
	mux.Handle("POST /whatsapp/test", s.authed(s.waTest))
	mux.Handle("POST /google/connect", s.authed(s.googleConnect))
	mux.Handle("POST /google/paste", s.authed(s.googlePaste))
	mux.Handle("POST /google/disconnect", s.authed(s.googleDisconnect))
	mux.Handle("GET /settings", s.authed(s.settingsPage))
	mux.Handle("POST /settings", s.authed(s.settingsSave))
	mux.Handle("POST /settings/reset", s.authed(s.settingsReset))
	mux.Handle("GET /logs", s.authed(s.logsPage))
	mux.Handle("GET /api/logs", s.authed(s.apiLogs))
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' https://fonts.googleapis.com; font-src https://fonts.gstatic.com; script-src 'self'; form-action 'self' https://accounts.google.com; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

type ctxKey struct{}

// authed requires a signed-in session, and a CSRF token on every POST.
func (s *Server) authed(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.currentSession(r)
		if !ok {
			if strings.HasPrefix(r.URL.Path, "/api/") || r.Method != http.MethodGet {
				http.Error(w, "not signed in", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if r.Method == http.MethodPost && !s.checkCSRF(r, sess) {
			http.Error(w, "This form expired. Go back, reload the page and try again.", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, sess)))
	})
}

// ---- rendering ----

type pageData struct {
	Tab       string
	CSRF      string
	Flash     *flash
	WA        whatsapp.Status
	Google    bool
	Recipient string
	Sender    string
	Warnings  int // setting problems, shown as a dot on the Logs tab
	Data      any
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, page string, status int, data any) {
	pd := pageData{Tab: page, Flash: s.takeFlash(w, r), WA: s.wa.Status(), Google: s.google.Connected(),
		Recipient: s.cfg.RecipientPhone, Sender: s.cfg.SenderPhone, Warnings: len(s.cfg.Warnings), Data: data}
	if sess, ok := r.Context().Value(ctxKey{}).(session); ok {
		pd.CSRF = s.csrfToken(sess)
	}
	var buf bytes.Buffer
	if err := s.pages[page].ExecuteTemplate(&buf, "layout", pd); err != nil {
		s.log.Error("render page", "page", page, "err", err)
		http.Error(w, "page error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

func (s *Server) back(w http.ResponseWriter, r *http.Request, to, kind, text string) {
	if text != "" {
		s.setFlash(w, kind, text)
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// ---- login ----

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.currentSession(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, r, "login", http.StatusOK, "")
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if wait := s.limit.wait(ip); wait > 0 {
		s.render(w, r, "login", http.StatusTooManyRequests,
			fmt.Sprintf("Too many wrong passwords. Try again in %d seconds.", int(wait.Seconds())+1))
		return
	}
	user := strings.TrimSpace(r.PostFormValue("username"))
	pass := r.PostFormValue("password")
	if !credentialsMatch(user, pass, s.cfg.DashboardUser, s.cfg.DashboardPassword) {
		s.limit.fail(ip)
		s.log.Warn("failed dashboard login", "ip", ip)
		s.render(w, r, "login", http.StatusUnauthorized, "The seal was rejected. Check your username and password.")
		return
	}
	s.limit.reset(ip)
	s.setSession(w, s.cfg.DashboardUser)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	s.clearSession(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// home opens Connections until both WhatsApp and Google are set up.
func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	st := s.wa.Status().State
	if st == whatsapp.StateUnlinked || st == whatsapp.StateLinking || !s.google.Connected() {
		http.Redirect(w, r, "/connections", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/tasks", http.StatusSeeOther)
}

// ---- tasks ----

func (s *Server) tasksPage(w http.ResponseWriter, r *http.Request) {
	snap, err := s.eng.Snapshot(r.Context())
	if err != nil {
		s.log.Error("load tasks", "err", err)
		http.Error(w, "could not load reminders", http.StatusInternalServerError)
		return
	}
	s.render(w, r, "tasks", http.StatusOK, struct {
		reminders.Snapshot
		Timezone clock.Status
	}{snap, s.tz.Status()})
}

func (s *Server) syncNow(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	if err := s.eng.Sync(ctx); err != nil {
		s.back(w, r, "/tasks", "err", "Sync had problems: "+err.Error())
		return
	}
	go s.eng.Tick(s.ctx)
	s.back(w, r, "/tasks", "ok", "Synced with Google.")
}

// ---- connections ----

type connectionsData struct {
	GoogleSince time.Time
	RedirectURL string
}

func (s *Server) connectionsPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "connections", http.StatusOK, connectionsData{
		GoogleSince: s.google.ConnectedSince(),
		RedirectURL: s.google.RedirectURL(),
	})
}

func (s *Server) apiStatus(w http.ResponseWriter, _ *http.Request) {
	st := s.wa.Status()
	qrID := ""
	if st.QR != "" {
		qrID = s.sign([]byte(st.QR))[:12]
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"whatsapp": map[string]any{"state": st.State, "qr": qrID, "pairCode": st.PairCode, "error": st.Error},
		"google":   s.google.Connected(),
	})
}

func (s *Server) qrImage(w http.ResponseWriter, _ *http.Request) {
	st := s.wa.Status()
	if st.State != whatsapp.StateLinking || st.QR == "" {
		http.NotFound(w, nil)
		return
	}
	png, err := qrcode.Encode(st.QR, qrcode.Medium, 320)
	if err != nil {
		http.Error(w, "could not draw QR code", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(png)
}

func (s *Server) waLink(w http.ResponseWriter, r *http.Request) {
	if err := s.wa.Link(); err != nil {
		s.back(w, r, "/connections", "err", err.Error())
		return
	}
	http.Redirect(w, r, "/connections", http.StatusSeeOther)
}

func (s *Server) waPair(w http.ResponseWriter, r *http.Request) {
	number := phone.Normalize(r.PostFormValue("phone"))
	if len(number) < 8 {
		s.back(w, r, "/connections", "err", "Enter the sender's full number with country code, for example +52 55 1234 5678.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if _, err := s.wa.PairCode(ctx, number); err != nil {
		s.back(w, r, "/connections", "err", err.Error())
		return
	}
	http.Redirect(w, r, "/connections", http.StatusSeeOther)
}

func (s *Server) waCancel(w http.ResponseWriter, r *http.Request) {
	s.wa.CancelLink()
	http.Redirect(w, r, "/connections", http.StatusSeeOther)
}

func (s *Server) waUnlink(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := s.wa.Unlink(ctx); err != nil {
		s.back(w, r, "/connections", "err", "Unlink failed: "+err.Error())
		return
	}
	s.back(w, r, "/connections", "ok", "WhatsApp unlinked.")
}

func (s *Server) waReconnect(w http.ResponseWriter, r *http.Request) {
	s.wa.Reconnect(s.ctx)
	s.back(w, r, "/connections", "ok", "Reconnecting to WhatsApp…")
}

func (s *Server) waTest(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	if err := s.wa.Send(ctx, "*🔔 Heraldo test*\nIf you can read this, reminders will reach you."); err != nil {
		s.back(w, r, "/connections", "err", "Test message failed: "+err.Error())
		return
	}
	s.back(w, r, "/connections", "ok", "Test message sent to +"+s.cfg.RecipientPhone+".")
}

func (s *Server) googleConnect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, s.google.AuthURL(), http.StatusSeeOther)
}

func (s *Server) finishGoogle(ctx context.Context, code, state string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s.google.Finish(ctx, code, state); err != nil {
		return err
	}
	go func() {
		if err := s.eng.Sync(s.ctx); err == nil {
			s.eng.Tick(s.ctx)
		}
	}()
	return nil
}

// googleCallback is where Google sends the browser when Heraldo is reachable
// at the redirect address (for example, through an SSH tunnel).
func (s *Server) googleCallback(w http.ResponseWriter, r *http.Request) {
	code, state, err := google.ParseRedirect(r.URL.String())
	if err == nil {
		err = s.finishGoogle(r.Context(), code, state)
	}
	msg := "Google is connected. You can close this tab or go back to the dashboard."
	status := http.StatusOK
	if err != nil {
		msg = err.Error()
		status = http.StatusBadRequest
	}
	s.render(w, r, "callback", status, struct {
		OK      bool
		Message string
	}{err == nil, msg})
}

func (s *Server) googlePaste(w http.ResponseWriter, r *http.Request) {
	code, state, err := google.ParseRedirect(r.PostFormValue("url"))
	if err == nil {
		err = s.finishGoogle(r.Context(), code, state)
	}
	if err != nil {
		s.back(w, r, "/connections", "err", err.Error())
		return
	}
	s.back(w, r, "/connections", "ok", "Google is connected. Syncing your tasks now.")
}

func (s *Server) googleDisconnect(w http.ResponseWriter, r *http.Request) {
	if err := s.google.Disconnect(r.Context()); err != nil {
		s.back(w, r, "/connections", "err", err.Error())
		return
	}
	s.back(w, r, "/connections", "ok", "Google disconnected. Heraldo has forgotten its login.")
}

// ready is for uptime monitors: 200 only when both WhatsApp and Google work.
func (s *Server) ready(w http.ResponseWriter, _ *http.Request) {
	wa := s.wa.Ready()
	g := s.google.Connected()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if !wa || !g {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(map[string]bool{"whatsapp": wa, "google": g})
}

// ---- settings ----

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request) {
	_, views, err := settings.Effective(r.Context(), s.st, s.env)
	if err != nil {
		http.Error(w, "could not load settings", http.StatusInternalServerError)
		return
	}
	byKey := map[string]settings.View{}
	for _, v := range views {
		byKey[v.Key] = v
	}
	s.render(w, r, "settings", http.StatusOK, struct {
		Fields   map[string]settings.View
		Timezone clock.Status
		Now      string
	}{byKey, s.tz.Status(), s.tz.Now().Format("Mon Jan 2, 15:04")})
}

// applySettings loads the effective settings into the clock and engine and
// re-syncs, since the timezone and all-day time decide when reminders are due.
func (s *Server) applySettings(ctx context.Context) error {
	eff, _, err := settings.Effective(ctx, s.st, s.env)
	if err != nil {
		return err
	}
	if eff.Timezone != s.tz.Location().String() {
		s.log.Info("timezone changed", "zone", eff.Timezone)
	}
	s.tz.Set(eff.Location(), settings.Source(eff, s.env))
	s.eng.SetSettings(eff.Settings)
	go func() {
		_ = s.eng.Sync(s.ctx)
		s.eng.Tick(s.ctx)
	}()
	return nil
}

func (s *Server) settingsSave(w http.ResponseWriter, r *http.Request) {
	heartbeat := r.PostFormValue(settings.Heartbeat)
	if r.PostFormValue("heartbeat_on") == "" {
		heartbeat = "off"
	}
	values := map[string]string{
		settings.Timezone:  r.PostFormValue(settings.Timezone),
		settings.Summary:   r.PostFormValue(settings.Summary),
		settings.Heartbeat: heartbeat,
		settings.AllDay:    r.PostFormValue(settings.AllDay),
	}
	if err := settings.Save(r.Context(), s.st, s.env, values); err != nil {
		s.back(w, r, "/settings", "err", err.Error())
		return
	}
	if err := s.applySettings(r.Context()); err != nil {
		s.back(w, r, "/settings", "err", err.Error())
		return
	}
	s.back(w, r, "/settings", "ok", "Settings saved. They apply right away.")
}

func (s *Server) settingsReset(w http.ResponseWriter, r *http.Request) {
	if err := settings.Reset(r.Context(), s.st); err == nil {
		err = s.applySettings(r.Context())
		if err == nil {
			s.back(w, r, "/settings", "ok", "Settings are back to the values in .env.")
			return
		}
	}
	s.back(w, r, "/settings", "err", "Could not reset settings.")
}

// ---- logs ----

// logLine is a log entry as the Logs tab shows it, in Heraldo's timezone.
type logLine struct {
	Seq   int64  `json:"seq"`
	Time  string `json:"time"`
	Level string `json:"level"`
	Msg   string `json:"msg"`
	Attrs string `json:"attrs"`
}

func (s *Server) logLines(after int64, limit int) []logLine {
	loc := s.tz.Location()
	entries := s.logs.After(after, limit)
	out := make([]logLine, len(entries))
	for i, e := range entries {
		out[i] = logLine{Seq: e.Seq, Time: e.At.In(loc).Format("Jan 2 15:04:05"), Level: e.Level, Msg: e.Msg, Attrs: e.Attrs}
	}
	return out
}

func (s *Server) logsPage(w http.ResponseWriter, r *http.Request) {
	lines := s.logLines(0, 300)
	var last int64
	if len(lines) > 0 {
		last = lines[len(lines)-1].Seq
	}
	s.render(w, r, "logs", http.StatusOK, struct {
		Warnings []string
		Lines    []logLine
		Last     int64
		Level    string
		Timezone string
	}{s.cfg.Warnings, lines, last, s.cfg.LogLevel, s.tz.Location().String()})
}

// apiLogs returns log lines newer than ?after=, for the live view.
func (s *Server) apiLogs(w http.ResponseWriter, r *http.Request) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.logLines(after, 300))
}
