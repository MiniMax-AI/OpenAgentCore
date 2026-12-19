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

const outcomeQuestion = "input_needed"

var (
	codeOrMention = regexp.MustCompile("(?is)(```.*?```|`[^`\\n]*`)|" + `<at\s+(?:id|user_id|email)\s*=[^<>]*>([^<]*)</at>`)
	mentionOpen   = regexp.MustCompile(`(?i)<at(\s+(?:id|user_id|email)\s*=)`)
	openID        = regexp.MustCompile(`^ou_[A-Za-z0-9_-]+$`)
)

// withoutMentions is an answer that mentions no one: outside code a mention becomes the name
// it shows, and any mention markup left, in code too, is escaped.
func withoutMentions(text string) string {
	text = strings.TrimSpace(codeOrMention.ReplaceAllString(text, "$1$2"))
	return mentionOpen.ReplaceAllString(text, "&lt;at$1")
}

// notifiesIn says whether the bot mentions people in this conversation's topic.
func (b *bot) notifiesIn(conv *conversation) bool {
	return b.Notify && b.Groups && conv.ChatType == "group"
}

func (s *Service) finishCard(ctx context.Context, m *message, status string, shown, notify bool) error {
	mention := shown && notify && (status == cardCompleted || status == outcomeQuestion || status == cardWaiting || status == cardFailed)
	next := stateDone
	if mention {
		next = stateNotice
	}
	_, err := s.setMessage(ctx, m, next, questionOnlyIfMentioned(status, mention), m.State)
	return err
}

func questionOnlyIfMentioned(status string, mentioned bool) string {
	if status == outcomeQuestion && !mentioned {
		return cardCompleted
	}
	return status
}

// rejected is a message the server refused: it never joined a turn.
func (m *message) rejected() bool {
	return m.StartSeq == 0 && m.Outcome == cardFailed
}

type responder struct {
	id string
	at int64
}

func (q *message) responders(topic string, newestFirst []*message) []responder {
	opener := newestFirst[len(newestFirst)-1]
	var people []responder
	for _, msg := range newestFirst {
		in := msg.input()
		if in.SentAt < q.QuestionFirstAttemptAt {
			continue
		}
		var answers bool
		if parent := in.ParentID; parent == "" || parent == topic {
			answers = msg == opener
		} else {
			answers = parent == q.CardID || parent == q.NoticeID
		}
		if answers {
			people = append(people, responder{msg.SenderID, in.SentAt})
		}
	}
	return people
}

var errPendingMention = errors.New("waiting for the question's mention ID")

// taskPeople walks back from m over the messages of its turn and the questions answered on
// the way, to the requester who opened the task and the people who answered its questions.
func (s *Service) taskPeople(ctx context.Context, conv *conversation, m *message) (requester string, answers []responder, err error) {
	turn := []*message{m}
	var rejectedAt int64
	for before := m.ID; ; {
		var prev message
		err := s.db.QueryRowContext(ctx, `SELECT id, sender_id, state, outcome, created_at, question_at, start_seq, card_id, notice_id, kind, body
			FROM plugin_feishu_messages WHERE conversation_id = ? AND session_id = ? AND id < ?
			AND (start_seq > 0 OR (? AND outcome = ?)) ORDER BY id DESC LIMIT 1`,
			conv.ID, m.SessionID, before, rejectedAt == 0, cardFailed).
			Scan(&before, &prev.SenderID, &prev.State, &prev.Outcome, &prev.CreatedAt, &prev.QuestionFirstAttemptAt, &prev.StartSeq, &prev.CardID, &prev.NoticeID, &prev.Kind, &prev.Body)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return "", nil, err
		}
		if prev.rejected() {
			rejectedAt = prev.input().SentAt
			continue
		}
		if prev.Outcome == outcomeQuestion && rejectedAt < prev.QuestionFirstAttemptAt {
			// A reply can name the mention before Feishu has returned its ID.
			if prev.State == stateNotice {
				return "", nil, errPendingMention
			}
			people := prev.responders(conv.Topic, turn)
			if len(people) == 0 {
				break
			}
			answers = append(answers, people...)
			turn = turn[:0]
		} else if prev.Outcome != cardMerged || turn[0].rejected() {
			break
		}
		turn = append(turn, &prev)
		rejectedAt = 0
	}
	return turn[len(turn)-1].SenderID, answers, nil
}

// mentionText mentions the requester and the latest other person who answered a question.
func mentionText(requester string, answers []responder) string {
	tag := func(id string) string { return fmt.Sprintf(`<at user_id="%s"></at>`, id) }
	var tags []string
	if openID.MatchString(requester) {
		tags = append(tags, tag(requester))
	}
	var latest responder
	for _, p := range answers {
		if p.id != requester && openID.MatchString(p.id) && (latest.id == "" || p.at > latest.at) {
			latest = p
		}
	}
	if latest.id != "" {
		tags = append(tags, tag(latest.id))
	}
	return strings.Join(tags, " ")
}

func (s *Service) notifyTopic(ctx context.Context, rt *runtime, conv *conversation, m *message, notify bool) error {
	if notify && conv.SessionID == m.SessionID && (m.NoticeUUIDWindowStart == 0 || time.Since(time.UnixMilli(m.NoticeUUIDWindowStart)) < cardSendWindow) {
		requester, answers, err := s.taskPeople(ctx, conv, m)
		if errors.Is(err, errPendingMention) {
			return nil
		}
		if err != nil {
			return err
		}
		if text := mentionText(requester, answers); text != "" {
			if m.NoticeUUIDWindowStart == 0 {
				m.NoticeUUIDWindowStart = now()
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
