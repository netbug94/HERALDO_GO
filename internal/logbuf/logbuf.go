// Package logbuf keeps Heraldo's most recent log lines in memory, so the
// dashboard can show them live without reading files or Docker logs.
package logbuf

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Entry is one log line.
type Entry struct {
	Seq   int64
	At    time.Time
	Level string // DEBUG, INFO, WARN or ERROR
	Msg   string
	Attrs string // key=value pairs
}

// Buffer holds the last few hundred entries.
type Buffer struct {
	mu      sync.Mutex
	entries []Entry // ring
	start   int
	size    int
	seq     int64
}

func New(capacity int) *Buffer {
	return &Buffer{entries: make([]Entry, capacity)}
}

func (b *Buffer) add(e Entry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seq++
	e.Seq = b.seq
	if b.size < len(b.entries) {
		b.entries[(b.start+b.size)%len(b.entries)] = e
		b.size++
		return
	}
	b.entries[b.start] = e
	b.start = (b.start + 1) % len(b.entries)
}

// After returns the entries newer than seq, oldest first, at most limit.
func (b *Buffer) After(seq int64, limit int) []Entry {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Entry, 0, min(b.size, limit))
	for i := 0; i < b.size; i++ {
		e := b.entries[(b.start+i)%len(b.entries)]
		if e.Seq > seq {
			out = append(out, e)
		}
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// Handler sends every record to next (stdout) and keeps a copy in buf.
type Handler struct {
	next   slog.Handler
	buf    *Buffer
	attrs  string // pre-formatted attributes from With
	prefix string // group prefix from WithGroup
}

func NewHandler(next slog.Handler, buf *Buffer) *Handler {
	return &Handler{next: next, buf: buf}
}

func (h *Handler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	var sb strings.Builder
	sb.WriteString(h.attrs)
	r.Attrs(func(a slog.Attr) bool {
		writeAttr(&sb, h.prefix, a)
		return true
	})
	h.buf.add(Entry{
		At:    r.Time,
		Level: r.Level.String(),
		Msg:   r.Message,
		Attrs: strings.TrimSpace(sb.String()),
	})
	return h.next.Handle(ctx, r)
}

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	var sb strings.Builder
	sb.WriteString(h.attrs)
	for _, a := range attrs {
		writeAttr(&sb, h.prefix, a)
	}
	return &Handler{next: h.next.WithAttrs(attrs), buf: h.buf, attrs: sb.String(), prefix: h.prefix}
}

func (h *Handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &Handler{next: h.next.WithGroup(name), buf: h.buf, attrs: h.attrs, prefix: h.prefix + name + "."}
}

func writeAttr(sb *strings.Builder, prefix string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		p := prefix
		if a.Key != "" {
			p += a.Key + "."
		}
		for _, g := range a.Value.Group() {
			writeAttr(sb, p, g)
		}
		return
	}
	v := a.Value.String()
	if strings.ContainsAny(v, " \t\n\"=") || v == "" {
		v = fmt.Sprintf("%q", v)
	}
	sb.WriteString(" " + prefix + a.Key + "=" + v)
}
