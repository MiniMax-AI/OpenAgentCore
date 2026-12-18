package feishu

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// A card that could not be sent within Feishu's de-duplication window is given up: after
// it, sending again could put a second card in the chat.
const cardSendWindow = time.Hour

// sweep looks again at every conversation with unfinished messages. It is what resumes work
// after a restart and retries what failed for a while: Feishu or the server not answering.
func (s *Service) sweep() {
	rows, err := s.db.QueryContext(s.ctx, "SELECT DISTINCT conversation_id FROM plugin_feishu_messages WHERE state IN ('new', 'queued', 'posting', 'running', 'notifying')")
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			s.spawn(func() { s.advance(id, false) })
		}
	}
}

// advance moves a conversation's unfinished messages forward, in the order they arrived:
// answers a command, gives a message its card, posts it to the session, and follows it. It is
// safe to call at any time and any number of times; wait says whether to queue behind a call
// already at work on the conversation.
func (s *Service) advance(convID int64, wait bool) {
	s.mu.Lock()
	lock := s.convLocks[convID]
	if lock == nil {
		lock = &sync.Mutex{}
		s.convLocks[convID] = lock
	}
	s.mu.Unlock()
	if wait {
		lock.Lock()
	} else if !lock.TryLock() {
		return
	}
	defer lock.Unlock()

	ctx := s.ctx
	conv, err := s.getConversation(ctx, "id = ?", convID)
	if err != nil || conv == nil {
		return
	}
	rt := s.runtime(conv.BotID)
	if rt == nil {
		return // the bot is off; its messages wait
	}
	b, err := s.getBot(ctx, conv.BotID)
	if err != nil || b == nil {
		return
	}
	open, err := s.openMessages(ctx, convID)
	if err != nil {
		return
	}
	stop, err := s.lastStop(ctx, convID)
	if err != nil {
		return
	}
	var running int64 // the latest message that is running
	for i := range open {
		m := &open[i]
		m.Notify = b.Notify && b.Groups && conv.ChatType == "group"
		if m.State == stateNew {
			if err := s.accept(ctx, rt, conv, m); err != nil {
				s.retryLater(rt, m, "answered", err)
				return // keep the order; the sweep tries again
			}
			if m.Kind == kindCommand && m.Body == "/stop" {
				stop = m.ID
			}
		}
		switch m.State {
		case stateQueued, statePosting:
			// A message after a /stop waits for the turn it stops to end. Posted sooner, it
			// could be taken into that turn and stopped with it.
			if running != 0 && running < stop && stop < m.ID {
				continue
			}
			if err := s.startTurn(ctx, rt, b, conv, m); err != nil {
				s.retryLater(rt, m, "started", err)
				return
			}
		case stateRunning:
			s.follow(rt, conv, *m)
			running = m.ID
		}
		// A previous card may still be settling its outcome, e.g. a merged turn.
		if m.State == stateNotice && (running == 0 || m.StartSeq == 0) {
			if err := s.notifyTopic(rt.ctx, rt, conv, m); err != nil {
				s.retryLater(rt, m, "notified", err)
			}
		}
	}
}

func (s *Service) retryLater(rt *runtime, m *message, what string, err error) {
	if s.ctx.Err() == nil {
		log.Printf("feishu: bot %s: message %s is not %s yet, will try again: %v", rt.id, m.MessageID, what, err)
	}
}

// replyTo is the message a card answers: in a private chat the message itself, in a group
// the topic's first message, so every card lands in the topic.
func replyTo(conv *conversation, m *message) (string, bool) {
	if conv.ChatType == "p2p" {
		return m.MessageID, false
	}
	return conv.Topic, true
}

// accept gives a new message its first answer. A command is carried out here, at once, even
// while a turn is running; an ordinary message gets its card and is then posted.
func (s *Service) accept(ctx context.Context, rt *runtime, conv *conversation, m *message) error {
	target, inThread := replyTo(conv, m)
	timing := cardTiming{received: m.CreatedAt}
	initial := view{Preparing: conv.SessionID == "", Metrics: timing.footer(rt.english, time.Now(), "")}
	card := turnCard(rt.english, cardRunning, initial, "")
	outcome := ""
	switch {
	case time.Since(time.UnixMilli(m.CreatedAt)) > cardSendWindow:
		_, err := s.setMessage(ctx, m, stateDone, cardDropped, stateNew)
		return err
	case m.Kind == kindUnsupported:
		outcome = "refused"
		card = noteCard(pick(rt.english, "这条消息太长了，请缩短后再发。", "This message is too long. Please send a shorter one."))
	case m.Kind == kindCommand:
		text, err := s.runCommand(ctx, rt, conv, m)
		if err != nil {
			return err
		}
		outcome, card = "command", noteCard(text)
	}
	// The uuid makes a retry after a lost answer return the card already sent. It is made
	// from Feishu's own message ID, so it means the same message whatever database this is.
	id, threadID, err := rt.ops.ReplyCard(ctx, target, inThread, card, cardUUID(m.MessageID))
	if errors.Is(err, ErrRefused) {
		// Nothing can be shown for this message, e.g. it was recalled: it is not run either.
		log.Printf("feishu: bot %s: message %s cannot be answered: %v", rt.id, m.MessageID, err)
		_, err = s.setMessage(ctx, m, stateDone, cardDropped, stateNew)
		return err
	} else if err != nil {
		return err
	}
	m.CardID = id
	// A mention outside a topic gets its thread ID only when we reply.
	if inThread && threadID != "" {
		m.ThreadID = threadID
	}
	next := stateQueued
	if outcome != "" {
		next = stateDone
	}
	_, err = s.setMessage(ctx, m, next, outcome, stateNew)
	return err
}

