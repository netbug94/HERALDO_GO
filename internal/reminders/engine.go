package reminders

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/netbug94/heraldo-go/internal/clock"
	"github.com/netbug94/heraldo-go/internal/store"
)

// Messenger delivers text to the configured recipient.
type Messenger interface {
	Ready() bool
	Send(ctx context.Context, text string) error
}

// Source reads from and writes to Google.
type Source interface {
	Connected() bool
	FetchTasks(ctx context.Context) ([]TaskInput, error)
	FetchEvents(ctx context.Context, start, end time.Time) ([]EventInput, error)
	CompleteTask(ctx context.Context, listID, taskID string) error
	// IsAuthError reports whether err means the Google login is no longer valid.
	IsAuthError(err error) bool
	// MarkExpired forgets the Google login after an auth error.
	MarkExpired(ctx context.Context)
}

// ErrNotConnected is returned by a Source that has no Google login yet.
var ErrNotConnected = errors.New("google account not connected")

// Settings can change while Heraldo runs (from the dashboard).
type Settings struct {
	AllDayTime    string // HH:MM
	SummaryTime   string // HH:MM
	HeartbeatTime string // HH:MM, or "" when disabled
}

// Timing rules that are not user settings.
const (
	// LateAfter is how late a reminder can be and still count as on time.
	// Later than this it is labelled PAST DUE and a task stays open in Google.
	LateAfter = 10 * time.Minute
	// SummaryWait is how long the summary waits for today's Google Tasks
	// before going out with what Heraldo already knows.
	SummaryWait = 2 * time.Hour
	// sendGap spaces out messages sent back to back, so a burst after
	// downtime looks less like a bot.
	sendGap = 3 * time.Second
)

// retryDelays is the wait after each failed send. After the last one the
// reminder is marked failed, and the next morning summary lists it.
var retryDelays = []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 30 * time.Minute}

type Clock interface {
	clock.Clock
	Location() *time.Location
}

// Engine syncs Google into the database and sends reminders when they are due.
type Engine struct {
	st    *store.Store
	src   Source
	msg   Messenger
	clock Clock
	log   *slog.Logger
	gap   time.Duration

	clockPoll, clockMaxWait time.Duration // see waitForClock

	syncMu sync.Mutex // one sync at a time
	tickMu sync.Mutex // one dispatch pass at a time

	mu          sync.RWMutex
	cfg         Settings
	lastSync    time.Time
	syncErrors  []string
	overdue     []Leftover
	skipped     []string
	tasksSynced string // date of the last successful task fetch
}

func NewEngine(cfg Settings, st *store.Store, src Source, msg Messenger, c Clock, log *slog.Logger) *Engine {
	return &Engine{cfg: cfg, st: st, src: src, msg: msg, clock: c, log: log, gap: sendGap,
		clockPoll: 10 * time.Second, clockMaxWait: 15 * time.Minute}
}

func (e *Engine) Settings() Settings {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.cfg
}

// SetSettings applies new settings from the next sync and check on.
func (e *Engine) SetSettings(s Settings) {
	e.mu.Lock()
	e.cfg = s
	e.mu.Unlock()
}

// ---- syncing ----

// Sync reads today's tasks and events from Google. A source that fails keeps
// its previously stored reminders instead of losing them.
func (e *Engine) Sync(ctx context.Context) error {
	e.syncMu.Lock()
	defer e.syncMu.Unlock()

	cfg := e.Settings()
	now := e.clock.Now()
	loc := e.clock.Location()
	today := now.Format(dateLayout)

	if err := e.st.RollOver(ctx, today); err != nil {
		return fmt.Errorf("roll over: %w", err)
	}
	if !e.src.Connected() {
		e.setSyncResult(now, nil, nil, nil, false, today) // the page already says Google is not connected
		return ErrNotConnected
	}

	var problems []string
	var authErr error

	var overdue []Leftover
	var skipped []string
	tasksOK := false
	tasks, err := e.src.FetchTasks(ctx)
	if err != nil {
		problems = append(problems, "Google Tasks: "+err.Error())
		if e.src.IsAuthError(err) {
			authErr = err
		}
	} else {
		plan := PlanTasks(tasks, today)
		if err := e.store(ctx, SourceTask, today, plan.Items); err != nil {
			return err
		}
		overdue, skipped, tasksOK = plan.Overdue, plan.Skipped, true
	}

	if authErr == nil {
		start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
		events, err := e.src.FetchEvents(ctx, start, start.AddDate(0, 0, 1))
		if err != nil {
			problems = append(problems, "Google Calendar: "+err.Error())
			if e.src.IsAuthError(err) {
				authErr = err
			}
		} else if err := e.store(ctx, SourceCalendar, today, PlanEvents(events, today, loc, cfg.AllDayTime)); err != nil {
			return err
		}
	}

	if authErr != nil {
		e.handleAuthExpired(ctx)
	} else {
		_ = e.st.Delete(ctx, "alert:google_expired")
		e.completeSentTasks(ctx)
	}

	e.setSyncResult(now, problems, overdue, skipped, tasksOK, today)
	_ = e.st.Set(ctx, clockKey, strconv.FormatInt(now.Unix(), 10))
	_ = e.st.Prune(ctx, now.AddDate(0, 0, -14).Format(dateLayout))
	if len(problems) > 0 {
		return errors.New(problems[0])
	}
	return nil
}

