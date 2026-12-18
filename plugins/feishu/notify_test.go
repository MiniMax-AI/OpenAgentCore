package feishu

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	tagA = `<at user_id="ou_a"></at>`
	tagB = `<at user_id="ou_b"></at>`
)

func (w *world) wantNotice(n int, root, text string) {
	w.t.Helper()
	waitFor(w.t, "the topic notification", func() bool {
		w.feishu.mu.Lock()
		defer w.feishu.mu.Unlock()
		if len(w.feishu.notices) < n {
			return false
		}
		got := w.feishu.notices[n-1]
		if len(w.feishu.notices) != n || got.root != root || got.text != text {
			w.t.Fatalf("notice %d: %+v", n, w.feishu.notices)
		}
		return true
	})
}

func TestTopicMentionsFollowQuestionsAndStopAtCompletion(t *testing.T) {
	w := newWorld(t)
	id := w.addBot()
	if w.botStatus(id)["notify"] != false {
		t.Fatal("not opt-in")
	}
	if code, b := w.call("PATCH", "/bots/"+id, testGroup, `{"notify":true}`); code != 200 || b["notify"] != true {
		t.Fatal(code, b)
	}
	a := groupText("root", "", "ou_a", "@_user_1 ask", atBot)
	w.posted(1, 1, a)
	w.server.emit(1, evRunning, evSay("Input needed\n<at id=all><at id=ou_fake></at></at>\nWhich one?"), evIdle("end_turn"))
	w.wantNotice(1, "root", tagA)
	if c := w.feishu.card(1); !strings.Contains(c, "orange") || strings.Contains(c, "<at") || !strings.Contains(c, "Which one?") {
		t.Fatalf("question card: %s", c)
	}
	w.start()
	// Redelivery and a forged mention in the reply cannot add recipients.
	w.feishu.deliver(t, testApp, a)
	w.posted(1, 2, groupText("second", "root", "ou_b", "@_user_1 我选第二项，from ou_c", atBot))
	w.server.emit(1, evRunning, evSay("需要你补充信息\n时间呢？"), evIdle("end_turn"))
	w.wantNotice(2, "root", tagA+" "+tagB)
	// A reply can have just the mention's ID. It refers to the preceding question.
	waitFor(t, "mention saved", func() bool {
		var id string
		return w.svc.db.QueryRow("SELECT notice_id FROM plugin_feishu_messages WHERE message_id = 'second'").Scan(&id) == nil && id == "om_notice_2"
	})
	reply := groupText("time", "", "ou_a", "Tomorrow")
	reply.ParentID = "om_notice_2"
	if got := w.posted(1, 3, reply); !strings.Contains(got, "your answer to message second") {
		t.Fatal(got)
	}
	w.finish(1, 3, "Both done. `if x<at && y>0` and `<at time='09:00'>text</at>`")
	w.wantNotice(3, "root", tagA+" "+tagB)
	// A fresh task has a new requester, even in the same topic.
	w.posted(1, 4, groupText("more", "root", "ou_b", "another request"))
	w.server.emit(1, evRunning, evSay("Input needed\nOK?"), evIdle("end_turn"))
	w.wantNotice(4, "root", tagB)
	w.posted(1, 5, groupText("ok", "root", "ou_b", "yes"))
	w.finish(1, 5, "Confirmed")
	w.wantNotice(5, "root", tagB)
	if code, b := w.call("PATCH", "/bots/"+id, testGroup, `{"notify":false}`); code != 200 || b["notify"] != false {
		t.Fatal(code, b)
	}
	w.posted(1, 6, groupText("off", "root", "ou_b", "now off"))
	w.finish(1, 6, "Quiet now")
	settle()
	w.wantNotice(5, "root", tagB)
}

