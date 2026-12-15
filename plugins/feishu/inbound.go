package feishu

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// Longer than this is not a chat message; the server would refuse it anyway.
const maxMessageChars = 40000

// receive decides whether a message is for the bot and stores it. It runs before the event
// is acknowledged: once it returns nil the message is in the database, and a redelivery of
// the same message is recognised by its ID. Everything slower happens afterwards.
func (s *Service) receive(ctx context.Context, rt *runtime, m Message) error {
	private := m.ChatType == "p2p"
	if m.SenderType != "user" || m.SenderID == "" || m.MessageID == "" || m.ChatID == "" || (!private && m.ChatType != "group") {
		return nil
	}
	// The bot serves its own tenant; people from another one are not answered.
	if m.TenantKey != "" && m.SenderTenant != "" && m.SenderTenant != m.TenantKey {
		return nil
	}
	text, mentioned, others, all := readContent(m, rt.botOpenID())
	// A bot that may read all group messages gets every one of them. Most are not for it,
	// and that is decided here, before the database is asked anything: without a mention,
	// only a reply inside a topic can be.
	if all || (!private && !mentioned && (others || m.RootID == "")) {
		return nil
	}
	b, err := s.getBot(ctx, rt.id)
	if err != nil || b == nil || b.Status != botActive {
		return err
	}
	if (private && !b.Direct) || (!private && !b.Groups) {
		return nil
	}
	// A private chat is one conversation per person. In a group a topic is one, named by
	// its first message: the one that mentioned the bot.
	topic := m.SenderID
	if !private {
		topic = m.RootID
		if topic == "" {
			topic = m.MessageID
		}
	}
	conv, err := s.getConversation(ctx, "bot_id = ? AND chat_id = ? AND topic = ?", b.ID, m.ChatID, topic)
	if err != nil {
		return err
	}
	if !private && !mentioned {
		// And then only from someone who has mentioned the bot in this topic before.
		if conv == nil {
			return nil
		}
		var one int
		err := s.db.QueryRowContext(ctx, "SELECT 1 FROM plugin_feishu_participants WHERE conversation_id = ? AND open_id = ?", conv.ID, m.SenderID).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
	}

	kind := kindText
	switch {
	case m.Kind != "text" && m.Kind != "post":
		kind, text = kindUnsupported, ""
	case text == "":
		return nil
	case len([]rune(text)) > maxMessageChars:
		kind, text = kindUnsupported, "long"
	case command(text) != "":
		kind, text = kindCommand, command(text)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// LAST_INSERT_ID(id) makes the insert report the row's ID also when the row was there.
	res, err := tx.ExecContext(ctx, `INSERT INTO plugin_feishu_conversations (bot_id, chat_id, chat_type, topic, created_at) VALUES (?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE id = LAST_INSERT_ID(id)`, b.ID, m.ChatID, m.ChatType, topic, now())
	if err != nil {
		return err
	}
	convID, err := res.LastInsertId()
	if err != nil {
		return err
	}
	if !private && mentioned {
		if _, err := tx.ExecContext(ctx, "INSERT IGNORE INTO plugin_feishu_participants (conversation_id, open_id) VALUES (?, ?)", convID, m.SenderID); err != nil {
			return err
		}
	}
	// The unique key on (bot, message) is what makes a redelivered event harmless, also
	// when it reaches another instance of the plugin.
	if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO plugin_feishu_messages (bot_id, conversation_id, message_id, sender_id, kind, body, state, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, b.ID, convID, m.MessageID, m.SenderID, kind, text, stateNew, now()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.spawn(func() { s.advance(convID, true) })
	return nil
}

var mentionKey = regexp.MustCompile(`@_user_\d+|@_all`)

// readContent flattens a text or rich-text message to plain text. The bot's own mention is
// dropped and other people's become @Name.
func readContent(m Message, botOpenID string) (text string, mentionedBot, mentionsOthers, mentionsAll bool) {
	names := map[string]string{}
	for _, mention := range m.Mentions {
		if mention.OpenID == botOpenID && botOpenID != "" {
			mentionedBot = true
			names[mention.Key] = ""
		} else {
			mentionsOthers = true
			names[mention.Key] = "@" + mention.Name
		}
	}
	var raw string
	switch m.Kind {
	case "text":
		var c struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal([]byte(m.Content), &c)
		raw = c.Text
	case "post":
		var c struct {
			Title   string `json:"title"`
			Content [][]struct {
				Tag      string `json:"tag"`
				Text     string `json:"text"`
				Href     string `json:"href"`
				UserID   string `json:"user_id"`
				Language string `json:"language"`
			} `json:"content"`
		}
		_ = json.Unmarshal([]byte(m.Content), &c)
		lines := []string{c.Title}
		for _, paragraph := range c.Content {
			var line strings.Builder
			for _, el := range paragraph {
				switch el.Tag {
				case "at":
					line.WriteString(el.UserID)
				case "a":
					line.WriteString(el.Text + " (" + el.Href + ")")
				case "code_block":
					line.WriteString("```" + el.Language + "\n" + el.Text + "\n```")
				default:
					line.WriteString(el.Text)
				}
			}
			lines = append(lines, line.String())
		}
		raw = strings.Join(lines, "\n")
	}
	text = mentionKey.ReplaceAllStringFunc(raw, func(key string) string {
		if key == "@_all" {
			mentionsAll = true
		}
		return names[key]
	})
	return strings.TrimSpace(text), mentionedBot, mentionsOthers, mentionsAll
}

// command returns the command a message is, or "". Feishu's rich-text box can bold or
// code-format a command; it is what remains without that formatting.
func command(text string) string {
	switch c := strings.TrimSpace(strings.Trim(strings.TrimSpace(text), "*_~`")); c {
	case "/clear", "/stop", "/help":
		return c
	}
	return ""
}
