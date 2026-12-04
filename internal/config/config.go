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

	LeadTime      time.Duration
	AllDayTime    string // HH:MM
	SummaryTime   string // HH:MM
	HeartbeatTime string // HH:MM, or "" when disabled
	SyncInterval  time.Duration

	LogLevel string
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

// Load reads and validates the configuration. All problems are reported at once.
func Load() (*Config, error) {
	var errs []error
	c := &Config{
		ListenAddr:        or(env("LISTEN_ADDR"), ":8080"),
		DataDir:           or(env("DATA_DIR"), "./data"),
		DashboardUser:     env("DASHBOARD_USER"),
		DashboardPassword: os.Getenv("DASHBOARD_PASSWORD"),
		GoogleRedirectURL: or(env("GOOGLE_REDIRECT_URL"), "http://localhost:8080/google/callback"),
		LogLevel:          strings.ToLower(or(env("LOG_LEVEL"), "info")),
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

	c.CookieSecure, _ = strconv.ParseBool(env("COOKIE_SECURE"))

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

	lead, err := strconv.Atoi(or(env("ALERT_LEAD_TIME_MINUTES"), "0"))
	if err != nil || lead < 0 || lead > 720 {
		errs = append(errs, errors.New("ALERT_LEAD_TIME_MINUTES must be a number of minutes between 0 and 720"))
	}
	c.LeadTime = time.Duration(lead) * time.Minute

	c.AllDayTime = clockVar(&errs, "ALL_DAY_TIME", "09:00", "ALL_DAY_TIME", "ALL_DAY_MENSAJERO_TIME")
	c.SummaryTime = clockVar(&errs, "SUMMARY_TIME", "07:00", "SUMMARY_TIME", "SUMMARY_TASK_TIME")
	if hb := strings.ToLower(env("HEARTBEAT_TIME")); hb == "off" || hb == "none" {
		c.HeartbeatTime = ""
	} else {
		c.HeartbeatTime = clockVar(&errs, "HEARTBEAT_TIME", "12:00", "HEARTBEAT_TIME")
	}

	sync, err := strconv.Atoi(or(env("SYNC_INTERVAL_MINUTES"), "10"))
	if err != nil || sync < 1 || sync > 120 {
		errs = append(errs, errors.New("SYNC_INTERVAL_MINUTES must be between 1 and 120"))
		sync = 10
	}
	c.SyncInterval = time.Duration(sync) * time.Minute

	return c, errors.Join(errs...)
}

func clockVar(errs *[]error, label, def string, names ...string) string {
	v := or(env(names...), def)
	if _, err := time.Parse("15:04", v); err != nil {
		*errs = append(*errs, fmt.Errorf("%s must look like 07:30 (24-hour), got %q", label, v))
		return def
	}
	return v
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
