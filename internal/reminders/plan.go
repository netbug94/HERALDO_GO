// Package reminders decides what to send and when. The functions in this file
// are pure (no network, no database) so the rules can be tested directly.
package reminders

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	SourceTask     = "task"
	SourceCalendar = "calendar"

	dateLayout = "2006-01-02"
	timeLayout = "15:04"
)

// TaskInput is a Google Task as Heraldo needs it.
type TaskInput struct {
	ID     string
	ListID string
	Title  string
	Notes  string
	Due    string // RFC 3339; Google only keeps the date part
}

// EventInput is a Google Calendar event as Heraldo needs it.
type EventInput struct {
	ID           string
	Summary      string
	Description  string
	Status       string    // "confirmed", "tentative" or "cancelled"
	Start        time.Time // zero for all-day events
	StartDate    string    // all-day events: first day (2006-01-02)
	EndDate      string    // all-day events: day after the last day (exclusive)
	SelfDeclined bool
}

// Item is one reminder planned for a specific day and time.
type Item struct {
	Key      string
	Source   string
	SourceID string
	ListID   string
	Title    string
	Notes    string
	Date     string // 2006-01-02
	Time     string // 15:04
	AllDay   bool
}

var titleTime = regexp.MustCompile(`^\[(\d{1,2}):(\d{2})\]\s*(.+)$`)

// ParseTaskTitle reads "[HH:MM] Title". ok is false when there is no valid time.
func ParseTaskTitle(raw string) (hhmm, title string, ok bool) {
	raw = strings.TrimSpace(raw)
	m := titleTime.FindStringSubmatch(raw)
	if m == nil {
		return "", raw, false
	}
	hour := m[1]
	if len(hour) == 1 {
		hour = "0" + hour
	}
	t, err := time.Parse(timeLayout, hour+":"+m[2])
	if err != nil {
		return "", raw, false
	}
	title = strings.TrimSpace(m[3])
	if title == "" {
		return "", raw, false
	}
	return t.Format(timeLayout), title, true
}

// taskDueDate returns the task's due date (2006-01-02) or "".
func taskDueDate(due string) string {
	if len(due) < 10 {
		return ""
	}
	d := due[:10]
	if _, err := time.Parse(dateLayout, d); err != nil {
		return ""
	}
	return d
}

// Leftover is something from an earlier day that is still not done.
type Leftover struct {
	SourceID string
	Title    string
	Date     string // 2006-01-02
	Time     string // 15:04
}

// TaskPlan is the result of looking at all tasks for one day.
type TaskPlan struct {
	Items   []Item
	Overdue []Leftover // timed tasks from earlier days still not done
	Skipped []string   // titles due today that lack a [HH:MM] time
}

// PlanTasks turns Google Tasks into today's reminders.
func PlanTasks(tasks []TaskInput, today string) TaskPlan {
	var p TaskPlan
	for _, t := range tasks {
		date := taskDueDate(t.Due)
		if date == "" || date > today {
			continue
		}
		hhmm, title, ok := ParseTaskTitle(t.Title)
		if date < today {
			if ok {
				p.Overdue = append(p.Overdue, Leftover{SourceID: t.ID, Title: title, Date: date, Time: hhmm})
			}
			continue
		}
		if !ok {
			p.Skipped = append(p.Skipped, strings.TrimSpace(t.Title))
			continue
		}
		p.Items = append(p.Items, Item{
			Key:      fmt.Sprintf("task:%s@%sT%s", t.ID, date, hhmm),
			Source:   SourceTask,
			SourceID: t.ID,
			ListID:   t.ListID,
			Title:    title,
			Notes:    strings.TrimSpace(t.Notes),
			Date:     date,
			Time:     hhmm,
		})
	}
	return p
}

// PlanEvents turns calendar events into today's reminders.
//
// Timed events alert at their start time, but only on the day they start: an
// event from 23:00 yesterday to 01:00 today does not alert again today.
// All-day events alert at allDayTime on every day they cover.
func PlanEvents(events []EventInput, today string, loc *time.Location, allDayTime string) []Item {
	var out []Item
	for _, e := range events {
		if e.Status == "cancelled" || e.SelfDeclined {
			continue
		}
		title := strings.TrimSpace(e.Summary)
		if title == "" {
			title = "Busy"
		}
		it := Item{
			Source:   SourceCalendar,
			SourceID: e.ID,
			Notes:    strings.TrimSpace(e.Description),
			Date:     today,
		}
		if !e.Start.IsZero() {
			start := e.Start.In(loc)
			if start.Format(dateLayout) != today {
				continue
			}
			it.Time = start.Format(timeLayout)
			it.Title = "🗓️ " + title
		} else {
			if e.StartDate == "" || e.StartDate > today {
				continue
			}
			end := e.EndDate
			if end == "" {
				end = nextDay(e.StartDate)
			}
			if today >= end {
				continue
			}
			it.Time = allDayTime
			it.AllDay = true
			it.Title = "🌅 [All Day] " + title
		}
		it.Key = fmt.Sprintf("cal:%s@%sT%s", e.ID, it.Date, it.Time)
		out = append(out, it)
	}
	return out
}

func nextDay(date string) string {
	d, err := time.Parse(dateLayout, date)
	if err != nil {
		return date
	}
	return d.AddDate(0, 0, 1).Format(dateLayout)
}

// DueAt is when an item should be sent, after subtracting the lead time.
func DueAt(date, hhmm string, loc *time.Location, lead time.Duration) (time.Time, error) {
	t, err := time.ParseInLocation(dateLayout+" "+timeLayout, date+" "+hhmm, loc)
	if err != nil {
		return time.Time{}, err
	}
	return t.Add(-lead), nil
}

// FormatReminder builds the WhatsApp text for one reminder.
func FormatReminder(title, notes, hhmm string, late bool) string {
	var b strings.Builder
	if late {
		fmt.Fprintf(&b, "*📜❗PAST DUE*\n*⏳ Scheduled: %s*\n*%s*", hhmm, title)
	} else {
		fmt.Fprintf(&b, "*📜 %s*", title)
	}
	if notes != "" {
		b.WriteString("\n")
		b.WriteString(notes)
	}
	return b.String()
}

// FormatSummary builds the single morning message listing everything that
// was not done, oldest first, with the day and time it was meant for.
func FormatSummary(items []Leftover, today string) string {
	sorted := append([]Leftover(nil), items...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Date != sorted[j].Date {
			return sorted[i].Date < sorted[j].Date
		}
		return sorted[i].Time < sorted[j].Time
	})
	var b strings.Builder
	fmt.Fprintf(&b, "*📜‼️ Morning summary: %d not done*", len(sorted))
	for _, it := range sorted {
		day := "today"
		if it.Date != today {
			if d, err := time.Parse(dateLayout, it.Date); err == nil {
				day = d.Format("Mon Jan 2")
			} else {
				day = it.Date
			}
		}
		fmt.Fprintf(&b, "\n• %s %s · %s", day, it.Time, it.Title)
	}
	return b.String()
}