func cardUUID(of string) string { return fmt.Sprintf("oac-%x", sha256.Sum256([]byte(of)))[:40] }

// runCommand carries out /clear, /stop or /help and returns the answer.
func (s *Service) runCommand(ctx context.Context, rt *runtime, conv *conversation, m *message) (string, error) {
	if m.Body == "/help" {
		return pick(rt.english,
			"直接发消息即可对话。\n/clear 清空上下文，下一条消息开始新对话\n/stop 停止正在执行的任务\n/help 显示这段说明",
			"Send a message to talk to the Agent.\n/clear forgets the context; your next message starts a new conversation\n/stop stops the task that is running\n/help shows this text"), nil
	}
	// Every message before the command has been posted: the session they went to is
	// interrupted, once. The followers close their cards when the session stops.
	open, err := s.openMessages(ctx, conv.ID)
	if err != nil {
		return "", err
	}
	stopped := map[string]bool{}
	for _, prev := range open {
		if prev.ID < m.ID && prev.State != stateNotice && prev.SessionID != "" && !stopped[prev.SessionID] {
			if err := s.oac.interrupt(ctx, rt.group, prev.SessionID); err != nil && refused(err) == nil {
				return "", err
			}
			stopped[prev.SessionID] = true
		}
	}
	if m.Body == "/stop" {
		if len(stopped) == 0 {
			return pick(rt.english, "现在没有正在执行的任务。", "Nothing is running right now."), nil
		}
		return pick(rt.english, "已停止。", "Stopped."), nil
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE plugin_feishu_conversations SET session_id = '' WHERE id = ?", conv.ID); err != nil {
		return "", err
	}
	conv.SessionID = ""
	if conv.ChatType == "p2p" {
		return pick(rt.english, "已清空上下文，下一条消息开始新对话。", "Context cleared. Your next message starts a new conversation."), nil
	}
	return pick(rt.english, "已清空这个话题的上下文，接着在这里发消息即可开始新对话。", "Context cleared for this topic. Your next message here starts a new conversation."), nil
}

// sourceLine tells the Agent where a message came from. It is also how the plugin knows a
// message in the session as one from the chat (sourceHead), and its message ID how a message
// already posted is recognised after a lost answer (postedMarker).
//
// It is a plain sentence on purpose. A bracketed line of key=value pairs reads to a model
// like the context some other product injects, and one model then answered as that product.
func sourceLine(conv *conversation, m *message) string {
	where := "a Feishu private chat"
	if conv.ChatType != "p2p" {
		where = "a topic of a Feishu group"
	}
	line := fmt.Sprintf(sourceHead+"%s %s from %s). Ask follow-up questions in plain text with 'Input needed' on its own first line. Do not call ask_user. Your final reply is delivered there automatically.", where, postedMarker(m), m.SenderID)
	if m.Notify {
		line += " The plugin mentions people for you. Do not tag anyone or send a separate reminder. Use 'Input needed' for confirmation requests too."
	}
	return line
}

const sourceHead = "This message was sent to you in "

func postedMarker(m *message) string { return "(message " + m.MessageID + "," }

