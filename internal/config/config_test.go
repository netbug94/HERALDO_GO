package config

import (
	"strings"
	"testing"
	"time"
)

func required(t *testing.T) {
	t.Setenv("DASHBOARD_USER", "tester")
	t.Setenv("DASHBOARD_PASSWORD", "a-long-test-password")
	t.Setenv("RECIPIENT_PHONE", "+52 55 1234 5678")
	t.Setenv("GOOGLE_CREDENTIALS_JSON", `{"installed":{}}`)
	t.Setenv("TIMEZONE", "America/Mexico_City")
}

// Invalid optional settings fall back to their defaults with a warning
// instead of stopping Heraldo.
func TestInvalidOptionalSettingsFallBack(t *testing.T) {
	required(t)
	t.Setenv("SYNC_INTERVAL_MINUTES", "500")
	t.Setenv("SUMMARY_TIME", "9am")
	t.Setenv("HEARTBEAT_TIME", "25:00")
	t.Setenv("ALL_DAY_CALENDAR_EVENT_TIME", "")
	t.Setenv("LOG_LEVEL", "loud")
	t.Setenv("COOKIE_SECURE", "maybe")
	t.Setenv("ALERT_LEAD_TIME_MINUTES", "15")

	c, err := Load()
	if err != nil {
		t.Fatalf("optional settings must not stop Heraldo: %v", err)
	}
	if c.SyncInterval != 10*time.Minute || c.SummaryTime != "07:00" || c.HeartbeatTime != "12:00" ||
		c.AllDayTime != "09:00" || c.LogLevel != "info" || c.CookieSecure {
		t.Errorf("defaults not used: %+v", c)
	}
	all := strings.Join(c.Warnings, "\n")
	for _, want := range []string{"SYNC_INTERVAL_MINUTES", "SUMMARY_TIME", "HEARTBEAT_TIME", "LOG_LEVEL", "COOKIE_SECURE", "ALERT_LEAD_TIME_MINUTES"} {
		if !strings.Contains(all, want) {
			t.Errorf("no warning about %s in:\n%s", want, all)
		}
	}
	if strings.Contains(all, "ALL_DAY_CALENDAR_EVENT_TIME") {
		t.Errorf("an empty setting just uses the default, without a warning:\n%s", all)
	}
}

func TestValidSettingsHaveNoWarnings(t *testing.T) {
	required(t)
	t.Setenv("SYNC_INTERVAL_MINUTES", "30")
	t.Setenv("SUMMARY_TIME", "9:00")
	t.Setenv("HEARTBEAT_TIME", "off")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", c.Warnings)
	}
	if c.SyncInterval != 30*time.Minute || c.SummaryTime != "09:00" || c.HeartbeatTime != "" {
		t.Errorf("settings not read: %+v", c)
	}
}

func TestMissingRequiredSettingStillStops(t *testing.T) {
	required(t)
	t.Setenv("TIMEZONE", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "TIMEZONE") {
		t.Errorf("err = %v", err)
	}
}
