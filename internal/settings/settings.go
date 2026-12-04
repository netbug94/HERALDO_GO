// Package settings lets the dashboard override reminder timing and the
// timezone from .env.
// Overrides are saved in the database: .env is never rewritten, and
// resetting a setting goes back to its .env value.
package settings

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/netbug94/heraldo-go/internal/reminders"
	"github.com/netbug94/heraldo-go/internal/store"
)

const prefix = "setting:"

const (
	Summary   = "summary_time"
	Heartbeat = "heartbeat_time" // "off" disables it
	AllDay    = "all_day_time"
	LeadTime  = "lead_minutes"
	Timezone  = "timezone"
)

// Keys lists every setting the dashboard can change.
var Keys = []string{Timezone, Summary, Heartbeat, AllDay, LeadTime}

// Values is everything the dashboard can change.
type Values struct {
	reminders.Settings
	Timezone string // IANA name, such as America/Mexico_City
}

// Source says where the timezone came from, for the dashboard.
func Source(eff, env Values) string {
	if eff.Timezone == env.Timezone {
		return ".env"
	}
	return "Settings"
}

// Location loads the timezone. Values from Effective are always valid.
func (v Values) Location() *time.Location {
	loc, err := time.LoadLocation(v.Timezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

// View is one setting as the dashboard shows it.
type View struct {
	Key      string
	Value    string // current value
	EnvValue string // value from .env
	Changed  bool   // overridden from the dashboard
}

func format(s Values, key string) string {
	switch key {
	case Timezone:
		return s.Timezone
	case Summary:
		return s.SummaryTime
	case Heartbeat:
		if s.HeartbeatTime == "" {
			return "off"
		}
		return s.HeartbeatTime
	case AllDay:
		return s.AllDayTime
	case LeadTime:
		return strconv.Itoa(int(s.LeadTime / time.Minute))
	}
	return ""
}

// Validate checks and cleans a value typed into the dashboard.
func Validate(key, value string) (string, error) {
	value = strings.TrimSpace(value)
	if key == Timezone {
		loc, err := time.LoadLocation(value)
		if err != nil || value == "" || value == "Local" {
			return "", fmt.Errorf("%q is not a timezone name like America/Mexico_City or Asia/Shanghai", value)
		}
		return loc.String(), nil
	}
	value = strings.ToLower(value)
	switch key {
	case Heartbeat:
		if value == "" || value == "off" {
			return "off", nil
		}
		fallthrough
	case Summary, AllDay:
		t, err := time.Parse("15:04", value)
		if err != nil {
			return "", fmt.Errorf("%q is not a 24-hour time like 07:30", value)
		}
		return t.Format("15:04"), nil
	case LeadTime:
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 || n > 720 {
			return "", fmt.Errorf("lead time must be between 0 and 720 minutes")
		}
		return strconv.Itoa(n), nil
	}
	return "", fmt.Errorf("unknown setting %q", key)
}

func apply(s *Values, key, value string) {
	switch key {
	case Timezone:
		s.Timezone = value
	case Summary:
		s.SummaryTime = value
	case Heartbeat:
		if value == "off" {
			s.HeartbeatTime = ""
		} else {
			s.HeartbeatTime = value
		}
	case AllDay:
		s.AllDayTime = value
	case LeadTime:
		n, _ := strconv.Atoi(value)
		s.LeadTime = time.Duration(n) * time.Minute
	}
}

// Effective returns the .env settings with dashboard overrides applied.
func Effective(ctx context.Context, st *store.Store, env Values) (Values, []View, error) {
	out := env
	var views []View
	for _, k := range Keys {
		v := View{Key: k, EnvValue: format(env, k)}
		saved, ok, err := st.Get(ctx, prefix+k)
		if err != nil {
			return env, nil, err
		}
		if clean, verr := Validate(k, saved); ok && verr == nil {
			apply(&out, k, clean)
			v.Changed = clean != v.EnvValue
		}
		v.Value = format(out, k)
		views = append(views, v)
	}
	return out, views, nil
}

// Save stores dashboard values. A value equal to .env removes the override.
func Save(ctx context.Context, st *store.Store, env Values, values map[string]string) error {
	clean := map[string]string{}
	for _, k := range Keys {
		raw, ok := values[k]
		if !ok {
			continue
		}
		v, err := Validate(k, raw)
		if err != nil {
			return err
		}
		clean[k] = v
	}
	for k, v := range clean {
		var err error
		if v == format(env, k) {
			err = st.Delete(ctx, prefix+k)
		} else {
			err = st.Set(ctx, prefix+k, v)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Reset removes every override, going back to .env.
func Reset(ctx context.Context, st *store.Store) error {
	for _, k := range Keys {
		if err := st.Delete(ctx, prefix+k); err != nil {
			return err
		}
	}
	return nil
}