// startTurn posts a queued message to the conversation's session, creating the session when
// the conversation has none, and starts following it. An error means: try again later.
// A refusal by the server is final and goes on the card.
func (s *Service) startTurn(ctx context.Context, rt *runtime, b *bot, conv *conversation, m *message) error {
	fail := func(ae *apiError) error {
		s.posted(m)
		reason := pick(rt.english,
			"OAC 无法处理这条消息（HTTP %d），请检查 Agent 和环境配置。",
			"OAC could not accept the message (HTTP %d). Check the agent and environment.")
		m.SessionID = conv.SessionID
		card := turnCard(rt.english, cardFailed, view{}, fmt.Sprintf(reason, ae.Status))
		err := s.thrice(ctx, func() error { return rt.ops.UpdateCard(ctx, m.CardID, card) })
		return s.finishCard(ctx, m, cardFailed, err == nil)
	}
	// A message found in "posting" was being posted when the plugin stopped: it may be in
	// the session already.
	if m.State == statePosting {
		seq, err := s.oac.findPosted(ctx, rt.group, m.SessionID, postedMarker(m))
		if err != nil && refused(err) == nil {
			return err
		}
		m.StartSeq = seq
	}
	in := m.input()
	for attempt := 0; m.StartSeq == 0; attempt++ {
		fresh := conv.SessionID == ""
		if fresh {
			// The session is named after the message's first line, or after what it carries.
			own := readContent(Message{Kind: in.Kind, Content: in.Content, Mentions: in.Mentions}, rt.botOpenID())
			title := []rune(strings.SplitN(own.Text, "\n", 2)[0])
			if len(title) == 0 && len(own.Files) > 0 {
				title = []rune(own.Files[0].label(rt.english))
			}
			id, err := s.oac.createSession(ctx, rt.group, b.AgentID, b.EnvironmentID, string(title[:min(len(title), 60)]), conv.ChatType)
			if ae := refused(err); ae != nil {
				return fail(ae)
			} else if err != nil {
				return err
			}
			if _, err := s.db.ExecContext(ctx, "UPDATE plugin_feishu_conversations SET session_id = ? WHERE id = ?", id, conv.ID); err != nil {
				return err
			}
			conv.SessionID = id
		}
		// What the message carries is fetched and attached before the message is posted. All
		// of it can be done again, as after a restart: a file the session has is not
		// attached twice, and the note has one uuid.
		out, err := s.compose(ctx, rt, conv, m, in, fresh)
		if err == nil && out.note != "" {
			target, inThread := replyTo(conv, m)
			if _, _, err = rt.ops.ReplyCard(ctx, target, inThread, plainNote(out.note), cardUUID(m.MessageID+" note")); errors.Is(err, ErrRefused) {
				err = nil
			}
		}
		var seq int64
		if err == nil {
			from := m.State
			m.SessionID = conv.SessionID
			if ok, err := s.setMessage(ctx, m, statePosting, "", from); err != nil || !ok && from != statePosting {
				return err // no longer waiting: taken or dropped elsewhere
			}
			seq, err = s.oac.postMessage(ctx, rt.group, m.SessionID, out.blocks)
		}
		ae := refused(err)
		switch {
		case err == nil:
			m.StartSeq = seq
		case ae == nil:
			return err
		case attempt == 0 && (ae.Status == http.StatusNotFound || strings.Contains(ae.Message, "archived")):
			// The session was deleted or archived on the server: the conversation goes on
			// in a new one.
			conv.SessionID = ""
		default:
			return fail(ae)
		}
	}
	s.posted(m)
	if _, err := s.setMessage(ctx, m, stateRunning, "", statePosting); err != nil {
		return err
	}
	s.follow(rt, conv, *m)
	return nil
}

