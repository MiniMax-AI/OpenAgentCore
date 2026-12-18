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
	c := readContent(m, rt.botOpenID())
	mentioned, others, all := c.MentionedBot, c.MentionsOthers, c.MentionsAll
	// A bot that may read all group messages gets every one of them. Most are not for it,
	// and that is decided here, before the database is asked anything: without a mention,
	// only a reply inside a topic can be.
	reply := m.RootID != "" || m.ParentID != "" || m.ThreadID != ""
	if all || (!private && !mentioned && (others || !reply)) {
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
	// Some replies name just a card, a mention, a parent or a thread. Resolve them
	// within the bot and group before applying the same participant check.
	if !private && conv == nil && reply {
		// Prefer an explicit root, and never guess between conflicting topics.
		parent, thread := m.RootID, ""
		if parent == "" {
			parent, thread = m.ParentID, m.ThreadID
		}
		conv, err = s.getConversation(ctx, `id = (
			SELECT MIN(c.id) FROM plugin_feishu_conversations c
			JOIN plugin_feishu_messages m ON m.conversation_id = c.id AND m.bot_id = c.bot_id
			WHERE c.bot_id = ? AND c.chat_id = ? AND c.chat_type = 'group'
			AND ((? <> '' AND m.thread_id = ?) OR (? <> '' AND ? IN (c.topic, m.message_id, m.card_id, m.notice_id)))
			HAVING COUNT(DISTINCT c.id) = 1)`, b.ID, m.ChatID, thread, thread, parent, parent)
		if err != nil {
			return err
		}
		if conv != nil {
			topic = conv.Topic
		}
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

	// What the message carries is fetched when its turn starts, after the event has been
	// acknowledged; until then it is kept as Feishu sent it.
	kind, body := kindMessage, ""
	switch written := m.Kind == "text" || m.Kind == "post"; {
	// Nothing was said. A reply may still be the point: "look at this". In a topic that
	// exists, though, every message is a reply to the topic's first one.
	case written && c.Text == "" && len(c.Files) == 0 && (m.ParentID == "" || (!private && conv != nil)):
		return nil
	case len([]rune(c.Text)) > maxMessageChars:
		kind, body = kindUnsupported, "long"
	case written && command(c.Text) != "":
		kind, body = kindCommand, command(c.Text)
	default:
		b, err := json.Marshal(stored{Kind: m.Kind, Content: m.Content, Mentions: m.Mentions, ParentID: m.ParentID, SentAt: m.SentAt})
		if err != nil {
			return err
		}
		body = string(b)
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
	if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO plugin_feishu_messages (bot_id, conversation_id, message_id, sender_id, kind, body, state, created_at, thread_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, b.ID, convID, m.MessageID, m.SenderID, kind, body, stateNew, now(), m.ThreadID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.spawn(func() { s.advance(convID, true) })
	return nil
}

// stored is an inbound message as it is kept until its turn starts.
type stored struct {
	Kind     string    `json:"kind"`
	Content  string    `json:"content"`
	Mentions []Mention `json:"mentions,omitempty"`
	ParentID string    `json:"parent_id,omitempty"`
	SentAt   int64     `json:"sent_at,omitempty"`
}

func (m *message) input() stored {
	if m.Kind == kindMessage {
		var in stored
		if json.Unmarshal([]byte(m.Body), &in) == nil {
			if in.SentAt <= 0 {
				in.SentAt = m.CreatedAt
			}
			return in
		}
	}
	return stored{Kind: "text", Content: toJSON(map[string]string{"text": m.Body}), SentAt: m.CreatedAt}
}

// content is a message read: its text, and what it carries besides text.
type content struct {
	Text  string
	Files []attachment
	// Refused is set, to Feishu's name of the message type, for a type that is not passed on.
	Refused string

	MentionedBot, MentionsOthers, MentionsAll bool
}

// attachment is an image, a file, a recording or a video of a message.
type attachment struct {
	Key   string // what Feishu serves it under
	Image bool   // an image; everything else is served as a file
	Name  string // the file name the sender gave it; without one it is called by Word and N
	Word  string // image | file | video | audio
	N     int    // 1 for the message's first attachment of this kind that has no name
}

var mentionKey = regexp.MustCompile(`@_user_\d+|@_all`)

// readContent reads a message of any type. Text and rich text become plain text that keeps
// the structure as Markdown: links keep their URLs, other people's mentions become @Name
// and the bot's own is dropped (pass no botOpenID to keep it). An image inside rich text
// leaves [image 1] where it stood.
func readContent(m Message, botOpenID string) (c content) {
	names := map[string]string{"@_all": "@all"}
	for _, mention := range m.Mentions {
		if mention.OpenID == botOpenID && botOpenID != "" {
			c.MentionedBot = true
			names[mention.Key] = ""
		} else {
			c.MentionsOthers = true
			names[mention.Key] = "@" + mention.Name
		}
	}
	counts := map[string]int{}
	carry := func(key, word, name string, image bool) string {
		name = strings.Join(strings.Fields(name), " ") // a name is one line
		f := attachment{Key: key, Image: image, Name: name, Word: word}
		if name == "" {
			counts[word]++
			f.N = counts[word]
		}
		c.Files = append(c.Files, f)
		return "[" + f.label(true) + "]"
	}
	var body struct {
		Text     string `json:"text"`
		ImageKey string `json:"image_key"`
		FileKey  string `json:"file_key"`
		FileName string `json:"file_name"`
		Title    string `json:"title"`
		Content  [][]struct {
			Tag       string   `json:"tag"`
			Text      string   `json:"text"`
			Href      string   `json:"href"`
			UserID    string   `json:"user_id"`
			Language  string   `json:"language"`
			ImageKey  string   `json:"image_key"`
			FileKey   string   `json:"file_key"`
			EmojiType string   `json:"emoji_type"`
			Style     []string `json:"style"`
		} `json:"content"`
	}
	var raw string
	switch m.Kind {
	case "text":
		_ = json.Unmarshal([]byte(m.Content), &body)
		raw = body.Text
	case "post":
		_ = json.Unmarshal([]byte(m.Content), &body)
		var lines []string
		if body.Title != "" {
			lines = append(lines, "# "+body.Title)
		}
		for _, paragraph := range body.Content {
			var line strings.Builder
			for _, el := range paragraph {
				text := el.Text
				for _, style := range el.Style {
					if mark := map[string]string{"bold": "**", "italic": "*", "lineThrough": "~~"}[style]; mark != "" && text != "" {
						text = mark + text + mark
					}
				}
				switch el.Tag {
				case "at":
					line.WriteString(el.UserID)
				case "a":
					if el.Text == "" || el.Text == el.Href {
						line.WriteString(el.Href)
					} else {
						line.WriteString("[" + text + "](" + el.Href + ")")
					}
				case "img":
					line.WriteString(carry(el.ImageKey, "image", "", true))
				case "media":
					line.WriteString(carry(el.FileKey, "video", "", false))
				case "emotion":
					line.WriteString(":" + el.EmojiType + ":")
				case "hr":
					line.WriteString("---")
				case "code_block":
					line.WriteString("```" + strings.ToLower(el.Language) + "\n" + el.Text + "\n```")
				default:
					if text == "" {
						text = "[" + el.Tag + "]" // an element this version does not know
					}
					line.WriteString(text)
				}
			}
			lines = append(lines, line.String())
		}
		raw = strings.Join(lines, "\n")
	case "image":
		_ = json.Unmarshal([]byte(m.Content), &body)
		carry(body.ImageKey, "image", "", true)
	case "file", "media", "audio":
		_ = json.Unmarshal([]byte(m.Content), &body)
		carry(body.FileKey, map[string]string{"file": "file", "media": "video", "audio": "audio"}[m.Kind], body.FileName, false)
	default:
		c.Refused = m.Kind
	}
	c.Text = strings.TrimSpace(mentionKey.ReplaceAllStringFunc(raw, func(key string) string {
		if key == "@_all" {
			c.MentionsAll = true
		}
		return names[key]
	}))
	return c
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