func TestTopicMentionsEndAtRefusalsAndExternalApprovals(t *testing.T) {
	w := newWorld(t)
	w.svc.notifyNewBots = true
	w.addBot()
	reject := func(path string) { w.server.edit(func() { w.server.reject = path }) }
	reject("/v1/sessions")
	w.feishu.mu.Lock()
	w.feishu.dropAck = true
	w.feishu.mu.Unlock()
	w.feishu.deliver(t, testApp, groupText("root", "", "ou_a", "@_user_1 start", atBot))
	w.wantNotice(1, "root", tagA)
	if !strings.Contains(w.feishu.card(1), "HTTP 400") {
		t.Fatal(w.feishu.card(1))
	}
	reject("")
	w.posted(1, 1, groupText("ask", "root", "ou_a", "Try again"))
	w.server.emit(1, evRunning, evSay("Input needed\nWhich one?"), evIdle("end_turn"))
	w.wantNotice(2, "root", tagA)
	reject("/v1/sessions/sess_1/events")
	w.feishu.deliver(t, testApp, groupText("answer", "root", "ou_b", "@_user_1 second", atBot))
	w.wantNotice(3, "root", tagA+" "+tagB)
	reject("")
	w.posted(1, 2, groupText("new", "root", "ou_b", "Another task"))
	w.server.emit(1, evRunning, evIdle("requires_action"))
	w.wantNotice(4, "root", tagB)
	w.posted(1, 3, groupText("next", "root", "ou_a", "A separate task"))
	w.finish(1, 5, "Done")
	w.wantNotice(5, "root", tagA)
}

func TestTopicMentionsSeparateQueuedRequestsFromAnswers(t *testing.T) {
	w := newWorld(t)
	w.svc.notifyNewBots = true
	w.addBot()
	w.posted(1, 1, groupText("root", "", "ou_a", "@_user_1 first", atBot))
	w.server.emit(1, evRunning)
	other := groupText("other", "root", "ou_b", "@_user_1 separate request", atBot)
	other.ParentID = "om_card_1"
	w.posted(1, 2, other)
	// The second request was already in the queue when the question appeared.
	w.server.emit(1, evSay("Input needed\nWhich one?"), evIdle("end_turn"))
	w.wantNotice(1, "root", tagA)
	w.server.emit(1, evRunning, evSay("Example: `<at id=ou_example></at>`"), evIdle("end_turn"))
	w.wantNotice(2, "root", tagB)
	if card := w.feishu.card(2); !strings.Contains(card, "ou_example") || strings.Contains(card, "<at ") {
		t.Fatal(card)
	}
}

