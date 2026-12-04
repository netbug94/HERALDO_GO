package reminders

import (
	"testing"
	"time"
)

func TestParseTaskTitle(t *testing.T) {
	cases := []struct {
		in, time, title string
		ok              bool
	}{
		{"[09:30] Morning meeting", "09:30", "Morning meeting", true},
		{"   [14:00]   Buy groceries   ", "14:00", "Buy groceries", true},
		{"[9:30] Single-digit hour", "09:30", "Single-digit hour", true},
		{"[15:00] Read [Important] Document", "15:00", "Read [Important] Document", true},
		{"08:15 Workout", "", "08:15 Workout", false},
		{"Just a regular task", "", "Just a regular task", false},
		{"[25:00] Impossible", "", "[25:00] Impossible", false},
		{"[12:61] Impossible", "", "[12:61] Impossible", false},
		{"Morning meeting [09:30]", "", "Morning meeting [09:30]", false},
		{"[10:00]   ", "", "[10:00]", false},
	}
	for _, c := range cases {
		hhmm, title, ok := ParseTaskTitle(c.in)
		if hhmm != c.time || title != c.title || ok != c.ok {
			t.Errorf("ParseTaskTitle(%q) = %q, %q, %v; want %q, %q, %v", c.in, hhmm, title, ok, c.time, c.title, c.ok)
		}
	}
}

func TestPlanTasks(t *testing.T) {
	today := "2026-12-04"
	p := PlanTasks([]TaskInput{
		{ID: "a", ListID: "L", Title: "[08:00] Today timed", Due: "2026-12-04T00:00:00.000Z", Notes: " note "},
		{ID: "b", ListID: "L", Title: "Today untimed", Due: "2026-12-04T00:00:00.000Z"},
		{ID: "c", ListID: "L", Title: "[09:00] Yesterday timed", Due: "2026-12-03T00:00:00.000Z"},
		{ID: "d", ListID: "L", Title: "Yesterday untimed", Due: "2026-12-03T00:00:00.000Z"},
		{ID: "e", ListID: "L", Title: "[10:00] Tomorrow", Due: "2026-12-05T00:00:00.000Z"},
		{ID: "f", ListID: "L", Title: "[10:00] No due date"},
	}, today)

	if len(p.Items) != 1 || p.Items[0].SourceID != "a" || p.Items[0].Time != "08:00" || p.Items[0].Notes != "note" {
		t.Fatalf("items = %+v", p.Items)
	}
	if p.Items[0].Key != "task:a@2026-12-04T08:00" {
		t.Errorf("key = %q", p.Items[0].Key)
	}
	if len(p.Overdue) != 1 || p.Overdue[0] != (Leftover{SourceID: "c", Title: "Yesterday timed", Date: "2026-12-03", Time: "09:00"}) {
		t.Errorf("overdue = %v", p.Overdue)
	}
	if len(p.Skipped) != 1 || p.Skipped[0] != "Today untimed" {
		t.Errorf("skipped = %v", p.Skipped)
	}
}

func TestPlanEvents(t *testing.T) {
	loc, _ := time.LoadLocation("America/Mexico_City")
	today := "2026-12-04"
	at := func(d string, h, m int) time.Time {
		day, _ := time.ParseInLocation("2006-01-02", d, loc)
		return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
	}
	items := PlanEvents([]EventInput{
		{ID: "timed", Summary: "Dentist", Start: at(today, 15, 30)},
		{ID: "overnight", Summary: "Night shift", Start: at("2026-12-03", 23, 0)},
		{ID: "cancelled", Summary: "Nope", Status: "cancelled", Start: at(today, 10, 0)},
		{ID: "declined", Summary: "Nope", SelfDeclined: true, Start: at(today, 11, 0)},
		{ID: "trip", Summary: "Trip", StartDate: "2026-12-03", EndDate: "2026-12-06"},
		{ID: "ended", Summary: "Over", StartDate: "2026-12-02", EndDate: "2026-12-04"},
		{ID: "notitle", Start: at(today, 18, 0)},
	}, today, loc, "09:00")

	got := map[string]Item{}
	for _, it := range items {
		got[it.SourceID] = it
	}
	if len(items) != 3 {
		t.Fatalf("got %d items: %+v", len(items), items)
	}
	if it := got["timed"]; it.Time != "15:30" || it.Title != "🗓️ Dentist" || it.Key != "cal:timed@2026-12-04T15:30" {
		t.Errorf("timed = %+v", it)
	}
	// A multi-day all-day event alerts on each day it covers, not just the first.
	if it := got["trip"]; it.Time != "09:00" || !it.AllDay || it.Key != "cal:trip@2026-12-04T09:00" {
		t.Errorf("trip = %+v", it)
	}
	if it := got["notitle"]; it.Title != "🗓️ Busy" {
		t.Errorf("notitle = %+v", it)
	}
	if _, ok := got["overnight"]; ok {
		t.Error("an event that started yesterday must not alert again today")
	}
}

func TestFormatReminder(t *testing.T) {
	if got := FormatReminder("Gym", "", "07:00", false); got != "*📜 Gym*" {
		t.Errorf("on time = %q", got)
	}
	want := "*📜❗PAST DUE*\n*⏳ Scheduled: 07:00*\n*Gym*\nbring towel"
	if got := FormatReminder("Gym", "bring towel", "07:00", true); got != want {
		t.Errorf("late = %q", got)
	}
}

func TestFormatSummary(t *testing.T) {
	got := FormatSummary([]Leftover{
		{Title: "Late today", Date: "2026-12-04", Time: "03:00"},
		{Title: "🗓️ Dentist", Date: "2026-12-03", Time: "21:00"},
		{Title: "File taxes", Date: "2026-12-02", Time: "10:00"},
	}, "2026-12-04")
	want := "*📜‼️ Morning summary: 3 not done*\n" +
		"• Wed Dec 2 10:00 · File taxes\n" +
		"• Thu Dec 3 21:00 · 🗓️ Dentist\n" +
		"• today 03:00 · Late today"
	if got != want {
		t.Errorf("summary =\n%s\nwant\n%s", got, want)
	}
}
