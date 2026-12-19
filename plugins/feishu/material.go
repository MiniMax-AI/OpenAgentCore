package feishu

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
)

// What a message carries besides text, and the message it replies to, on their way to the
// Agent. An image or a file becomes a file of the session, which the Agent opens in its
// sandbox with its own tools; an image is also shown to a model that reads images. What
// cannot be passed on is said to the Agent and to the person, each in the same message.

const (
	// The most the server takes as a file.
	maxFileBytes = 32 << 20
	// How much is shown to the model directly, for one image and for one message: the user
	// message has to fit the server's request limit, and the model is sent it again with
	// every later step of the session.
	maxImageBytes  = 5 << 20
	maxImagesBytes = 8 << 20

	uploadsDir = "/mnt/session/uploads/"
)

// The image types a model is shown, and the extension a file gets that came without a name.
var (
	shownImages = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}
	extensions  = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp", "image/bmp": ".bmp", "application/ogg": ".ogg", "video/mp4": ".mp4"}
	wordsZh     = map[string]string{"image": "图片", "file": "文件", "video": "视频", "audio": "语音"}
)

// label is what the Agent (in English) and the person are told an attachment is.
func (f attachment) label(english bool) string {
	switch {
	case f.Name != "":
		return f.Name
	case english:
		return fmt.Sprintf("%s %d", f.Word, f.N)
	}
	return fmt.Sprintf("%s %d", wordsZh[f.Word], f.N)
}

// safeName makes a name Feishu gave into one path segment: letters and digits of any script,
// dots, dashes and underscores stay, everything else becomes an underscore.
func safeName(name string) string {
	name = strings.TrimLeft(strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, name), ".")
	if r := []rune(name); len(r) > 100 {
		name = string(r[len(r)-100:]) // the end has the extension
	}
	if name == "" {
		return "file"
	}
	return name
}

func size(n int) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d bytes", n)
	case n < 1<<20:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

// thrice makes a call to Feishu up to three times while Feishu does not answer.
func (s *Service) thrice(ctx context.Context, call func() error) (err error) {
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(s.cardEvery):
			}
		}
		if err = call(); err == nil || errors.Is(err, ErrRefused) {
			break
		}
	}
	return err
}

// missed is something that could not be passed on and why: for the person in their
// language, for the Agent in English.
type missed struct{ what, whatEn, whyZh, whyEn string }

// composer builds the user message one Feishu message becomes.
type composer struct {
	s       *Service
	ctx     context.Context
	rt      *runtime
	session string

	info           *sessionInfo     // read once, when the message turns out to carry something
	sandbox, reads *bool            // asked once: is a sandbox online, does the model read images
	shown          int              // bytes of images shown to the model
	images         []map[string]any // the image blocks
	missed         []missed
}

func (c *composer) miss(what, whatEn, whyZh, whyEn string) {
	c.missed = append(c.missed, missed{what, whatEn, whyZh, whyEn})
}

// ask answers a yes-or-no question about the installation once per message.
func (c *composer) ask(answer **bool, question func() (bool, error)) (bool, error) {
	if *answer == nil {
		yes, err := question()
		if err != nil {
			return false, err
		}
		*answer = &yes
	}
	return **answer, nil
}

