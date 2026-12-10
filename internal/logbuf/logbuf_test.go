package logbuf

import (
	"io"
	"log/slog"
	"strings"
	"testing"
)

func TestKeepsLatestAndFormatsAttrs(t *testing.T) {
	buf := New(3)
	log := slog.New(NewHandler(slog.NewTextHandler(io.Discard, nil), buf)).With("module", "web")
	for _, m := range []string{"one", "two", "three", "four"} {
		log.Info(m, "title", "Call mom", "n", 2)
	}
	got := buf.After(0, 10)
	if len(got) != 3 || got[0].Msg != "two" || got[2].Msg != "four" || got[2].Seq != 4 {
		t.Fatalf("got %+v", got)
	}
	if got[0].Attrs != `module=web title="Call mom" n=2` {
		t.Errorf("attrs = %q", got[0].Attrs)
	}
	if after := buf.After(3, 10); len(after) != 1 || after[0].Msg != "four" {
		t.Errorf("After(3) = %+v", after)
	}
	if last := buf.After(0, 1); len(last) != 1 || last[0].Msg != "four" {
		t.Errorf("limit keeps the newest: %+v", last)
	}
}

func TestRespectsLevel(t *testing.T) {
	buf := New(10)
	log := slog.New(NewHandler(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelWarn}), buf))
	log.Info("hidden")
	log.WithGroup("g").Warn("shown", "k", "v")
	got := buf.After(0, 10)
	if len(got) != 1 || got[0].Level != "WARN" || !strings.Contains(got[0].Attrs, "g.k=v") {
		t.Fatalf("got %+v", got)
	}
}
