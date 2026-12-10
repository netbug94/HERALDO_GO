// Package google connects to Google Tasks and Google Calendar with the user's
// own OAuth client, and keeps the login in Heraldo's database.
package google

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	googleoauth "golang.org/x/oauth2/google"
	"google.golang.org/api/calendar/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/api/tasks/v1"

	"github.com/netbug94/heraldo-go/internal/reminders"
	"github.com/netbug94/heraldo-go/internal/store"
)

const (
	tokenKey     = "google_token"
	callTimeout  = 60 * time.Second
	stateTimeout = 15 * time.Minute
)

type Client struct {
	cfg  *oauth2.Config
	st   *store.Store
	log  *slog.Logger
	http *http.Client

	mu       sync.RWMutex
	tasks    *tasks.Service
	calendar *calendar.Service
	since    time.Time
	gen      int // bumps on every connect/disconnect, so a stale refresh can't resurrect a login
	pending  map[string]pendingAuth
}

type pendingAuth struct {
	verifier string
	expires  time.Time
}

type storedToken struct {
	Token *oauth2.Token `json:"token"`
	Since time.Time     `json:"since"`
}

// New builds a client from the OAuth client JSON downloaded from Google Cloud
// Console (a "Desktop app" client). redirectURL must be a localhost address.
func New(ctx context.Context, credentials []byte, redirectURL string, st *store.Store, log *slog.Logger) (*Client, error) {
	cfg, err := googleoauth.ConfigFromJSON(credentials, tasks.TasksScope, calendar.CalendarReadonlyScope)
	if err != nil {
		return nil, fmt.Errorf("read Google credentials: %w", err)
	}
	cfg.RedirectURL = redirectURL
	c := &Client{
		cfg:     cfg,
		st:      st,
		log:     log,
		http:    &http.Client{Timeout: callTimeout},
		pending: map[string]pendingAuth{},
	}
	raw, ok, err := st.Get(ctx, tokenKey)
	if err != nil {
		return nil, err
	}
	if ok {
		var saved storedToken
		if err := json.Unmarshal([]byte(raw), &saved); err != nil || saved.Token == nil {
			log.Warn("stored Google login is unreadable; connect Google again")
		} else if err := c.useToken(saved.Token, saved.Since); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// savingSource stores refreshed tokens so a restart keeps the latest one.
type savingSource struct {
	base oauth2.TokenSource
	save func(*oauth2.Token)
	mu   sync.Mutex
	last string
}

func (s *savingSource) Token() (*oauth2.Token, error) {
	t, err := s.base.Token()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	changed := t.AccessToken != s.last
	s.last = t.AccessToken
	s.mu.Unlock()
	if changed {
		s.save(t)
	}
	return t, nil
}

func (c *Client) useToken(tok *oauth2.Token, since time.Time) error {
	c.mu.Lock()
	c.gen++
	gen := c.gen
	c.mu.Unlock()
	baseCtx := context.WithValue(context.Background(), oauth2.HTTPClient, c.http)
	ts := &savingSource{
		base: c.cfg.TokenSource(baseCtx, tok),
		last: tok.AccessToken,
		save: func(t *oauth2.Token) {
			c.mu.RLock()
			current := c.gen == gen && c.tasks != nil
			c.mu.RUnlock()
			if !current {
				return
			}
			if err := c.saveToken(context.Background(), t, since); err != nil {
				c.log.Error("save refreshed Google token", "err", err)
			}
		},
	}
	opts := []option.ClientOption{option.WithTokenSource(ts)}
	ts2, err := tasks.NewService(context.Background(), opts...)
	if err != nil {
		return fmt.Errorf("start Google Tasks client: %w", err)
	}
	cal, err := calendar.NewService(context.Background(), opts...)
	if err != nil {
		return fmt.Errorf("start Google Calendar client: %w", err)
	}
	c.mu.Lock()
	if c.gen == gen {
		c.tasks, c.calendar, c.since = ts2, cal, since
	}
	c.mu.Unlock()
	return nil
}

func (c *Client) saveToken(ctx context.Context, tok *oauth2.Token, since time.Time) error {
	b, err := json.Marshal(storedToken{Token: tok, Since: since})
	if err != nil {
		return err
	}
	return c.st.Set(ctx, tokenKey, string(b))
}

// ---- login flow ----

// AuthURL starts a login and returns the Google consent page address.
func (c *Client) AuthURL() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	state := hex.EncodeToString(b)
	verifier := oauth2.GenerateVerifier()

	c.mu.Lock()
	now := time.Now()
	for k, p := range c.pending {
		if now.After(p.expires) {
			delete(c.pending, k)
		}
	}
	c.pending[state] = pendingAuth{verifier: verifier, expires: now.Add(stateTimeout)}
	c.mu.Unlock()

	return c.cfg.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.ApprovalForce,
		oauth2.S256ChallengeOption(verifier))
}

// RedirectURL is where Google sends the browser after consent.
func (c *Client) RedirectURL() string { return c.cfg.RedirectURL }

