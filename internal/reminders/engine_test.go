package reminders

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/netbug94/heraldo-go/internal/store"
)

// ---- fakes ----

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time           { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *fakeClock) Location() *time.Location { return c.Now().Location() }
func (c *fakeClock) set(t time.Time)          { c.mu.Lock(); c.now = t; c.mu.Unlock() }

type fakeMessenger struct {
	ready bool
	fail  error
	sent  []string
}

func (m *fakeMessenger) Ready() bool { return m.ready }
func (m *fakeMessenger) Send(_ context.Context, text string) error {
	if m.fail != nil {
		return m.fail
	}
	m.sent = append(m.sent, text)
	return nil
}

var errAuth = errors.New("invalid_grant")

type fakeSource struct {
	connected bool
	tasks     []TaskInput
	events    []EventInput
	taskErr   error
	eventErr  error
	completed []string
	expired   bool
}

func (s *fakeSource) Connected() bool { return s.connected }
func (s *fakeSource) FetchTasks(context.Context) ([]TaskInput, error) {
	return s.tasks, s.taskErr
}
func (s *fakeSource) FetchEvents(context.Context, time.Time, time.Time) ([]EventInput, error) {
	return s.events, s.eventErr
}
func (s *fakeSource) CompleteTask(_ context.Context, _, id string) error {
	s.completed = append(s.completed, id)
	return nil
}
func (s *fakeSource) IsAuthError(err error) bool  { return errors.Is(err, errAuth) }
func (s *fakeSource) MarkExpired(context.Context) { s.expired = true; s.connected = false }

type harness struct {
	t     *testing.T
	ctx   context.Context
	loc   *time.Location
	clock *fakeClock
	msg   *fakeMessenger
	src   *fakeSource
	st    *store.Store
	eng   *Engine
}