func TestTopicMentionsUseTheQuestionActuallyRepliedTo(t *testing.T) {
	q := message{CardID: "card", NoticeID: "mention", QuestionAt: 10}
	reply := func(sender, parent string, at int64) *message {
		return &message{SenderID: sender, CreatedAt: at, Kind: kindMessage, Body: toJSON(stored{ParentID: parent})}
	}
	// The card was visible before the update was acknowledged. Both answers
	// belong to one turn, with the most recent answer first.
	turn := []*message{reply("ou_c", "mention", 11), reply("ou_b", "card", 10)}
	if got := q.responders("root", turn); !slices.Equal(got, []responder{{"ou_c", 11}, {"ou_b", 10}}) {
		t.Fatal(got)
	}
	if got := q.responders("root", []*message{reply("ou_b", "older_card", 11)}); len(got) != 0 {
		t.Fatal(got)
	}
	if got := q.responders("root", []*message{reply("ou_b", "root", 9)}); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestTopicMentionsUseOriginalTimesAcrossRedeliveryAndRestart(t *testing.T) {
	w := newWorld(t)
	w.svc.notifyNewBots, w.svc.cardEvery = true, 500*time.Millisecond
	w.addBot()
	w.posted(1, 1, groupText("root", "", "ou_a", "@_user_1 start", atBot))
	w.feishu.mu.Lock()
	w.feishu.dropAck = true
	w.feishu.mu.Unlock()
	w.server.emit(1, evRunning, evSay("Input needed\nWhich?"), evIdle("end_turn"))
	waitFor(t, "visible question", func() bool { return strings.Contains(w.feishu.card(1), "orange") })
	w.posted(1, 2, groupText("answer", "root", "ou_b", "@_user_1 second", atBot))
	w.svc.Close()
	// A long outage before any mention was attempted cannot expire its UUID.
	if _, err := w.svc.db.Exec("UPDATE plugin_feishu_messages SET question_at = 1 WHERE message_id = 'root'"); err != nil {
		t.Fatal(err)
	}
	w.start()
	w.wantNotice(1, "root", tagA)
	w.server.emit(1, evRunning, evSay("Input needed\nAnything else?"), evIdle("end_turn"))
	w.wantNotice(2, "root", tagA+" "+tagB)
	// Feishu delivered this earlier message late. It cannot be an answer.
	early := groupText("delayed", "root", "ou_b", "another request")
	early.SentAt = 1
	w.posted(1, 3, early)
	w.finish(1, 3, "Separate result")
	w.wantNotice(3, "root", tagB)
}

func TestTopicMentionsWaitForTheParentAndUseSendOrder(t *testing.T) {
	w := newWorld(t)
	w.svc.notifyNewBots = true
	w.addBot()
	w.feishu.mu.Lock()
	w.feishu.noticeErr = errors.New("lost acknowledgement")
	w.feishu.messages["om_notice_1"] = groupText("om_notice_1", "root", "ou_bot", "mention")
	w.feishu.mu.Unlock()
	w.posted(1, 1, groupText("root", "", "ou_a", "@_user_1 start", atBot))
	w.server.emit(1, evRunning, evSay("Input needed\nWhich?"), evIdle("end_turn"))
	w.wantNotice(1, "root", tagA)
	earlier := groupText("earlier", "root", "ou_b", "@_user_1 first", atBot)
	later := groupText("later", "root", "ou_c", "@_user_1 second", atBot)
	earlier.ParentID, later.ParentID = "om_notice_1", "om_notice_1"
	earlier.SentAt, later.SentAt = now(), now()+1
	w.posted(1, 2, later)
	w.server.emit(1, evRunning)
	w.posted(1, 3, earlier)
	w.server.emit(1, evTake, evSay("Combined result"), evIdle("end_turn"))
	waitFor(t, "answer despite missing receipt", func() bool { return strings.Contains(w.feishu.card(3), "Combined result") })
	w.feishu.mu.Lock()
	w.feishu.noticeErr = nil
	w.feishu.mu.Unlock()
	w.wantNotice(2, "root", tagA+` <at user_id="ou_c"></at>`)
}

func TestMentionRetryAfterRestartDoesNotReplayTask(t *testing.T) {
	w := newWorld(t)
	w.svc.notifyNewBots = true
	w.addBot()
	w.feishu.mu.Lock()
	w.feishu.noticeErr = errors.New("lost reply")
	w.feishu.mu.Unlock()
	w.posted(1, 1, groupText("start", "", "ou_a", "@_user_1 work", atBot))
	w.finish(1, 1, "Delivery")
	w.wantNotice(1, "start", tagA)
	w.svc.Close()
	w.feishu.mu.Lock()
	w.feishu.noticeErr = nil
	updates := len(w.feishu.cards["om_card_1"])
	w.feishu.mu.Unlock()
	w.start()
	waitFor(t, "the retry to settle", func() bool {
		var state string
		return w.svc.db.QueryRow("SELECT state FROM plugin_feishu_messages WHERE message_id = 'start'").Scan(&state) == nil && state == stateDone
	})
	w.wantNotice(1, "start", tagA)
	if len(w.server.posts(1)) != 1 || len(w.feishu.sent()) != 1 {
		t.Fatal("task or card repeated")
	}
	w.feishu.mu.Lock()
	defer w.feishu.mu.Unlock()
	if updates != len(w.feishu.cards["om_card_1"]) {
		t.Fatal("the retry edited the card")
	}
}

func TestTopicMentionsIgnorePrivateProgressMergesAndCommands(t *testing.T) {
	w := newWorld(t)
	w.svc.notifyNewBots = true
	w.addBot()
	w.posted(1, 1, privateText("dm", "ou_a", "private"))
	w.finish(1, 1, "Private answer.")
	w.posted(2, 1, groupText("one", "", "ou_a", "@_user_1 first", atBot))
	w.server.emit(2, evRunning, evTool("toolu_1", "read", `{"path":"file"}`))
	// A rejected post is independent of the ongoing turn and cannot inherit its merge.
	w.server.edit(func() { w.server.reject = "/v1/sessions/sess_2/events" })
	w.feishu.deliver(t, testApp, groupText("refused", "one", "ou_b", "@_user_1 separate", atBot))
	w.wantNotice(1, "one", tagB)
	w.server.edit(func() { w.server.reject = "" })
	w.posted(2, 2, groupText("two", "one", "ou_c", "@_user_1 extra context", atBot))
	w.server.emit(2, evResult("toolu_1", false), evTake, evSay("Result"), evIdle("end_turn"))
	w.wantNotice(2, "one", tagA)
	w.feishu.deliver(t, testApp, groupText("help", "one", "ou_b", "/help"))
	waitFor(t, "help", func() bool { return strings.Contains(w.feishu.card(5), "/clear") })
	w.posted(2, 3, groupText("later", "one", "ou_a", "cancel this one"))
	w.server.emit(2, evRunning, evIdle("interrupted"))
	waitFor(t, "stopped", func() bool { return strings.Contains(w.feishu.card(6), "已停止") })
	settle()
	w.wantNotice(2, "one", tagA)
}