// follow keeps a posted message's card current with the turn that takes it in, until that
// turn ends or a later message joins it; the later message's card then goes on with the turn,
// so a turn's answer is on one card. One goroutine per message; calling it again for the same
// message does nothing. All it needs is in the message's row, so a message found running
// after a restart is followed the same way.
func (s *Service) follow(rt *runtime, conv *conversation, m message) {
	s.mu.Lock()
	if s.following[m.ID] != nil {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(rt.ctx)
	s.following[m.ID] = cancel
	s.mu.Unlock()

	s.spawn(func() {
		finished := s.followTurn(ctx, rt, &m)
		cancel()
		s.mu.Lock()
		delete(s.following, m.ID)
		s.mu.Unlock()
		if finished {
			s.advance(conv.ID, true)
		}
	})
}

func (s *Service) followTurn(ctx context.Context, rt *runtime, m *message) (finished bool) {
	events := make(chan sessionEvent, 64)
	gone := make(chan error, 1)
	go func() {
		gone <- s.oac.stream(ctx, rt.group, m.SessionID, m.StartSeq, func(ev sessionEvent) {
			select {
			case events <- ev:
			case <-ctx.Done():
			}
		})
	}()
	tick := time.NewTicker(s.cardEvery)
	defer tick.Stop()
	var v view
	timing := cardTiming{received: m.CreatedAt}
	// The session's log shows a message where the Agent takes it in, which may be in the
	// middle of a turn or after it. What comes before is not this message's turn.
	taken, dirty, shown := false, false, ""
	engineRemoved := false
	finish := func(status, reason string) bool {
		card, plain := turnCard(rt.english, status, v, reason), plainCard(rt.english, status, v, reason)
		// Feishu can display a question before acknowledging the update. Remember
		// the first attempt across restarts so a reply in between still counts.
		if _, question := questionBody(v.answer()); m.Notify && status == cardCompleted && question {
			status = outcomeQuestion
			if m.QuestionAt == 0 {
				m.QuestionAt = now()
				if ok, err := s.setMessage(ctx, m, stateRunning, "", stateRunning); err != nil || !ok {
					return false
				}
			}
		}
		// The final card matters most. Feishu not answering is waited out: the turn stays
		// open and the sweep comes back to it. A card Feishu refuses is sent once more as
		// plain text, so that what it cannot draw does not leave the person with "working";
		// if that is refused too, the card itself is gone and the turn is closed without it.
		for attempt := 0; ; attempt++ {
			err := rt.ops.UpdateCard(ctx, m.CardID, card)
			if errors.Is(err, ErrRefused) && card != plain {
				log.Printf("feishu: bot %s: the final card of message %s was refused, sending it as plain text: %v", rt.id, m.MessageID, err)
				card = plain
				continue
			}
			if err == nil || errors.Is(err, ErrRefused) {
				return s.finishCard(ctx, m, status, err == nil) == nil
			}
			if attempt == 4 {
				log.Printf("feishu: bot %s: the final card of message %s is not updated yet, will try again: %v", rt.id, m.MessageID, err)
				return false
			}
			select {
			case <-ctx.Done():
				return false
			case <-time.After(s.cardEvery):
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			return false
		case err := <-gone:
			if ctx.Err() != nil {
				return false
			}
			log.Printf("feishu: bot %s: session %s can no longer be read: %v", rt.id, m.SessionID, err)
			reason := pick(rt.english, "暂时无法读取会话，请在 OAC 中查看详情。", "The session could not be read. Check it in OAC.")
			if ae := refused(err); ae != nil && ae.Status == http.StatusNotFound {
				reason = pick(rt.english, "这个对话在服务端已经不存在了，再发一条消息会开始新的对话。", "The conversation no longer exists on the server. Send another message to start a new one.")
			}
			return finish(cardFailed, reason)
		case ev := <-events:
			switch {
			case ev.Type == streamStart:
				v, taken, dirty = view{}, false, false
				timing.taken, timing.spans = 0, nil
				timing.live.observe(ev)
				continue
			case ev.Type == "user.message" && seqOf(ev.ID) == m.StartSeq:
				taken, dirty = true, true
				timing.taken = ev.At.UnixMilli()
				v.apply(ev)
				continue
			case !taken:
				continue
			case ev.Type == "user.message" && strings.Contains(ev.text(), sourceHead):
				// A later message from the chat joined the turn: the turn goes on, and ends,
				// on its card.
				return finish(cardMerged, "")
			}
			// After a failed trace read, the next draft fragment can request a fresh sample.
			if timing.live.observe(ev) || timing.spans == nil {
				dirty = true
			}
			if ev.PreviewBytes > 0 {
				continue
			}
			v.apply(ev)
			if m.Notify && ev.Type == "agent.message" {
				v.Text = strings.TrimSpace(cardMention.ReplaceAllString(v.Text, "$1$2"))
				v.Text = atStart.ReplaceAllString(v.Text, "&lt;at$1")
			}
			dirty = true
			if ev.Type == "session.error" && ev.Error != nil && ev.Error.Type == contracts.SessionErrorHarnessNotInstalled {
				engineRemoved = true
			}
			if ev.Type != "session.status_idle" || ev.StopReason == nil {
				continue
			}
			if !ev.At.IsZero() {
				timing.idleID = ev.ID
				timing.spans = s.oac.timingSpans(ctx, rt.group, m.SessionID, 1200*time.Millisecond)
				v.Metrics = timing.footer(rt.english, ev.At, ev.StopReason.Type)
			}
			switch stop := ev.StopReason.Type; stop {
			case "end_turn":
				return finish(cardCompleted, "")
			case "interrupted":
				return finish(cardStopped, "")
			case "requires_action":
				return finish(cardWaiting, waitingReason(rt.english, v, ev.StopReason.EventIDs))
			default:
				if engineRemoved {
					return finish(cardStartOver, engineRemovedReason(rt.english))
				}
				return finish(cardFailed, failureReason(rt.english, stop))
			}
		case <-tick.C:
			if dirty {
				timing.spans = s.oac.timingSpans(ctx, rt.group, m.SessionID, 400*time.Millisecond)
				dirty = false
			}
			running := v
			running.Metrics = timing.footer(rt.english, time.Now(), "")
			if card := turnCard(rt.english, cardRunning, running, ""); card != shown && rt.ops.UpdateCard(ctx, m.CardID, card) == nil {
				shown = card
			}
		}
	}
}
