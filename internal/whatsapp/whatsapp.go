// Package whatsapp links Heraldo to one WhatsApp account as a linked device
// (like WhatsApp Web, without a browser) and sends text to one recipient.
package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/netbug94/heraldo-go/internal/phone"
)

// State is the connection state shown on the dashboard.
type State string

const (
	StateUnlinked     State = "unlinked"     // no account linked yet
	StateLinking      State = "linking"      // showing a QR or pairing code
	StateConnecting   State = "connecting"   // linked, connecting
	StateConnected    State = "connected"    // ready to send
	StateDisconnected State = "disconnected" // linked, connection lost, retrying
	StateError        State = "error"        // needs attention; see Status.Error
)

var ErrNotReady = errors.New("WhatsApp is not connected")

type Status struct {
	State    State
	Account  string // linked account's number
	QR       string // current QR payload while linking
	PairCode string // current pairing code while linking
	Error    string
	Since    time.Time
}

type Manager struct {
	container *sqlstore.Container
	recipient string // digits
	sender    string // digits, optional
	kv        KV     // remembers the disappearing-messages timer; may be nil
	log       *slog.Logger
	waLog     waLog.Logger

	mu          sync.Mutex
	client      *whatsmeow.Client
	status      Status
	recipientID types.JID
	linkCancel  context.CancelFunc
	stopRetry   context.CancelFunc
	timer       uint32 // chat's disappearing-messages timer in seconds; 0 = off
}

func New(container *sqlstore.Container, recipient, sender string, kv KV, log *slog.Logger) *Manager {
	store.SetOSInfo("Heraldo", [3]uint32{2, 0, 0})
	return &Manager{
		container: container,
		recipient: recipient,
		sender:    sender,
		kv:        kv,
		log:       log,
		waLog:     slogAdapter{log: log.With("module", "whatsmeow")},
		status:    Status{State: StateUnlinked, Since: time.Now()},
	}
}

