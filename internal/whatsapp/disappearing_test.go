package whatsapp

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type memKV map[string]string

func (k memKV) Get(_ context.Context, key string) (string, bool, error) {
	v, ok := k[key]
	return v, ok, nil
}
func (k memKV) Set(_ context.Context, key, value string) error { k[key] = value; return nil }

const week = 7 * 24 * 3600

func testManager(kv KV) *Manager {
	return &Manager{recipient: "5215512345678", kv: kv, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func chatMsg(chat string, fromMe bool, msg *waE2E.Message) *events.Message {
	j, _ := types.ParseJID(chat)
	return &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: j, IsFromMe: fromMe}}, Message: msg}
}

func setting(seconds uint32) *waE2E.Message {
	return &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type:                waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum(),
		EphemeralExpiration: proto.Uint32(seconds),
	}}
}

func TestEitherSideTurnsTimerOnAndOff(t *testing.T) {
	kv := memKV{}
	m := testManager(kv)
	// The recipient turns it on (their chat, written without the extra mobile 1).
	m.watchTimer(chatMsg("525512345678@s.whatsapp.net", false, setting(week)))
	if got := m.DisappearingTimer(); got != 7*24*time.Hour {
		t.Fatalf("timer = %v, want 7 days", got)
	}
	// The sender's phone turns it off.
	m.watchTimer(chatMsg("5215512345678@s.whatsapp.net", true, setting(0)))
	if got := m.DisappearingTimer(); got != 0 {
		t.Fatalf("timer = %v, want off", got)
	}
	if kv[m.timerKey()] != "0" {
		t.Fatalf("saved timer = %q, want 0", kv[m.timerKey()])
	}
}

func TestMessageWithTimerTurnsItOn(t *testing.T) {
	m := testManager(nil)
	photo := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{ContextInfo: &waE2E.ContextInfo{Expiration: proto.Uint32(86400)}}}
	m.watchTimer(chatMsg("5215512345678@s.whatsapp.net", false, photo))
	if got := m.DisappearingTimer(); got != 24*time.Hour {
		t.Fatalf("timer = %v, want 24h", got)
	}
	// A plain message does not turn it off: only a timer change does.
	m.watchTimer(chatMsg("5215512345678@s.whatsapp.net", false, &waE2E.Message{Conversation: proto.String("hi")}))
	if got := m.DisappearingTimer(); got != 24*time.Hour {
		t.Fatalf("timer = %v after a plain message, want 24h", got)
	}
}

func TestOtherChatsAreIgnored(t *testing.T) {
	m := testManager(nil)
	m.watchTimer(chatMsg("5219999999999@s.whatsapp.net", false, setting(week)))
	group := chatMsg("120363000000000000@g.us", false, setting(week))
	group.Info.IsGroup = true
	m.watchTimer(group)
	if got := m.DisappearingTimer(); got != 0 {
		t.Fatalf("timer = %v, want off", got)
	}
}

func TestTimerFromChatListAndRestart(t *testing.T) {
	kv := memKV{}
	m := testManager(kv)
	m.watchHistory(&events.HistorySync{Data: &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{
		{ID: proto.String("5219999999999@s.whatsapp.net"), EphemeralExpiration: proto.Uint32(86400)},
		{ID: proto.String("5215512345678@s.whatsapp.net"), EphemeralExpiration: proto.Uint32(week)},
	}}})
	if got := m.DisappearingTimer(); got != 7*24*time.Hour {
		t.Fatalf("timer = %v, want 7 days", got)
	}
	again := testManager(kv)
	again.loadTimer(context.Background())
	if got := again.DisappearingTimer(); got != 7*24*time.Hour {
		t.Fatalf("after restart timer = %v, want 7 days", got)
	}
}

func TestReminderMessage(t *testing.T) {
	plain := reminderMessage("hola", 0)
	if plain.GetConversation() != "hola" || plain.GetExtendedTextMessage() != nil {
		t.Fatalf("timer off should send a plain message: %v", plain)
	}
	timed := reminderMessage("hola", week)
	if timed.GetExtendedTextMessage().GetText() != "hola" || messageTimer(timed) != week {
		t.Fatalf("timer on should send the text with the timer: %v", timed)
	}
}
