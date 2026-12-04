package settings

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/netbug94/heraldo-go/internal/reminders"
	"github.com/netbug94/heraldo-go/internal/store"
)

func TestOverridesAndReset(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	env := Values{
		Settings: reminders.Settings{SummaryTime: "07:00", HeartbeatTime: "12:00", AllDayTime: "09:00"},
		Timezone: "America/Mexico_City",
	}

	if err := Save(ctx, st, env, map[string]string{Summary: "6:30", Heartbeat: "off", LeadTime: "10", AllDay: "09:00", Timezone: " Asia/Shanghai "}); err != nil {
		t.Fatal(err)
	}
	got, views, err := Effective(ctx, st, env)
	if err != nil {
		t.Fatal(err)
	}
	want := Values{
		Settings: reminders.Settings{SummaryTime: "06:30", HeartbeatTime: "", AllDayTime: "09:00", LeadTime: 10 * time.Minute},
		Timezone: "Asia/Shanghai",
	}
	if got != want {
		t.Fatalf("effective = %+v, want %+v", got, want)
	}
	changed := map[string]bool{}
	for _, v := range views {
		changed[v.Key] = v.Changed
	}
	if !changed[Summary] || !changed[Heartbeat] || !changed[LeadTime] || !changed[Timezone] || changed[AllDay] {
		t.Errorf("changed = %v", changed)
	}

	if err := Save(ctx, st, env, map[string]string{Summary: "25:00"}); err == nil {
		t.Error("an invalid time must be rejected")
	}
	for _, bad := range []string{"Mars/Olympus", "", "Local"} {
		if err := Save(ctx, st, env, map[string]string{Timezone: bad}); err == nil {
			t.Errorf("timezone %q must be rejected", bad)
		}
	}

	if err := Reset(ctx, st); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := Effective(ctx, st, env); got != env {
		t.Errorf("after reset = %+v, want %+v", got, env)
	}
}
