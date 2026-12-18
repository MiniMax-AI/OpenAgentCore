// Package feishu is the Feishu (Lark) plugin: a person talks to an OAC Agent by messaging a
// Feishu bot. It is a process of its own beside the server and uses nothing but the server's
// public /v1 API; see internal/api/plugins.go for the two places where they meet.
//
// One bot is one Agent. A message becomes one turn of a session and one card in the chat,
// which is updated in place until the turn ends. Everything that must survive a restart is in
// the plugin_feishu_ tables: a message is stored before its event is acknowledged, and each
// turn keeps the session event it has read up to.
//
// The Agent gets a message's material as it is: the text, the images and files it carries
// (material.go) and the message it replies to. Nothing is summarised or converted here.
package feishu

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Message is one im.message.receive_v1 event, reduced to what the rules read, or a message
// fetched because another one replies to it.
type Message struct {
	TenantKey    string // the tenant the event was delivered for
	SenderID     string // open_id
	SenderType   string // "user" for a person
	SenderTenant string
	MessageID    string
	SentAt       int64  // Feishu message creation time, in milliseconds
	RootID       string // the first message of the topic this one replies in
	ParentID     string // the message this one replies to
	ThreadID     string // the Feishu thread ID, when present
	ChatID       string
	ChatType     string // p2p | group
	Kind         string // text, post, image, file, ...
	Content      string // JSON, as Feishu sends it
	Mentions     []Mention
}

type Mention struct {
	Key    string // the placeholder in the text, e.g. @_user_1
	OpenID string
	Name   string
}

// Transport is a bot's long connection to Feishu.
type Transport interface {
	// Run delivers message events until ctx ends or the connection is lost for good. The
	// event is acknowledged when handle returns nil; an error makes Feishu deliver it again.
	// state is called whenever the connection comes up or goes down.
	Run(ctx context.Context, handle func(context.Context, Message) error, state func(connected bool, err error)) error
}

// Operations are the Feishu API calls the plugin makes as one bot.
type Operations interface {
	// BotInfo also proves the credentials: it needs a tenant token.
	BotInfo(ctx context.Context) (name, openID string, err error)
	// ReplyCard replies to a message with a card and returns its message and thread IDs. Calls
	// with the same uuid send at most one card.
	ReplyCard(ctx context.Context, messageID string, inThread bool, card, uuid string) (string, string, error)
	// ReplyText replies in the topic and returns the reply ID, with the same UUID guarantee.
	ReplyText(ctx context.Context, root, text, uuid string) (string, error)
	// UpdateCard replaces a card in place.
	UpdateCard(ctx context.Context, messageID, card string) error
	// Fetch returns a message of a chat the bot is in.
	Fetch(ctx context.Context, messageID string) (Message, error)
	// Resource downloads what a message carries under key: kind is "image" for an image
	// and "file" for a file, a recording or a video.
	Resource(ctx context.Context, messageID, key, kind string) ([]byte, error)
	// TenantToken exchanges the app's secret for a tenant token, which Feishu renews when
	// less than half an hour of it is left.
	TenantToken(ctx context.Context) (string, error)
}

// ErrRefused wraps an error of an operation when Feishu has answered and the answer will not
// change: the message was recalled or deleted, the bot is no longer in the chat, the card is
// not accepted. Any other error means Feishu did not answer, and the call is worth making
// again. ErrTooLarge and ErrNoPermission are refusals the person is told in their own words.
var (
	ErrRefused      = errors.New("refused by Feishu")
	ErrTooLarge     = fmt.Errorf("%w: larger than a bot may download", ErrRefused)
	ErrNoPermission = fmt.Errorf("%w: the app lacks the permission", ErrRefused)
)

// Connect makes the two for one app.
type Connect func(appID, appSecret, brand string) (Operations, Transport)

type Config struct {
	DB          *sql.DB
	ServerURL   string // the OAC server, e.g. http://server:8080
	PluginToken string // the secret shared with the server
	MasterKey   []byte // 32 bytes; seals app secrets at rest
	Connect     Connect

	NotifyNewBots bool // default for registrations, never changes existing bots
}

type Service struct {
	db      *sql.DB
	token   string
	key     []byte
	connect Connect
	oac     *oacClient
	reg     registrar

	notifyNewBots bool

	// How often a running card is updated, unfinished work is looked at again, pending
	// registrations are checked for being due, and the tenant tokens of the Feishu CLI are
	// exchanged again.
	cardEvery, sweepEvery, pollEvery, cliEvery time.Duration
	// cliMu makes one change to the Feishu CLI at a time.
	cliMu sync.Mutex

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Downloads from Feishu are held in memory, up to 100 MB each, so few run at a time.
	downloads chan struct{}

	mu        sync.Mutex
	closed    bool
	bots      map[string]*runtime          // connected bots, by bot ID
	convLocks map[int64]*sync.Mutex        // one conversation is advanced by one goroutine at a time
	following map[int64]context.CancelFunc // turns being followed, by message row
	composed  map[int64]*outbound          // messages composed and not yet posted, by message row
	cliTokens map[string]string            // the tenant token last written to a bot's vault, by bot ID
}

// runtime is one connected bot.
type runtime struct {
	id, group string
	english   bool
	ops       Operations
	ctx       context.Context
	cancel    context.CancelFunc

	mu      sync.Mutex
	openID  string
	state   string // connecting | connected | error
	lastErr string
}

