package feishu

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// The plugin's tables live in the server's database under their own prefix and are created
// here, so the server's schema knows nothing about the plugin.
const schema = `
CREATE TABLE IF NOT EXISTS plugin_feishu_bots (
  id               VARCHAR(40) NOT NULL,
  group_id         VARCHAR(128) NOT NULL,
  status           VARCHAR(16) NOT NULL,
  error_code       VARCHAR(64) NOT NULL DEFAULT '',
  name             VARCHAR(255) NOT NULL DEFAULT '',
  app_id           VARCHAR(64) NULL,
  brand            VARCHAR(16) NOT NULL DEFAULT 'feishu',
  secret           TEXT NULL,
  open_id          VARCHAR(64) NOT NULL DEFAULT '',
  agent_id         VARCHAR(64) NOT NULL,
  environment_id   VARCHAR(64) NOT NULL,
  direct_chat      TINYINT(1) NOT NULL DEFAULT 1,
  group_chat       TINYINT(1) NOT NULL DEFAULT 1,
  verification_url TEXT NULL,
  expires_at       BIGINT NOT NULL DEFAULT 0,
  poll_interval    INT NOT NULL DEFAULT 0,
  next_poll_at     BIGINT NOT NULL DEFAULT 0,
  created_at       BIGINT NOT NULL,
  cli              TINYINT(1) NOT NULL DEFAULT 0,
  notify           TINYINT(1) NOT NULL DEFAULT 0,
  cli_vault_id     VARCHAR(64) NOT NULL DEFAULT '',
  PRIMARY KEY (id),
  UNIQUE KEY uk_pfb_app (app_id),
  KEY idx_pfb_group (group_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS plugin_feishu_conversations (
  id         BIGINT NOT NULL AUTO_INCREMENT,
  bot_id     VARCHAR(40) NOT NULL,
  chat_id    VARCHAR(64) NOT NULL,
  chat_type  VARCHAR(16) NOT NULL,
  topic      VARCHAR(64) NOT NULL,
  session_id VARCHAR(64) NOT NULL DEFAULT '',
  created_at BIGINT NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_pfc_topic (bot_id, chat_id, topic)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS plugin_feishu_participants (
  conversation_id BIGINT NOT NULL,
  open_id         VARCHAR(64) NOT NULL,
  PRIMARY KEY (conversation_id, open_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS plugin_feishu_messages (
  id              BIGINT NOT NULL AUTO_INCREMENT,
  bot_id          VARCHAR(40) NOT NULL,
  conversation_id BIGINT NOT NULL,
  message_id      VARCHAR(64) NOT NULL,
  sender_id       VARCHAR(64) NOT NULL,
  kind            VARCHAR(16) NOT NULL,
  body            MEDIUMTEXT NOT NULL,
  state           VARCHAR(16) NOT NULL,
  outcome         VARCHAR(16) NOT NULL DEFAULT '',
  session_id      VARCHAR(64) NOT NULL DEFAULT '',
  card_id         VARCHAR(64) NOT NULL DEFAULT '',
  thread_id       VARCHAR(64) NOT NULL DEFAULT '',
  notice_id       VARCHAR(64) NOT NULL DEFAULT '',
  question_at     BIGINT NOT NULL DEFAULT 0,
  notice_at       BIGINT NOT NULL DEFAULT 0,
  start_seq       BIGINT NOT NULL DEFAULT 0,
  created_at      BIGINT NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_pfm_message (bot_id, message_id),
  KEY idx_pfm_topic (conversation_id, session_id, id),
  KEY idx_pfm_thread (bot_id, thread_id),
  KEY idx_pfm_state (state, conversation_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`

// Bring tables made by earlier versions up to date at plugin startup.
var addedColumns = []struct{ table, name, definition string }{
	{"plugin_feishu_bots", "cli", "TINYINT(1) NOT NULL DEFAULT 0"},
	{"plugin_feishu_bots", "cli_vault_id", "VARCHAR(64) NOT NULL DEFAULT ''"},
	{"plugin_feishu_bots", "notify", "TINYINT(1) NOT NULL DEFAULT 0"},
	{"plugin_feishu_messages", "notice_id", "VARCHAR(64) NOT NULL DEFAULT ''"},
	{"plugin_feishu_messages", "question_at", "BIGINT NOT NULL DEFAULT 0"},
	{"plugin_feishu_messages", "notice_at", "BIGINT NOT NULL DEFAULT 0, ADD KEY idx_pfm_topic (conversation_id, session_id, id)"},
	{"plugin_feishu_messages", "thread_id", "VARCHAR(64) NOT NULL DEFAULT '', ADD KEY idx_pfm_thread (bot_id, thread_id)"},
}

