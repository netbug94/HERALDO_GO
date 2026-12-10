// Package config reads Heraldo's settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/netbug94/heraldo-go/internal/phone"
)

type Config struct {
	ListenAddr string
	DataDir    string

	DashboardUser     string
	DashboardPassword string
	CookieSecure      bool

	RecipientPhone string // digits only
	SenderPhone    string // digits only; empty means any account may link

	GoogleCredentials []byte
	GoogleRedirectURL string

	Timezone *time.Location

	AllDayTime    string // HH:MM
	SummaryTime   string // HH:MM
	HeartbeatTime string // HH:MM, or "" when disabled
	SyncInterval  time.Duration

	LogLevel string // debug, info, warn or error

	// Warnings lists optional settings that were invalid (a default is used
	// instead) or out of date. They are logged and shown on the Logs tab.
	Warnings []string
}

func (c *Config) warn(format string, args ...any) {
	c.Warnings = append(c.Warnings, fmt.Sprintf(format, args...))
}

// env returns the first non-empty variable among names.
func env(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

// Load reads and validates the configuration. A missing or invalid required
// setting stops Heraldo, with all problems reported at once. An invalid
// optional setting falls back to its default and is added to Warnings.
func Load() (*Config, error) {
	var errs []error
	c := &Config{
		ListenAddr:        or(env("LISTEN_ADDR"), ":8080"),
		DataDir:           or(env("DATA_DIR"), "./data"),
		DashboardUser:     env("DASHBOARD_USER"),
		DashboardPassword: os.Getenv("DASHBOARD_PASSWORD"),
		GoogleRedirectURL: or(env("GOOGLE_REDIRECT_URL"), "http://localhost:8080/google/callback"),
	}

	switch lvl := strings.ToLower(or(env("LOG_LEVEL"), "info")); lvl {
	case "debug", "info", "warn", "error":
		c.LogLevel = lvl
	default:
		c.LogLevel = "info"
		c.warn("LOG_LEVEL %q is not debug, info, warn or error; using info", lvl)
	}

	if c.DashboardUser == "" {
		errs = append(errs, errors.New("DASHBOARD_USER is required"))
	}
	switch {
	case c.DashboardPassword == "":
		errs = append(errs, errors.New("DASHBOARD_PASSWORD is required"))
	case len(c.DashboardPassword) < 10:
		errs = append(errs, errors.New("DASHBOARD_PASSWORD must be at least 10 characters"))
	case strings.Contains(strings.ToLower(c.DashboardPassword), "change_me"),
		c.DashboardPassword == "your_strong_password_here":
		errs = append(errs, errors.New("DASHBOARD_PASSWORD is still the example value; set your own"))
	}

	if v := env("COOKIE_SECURE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			c.warn("COOKIE_SECURE %q is not true or false; using false", v)
		}
		c.CookieSecure = b
	}

	// Spaces, dashes, brackets and a leading + or 00 are all fine.
	c.RecipientPhone = phone.Normalize(env("RECIPIENT_PHONE", "MENSAJERO_PHONE"))
	if len(c.RecipientPhone) < 8 {
		errs = append(errs, errors.New("RECIPIENT_PHONE is required: the WhatsApp number that receives reminders, with country code (for example +52 55 1234 5678)"))
	}
	c.SenderPhone = phone.Normalize(env("SENDER_PHONE"))
	if c.SenderPhone != "" && len(c.SenderPhone) < 8 {
		errs = append(errs, errors.New("SENDER_PHONE must include the country code (for example +52 55 1234 5678)"))
	}

	if raw := env("GOOGLE_CREDENTIALS_JSON"); raw != "" {
		c.GoogleCredentials = []byte(strings.Trim(raw, "'"))
	} else if path := env("GOOGLE_CREDENTIALS_FILE"); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			errs = append(errs, fmt.Errorf("GOOGLE_CREDENTIALS_FILE: %w", err))
		}
		c.GoogleCredentials = b
	} else {
		errs = append(errs, errors.New("GOOGLE_CREDENTIALS_JSON (or GOOGLE_CREDENTIALS_FILE) is required"))
	}

	// Required: it is the default when the dashboard hasn't changed it, and a
	// silent UTC default would shift every reminder by hours.
	loc := time.UTC
	if tzName := env("TIMEZONE"); tzName == "" {
		errs = append(errs, errors.New("TIMEZONE is required, for example TIMEZONE=America/Mexico_City"))
	} else if l, err := time.LoadLocation(tzName); err != nil || tzName == "Local" {
		errs = append(errs, fmt.Errorf("TIMEZONE %q is not a valid timezone name like America/Mexico_City", tzName))
	} else {
		loc = l
	}
	c.Timezone = loc

	// ALL_DAY_TIME and ALL_DAY_MENSAJERO_TIME are older names, still accepted.
	c.AllDayTime = c.clockVar("ALL_DAY_CALENDAR_EVENT_TIME", "09:00", "ALL_DAY_TIME", "ALL_DAY_MENSAJERO_TIME")
	c.SummaryTime = c.clockVar("SUMMARY_TIME", "07:00", "SUMMARY_TASK_TIME")
	if hb := strings.ToLower(env("HEARTBEAT_TIME")); hb == "off" || hb == "none" {
		c.HeartbeatTime = ""
	} else {
		c.HeartbeatTime = c.clockVar("HEARTBEAT_TIME", "12:00")
	}

	c.SyncInterval = 10 * time.Minute
	if v := env("SYNC_INTERVAL_MINUTES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 120 {
			c.warn("SYNC_INTERVAL_MINUTES %q is not a number from 1 to 120; using 10", v)
		} else {
			c.SyncInterval = time.Duration(n) * time.Minute
		}
	}

	for _, r := range [][2]string{
		{"MENSAJERO_PHONE", "RECIPIENT_PHONE"},
		{"ALL_DAY_TIME", "ALL_DAY_CALENDAR_EVENT_TIME"},
		{"ALL_DAY_MENSAJERO_TIME", "ALL_DAY_CALENDAR_EVENT_TIME"},
		{"SUMMARY_TASK_TIME", "SUMMARY_TIME"},
	} {
		if env(r[0]) != "" {
			c.warn("%s is an old name; rename it to %s in .env (it still works for now)", r[0], r[1])
		}
	}
	for _, name := range []string{"ALERT_LEAD_TIME_MINUTES", "REMIND_EARLY_MINUTES", "TIMEZONE_URL", "GIST_TIMEZONE_URL"} {
		if env(name) != "" {
			c.warn("%s is no longer used and is ignored; you can delete it from .env", name)
		}
	}

	return c, errors.Join(errs...)
}

// clockVar reads an optional HH:MM setting (from name, or an older name),
// falling back to def with a warning if it is not a valid time.
func (c *Config) clockVar(name, def string, older ...string) string {
	v := env(append([]string{name}, older...)...)
	if v == "" {
		return def
	}
	t, err := time.Parse("15:04", v)
	if err != nil {
		c.warn("%s %q is not a 24-hour time like 07:30; using %s", name, v, def)
		return def
	}
	return t.Format("15:04")
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
