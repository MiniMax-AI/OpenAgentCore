package feishu

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// A reply to this card continues the same task. An ordinary completion ends it.
const outcomeQuestion = "input_needed"

var (
	// Legacy agent prompts can still put a mention in the card. In notification
	// mode only send mentions built from the actual senders, never from its text.
	// Preserve code examples as text, including examples of mention markup.
	cardMention = regexp.MustCompile("(?is)(```.*?```|`[^`\\n]*`)|" + `<at\s+(?:id|user_id|email)\s*=[^<>]*>([^<]*)</at>`)
	atStart     = regexp.MustCompile(`(?i)<at(\s+(?:id|user_id|email)\s*=)`)
	openID      = regexp.MustCompile(`^ou_[A-Za-z0-9_-]+$`)
)

// The visible result may be a refusal before the turn even started. Only
// questions the chat can answer carry the requester into the next turn.
func (s *Service) finishCard(ctx context.Context, m *message, status string, shown bool) error {
	next := stateDone
	if shown && m.Notify && (status == cardCompleted || status == outcomeQuestion || status == cardWaiting || status == cardFailed) {
		next = stateNotice
	} else if status == outcomeQuestion {
		status = cardCompleted
	}
	_, err := s.setMessage(ctx, m, next, status, m.State)
	return err
}

type responder struct {
	id string
	at int64
}

// The same card exists while work is in progress. Even direct replies must
// follow the first attempt to show the question, which may precede its ack.
// For a merged turn (newest first) only direct replies and the opener count.
func (q *message) responders(topic string, turn []*message) []responder {
	var people []responder
	for i, msg := range turn {
		in := msg.input()
		if in.SentAt < q.QuestionAt {
			continue
		}
		if parent := in.ParentID; parent != "" && parent != topic {
			if parent != q.CardID && parent != q.NoticeID {
				continue
			}
		} else if i != len(turn)-1 {
			continue
		}
		people = append(people, responder{msg.SenderID, in.SentAt})
	}
	return people
}

var errPendingMention = errors.New("waiting for the question's mention ID")

// Walk back over messages taken into the same turn and replies to questions.
func (s *Service) topicMentions(ctx context.Context, conv *conversation, m *message) (string, error) {
	turn := []*message{m}
	var rejectedAt int64
	var replies []responder
	for before := m.ID; ; {
		var prev message
		err := s.db.QueryRowContext(ctx, `SELECT id, sender_id, state, outcome, created_at, question_at, start_seq, card_id, notice_id, kind, body
			FROM plugin_feishu_messages WHERE conversation_id = ? AND session_id = ? AND id < ?
			AND (start_seq > 0 OR (? AND outcome = ?)) ORDER BY id DESC LIMIT 1`,
			conv.ID, m.SessionID, before, rejectedAt == 0, cardFailed).
			Scan(&before, &prev.SenderID, &prev.State, &prev.Outcome, &prev.CreatedAt, &prev.QuestionAt, &prev.StartSeq, &prev.CardID, &prev.NoticeID, &prev.Kind, &prev.Body)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return "", err
		}
		// A rejected submission can close a visible question, but never joins a turn.
		if prev.StartSeq == 0 {
			rejectedAt = prev.input().SentAt
			continue
		}
		if prev.Outcome == outcomeQuestion && rejectedAt < prev.QuestionAt {
			// A reply can name the mention before Feishu has returned its ID.
			if prev.State == stateNotice {
				return "", errPendingMention
			}
			people := prev.responders(conv.Topic, turn)
			if len(people) == 0 {
				break
			}
			replies = append(replies, people...)
			turn = turn[:0]
		} else if prev.Outcome != cardMerged || turn[0].StartSeq == 0 {
			break
		}
		turn = append(turn, &prev)
		rejectedAt = 0
	}
	// The latest other person who answered a question stays on the task until
	// completion, even when the requester answers a later question themselves.
	tag := func(id string) string { return fmt.Sprintf(`<at user_id="%s"></at>`, id) }
	owner := turn[len(turn)-1].SenderID
	var tags []string
	if openID.MatchString(owner) {
		tags = append(tags, tag(owner))
	}
	var latest responder
	for _, p := range replies {
		if p.id != owner && openID.MatchString(p.id) && (latest.id == "" || p.at > latest.at) {
			latest = p
		}
	}
	if latest.id != "" {
		tags = append(tags, tag(latest.id))
	}
	return strings.Join(tags, " "), nil
}

// The final card is already visible. A retry must not rewrite it or run the
// agent again. Reuse the same reply UUID even across a plugin restart.
func (s *Service) notifyTopic(ctx context.Context, rt *runtime, conv *conversation, m *message) error {
	if m.Notify && conv.SessionID == m.SessionID && (m.NoticeAt == 0 || time.Since(time.UnixMilli(m.NoticeAt)) < cardSendWindow) {
		text, err := s.topicMentions(ctx, conv, m)
		if errors.Is(err, errPendingMention) {
			return nil // the sweep retries just this reminder
		}
		if err != nil {
			return err
		}
		if text != "" {
			if m.NoticeAt == 0 {
				m.NoticeAt = now()
				if ok, err := s.setMessage(ctx, m, stateNotice, m.Outcome, stateNotice); err != nil || !ok {
					return err
				}
			}
			m.NoticeID, err = rt.ops.ReplyText(ctx, conv.Topic, text, cardUUID(m.MessageID+" notify"))
			if err != nil && !errors.Is(err, ErrRefused) {
				return err
			}
		}
	}
	_, err := s.setMessage(ctx, m, stateDone, m.Outcome, stateNotice)
	return err
}