func (e *Engine) store(ctx context.Context, source, today string, items []Item) error {
	keep := make(map[string]bool, len(items))
	for _, it := range items {
		keep[it.Key] = true
		err := e.st.UpsertPending(ctx, store.Occurrence{
			Key: it.Key, Source: it.Source, SourceID: it.SourceID, ListID: it.ListID,
			Title: it.Title, Notes: it.Notes, LocalDate: it.Date, LocalTime: it.Time, AllDay: it.AllDay,
		})
		if err != nil {
			return fmt.Errorf("save reminder: %w", err)
		}
	}
	if err := e.st.CancelMissing(ctx, source, today, keep); err != nil {
		return fmt.Errorf("cancel removed reminders: %w", err)
	}
	return nil
}

func (e *Engine) setSyncResult(now time.Time, problems []string, overdue []Leftover, skipped []string, tasksOK bool, today string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lastSync = now
	e.syncErrors = problems
	if tasksOK {
		e.overdue = overdue
		e.skipped = skipped
		e.tasksSynced = today
	}
}

// handleAuthExpired forgets the dead login and warns the user once on WhatsApp.
func (e *Engine) handleAuthExpired(ctx context.Context) {
	e.src.MarkExpired(ctx)
	if _, done, _ := e.st.Get(ctx, "alert:google_expired"); done {
		return
	}
	if !e.msg.Ready() {
		return // try again on a later sync
	}
	text := "*🚨 Heraldo: Google connection expired*\nOpen the dashboard → Connections and connect Google again."
	if err := e.msg.Send(ctx, text); err == nil {
		_ = e.st.Set(ctx, "alert:google_expired", e.clock.Now().Format(time.RFC3339))
	}
}

// completeSentTasks marks Google Tasks delivered on time as done in Google,
// retrying any that failed before. Tasks sent late (PAST DUE) or never
// delivered are left open: you may have missed them, so they stay in Google
// and show up in the next morning summary until you complete or reschedule them.
func (e *Engine) completeSentTasks(ctx context.Context) {
	list, err := e.st.UnfinishedGoogleTasks(ctx)
	if err != nil {
		e.log.Error("list unfinished tasks", "err", err)
		return
	}
	for _, o := range list {
		if err := e.src.CompleteTask(ctx, o.ListID, o.SourceID); err != nil {
			e.log.Warn("could not mark task done in Google; will retry", "title", o.Title, "err", err)
			continue
		}
		_ = e.st.MarkGoogleDone(ctx, o.Key)
	}
}

// ---- sending ----

func at(day, hhmm string, loc *time.Location) time.Time {
	t, _ := DueAt(day, hhmm, loc)
	return t
}