func (s *Service) addColumns(ctx context.Context) error {
	for _, c := range addedColumns {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns
			WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`, c.table, c.name).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := s.db.ExecContext(ctx, "ALTER TABLE "+c.table+" ADD COLUMN "+c.name+" "+c.definition); err != nil {
				return err
			}
		}
	}
	return nil
}

const (
	botPending  = "pending"  // waiting for the QR code to be scanned
	botActive   = "active"   // has credentials and is enabled
	botDisabled = "disabled" // has credentials, switched off
	botFailed   = "failed"   // the registration ended without credentials
)

// bot is a row of plugin_feishu_bots: a bot, or a registration that may become one.
type bot struct {
	ID, GroupID, Status, Error string
	Name, AppID, Brand, OpenID string
	AgentID, EnvironmentID     string
	Direct, Groups, Notify     bool
	VerificationURL            string
	ExpiresAt, NextPollAt      int64
	Interval                   int
	CreatedAt                  int64
	secret                     string // sealed: the app secret, or the device code while pending
	// CLI lets the bot's Agent use the Feishu command-line tool as the bot. CLIVaultID is the
	// vault that gives the Agent's sessions what the tool needs, while it is given.
	CLI        bool
	CLIVaultID string
}

const botColumns = "id, group_id, status, error_code, name, COALESCE(app_id, ''), brand, COALESCE(secret, ''), open_id, agent_id, environment_id, direct_chat, group_chat, COALESCE(verification_url, ''), expires_at, poll_interval, next_poll_at, created_at, cli, cli_vault_id, notify"

func (s *Service) listBots(ctx context.Context, where string, args ...any) ([]bot, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+botColumns+" FROM plugin_feishu_bots WHERE "+where+" ORDER BY created_at, id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []bot
	for rows.Next() {
		var b bot
		if err := rows.Scan(&b.ID, &b.GroupID, &b.Status, &b.Error, &b.Name, &b.AppID, &b.Brand, &b.secret, &b.OpenID, &b.AgentID, &b.EnvironmentID, &b.Direct, &b.Groups, &b.VerificationURL, &b.ExpiresAt, &b.Interval, &b.NextPollAt, &b.CreatedAt, &b.CLI, &b.CLIVaultID, &b.Notify); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// getBot returns nil when there is no such bot.
func (s *Service) getBot(ctx context.Context, id string) (*bot, error) {
	list, err := s.listBots(ctx, "id = ?", id)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

func (s *Service) insertBot(ctx context.Context, b *bot) error {
	b.CreatedAt = now()
	var appID any
	if b.AppID != "" {
		appID = b.AppID
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO plugin_feishu_bots
		(id, group_id, status, name, app_id, brand, secret, open_id, agent_id, environment_id, direct_chat, group_chat, verification_url, expires_at, poll_interval, next_poll_at, created_at, cli, notify)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		b.ID, b.GroupID, b.Status, b.Name, appID, b.Brand, b.secret, b.OpenID, b.AgentID, b.EnvironmentID, b.Direct, b.Groups, b.VerificationURL, b.ExpiresAt, b.Interval, b.NextPollAt, b.CreatedAt, b.CLI, b.Notify)
	return err
}

// deleteBot forgets a bot and everything it stored.
func (s *Service) deleteBot(ctx context.Context, id string) error {
	for _, q := range []string{
		"DELETE FROM plugin_feishu_participants WHERE conversation_id IN (SELECT id FROM plugin_feishu_conversations WHERE bot_id = ?)",
		"DELETE FROM plugin_feishu_messages WHERE bot_id = ?",
		"DELETE FROM plugin_feishu_conversations WHERE bot_id = ?",
		"DELETE FROM plugin_feishu_bots WHERE id = ?",
	} {
		if _, err := s.db.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	return nil
}

func newBotID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return "fbot_" + hex.EncodeToString(b)
}

// seal and open keep a bot's secret encrypted with the server's envelope scheme, bound to
// the bot it belongs to.
func (s *Service) seal(botID, plain string) (string, error) {
	dek, ct, err := store.SealDEKEnvelope([]byte(plain), s.key, []byte("oac-feishu:"+botID))
	return dek + ":" + ct, err
}

func (s *Service) open(botID, sealed string) (string, error) {
	dek, ct, ok := strings.Cut(sealed, ":")
	if !ok {
		return "", errors.New("no sealed secret")
	}
	plain, err := store.OpenDEKEnvelope(dek, ct, s.key, []byte("oac-feishu:"+botID))
	return string(plain), err
}

// conversation is a private chat with one person, or one topic of a group.
type conversation struct {
	ID        int64
	BotID     string
	ChatType  string
	Topic     string // the sender's open_id in a private chat, the topic's first message in a group
	SessionID string // empty: the next message starts a new session
}

func (s *Service) getConversation(ctx context.Context, where string, args ...any) (*conversation, error) {
	var c conversation
	err := s.db.QueryRowContext(ctx, "SELECT id, bot_id, chat_type, topic, session_id FROM plugin_feishu_conversations WHERE "+where, args...).
		Scan(&c.ID, &c.BotID, &c.ChatType, &c.Topic, &c.SessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &c, err
}

const (
	kindMessage     = "message"     // body is the message as Feishu sent it (stored)
	kindText        = "text"        // body is plain text: what earlier versions stored
	kindCommand     = "command"     // body is the command
	kindUnsupported = "unsupported" // too long: answered with a note

	stateNew     = "new"       // stored, nothing sent yet
	stateQueued  = "queued"    // has its card, is to be posted
	statePosting = "posting"   // being posted to the session
	stateRunning = "running"   // posted; its turn is being followed
	stateNotice  = "notifying" // card delivered; only the topic mention remains
	stateDone    = "done"
)

// message is a row of plugin_feishu_messages: an inbound message and the turn it became.
type message struct {
	ID         int64
	Notify     bool // this bot has topic mentions on and this is a group
	MessageID  string
	SenderID   string
	Kind, Body string
	State      string
	Outcome    string
	NoticeID   string // a reply to the mention also belongs to this topic
	QuestionAt int64  // first attempt to show the question on the card
	NoticeAt   int64  // start of the reply UUID window, independent of task duration
	SessionID  string
	CardID     string // the message ID of the card that answers it
	ThreadID   string // the thread of the incoming message or the first reply
	StartSeq   int64  // where its user message is in the session's log; its turn is read from there
	CreatedAt  int64
}

// openMessages returns a conversation's unfinished messages in the order they arrived.
func (s *Service) openMessages(ctx context.Context, conversationID int64) ([]message, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, message_id, sender_id, kind, body, state, outcome, question_at, notice_at, session_id, card_id, thread_id, start_seq, created_at
		FROM plugin_feishu_messages WHERE conversation_id = ? AND state IN ('new', 'queued', 'posting', 'running', 'notifying') ORDER BY id`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []message
	for rows.Next() {
		var m message
		if err := rows.Scan(&m.ID, &m.MessageID, &m.SenderID, &m.Kind, &m.Body, &m.State, &m.Outcome, &m.QuestionAt, &m.NoticeAt, &m.SessionID, &m.CardID, &m.ThreadID, &m.StartSeq, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// lastStop returns the row ID of the conversation's latest /stop, or 0.
func (s *Service) lastStop(ctx context.Context, conversationID int64) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM plugin_feishu_messages
		WHERE state = 'done' AND conversation_id = ? AND kind = 'command' AND body = '/stop'`, conversationID).Scan(&id)
	return id, err
}

// setMessage writes the fields a turn changes, but only while the message is still in the
// state the caller saw, and reports whether it wrote anything.
func (s *Service) setMessage(ctx context.Context, m *message, state, outcome, fromState string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE plugin_feishu_messages SET state = ?, outcome = ?, notice_id = ?, question_at = ?, notice_at = ?, session_id = ?, card_id = ?, thread_id = ?, start_seq = ?
		WHERE id = ? AND state = ?`, state, outcome, m.NoticeID, m.QuestionAt, m.NoticeAt, m.SessionID, m.CardID, m.ThreadID, m.StartSeq, m.ID, fromState)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		m.State, m.Outcome = state, outcome
	}
	return n > 0, nil
}