func New(cfg Config) (*Service, error) {
	if cfg.PluginToken == "" {
		return nil, errors.New("the plugin token is empty: set OAC_PLUGIN_TOKEN to the value the server has")
	}
	if len(cfg.MasterKey) != 32 {
		return nil, errors.New("the master key must be 32 bytes")
	}
	if cfg.Connect == nil {
		cfg.Connect = larkConnect
	}
	return &Service{
		db:         cfg.DB,
		token:      cfg.PluginToken,
		key:        cfg.MasterKey,
		connect:    cfg.Connect,
		oac:        newOACClient(cfg.ServerURL, cfg.PluginToken),
		reg:        registrar{feishu: "https://accounts.feishu.cn", lark: "https://accounts.larksuite.com"},
		cardEvery:  3 * time.Second,
		sweepEvery: 5 * time.Second,
		pollEvery:  time.Second,
		cliEvery:   10 * time.Minute,
		downloads:  make(chan struct{}, 2),
		bots:       map[string]*runtime{},
		convLocks:  map[int64]*sync.Mutex{},
		following:  map[int64]context.CancelFunc{},
		composed:   map[int64]*outbound{},
		cliTokens:  map[string]string{},

		notifyNewBots: cfg.NotifyNewBots,
	}, nil
}

// Start creates the tables, connects the enabled bots and takes up what a previous run left:
// pending registrations, messages not yet answered, turns still running.
func (s *Service) Start(ctx context.Context) error {
	for _, stmt := range strings.Split(schema, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	if err := s.addColumns(ctx); err != nil {
		return err
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	active, err := s.listBots(ctx, "status = ?", botActive)
	if err != nil {
		return err
	}
	for i := range active {
		s.startBot(&active[i])
	}
	// Two loops, so that a slow answer from Feishu's registration service never holds up
	// the conversations.
	every := func(interval time.Duration, do func()) {
		s.spawn(func() {
			tick := time.NewTicker(interval)
			defer tick.Stop()
			for {
				do()
				select {
				case <-s.ctx.Done():
					return
				case <-tick.C:
				}
			}
		})
	}
	every(s.sweepEvery, s.sweep)
	every(s.pollEvery, func() { s.pollRegistrations(s.ctx) })
	every(s.cliEvery, s.cliSweep)
	return nil
}

// Close stops everything and waits for it. Sessions on the server go on running; the next
// Start picks their turns up again.
func (s *Service) Close() {
	if s.cancel == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
}

// spawn runs f in a goroutine that Close waits for. After Close it does nothing.
func (s *Service) spawn(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		f()
	}()
}

// startBot connects a bot and keeps it connected until stopBot.
func (s *Service) startBot(b *bot) {
	secret, err := s.open(b.ID, b.secret)
	if err != nil {
		log.Printf("feishu: bot %s: its app secret cannot be read with this master key", b.ID)
		return
	}
	ops, transport := s.connect(b.AppID, secret, b.Brand)
	ctx, cancel := context.WithCancel(s.ctx)
	rt := &runtime{id: b.ID, group: b.GroupID, english: b.Brand == "lark", ops: ops, ctx: ctx, cancel: cancel, openID: b.OpenID, state: "connecting"}
	s.mu.Lock()
	if old := s.bots[b.ID]; old != nil {
		old.cancel()
	}
	s.bots[b.ID] = rt
	s.mu.Unlock()

	s.spawn(func() {
		for ctx.Err() == nil {
			rt.setState("connecting", nil)
			// The bot's own open_id tells its mentions from everyone else's, so no event is
			// handled before it is known. The name follows the app's name in Feishu.
			name, openID, err := ops.BotInfo(ctx)
			if err == nil {
				rt.mu.Lock()
				rt.openID = openID
				rt.mu.Unlock()
				_, _ = s.db.ExecContext(ctx, "UPDATE plugin_feishu_bots SET name = ?, open_id = ? WHERE id = ?", name, openID, b.ID)
				err = transport.Run(ctx, func(ctx context.Context, m Message) error { return s.receive(ctx, rt, m) }, func(connected bool, err error) {
					switch {
					case connected:
						rt.setState("connected", nil)
					case err != nil:
						rt.setState("error", err)
					default:
						rt.setState("connecting", nil)
					}
				})
			}
			if ctx.Err() != nil {
				return
			}
			rt.setState("error", err)
			select {
			case <-ctx.Done():
			case <-time.After(s.sweepEvery):
			}
		}
	})
}

// stopBot disconnects a bot and stops updating its cards. Turns already running on the server
// are not cancelled.
func (s *Service) stopBot(id string) {
	s.mu.Lock()
	rt := s.bots[id]
	delete(s.bots, id)
	s.mu.Unlock()
	if rt != nil {
		rt.cancel()
	}
}

func (s *Service) runtime(id string) *runtime {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bots[id]
}

var urlInError = regexp.MustCompile(`[a-z]+://\S+`)

func (rt *runtime) setState(state string, err error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.state = state
	if state == "connected" {
		rt.lastErr = ""
	}
	if err != nil {
		// A connection error can quote the connection URL, which carries a ticket.
		rt.lastErr = urlInError.ReplaceAllString(err.Error(), "<url>")
	}
}

func (rt *runtime) botOpenID() string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.openID
}

func now() int64 { return time.Now().UnixMilli() }