// carry hands the Agent what a message carries and returns a line about each thing handed
// over. quoted says the message is the one being replied to.
func (c *composer) carry(messageID string, files []attachment, quoted bool) (lines []string, err error) {
	for _, f := range files {
		what, whatEn := f.label(c.rt.english), f.label(true)
		if quoted {
			what, whatEn = pick(c.rt.english, "被回复消息里的 "+what, what+" of the message replied to"), whatEn+" of the message replied to"
		}
		// The server is asked first: while it is away, nothing is downloaded.
		if c.info == nil {
			info, err := c.s.oac.session(c.ctx, c.rt.group, c.session)
			if err != nil {
				return nil, err
			}
			c.info = &info
		}
		online, err := c.ask(&c.sandbox, func() (bool, error) { return c.s.oac.sandboxOnline(c.ctx, c.rt.group) })
		if err != nil {
			return nil, err
		}
		var data []byte
		select {
		case c.s.downloads <- struct{}{}:
		case <-c.ctx.Done():
			return nil, c.ctx.Err()
		}
		err = c.s.thrice(c.ctx, func() (err error) {
			data, err = c.rt.ops.Resource(c.ctx, messageID, f.Key, map[bool]string{true: "image", false: "file"}[f.Image])
			return err
		})
		<-c.s.downloads
		switch detail := strings.TrimPrefix(fmt.Sprint(err), ErrRefused.Error()+": "); {
		case c.ctx.Err() != nil:
			return nil, c.ctx.Err()
		case errors.Is(err, ErrTooLarge):
			c.miss(what, whatEn, "不小于 100 MB，飞书不允许机器人下载", "it is 100 MB or more, which Feishu does not let a bot download")
		case errors.Is(err, ErrNoPermission):
			c.miss(what, whatEn, "机器人的飞书应用没有读取消息的权限（im:message:readonly），请在飞书开放平台为应用开通", "the bot's Feishu app lacks the permission to read messages (im:message:readonly)")
		case errors.Is(err, ErrRefused):
			c.miss(what, whatEn, "飞书拒绝提供（"+detail+"）", "Feishu refused it ("+detail+")")
		case err != nil:
			c.miss(what, whatEn, "下载失败（"+detail+"）", "the download failed ("+detail+")")
		case len(data) > maxFileBytes:
			c.miss(what, whatEn, "大小为 "+size(len(data))+"，超过了 32 MB 的上限", "it is "+size(len(data))+", and a file of a session may be 32 MB at most")
		}
		if err != nil || len(data) > maxFileBytes {
			continue
		}

		kind, _, _ := strings.Cut(http.DetectContentType(data), ";")
		name, about := safeName(f.Name), size(len(data))
		if f.Name == "" {
			name, about = fmt.Sprintf("%s-%d%s", f.Word, f.N, extensions[kind]), kind+", "+about
		}
		path := uploadsDir + safeName(messageID) + "/" + name
		whyZh, whyEn := "此安装没有正在运行的沙箱，Agent 打不开文件", "this installation has no sandbox running for the Agent to open files in"
		if online && !c.info.Attached[path] {
			// A server that answers but does not keep the file has said no, whatever the
			// status: asking again would download the file again each time.
			id, err := c.s.oac.upload(c.ctx, c.rt.group, c.session, name, data)
			if ae := new(apiError); errors.As(err, &ae) {
				whyZh, whyEn = "服务端没有接收（"+ae.Message+"）", "the server did not take it ("+ae.Message+")"
			} else if err != nil {
				return nil, err
			} else if err := c.s.oac.attach(c.ctx, c.rt.group, c.session, id, path); err != nil {
				_ = c.s.oac.deleteFile(c.ctx, c.rt.group, id)
				return nil, err
			} else {
				c.info.Attached[path] = true
			}
		}
		shown := false
		if f.Image && shownImages[kind] && len(data) <= maxImageBytes && c.shown+len(data) <= maxImagesBytes {
			if shown, err = c.ask(&c.reads, func() (bool, error) { return c.s.oac.readsImages(c.ctx, c.rt.group, c.info.Model) }); err != nil {
				return nil, err
			}
		}
		if shown {
			c.shown += len(data)
			block := map[string]any{"type": "image", "source": map[string]string{"type": "base64", "media_type": kind, "data": base64.StdEncoding.EncodeToString(data)}}
			// The image is that file of the session: an engine that keeps images as files
			// keeps this one there, not a copy.
			if c.info.Attached[path] {
				block["mount_path"] = path
			}
			c.images = append(c.images, block)
		}
		switch line := fmt.Sprintf("- %s (%s): ", f.label(true), about); {
		case c.info.Attached[path] && shown:
			lines = append(lines, line+path+", also attached here as an image")
		case c.info.Attached[path]:
			lines = append(lines, line+path)
		case shown:
			lines = append(lines, line+"attached here as an image. It is not saved as a file: "+whyEn)
		default:
			c.miss(what, whatEn, whyZh, whyEn)
		}
	}
	return lines, nil
}