func (m *Manager) setStatus(f func(s *Status)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f(&m.status)
	m.status.Since = time.Now()
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

// Start loads the stored session and connects if an account is linked.
func (m *Manager) Start(ctx context.Context) error {
	m.loadTimer(ctx)
	if err := m.newClient(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	linked := m.client.Store.ID != nil
	m.mu.Unlock()
	if linked {
		m.connectWithRetry(ctx)
	}
	return nil
}

func (m *Manager) newClient(ctx context.Context) error {
	device, err := m.container.GetFirstDevice(ctx)
	if err != nil {
		return fmt.Errorf("load WhatsApp session: %w", err)
	}
	cli := whatsmeow.NewClient(device, m.waLog)
	cli.AddEventHandler(m.onEvent)
	m.mu.Lock()
	m.client = cli
	m.recipientID = types.JID{}
	if device.ID != nil {
		m.status = Status{State: StateConnecting, Account: device.ID.User, Since: time.Now()}
	} else {
		m.status = Status{State: StateUnlinked, Since: time.Now()}
	}
	m.mu.Unlock()
	return nil
}

// connectWithRetry keeps trying the first connection (for example, when the
// network is not up yet at boot). After that, whatsmeow reconnects by itself.
func (m *Manager) connectWithRetry(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	m.mu.Lock()
	if m.stopRetry != nil {
		m.stopRetry()
	}
	m.stopRetry = cancel
	cli := m.client
	m.mu.Unlock()

	go func() {
		wait := 5 * time.Second
		for {
			err := cli.Connect()
			if err == nil || errors.Is(err, whatsmeow.ErrAlreadyConnected) {
				return
			}
			m.log.Warn("WhatsApp connect failed; retrying", "in", wait, "err", err)
			m.setStatus(func(s *Status) { s.State = StateDisconnected; s.Error = err.Error() })
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			if wait < 5*time.Minute {
				wait *= 2
			}
		}
	}()
}

func (m *Manager) onEvent(evt any) {
	switch e := evt.(type) {
	case *events.Message:
		m.watchTimer(e)
	case *events.HistorySync:
		m.watchHistory(e)
	case *events.PairSuccess:
		if m.sender != "" && !phone.Same(e.ID.User, m.sender) {
			m.log.Error("a different WhatsApp account was linked; unlinking it", "linked", e.ID.User, "expected", m.sender)
			go m.rejectAccount(e.ID.User)
			return
		}
		m.log.Info("WhatsApp linked", "account", e.ID.User)
		m.setStatus(func(s *Status) { *s = Status{State: StateConnecting, Account: e.ID.User} })
	case *events.Connected:
		m.mu.Lock()
		account := ""
		if m.client != nil && m.client.Store.ID != nil {
			account = m.client.Store.ID.User
		}
		m.mu.Unlock()
		if m.sender != "" && account != "" && !phone.Same(account, m.sender) {
			go m.rejectAccount(account)
			return
		}
		m.log.Info("WhatsApp connected", "account", account)
		m.setStatus(func(s *Status) { *s = Status{State: StateConnected, Account: account} })
	case *events.Disconnected:
		m.setStatus(func(s *Status) {
			if s.State == StateConnected || s.State == StateConnecting {
				s.State = StateDisconnected
			}
		})
	case *events.KeepAliveTimeout:
		m.setStatus(func(s *Status) { s.State = StateDisconnected; s.Error = "connection is not responding" })
	case *events.KeepAliveRestored:
		// The connection recovered without a full reconnect, so no Connected
		// event follows. Without this, Heraldo would think it is still offline.
		m.mu.Lock()
		ok := m.client != nil && m.client.IsLoggedIn()
		m.mu.Unlock()
		if ok {
			m.log.Info("WhatsApp connection recovered")
			m.setStatus(func(s *Status) {
				if s.State == StateDisconnected {
					s.State = StateConnected
					s.Error = ""
				}
			})
		}
	case *events.StreamReplaced:
		m.log.Error("WhatsApp session was opened by another copy of Heraldo; stopping this one")
		m.setStatus(func(s *Status) {
			s.State = StateError
			s.Error = "This WhatsApp session was opened somewhere else (is another copy of Heraldo still running?). Stop the other one, then press Reconnect."
		})
	case *events.LoggedOut:
		m.log.Error("WhatsApp unlinked this device", "reason", e.Reason.String())
		go func() {
			ctx := context.Background()
			if err := m.newClient(ctx); err != nil {
				m.log.Error("reset WhatsApp session", "err", err)
			}
			m.setStatus(func(s *Status) {
				s.State = StateUnlinked
				s.Error = "WhatsApp unlinked Heraldo (" + e.PermanentDisconnectDescription() + "). Link it again."
			})
		}()
	case *events.TemporaryBan:
		m.setStatus(func(s *Status) {
			s.State = StateError
			s.Error = "WhatsApp temporarily banned this account: " + e.String()
		})
	case *events.ClientOutdated:
		m.setStatus(func(s *Status) {
			s.State = StateError
			s.Error = "WhatsApp says this version is outdated. Update Heraldo."
		})
	case *events.ConnectFailure:
		m.setStatus(func(s *Status) {
			s.State = StateError
			s.Error = "WhatsApp refused the connection: " + e.Reason.String()
		})
	}
}

// rejectAccount unlinks an account that does not match SENDER_PHONE.
func (m *Manager) rejectAccount(account string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = m.Unlink(ctx)
	m.setStatus(func(s *Status) {
		s.State = StateUnlinked
		s.Error = fmt.Sprintf("The linked account (+%s) is not SENDER_PHONE (+%s), so it was unlinked.", account, m.sender)
	})
}

// Link starts linking a new account and shows QR codes until it succeeds or
// the codes run out (about 2–3 minutes).
func (m *Manager) Link() error {
	m.mu.Lock()
	cli := m.client
	if cli == nil {
		m.mu.Unlock()
		return errors.New("WhatsApp is still starting")
	}
	if cli.Store.ID != nil {
		m.mu.Unlock()
		return errors.New("an account is already linked; unlink it first")
	}
	if m.status.State == StateLinking {
		m.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.linkCancel = cancel
	m.status = Status{State: StateLinking, Since: time.Now()}
	m.mu.Unlock()

	qr, err := cli.GetQRChannel(ctx)
	if err != nil {
		cancel()
		m.setStatus(func(s *Status) { *s = Status{State: StateUnlinked, Error: err.Error()} })
		return err
	}
	if err := cli.Connect(); err != nil {
		cancel()
		m.setStatus(func(s *Status) { *s = Status{State: StateUnlinked, Error: err.Error()} })
		return err
	}
	go func() {
		defer cancel()
		for item := range qr {
			switch item.Event {
			case whatsmeow.QRChannelEventCode:
				m.setStatus(func(s *Status) {
					if s.State == StateLinking {
						s.QR = item.Code
					}
				})
			case whatsmeow.QRChannelSuccess.Event:
				// Connected/PairSuccess events update the status.
			case whatsmeow.QRChannelTimeout.Event:
				cli.Disconnect()
				m.setStatus(func(s *Status) {
					*s = Status{State: StateUnlinked, Error: "The QR code expired before it was scanned. Try again."}
				})
			case whatsmeow.QRChannelEventError:
				cli.Disconnect()
				msg := "Linking failed"
				if item.Error != nil {
					msg += ": " + item.Error.Error()
				}
				m.setStatus(func(s *Status) { *s = Status{State: StateUnlinked, Error: msg} })
			default:
				if item.Event != whatsmeow.QRChannelEventPasskeyRequest && item.Event != whatsmeow.QRChannelEventPasskeyResponse {
					cli.Disconnect()
					m.setStatus(func(s *Status) { *s = Status{State: StateUnlinked, Error: "Linking failed: " + item.Event} })
				}
			}
		}
	}()
	return nil
}

// PairCode asks for an 8-character code to type into WhatsApp instead of
// scanning the QR code. Linking must already be in progress.
func (m *Manager) PairCode(ctx context.Context, number string) (string, error) {
	number = phone.Normalize(number)
	m.mu.Lock()
	cli := m.client
	state := m.status.State
	m.mu.Unlock()
	if state != StateLinking || cli == nil {
		return "", errors.New("start linking first")
	}
	if m.sender != "" && !phone.Same(number, m.sender) {
		return "", fmt.Errorf("only SENDER_PHONE (+%s) may be linked", m.sender)
	}
	// The socket needs a moment after connecting; wait for the first QR.
	for i := 0; i < 20 && m.Status().QR == ""; i++ {
		time.Sleep(250 * time.Millisecond)
	}
	code, err := cli.PairPhone(ctx, number, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
	if err != nil {
		return "", fmt.Errorf("could not get a pairing code: %w", err)
	}
	m.setStatus(func(s *Status) { s.PairCode = code })
	return code, nil
}

// CancelLink stops showing QR codes.
func (m *Manager) CancelLink() {
	m.mu.Lock()
	cancel := m.linkCancel
	cli := m.client
	linking := m.status.State == StateLinking
	m.mu.Unlock()
	if !linking {
		return
	}
	if cancel != nil {
		cancel()
	}
	if cli != nil {
		cli.Disconnect()
	}
	m.setStatus(func(s *Status) { *s = Status{State: StateUnlinked} })
}

// Unlink logs out on WhatsApp's side and deletes the local session.
func (m *Manager) Unlink(ctx context.Context) error {
	m.mu.Lock()
	cli := m.client
	if m.stopRetry != nil {
		m.stopRetry()
	}
	m.mu.Unlock()
	if cli != nil && cli.Store.ID != nil {
		if err := cli.Logout(ctx); err != nil {
			m.log.Warn("WhatsApp logout request failed; deleting the local session anyway", "err", err)
			cli.Disconnect()
			_ = cli.Store.Delete(ctx)
		}
	}
	return m.newClient(ctx)
}

// Reconnect drops and re-opens the connection, for example after another copy
// of Heraldo took over the session and has been stopped.
func (m *Manager) Reconnect(ctx context.Context) {
	m.mu.Lock()
	cli := m.client
	m.mu.Unlock()
	if cli == nil || cli.Store.ID == nil {
		return
	}
	cli.Disconnect()
	m.setStatus(func(s *Status) { s.State = StateConnecting; s.Error = "" })
	m.connectWithRetry(ctx)
}

// Stop disconnects cleanly on shutdown.
func (m *Manager) Stop() {
	m.mu.Lock()
	cli := m.client
	if m.stopRetry != nil {
		m.stopRetry()
	}
	m.mu.Unlock()
	if cli != nil {
		cli.Disconnect()
	}
}

// ---- reminders.Messenger ----

func (m *Manager) Ready() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.client != nil && m.status.State == StateConnected && m.client.IsLoggedIn()
}

// Send delivers text to the configured recipient, and only to them.
func (m *Manager) Send(ctx context.Context, text string) error {
	if !m.Ready() {
		return ErrNotReady
	}
	m.mu.Lock()
	cli := m.client
	jid := m.recipientID
	timer := m.timer
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	if jid.IsEmpty() {
		res, err := cli.IsOnWhatsApp(ctx, []string{"+" + m.recipient})
		if err != nil {
			return fmt.Errorf("look up recipient: %w", err)
		}
		if len(res) == 0 || !res[0].IsIn {
			return fmt.Errorf("+%s is not on WhatsApp; check RECIPIENT_PHONE", m.recipient)
		}
		jid = res[0].JID
		m.mu.Lock()
		m.recipientID = jid
		m.mu.Unlock()
	}
	_, err := cli.SendMessage(ctx, jid, reminderMessage(text, timer))
	return err
}

// ---- logging ----

type slogAdapter struct{ log *slog.Logger }

func (a slogAdapter) Errorf(msg string, args ...any) { a.log.Error(fmt.Sprintf(msg, args...)) }
func (a slogAdapter) Warnf(msg string, args ...any)  { a.log.Warn(fmt.Sprintf(msg, args...)) }
func (a slogAdapter) Infof(msg string, args ...any)  { a.log.Info(fmt.Sprintf(msg, args...)) }
func (a slogAdapter) Debugf(msg string, args ...any) { a.log.Debug(fmt.Sprintf(msg, args...)) }
func (a slogAdapter) Sub(module string) waLog.Logger {
	return slogAdapter{log: a.log.With("sub", module)}
}