// Tick sends anything that is due. It is safe to call often.
//
// The rules:
//   - On time (within LateAfter): sent normally; a task is marked done in Google.
//   - Late, still the same day (any hour): sent right away as PAST DUE; a task
//     stays open in Google.
//   - Not sent by the end of its day: listed in the next morning summary.
func (e *Engine) Tick(ctx context.Context) {
	e.tickMu.Lock()
	defer e.tickMu.Unlock()

	cfg := e.Settings()
	now := e.clock.Now()
	loc := now.Location()
	today := now.Format(dateLayout)
	if err := e.st.RollOver(ctx, today); err != nil {
		e.log.Error("roll over", "err", err)
	}
	if !e.msg.Ready() {
		return // nothing counts as a failed attempt while WhatsApp is down
	}

	sentSomething := false
	send := func(text string) error {
		if sentSomething && e.gap > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(e.gap):
			}
		}
		err := e.msg.Send(ctx, text)
		if err == nil {
			sentSomething = true
		}
		return err
	}

	e.maybeSummary(ctx, cfg, now, today, send)
	e.maybeHeartbeat(ctx, cfg, now, today, send)

	pending, err := e.st.PendingForDate(ctx, today)
	if err != nil {
		e.log.Error("list pending reminders", "err", err)
		return
	}
	for _, o := range pending {
		due, err := DueAt(o.LocalDate, o.LocalTime, loc)
		if err != nil || now.Before(due) || now.Before(o.NextTry) {
			continue
		}
		// Anything due earlier today goes out as soon as possible, at any
		// hour. Only reminders whose day has ended wait for the summary.
		late := now.Sub(due) > LateAfter
		if !e.msg.Ready() {
			return
		}
		if err := send(FormatReminder(o.Title, o.Notes, o.LocalTime, late)); err != nil {
			e.recordFailure(ctx, o, now, err)
			continue
		}
		if err := e.st.MarkSent(ctx, o.Key, time.Now(), late); err != nil {
			e.log.Error("record sent reminder", "title", o.Title, "err", err)
		}
		e.log.Info("reminder sent", "title", o.Title, "late", late)
		if o.Source == SourceTask && !late && e.src.Connected() {
			if err := e.src.CompleteTask(ctx, o.ListID, o.SourceID); err == nil {
				_ = e.st.MarkGoogleDone(ctx, o.Key)
			} else {
				e.log.Warn("could not mark task done in Google; will retry", "title", o.Title, "err", err)
			}
		}
	}
}

func (e *Engine) recordFailure(ctx context.Context, o store.Occurrence, now time.Time, sendErr error) {
	n, err := e.st.RecordFailure(ctx, o.Key, sendErr.Error())
	if err != nil {
		e.log.Error("record failed send", "title", o.Title, "err", err)
		return
	}
	if n >= len(retryDelays) {
		_ = e.st.SetStatus(ctx, o.Key, store.StatusFailed, sendErr.Error())
		e.log.Error("giving up on reminder; it will be in the next morning summary", "title", o.Title, "err", sendErr)
		return
	}
	next := now.Add(retryDelays[n-1])
	_ = e.st.RetryAt(ctx, o.Key, next)
	e.log.Warn("send failed; will retry", "title", o.Title, "attempt", n, "retry_at", next.Format("15:04"), "err", sendErr)
}

// maybeHeartbeat sends one "still alive" message a day, at or after its time.
func (e *Engine) maybeHeartbeat(ctx context.Context, cfg Settings, now time.Time, today string, send func(string) error) {
	if cfg.HeartbeatTime == "" || now.Before(at(today, cfg.HeartbeatTime, now.Location())) {
		return
	}
	key := "heartbeat:" + today
	if _, done, _ := e.st.Get(ctx, key); done {
		return
	}
	if err := send("*🫀 System Heartbeat*\nHeraldo is online and watching your tasks."); err != nil {
		e.log.Warn("heartbeat failed; will retry", "err", err)
		return
	}
	_ = e.st.Set(ctx, key, now.Format(time.RFC3339))
}