// quote is the message another one replies to, as the Agent is told it: its text and what
// it carries, before the person's own words. Only the message replied to is read, not what
// that one replies to. A message the session already has is named, not repeated.
func (c *composer) quote(conv *conversation, parentID string, fresh bool) (lines []string, err error) {
	if parentID == "" {
		return nil, nil
	}
	// The parent as the plugin knows it: a message it passed on, or the card of one.
	var of, card, session string
	err = c.s.db.QueryRowContext(c.ctx, `SELECT message_id, card_id, session_id FROM plugin_feishu_messages
		WHERE bot_id = ? AND (message_id = ? OR card_id = ?) AND start_seq > 0 LIMIT 1`, conv.BotID, parentID, parentID).Scan(&of, &card, &session)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	switch known := err == nil; {
	// In a topic every message replies to the first one: it says nothing about this
	// message. When the first one is someone else's, the session is told it once, at its start.
	case conv.ChatType != "p2p" && parentID == conv.Topic && (known || !fresh):
		return nil, nil
	case known && session == c.session && card == parentID:
		return []string{"It replies to your answer to message " + of + "."}, nil
	case known && session == c.session:
		return []string{"It replies to message " + parentID + ", which is above in this conversation."}, nil
	}

	what, whatEn := pick(c.rt.english, "被回复的消息", "the message replied to"), "the message replied to"
	var parent Message
	err = c.s.thrice(c.ctx, func() (err error) {
		parent, err = c.rt.ops.Fetch(c.ctx, parentID)
		return err
	})
	q := readContent(parent, "")
	switch detail := strings.TrimPrefix(fmt.Sprint(err), ErrRefused.Error()+": "); {
	case c.ctx.Err() != nil:
		return nil, c.ctx.Err()
	case errors.Is(err, ErrNoPermission):
		c.miss(what, whatEn, "机器人的飞书应用没有读取消息的权限（im:message:readonly，群消息还需要 im:message.group_msg），请在飞书开放平台为应用开通", "the bot's Feishu app lacks the permission to read messages (im:message:readonly, and im:message.group_msg for a group)")
	case errors.Is(err, ErrRefused):
		c.miss(what, whatEn, "飞书拒绝提供（"+detail+"）", "Feishu refused it ("+detail+")")
	case err != nil:
		c.miss(what, whatEn, "读取失败（"+detail+"）", "it could not be read ("+detail+")")
	case q.Refused != "":
		c.miss(what, whatEn, "暂不支持转交 "+q.Refused+" 类型的消息", "messages of the type "+q.Refused+" are not passed on")
	}
	if err != nil || q.Refused != "" {
		return nil, nil
	}

	head := "It replies to message " + parentID
	if parent.SenderID != "" {
		head += " from " + parent.SenderID
	}
	if parent.ParentID != "" {
		head += ", itself a reply to an earlier message that is not included"
	}
	if text := []rune(q.Text); len(text) > maxMessageChars {
		q.Text = string(text[:maxMessageChars])
		c.miss(what, whatEn, fmt.Sprintf("超过 %d 个字符，后面的部分没有转交", maxMessageChars), fmt.Sprintf("it is longer than %d characters; what follows them is cut", maxMessageChars))
	}
	if q.Text == "" {
		lines = []string{head + "."}
	} else {
		lines = []string{head + ", which says:", "> " + strings.ReplaceAll(q.Text, "\n", "\n> ")}
	}
	carried, err := c.carry(parentID, q.Files, true)
	if len(carried) > 0 {
		lines = append(append(lines, "The message replied to carries:"), carried...)
	}
	return lines, err
}

// outbound is the user message a Feishu message has become, for one session.
type outbound struct {
	session string
	blocks  []map[string]any // the text, then the images shown to the model
	note    string           // what could not be passed on, for the person; "" when all of it was
}

// compose turns a stored message into the user message the Agent gets. fresh means the
// session was created for this message. An error means the server did not answer or the
// session is gone; nothing has been posted then.
//
// The result is kept until the message is posted (see posted): posting may have to be
// tried many times, and composing again would download everything from Feishu again.
func (s *Service) compose(ctx context.Context, rt *runtime, conv *conversation, m *message, in stored, fresh bool) (*outbound, error) {
	s.mu.Lock()
	out := s.composed[m.ID]
	s.mu.Unlock()
	if out != nil && out.session == conv.SessionID {
		return out, nil
	}
	c := &composer{s: s, ctx: ctx, rt: rt, session: conv.SessionID}
	text := []string{sourceLine(conv, m)}
	quoted, err := c.quote(conv, in.ParentID, fresh)
	if err != nil {
		return nil, err
	}
	text = append(text, quoted...)
	own := readContent(Message{Kind: in.Kind, Content: in.Content, Mentions: in.Mentions}, rt.botOpenID())
	if own.Refused != "" {
		c.miss(pick(rt.english, "这条消息", "this message"), "this message", "暂不支持转交 "+own.Refused+" 类型的消息", "messages of the type "+own.Refused+" are not passed on")
	}
	if own.Text != "" {
		if len(quoted) > 1 {
			text = append(text, "The reply itself:")
		}
		text = append(text, own.Text)
	}
	carried, err := c.carry(m.MessageID, own.Files, false)
	if err != nil {
		return nil, err
	}
	if len(carried) > 0 {
		text = append(append(text, "This message carries:"), carried...)
	}
	out = &outbound{session: conv.SessionID}
	if len(c.missed) > 0 {
		text = append(text, "Not passed on to you:")
		out.note = pick(rt.english, "以下内容没有转交给 Agent：", "Not passed on to the Agent:")
		for _, miss := range c.missed {
			text = append(text, "- "+miss.whatEn+": "+miss.whyEn)
			out.note += "\n· " + miss.what + pick(rt.english, "："+miss.whyZh, ": "+miss.whyEn)
		}
	}
	out.blocks = append([]map[string]any{textBlock(strings.Join(text, "\n"))}, c.images...)
	s.mu.Lock()
	s.composed[m.ID] = out
	s.mu.Unlock()
	return out, nil
}

// posted forgets what compose kept for a message: it is in the session, or never will be.
func (s *Service) posted(m *message) {
	s.mu.Lock()
	delete(s.composed, m.ID)
	s.mu.Unlock()
}
