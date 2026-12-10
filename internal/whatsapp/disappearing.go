package whatsapp

import (
	"context"
	"strconv"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/netbug94/heraldo-go/internal/phone"
)

// Disappearing messages
//
// Heraldo follows the chat's disappearing-messages timer, whoever sets it:
// the sender's phone or the recipient's. WhatsApp tells every device in the
// chat when the timer changes, and every message sent in a chat with a timer
// carries it, so Heraldo learns the current value from either. Reminders are
// then sent with the same timer, so they disappear like the rest of the chat.
// With the timer off, they are ordinary messages.

// KV keeps small values across restarts.
type KV interface {
	Get(ctx context.Context, key string) (string, bool, error)
	Set(ctx context.Context, key, value string) error
}

func (m *Manager) timerKey() string { return "whatsapp:disappearing:" + m.recipient }

// loadTimer reads the remembered timer at startup.
func (m *Manager) loadTimer(ctx context.Context) {
	if m.kv == nil {
		return
	}
	v, ok, err := m.kv.Get(ctx, m.timerKey())
	if err != nil || !ok {
		return
	}
	if n, err := strconv.ParseUint(v, 10, 32); err == nil {
		m.mu.Lock()
		m.timer = uint32(n)
		m.mu.Unlock()
	}
}

// DisappearingTimer is the chat's current timer; 0 means off.
func (m *Manager) DisappearingTimer() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return time.Duration(m.timer) * time.Second
}

func (m *Manager) setTimer(seconds uint32, why string) {
	m.mu.Lock()
	changed := m.timer != seconds
	m.timer = seconds
	m.mu.Unlock()
	if !changed {
		return
	}
	if seconds == 0 {
		m.log.Info("disappearing messages turned off; reminders are normal messages again", "seen", why)
	} else {
		m.log.Info("disappearing messages turned on; reminders will disappear too",
			"after", time.Duration(seconds)*time.Second, "seen", why)
	}
	if m.kv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := m.kv.Set(ctx, m.timerKey(), strconv.FormatUint(uint64(seconds), 10)); err != nil {
			m.log.Warn("could not save the disappearing-messages timer", "err", err)
		}
	}
}

// watchTimer updates the timer from a message in the recipient's chat.
func (m *Manager) watchTimer(e *events.Message) {
	if e.Info.IsGroup || e.Message == nil || !m.isRecipientChat(e.Info.Chat, e.Info.SenderAlt, e.Info.RecipientAlt) {
		return
	}
	// Someone changed the timer (0 = turned off).
	if p := e.Message.GetProtocolMessage(); p != nil && p.GetType() == waE2E.ProtocolMessage_EPHEMERAL_SETTING {
		m.setTimer(p.GetEphemeralExpiration(), "timer changed in the chat")
		return
	}
	// A message sent with a timer shows the timer is on, even if the change
	// itself happened while Heraldo was offline.
	if exp := messageTimer(e.Message); exp > 0 {
		m.setTimer(exp, "message with a timer")
	}
}

// watchHistory reads the timer from the chat list WhatsApp sends right after
// linking, so a timer set before Heraldo was linked is followed too.
func (m *Manager) watchHistory(e *events.HistorySync) {
	if e.Data == nil {
		return
	}
	for _, c := range e.Data.GetConversations() {
		if m.isHistoryChat(c) {
			m.setTimer(c.GetEphemeralExpiration(), "chat list after linking")
			return
		}
	}
}

func (m *Manager) isHistoryChat(c *waHistorySync.Conversation) bool {
	var ids []types.JID
	for _, s := range []string{c.GetID(), c.GetPnJID(), c.GetLidJID()} {
		if j, err := types.ParseJID(s); err == nil && s != "" {
			ids = append(ids, j)
		}
	}
	return len(ids) > 0 && m.isRecipientChat(ids[0], ids[1:]...)
}

// isRecipientChat reports whether any of the addresses is the recipient's
// one-to-one chat. WhatsApp may address it by phone number or by its private
// "LID" form, which the session can translate back to the number.
func (m *Manager) isRecipientChat(chat types.JID, alts ...types.JID) bool {
	for _, j := range append([]types.JID{chat}, alts...) {
		switch j.Server {
		case types.DefaultUserServer:
			if phone.Same(j.User, m.recipient) {
				return true
			}
		case types.HiddenUserServer:
			m.mu.Lock()
			cli := m.client
			m.mu.Unlock()
			if cli == nil || cli.Store == nil || cli.Store.LIDs == nil {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			pn, err := cli.Store.LIDs.GetPNForLID(ctx, j)
			cancel()
			if err == nil && !pn.IsEmpty() && phone.Same(pn.User, m.recipient) {
				return true
			}
		}
	}
	return false
}

// messageTimer finds the timer a message was sent with, whatever kind of
// message it is (text, photo, voice note...): they all carry it in the same
// "context info" part.
func messageTimer(msg *waE2E.Message) uint32 {
	var found uint32
	msg.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Kind() != protoreflect.MessageKind || fd.IsList() || fd.IsMap() {
			return true
		}
		if part, ok := v.Message().Interface().(interface{ GetContextInfo() *waE2E.ContextInfo }); ok {
			if exp := part.GetContextInfo().GetExpiration(); exp > 0 {
				found = exp
				return false
			}
		}
		return true
	})
	return found
}

// reminderMessage builds the message to send: plain text, or text with the
// chat's timer so it disappears like everything else in the chat.
func reminderMessage(text string, timer uint32) *waE2E.Message {
	if timer == 0 {
		return &waE2E.Message{Conversation: proto.String(text)}
	}
	return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String(text),
		ContextInfo: &waE2E.ContextInfo{Expiration: proto.Uint32(timer)},
	}}
}