func newHarness(t *testing.T, start string) *harness {
	t.Helper()
	ctx := context.Background()
	loc, _ := time.LoadLocation("America/Mexico_City")
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := &harness{t: t, ctx: ctx, loc: loc, clock: &fakeClock{}, msg: &fakeMessenger{ready: true},
		src: &fakeSource{connected: true}, st: st}
	h.at(start)
	h.eng = NewEngine(Settings{AllDayTime: "09:00", SummaryTime: "07:00", HeartbeatTime: ""}, st, h.src, h.msg, h.clock,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.eng.gap = 0
	return h
}

func (h *harness) at(s string) {
	h.t.Helper()
	tm, err := time.ParseInLocation("2006-01-02 15:04", s, h.loc)
	if err != nil {
		h.t.Fatal(err)
	}
	h.clock.set(tm)
}

func (h *harness) sync() {
	h.t.Helper()
	_ = h.eng.Sync(h.ctx)
}

func (h *harness) tick() { h.eng.Tick(h.ctx) }

func (h *harness) wantSent(n int) {
	h.t.Helper()
	if len(h.msg.sent) != n {
		h.t.Fatalf("sent %d messages, want %d: %q", len(h.msg.sent), n, h.msg.sent)
	}
}

func (h *harness) event(id, title, date string, hh, mm int) EventInput {
	d, _ := time.ParseInLocation("2006-01-02", date, h.loc)
	return EventInput{ID: id, Summary: title, Start: d.Add(time.Duration(hh)*time.Hour + time.Duration(mm)*time.Minute)}
}

// ---- tests ----

func TestSendsOnceAtTheRightTime(t *testing.T) {
	h := newHarness(t, "2026-12-04 08:00")
	h.src.tasks = []TaskInput{{ID: "t1", ListID: "L", Title: "[08:30] Pay rent", Due: "2026-12-04T00:00:00.000Z"}}
	h.sync()

	h.tick()
	h.wantSent(0)

	h.at("2026-12-04 08:30")
	h.tick()
	h.wantSent(1)
	if h.msg.sent[0] != "*📜 Pay rent*" {
		t.Errorf("message = %q", h.msg.sent[0])
	}
	if len(h.src.completed) != 1 {
		t.Errorf("task should be marked done in Google")
	}

	// Later ticks and syncs (Google may still list it) must not resend.
	h.at("2026-12-04 08:31")
	h.sync()
	h.tick()
	h.wantSent(1)
}

func TestLateReminderIsMarkedPastDue(t *testing.T) {
	h := newHarness(t, "2026-12-04 10:00")
	h.src.tasks = []TaskInput{{ID: "t1", Title: "[08:30] Pay rent", Due: "2026-12-04T00:00:00.000Z"}}
	h.sync()
	h.tick()
	h.wantSent(1)
	if !strings.Contains(h.msg.sent[0], "PAST DUE") {
		t.Errorf("message = %q", h.msg.sent[0])
	}
	if len(h.src.completed) != 0 {
		t.Errorf("a late task must stay open in Google: %v", h.src.completed)
	}
}

func TestNothingIsLostWhileWhatsAppIsDown(t *testing.T) {
	h := newHarness(t, "2026-12-04 08:30")
	h.src.tasks = []TaskInput{{ID: "t1", Title: "[08:30] Pay rent", Due: "2026-12-04T00:00:00.000Z"}}
	h.sync()
	h.msg.ready = false
	for i := 0; i < 10; i++ {
		h.tick()
	}
	h.msg.ready = true
	h.tick()
	h.wantSent(1)
}

// A failed send is retried after 1, 2, 5, 10 and 30 minutes, then given up.
func TestRetriesBackOffThenGiveUp(t *testing.T) {
	h := newHarness(t, "2026-12-04 08:30")
	h.src.tasks = []TaskInput{{ID: "t1", Title: "[08:30] Pay rent", Due: "2026-12-04T00:00:00.000Z"}}
	h.sync()
	h.msg.fail = errors.New("boom")
	key := "task:t1@2026-12-04T08:30"
	attempts := func() int {
		o, _, _ := h.st.GetOccurrence(h.ctx, key)
		return o.Attempts
	}

	h.tick()
	h.tick() // too soon: no second attempt
	if attempts() != 1 {
		t.Fatalf("attempts = %d, want 1", attempts())
	}
	for i, at := range []string{"08:31", "08:33", "08:38", "08:48"} {
		h.at("2026-12-04 " + at)
		h.tick()
		if attempts() != i+2 {
			t.Fatalf("at %s attempts = %d, want %d", at, attempts(), i+2)
		}
	}
	o, _, _ := h.st.GetOccurrence(h.ctx, key)
	if o.Status != store.StatusFailed {
		t.Fatalf("status = %s, want failed", o.Status)
	}

	// A temporary problem that clears before the last attempt still gets through.
	h2 := newHarness(t, "2026-12-04 08:30")
	h2.src.tasks = h.src.tasks
	h2.sync()
	h2.msg.fail = errors.New("hiccup")
	h2.tick()
	h2.msg.fail = nil
	h2.at("2026-12-04 08:31")
	h2.tick()
	h2.wantSent(1)
}

// Old bug: a Calendar error dropped that day's unsent calendar reminders.
func TestCalendarErrorKeepsExistingReminders(t *testing.T) {
	h := newHarness(t, "2026-12-04 08:00")
	h.src.events = []EventInput{h.event("e1", "Dentist", "2026-12-04", 9, 0)}
	h.sync()

	h.src.eventErr = errors.New("503 backend error")
	h.at("2026-12-04 08:45")
	h.sync()

	h.at("2026-12-04 09:00")
	h.tick()
	h.wantSent(1)
}

// Old bug: an event already sent and then moved to another day at the same
// time was never sent again.
func TestEventMovedToAnotherDayAlertsAgain(t *testing.T) {
	h := newHarness(t, "2026-12-04 09:00")
	h.src.events = []EventInput{h.event("e1", "Standup", "2026-12-04", 9, 0)}
	h.sync()
	h.tick()
	h.wantSent(1)

	h.at("2026-12-05 08:00")
	h.src.events = []EventInput{h.event("e1", "Standup", "2026-12-05", 9, 0)}
	h.sync()
	h.at("2026-12-05 09:00")
	h.tick()
	h.wantSent(2)
}

func TestRescheduledReminderUsesNewTimeOnly(t *testing.T) {
	h := newHarness(t, "2026-12-04 08:00")
	h.src.events = []EventInput{h.event("e1", "Call", "2026-12-04", 9, 0)}
	h.sync()

	h.src.events = []EventInput{h.event("e1", "Call", "2026-12-04", 11, 0)}
	h.sync()

	h.at("2026-12-04 09:30")
	h.tick()
	h.wantSent(0)
	h.at("2026-12-04 11:00")
	h.tick()
	h.wantSent(1)
}

func TestDeletedReminderIsNotSent(t *testing.T) {
	h := newHarness(t, "2026-12-04 08:00")
	h.src.events = []EventInput{h.event("e1", "Call", "2026-12-04", 9, 0)}
	h.sync()
	h.src.events = nil
	h.sync()
	h.at("2026-12-04 09:00")
	h.tick()
	h.wantSent(0)
}

// Old bug: missed calendar items could disappear from the morning summary.
func TestSummaryIncludesMissedAndOverdue(t *testing.T) {
	h := newHarness(t, "2026-12-03 08:00")
	h.src.events = []EventInput{h.event("e1", "Dentist", "2026-12-03", 15, 0)}
	h.sync()
	h.msg.ready = false // WhatsApp down for the rest of the day

	h.at("2026-12-04 06:00")
	h.src.events = nil
	h.src.tasks = []TaskInput{{ID: "t1", Title: "[10:00] File taxes", Due: "2026-12-03T00:00:00.000Z"}}
	h.sync()
	h.sync() // a second sync before the summary must not lose anything
	h.msg.ready = true

	h.tick()
	h.wantSent(0) // not 07:00 yet

	h.at("2026-12-04 07:00")
	h.tick()
	h.wantSent(1)
	s := h.msg.sent[0]
	if !strings.Contains(s, "2 not done") || !strings.Contains(s, "Thu Dec 3 15:00 · 🗓️ Dentist") ||
		!strings.Contains(s, "Thu Dec 3 10:00 · File taxes") {
		t.Fatalf("summary = %q", s)
	}
	if len(h.src.completed) != 0 {
		t.Errorf("summary items must not be marked done in Google: %v", h.src.completed)
	}

	// Only once a day.
	h.at("2026-12-04 08:00")
	h.tick()
	h.wantSent(1)
}

// Server down from 23:00 to 03:00: yesterday's 23:30 reminder is not sent at
// 03:00 (its day is over; it goes in the 07:00 summary), but today's 01:00 one
// is sent right away as PAST DUE, since it is still its day.
func TestDowntimeOverMidnight(t *testing.T) {
	h := newHarness(t, "2026-12-03 22:00")
	h.src.events = []EventInput{h.event("late", "Take pills", "2026-12-03", 23, 30)}
	h.sync()

	h.at("2026-12-04 03:00") // back up
	h.src.events = []EventInput{h.event("night", "Night alarm", "2026-12-04", 1, 0)}
	h.sync()
	h.tick()
	h.wantSent(1)
	if s := h.msg.sent[0]; !strings.Contains(s, "PAST DUE") || !strings.Contains(s, "Night alarm") {
		t.Fatalf("catch-up = %q", s)
	}

	h.at("2026-12-04 07:00")
	h.tick()
	h.wantSent(2)
	if s := h.msg.sent[1]; !strings.Contains(s, "Take pills") || strings.Contains(s, "Night alarm") {
		t.Fatalf("summary = %q", s)
	}
}

// A missed calendar event is in one morning summary only: Google Calendar has
// no "done", so it is not repeated. An open task is repeated every morning.
func TestMissedEventListedOnceOpenTaskEveryDay(t *testing.T) {
	h := newHarness(t, "2026-12-03 08:00")
	h.src.events = []EventInput{h.event("e1", "Dentist", "2026-12-03", 15, 0)}
	h.src.tasks = []TaskInput{{ID: "t1", Title: "[10:00] File taxes", Due: "2026-12-03T00:00:00.000Z"}}
	h.sync()
	h.msg.ready = false // down for the rest of the day

	h.at("2026-12-04 07:00")
	h.msg.ready = true
	h.src.events = nil
	h.sync()
	h.tick()
	h.wantSent(1)
	if s := h.msg.sent[0]; !strings.Contains(s, "Dentist") || !strings.Contains(s, "File taxes") {
		t.Fatalf("day 1 summary = %q", s)
	}

	h.at("2026-12-05 07:00")
	h.sync()
	h.tick()
	h.wantSent(2)
	if s := h.msg.sent[1]; strings.Contains(s, "Dentist") || !strings.Contains(s, "File taxes") {
		t.Fatalf("day 2 summary = %q", s)
	}
}

// An on-time reminder at night is sent at its time.
func TestOnTimeNightReminderIsSent(t *testing.T) {
	h := newHarness(t, "2026-12-04 00:30")
	h.src.events = []EventInput{h.event("e", "Night alarm", "2026-12-04", 1, 0)}
	h.sync()
	h.at("2026-12-04 01:00")
	h.tick()
	h.wantSent(1)
}

// Back up during the day: a reminder missed earlier today is sent right away
// as PAST DUE. It stays open in Google, so if it is still not done the next
// morning it is in the summary.
func TestSameDayCatchUpIsSentImmediately(t *testing.T) {
	h := newHarness(t, "2026-12-04 08:00")
	h.src.tasks = []TaskInput{{ID: "t1", Title: "[09:00] Call mom", Due: "2026-12-04T00:00:00.000Z"}}
	h.sync()
	h.msg.ready = false
	h.at("2026-12-04 09:00")
	h.tick()

	h.at("2026-12-04 13:00")
	h.msg.ready = true
	h.tick()
	h.wantSent(1) // nothing overdue from earlier days, so no summary either
	if !strings.Contains(h.msg.sent[0], "PAST DUE") || len(h.src.completed) != 0 {
		t.Fatalf("sent=%q completed=%v", h.msg.sent, h.src.completed)
	}

	h.sync() // the next sync must not complete it either
	if len(h.src.completed) != 0 {
		t.Fatalf("sync completed a late task: %v", h.src.completed)
	}

	// Still not done in Google the next morning: it is in the summary.
	h.at("2026-12-05 09:00")
	h.sync()
	h.tick()
	h.wantSent(2)
	if !strings.Contains(h.msg.sent[1], "Call mom") || len(h.src.completed) != 0 {
		t.Fatalf("summary=%q completed=%v", h.msg.sent[1], h.src.completed)
	}
}

// If Google is unreachable all morning, the summary still goes out after
// SummaryWait with what Heraldo already knows.
func TestSummaryDoesNotWaitForeverForGoogle(t *testing.T) {
	h := newHarness(t, "2026-12-03 08:00")
	h.src.events = []EventInput{h.event("e1", "Dentist", "2026-12-03", 15, 0)}
	h.sync()
	h.msg.ready = false
	h.at("2026-12-04 07:00")
	h.msg.ready = true
	h.src.taskErr = errors.New("503")
	h.sync()
	h.tick()
	h.wantSent(0)
	h.at("2026-12-04 09:00")
	h.tick()
	h.wantSent(1)
}

func TestSettingsChangeTakesEffect(t *testing.T) {
	h := newHarness(t, "2026-12-04 06:59")
	h.eng.SetSettings(Settings{AllDayTime: "09:00", SummaryTime: "07:00", HeartbeatTime: "07:00"})
	h.tick()
	h.wantSent(0)
	h.at("2026-12-04 07:00")
	h.tick()
	h.wantSent(1)
}

func TestNoSummaryWhenNothingPending(t *testing.T) {
	h := newHarness(t, "2026-12-04 07:00")
	h.sync()
	h.tick()
	h.wantSent(0)
}

// Old bug: the expired-login alert never fired.
func TestGoogleAuthExpiryAlertsOnce(t *testing.T) {
	h := newHarness(t, "2026-12-04 08:00")
	h.src.taskErr = errAuth
	h.sync()
	h.wantSent(1)
	if !h.src.expired || !strings.Contains(h.msg.sent[0], "Google connection expired") {
		t.Fatalf("expired=%v sent=%q", h.src.expired, h.msg.sent)
	}
	h.src.connected = true
	h.sync()
	h.wantSent(1)
}

// Old bug: the heartbeat only fired if a check landed on its exact minute.
func TestHeartbeatFiresOnceEvenIfMinuteIsMissed(t *testing.T) {
	h := newHarness(t, "2026-12-04 11:59")
	h.eng.SetSettings(Settings{AllDayTime: "09:00", SummaryTime: "07:00", HeartbeatTime: "12:00"})
	h.tick()
	h.wantSent(0)
	h.at("2026-12-04 12:03")
	h.tick()
	h.tick()
	h.wantSent(1)
	h.at("2026-12-05 12:00")
	h.tick()
	h.wantSent(2)
}

// Up to 10 minutes late still counts as on time and completes the task;
// more is PAST DUE and leaves it open in Google.
func TestPastDueStartsAfterTenMinutes(t *testing.T) {
	for _, c := range []struct {
		now  string
		late bool
	}{{"09:00", false}, {"09:10", false}, {"09:11", true}, {"09:45", true}} {
		h := newHarness(t, "2026-12-04 08:00")
		h.src.tasks = []TaskInput{{ID: "t1", Title: "[09:00] Standup", Due: "2026-12-04T00:00:00.000Z"}}
		h.sync()
		h.at("2026-12-04 " + c.now)
		h.tick()
		h.wantSent(1)
		if got := strings.Contains(h.msg.sent[0], "PAST DUE"); got != c.late {
			t.Errorf("at %s: past due = %v, want %v", c.now, got, c.late)
		}
		if done := len(h.src.completed) == 1; done == c.late {
			t.Errorf("at %s: completed in Google = %v, want %v", c.now, done, !c.late)
		}
	}
}

// A board without a clock battery can boot with yesterday's time. Heraldo
// waits for the clock to catch up instead of treating yesterday as today.
func TestWaitsForClockAfterBoot(t *testing.T) {
	h := newHarness(t, "2026-12-04 10:00")
	h.sync() // remembers 10:00 as the last time seen
	h.eng.clockPoll = 5 * time.Millisecond
	h.eng.clockMaxWait = 5 * time.Second

	h.at("2026-12-03 23:00") // rebooted with an old time
	done := make(chan struct{})
	go func() { h.eng.waitForClock(h.ctx); close(done) }()
	select {
	case <-done:
		t.Fatal("must wait while the clock is behind")
	case <-time.After(50 * time.Millisecond):
	}
	h.at("2026-12-04 10:20") // time server reached
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("must continue once the clock catches up")
	}
}

func TestWaitForClockGivesUp(t *testing.T) {
	h := newHarness(t, "2026-12-04 10:00")
	h.sync()
	h.eng.clockPoll = 5 * time.Millisecond
	h.eng.clockMaxWait = 30 * time.Millisecond
	h.at("2026-12-01 10:00")
	done := make(chan struct{})
	go func() { h.eng.waitForClock(h.ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("must give up after clockMaxWait")
	}
}

func TestOldDailyMarkersArePruned(t *testing.T) {
	h := newHarness(t, "2026-12-04 08:00")
	_ = h.st.Set(h.ctx, "summary:2026-11-01", "x")
	_ = h.st.Set(h.ctx, "heartbeat:2026-11-01", "x")
	_ = h.st.Set(h.ctx, "summary:2026-12-03", "x")
	h.sync()
	for key, want := range map[string]bool{"summary:2026-11-01": false, "heartbeat:2026-11-01": false, "summary:2026-12-03": true} {
		_, ok, _ := h.st.Get(h.ctx, key)
		if ok != want {
			t.Errorf("%s kept = %v, want %v", key, ok, want)
		}
	}
}
