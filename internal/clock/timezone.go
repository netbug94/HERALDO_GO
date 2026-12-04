// Package clock tells Heraldo what time it is for the user. The timezone is
// TIMEZONE from .env unless it was changed on the dashboard's Settings tab.
package clock

import (
	"sync"
	"time"
)

type Clock interface {
	Now() time.Time
}

// Timezone holds the user's current timezone. It is safe to change while
// Heraldo runs.
type Timezone struct {
	mu     sync.RWMutex
	loc    *time.Location
	source string
}

func NewTimezone(loc *time.Location, source string) *Timezone {
	return &Timezone{loc: loc, source: source}
}

// Set switches to a new timezone. source says where it came from, for the
// dashboard (".env" or "Settings").
func (t *Timezone) Set(loc *time.Location, source string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.loc, t.source = loc, source
}

func (t *Timezone) Location() *time.Location {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.loc
}

func (t *Timezone) Now() time.Time { return time.Now().In(t.Location()) }

// Status describes the current timezone for the dashboard.
type Status struct {
	Name   string
	Source string
}

func (t *Timezone) Status() Status {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return Status{Name: t.loc.String(), Source: t.source}
}