// ParseRedirect pulls the code and state out of a pasted redirect address,
// for when the browser could not reach Heraldo at localhost.
func ParseRedirect(pasted string) (code, state string, err error) {
	u, err := url.Parse(strings.TrimSpace(pasted))
	if err != nil {
		return "", "", errors.New("that does not look like an address")
	}
	q := u.Query()
	if e := q.Get("error"); e != "" {
		return "", "", fmt.Errorf("Google said: %s", e)
	}
	code, state = q.Get("code"), q.Get("state")
	if code == "" || state == "" {
		return "", "", errors.New("the address is missing the code= and state= parts; copy the whole address from the browser bar")
	}
	return code, state, nil
}

// Finish completes a login with the code Google returned.
func (c *Client) Finish(ctx context.Context, code, state string) error {
	c.mu.Lock()
	p, ok := c.pending[state]
	delete(c.pending, state)
	c.mu.Unlock()
	if !ok || time.Now().After(p.expires) {
		return errors.New("this login link has expired or was already used; start again from the dashboard")
	}
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, oauth2.HTTPClient, c.http), callTimeout)
	defer cancel()
	tok, err := c.cfg.Exchange(ctx, code, oauth2.VerifierOption(p.verifier))
	if err != nil {
		return fmt.Errorf("Google rejected the login: %w", err)
	}
	if tok.RefreshToken == "" {
		return errors.New("Google did not return a refresh token; remove Heraldo's access at myaccount.google.com/permissions and try again")
	}
	since := time.Now()
	if err := c.saveToken(ctx, tok, since); err != nil {
		return err
	}
	if err := c.useToken(tok, since); err != nil {
		return err
	}
	c.log.Info("Google connected")
	return nil
}

// Disconnect forgets the stored login.
func (c *Client) Disconnect(ctx context.Context) error {
	c.mu.Lock()
	c.tasks, c.calendar = nil, nil
	c.gen++
	c.mu.Unlock()
	return c.st.Delete(ctx, tokenKey)
}

// ---- reminders.Source ----

func (c *Client) Connected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tasks != nil
}

// ConnectedSince reports when the current login was made.
func (c *Client) ConnectedSince() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.since
}

func (c *Client) MarkExpired(ctx context.Context) {
	c.log.Warn("Google login expired or was revoked; connect Google again from the dashboard")
	_ = c.Disconnect(ctx)
}

func (c *Client) IsAuthError(err error) bool {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		return re.ErrorCode == "invalid_grant" || re.ErrorCode == "unauthorized_client" || re.ErrorCode == "invalid_client"
	}
	var ge *googleapi.Error
	return errors.As(err, &ge) && ge.Code == http.StatusUnauthorized
}

func (c *Client) services() (*tasks.Service, *calendar.Service, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.tasks == nil {
		return nil, nil, reminders.ErrNotConnected
	}
	return c.tasks, c.calendar, nil
}

// FetchTasks returns every incomplete task with a due date, across all lists
// and all result pages.
func (c *Client) FetchTasks(ctx context.Context) ([]reminders.TaskInput, error) {
	svc, _, err := c.services()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	var lists []*tasks.TaskList
	err = svc.Tasklists.List().MaxResults(100).Pages(ctx, func(p *tasks.TaskLists) error {
		lists = append(lists, p.Items...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	var out []reminders.TaskInput
	for _, l := range lists {
		err := svc.Tasks.List(l.Id).ShowCompleted(false).ShowHidden(false).MaxResults(100).
			Pages(ctx, func(p *tasks.Tasks) error {
				for _, t := range p.Items {
					if t.Due == "" || t.Status == "completed" || t.Deleted {
						continue
					}
					out = append(out, reminders.TaskInput{ID: t.Id, ListID: l.Id, Title: t.Title, Notes: t.Notes, Due: t.Due})
				}
				return nil
			})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// FetchEvents returns events on the primary calendar overlapping [start, end).
func (c *Client) FetchEvents(ctx context.Context, start, end time.Time) ([]reminders.EventInput, error) {
	_, svc, err := c.services()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	var out []reminders.EventInput
	err = svc.Events.List("primary").
		TimeMin(start.Format(time.RFC3339)).TimeMax(end.Format(time.RFC3339)).
		SingleEvents(true).OrderBy("startTime").MaxResults(250).
		Pages(ctx, func(p *calendar.Events) error {
			for _, e := range p.Items {
				if e.Start == nil {
					continue
				}
				in := reminders.EventInput{ID: e.Id, Summary: e.Summary, Description: e.Description, Status: e.Status}
				if e.Start.DateTime != "" {
					t, err := time.Parse(time.RFC3339, e.Start.DateTime)
					if err != nil {
						continue
					}
					in.Start = t
				} else {
					in.StartDate = e.Start.Date
					if e.End != nil {
						in.EndDate = e.End.Date
					}
				}
				for _, a := range e.Attendees {
					if a.Self && a.ResponseStatus == "declined" {
						in.SelfDeclined = true
					}
				}
				out = append(out, in)
			}
			return nil
		})
	return out, err
}

// CompleteTask marks a Google Task as done.
func (c *Client) CompleteTask(ctx context.Context, listID, taskID string) error {
	svc, _, err := c.services()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	_, err = svc.Tasks.Patch(listID, taskID, &tasks.Task{Status: "completed"}).Context(ctx).Do()
	var ge *googleapi.Error
	if errors.As(err, &ge) && (ge.Code == http.StatusNotFound || ge.Code == http.StatusGone) {
		return nil // deleted in Google since the reminder went out: nothing left to complete
	}
	return err
}