// maybeSummary sends one morning message listing everything not done:
// reminders from earlier days that were never delivered (each listed once,
// which is the only time a missed calendar event appears), and timed Google
// Tasks from earlier days still open in Google (listed every morning until
// completed or rescheduled). None of these are marked done in Google.
func (e *Engine) maybeSummary(ctx context.Context, cfg Settings, now time.Time, today string, send func(string) error) {
	summaryAt := at(today, cfg.SummaryTime, now.Location())
	if now.Before(summaryAt) {
		return
	}
	key := "summary:" + today
	if _, done, _ := e.st.Get(ctx, key); done {
		return
	}
	e.mu.RLock()
	synced := e.tasksSynced == today
	overdue := append([]Leftover(nil), e.overdue...)
	e.mu.RUnlock()
	// Wait for today's task list, but not forever: after SummaryWait, or when
	// Google is disconnected, send what is already known.
	if !synced && e.src.Connected() && now.Before(summaryAt.Add(SummaryWait)) {
		return
	}

	missed, err := e.st.Missed(ctx)
	if err != nil {
		e.log.Error("list missed reminders", "err", err)
		return
	}
	var items []Leftover
	seen := map[string]bool{}
	for _, o := range missed {
		seen[o.Source+":"+o.SourceID+"@"+o.LocalDate] = true
		items = append(items, Leftover{SourceID: o.SourceID, Title: o.Title, Date: o.LocalDate, Time: o.LocalTime})
	}
	for _, t := range overdue {
		if !seen[SourceTask+":"+t.SourceID+"@"+t.Date] {
			items = append(items, t)
		}
	}

	if len(items) > 0 {
		if err := send(FormatSummary(items, today)); err != nil {
			e.log.Warn("summary failed; will retry", "err", err)
			return
		}
		e.log.Info("morning summary sent", "items", len(items))
	}
	for _, o := range missed {
		_ = e.st.SetStatus(ctx, o.Key, store.StatusReported, "")
	}
	_ = e.st.Set(ctx, key, now.Format(time.RFC3339))
}

const clockKey = "clock:last_seen"

// waitForClock holds off until the system clock is at least the last time
// Heraldo saw. Boards without a clock battery (Orange Pi, Raspberry Pi) can
// boot with an old time until they reach a time server; acting on it would
// treat yesterday as today. It gives up after clockMaxWait.
func (e *Engine) waitForClock(ctx context.Context) {
	raw, ok, err := e.st.Get(ctx, clockKey)
	if err != nil || !ok {
		return
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return
	}
	last := time.Unix(n, 0)
	deadline := time.Now().Add(e.clockMaxWait)
	warned := false
	for e.clock.Now().Before(last.Add(-time.Minute)) {
		if time.Now().After(deadline) {
			e.log.Warn("system clock is still earlier than Heraldo's last run; continuing anyway", "now", e.clock.Now().Format(time.RFC3339), "last_seen", last.Format(time.RFC3339))
			return
		}
		if !warned {
			e.log.Warn("system clock looks out of date (earlier than Heraldo's last run); waiting for it to sync", "now", e.clock.Now().Format(time.RFC3339), "last_seen", last.Format(time.RFC3339))
			warned = true
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(e.clockPoll):
		}
	}
	if warned {
		e.log.Info("system clock is in sync; starting", "now", e.clock.Now().Format(time.RFC3339))
	}
}

// Run syncs every syncEvery and checks for due reminders every tickEvery.
func (e *Engine) Run(ctx context.Context, syncEvery, tickEvery time.Duration) {
	e.waitForClock(ctx)
	if ctx.Err() != nil {
		return
	}
	syncNow := func() {
		if err := e.Sync(ctx); err != nil && !errors.Is(err, ErrNotConnected) {
			e.log.Warn("sync finished with problems", "err", err)
		}
	}
	syncNow()
	e.Tick(ctx)

	syncT := time.NewTicker(syncEvery)
	tickT := time.NewTicker(tickEvery)
	defer syncT.Stop()
	defer tickT.Stop()
	lastDay := e.clock.Now().Format(dateLayout)
	for {
		select {
		case <-ctx.Done():
			return
		case <-syncT.C:
			syncNow()
		case <-tickT.C:
			// Re-sync right after midnight so the new day's reminders load promptly.
			if day := e.clock.Now().Format(dateLayout); day != lastDay {
				lastDay = day
				syncNow()
			}
			e.Tick(ctx)
		}
	}
}

// Snapshot is what the dashboard shows.
type Snapshot struct {
	Today      string
	Now        time.Time
	Reminders  []store.Occurrence
	LastSync   time.Time
	SyncErrors []string
	Overdue    []Leftover
	Skipped    []string
	Settings   Settings
}

func (e *Engine) Snapshot(ctx context.Context) (Snapshot, error) {
	now := e.clock.Now()
	today := now.Format(dateLayout)
	list, err := e.st.ForDate(ctx, today)
	if err != nil {
		return Snapshot{}, err
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return Snapshot{
		Today: today, Now: now, Reminders: list, LastSync: e.lastSync,
		SyncErrors: append([]string(nil), e.syncErrors...),
		Overdue:    append([]Leftover(nil), e.overdue...),
		Skipped:    append([]string(nil), e.skipped...),
		Settings:   e.cfg,
	}, nil
}
