package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// groupText is a text message in a group; mentions name who it is addressed to.
func groupText(messageID, rootID, sender, text string, mentions ...Mention) Message {
	content, _ := json.Marshal(map[string]string{"text": text})
	return Message{TenantKey: "tenant_1", SenderTenant: "tenant_1", SenderType: "user", SenderID: sender, MessageID: messageID, RootID: rootID,
		ChatID: "oc_group", ChatType: "group", Kind: "text", Content: string(content), Mentions: mentions}
}

var (
	atBot   = Mention{Key: "@_user_1", OpenID: "ou_bot_" + testApp, Name: "Bot"}
	atJelly = Mention{Key: "@_user_2", OpenID: "ou_jelly", Name: "Jelly"}
)

// stored reports whether the plugin kept a message, that is, took it as meant for the bot.
func (w *world) stored(messageID string) bool {
	w.t.Helper()
	var n int
	if err := w.svc.db.QueryRow("SELECT COUNT(*) FROM plugin_feishu_messages WHERE message_id = ?", messageID).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n > 0
}

// finish plays a short turn in the nth session and waits for its card to say done.
func (w *world) finish(session, card int, reply string) {
	w.t.Helper()
	w.server.emit(session, evRunning, evSay(reply), evIdle("end_turn"))
	waitFor(w.t, "the reply "+reply, func() bool { return strings.Contains(w.feishu.card(card), reply) })
}

func TestAPrivateChatIsOneConversationPerPerson(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.say("om_1", "ou_a", "What is in the repo?\nPlease list it.")
	waitFor(t, "the first message to be posted", func() bool { return len(w.server.posts(1)) == 1 })

	// The session says where it came from, and the Agent is told too.
	sess := w.server.sessionN(1)
	if sess.agent != "agent_1" || sess.environment != "env_1" || sess.title != "What is in the repo?" || sess.metadata["source"] != "feishu" || sess.metadata["feishu_chat_type"] != "p2p" {
		t.Errorf("session: %+v", sess)
	}
	want := "This message was sent to you in a Feishu private chat (message om_1, from ou_a). Ask follow-up questions in plain text with 'Input needed' on its own first line. Do not call ask_user. Your final reply is delivered there automatically.\nWhat is in the repo?\nPlease list it."
	if got := w.server.posts(1)[0]; got != want {
		t.Errorf("posted:\n%s\nwant:\n%s", got, want)
	}
	// One card, as a reply to the message, not in a thread; then the same card with the result.
	if sent := w.feishu.sent(); len(sent) != 1 || sent[0].To != "om_1" || sent[0].InThread {
		t.Fatalf("cards: %+v", sent)
	}
	if card := w.feishu.card(1); !strings.Contains(card, "处理中") {
		t.Errorf("first card: %s", card)
	}
	w.finish(1, 1, "It has a README.")
	if card := w.feishu.card(1); !strings.Contains(card, "已完成") || strings.Contains(card, "处理中") {
		t.Errorf("final card: %s", card)
	}

	// The same person goes on in the same session; someone else gets their own.
	w.say("om_2", "ou_a", "And the tests?")
	waitFor(t, "the second message in the same session", func() bool { return len(w.server.posts(1)) == 2 })
	w.finish(1, 2, "They pass.")
	w.say("om_3", "ou_b", "Hello")
	waitFor(t, "another person's own session", func() bool { return len(w.server.posts(2)) == 1 })
	if n := w.server.sessionCount(); n != 2 {
		t.Errorf("%d sessions for two people", n)
	}
	if sent := w.feishu.sent(); len(sent) != 3 {
		t.Errorf("%d cards for three messages", len(sent))
	}
}

func TestAGroupTopicIsSharedByThoseWhoMentionedTheBot(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	deliver := func(m Message) { w.feishu.deliver(t, testApp, m) }

	// Nobody is talking to the bot until it is mentioned.
	deliver(groupText("om_chatter", "", "ou_a", "lunch?"))
	deliver(groupText("om_first", "", "ou_a", "@_user_1 look into the checkout flow", atBot))
	waitFor(t, "the mention to open a topic", func() bool { return len(w.server.posts(1)) == 1 })
	if w.stored("om_chatter") {
		t.Error("a group message that does not mention the bot was taken")
	}
	// The bot's own mention is not part of what the Agent reads.
	if got := w.server.posts(1)[0]; !strings.HasSuffix(got, ".\nlook into the checkout flow") || !strings.Contains(got, "a topic of a Feishu group") {
		t.Errorf("posted: %q", got)
	}
	if sent := w.feishu.sent(); len(sent) != 1 || sent[0].To != "om_first" || !sent[0].InThread {
		t.Fatalf("the card does not open a topic under the message: %+v", sent)
	}
	w.finish(1, 1, "Looked.")

	// Whoever opened the topic goes on in it without a mention.
	deliver(groupText("om_follow", "om_first", "ou_a", "and the payment step"))
	waitFor(t, "the follow-up", func() bool { return len(w.server.posts(1)) == 2 })
	if sent := w.feishu.sent(); sent[1].To != "om_first" || !sent[1].InThread {
		t.Errorf("the follow-up's card is not in the topic: %+v", sent[1])
	}
	w.finish(1, 2, "Also looked.")

	// Others must mention it; once they have, they are part of the conversation too.
	deliver(groupText("om_b_plain", "om_first", "ou_b", "what about me"))
	// A reply addressed to other people is not for the bot, whoever writes it.
	deliver(groupText("om_a_to_jelly", "om_first", "ou_a", "@_user_2 can you check", atJelly))
	deliver(groupText("om_all", "om_first", "ou_a", "@_all heads up @_user_1", atBot))
	settle()
	for _, id := range []string{"om_b_plain", "om_a_to_jelly", "om_all"} {
		if w.stored(id) {
			t.Errorf("%s was taken as meant for the bot", id)
		}
	}
	deliver(groupText("om_b_mention", "om_first", "ou_b", "@_user_1 @_user_2 take a look together", atBot, atJelly))
	waitFor(t, "the colleague's mention", func() bool { return len(w.server.posts(1)) == 3 })
	if got := w.server.posts(1)[2]; !strings.HasSuffix(got, ".\n@Jelly take a look together") || !strings.Contains(got, "from ou_b)") {
		t.Errorf("posted: %q", got)
	}
	w.finish(1, 3, "Together.")
	deliver(groupText("om_b_follow", "om_first", "ou_b", "thanks, one more thing"))
	waitFor(t, "the colleague's follow-up without a mention", func() bool { return len(w.server.posts(1)) == 4 })
	w.finish(1, 4, "Sure.")

	// Another mention outside the topic is another conversation.
	deliver(groupText("om_second", "", "ou_b", "@_user_1 something else", atBot))
	waitFor(t, "a second topic", func() bool { return len(w.server.posts(2)) == 1 })
	if n := w.server.sessionCount(); n != 2 {
		t.Errorf("%d sessions for two topics", n)
	}
}

func TestMessagesThatAreNotForTheBot(t *testing.T) {
	w := newWorld(t)
	id := w.addBot()
	deliver := func(m Message) { w.feishu.deliver(t, testApp, m) }

	fromBot := privateText("om_bot", "ou_x", "I am a bot")
	fromBot.SenderType = "app"
	deliver(fromBot)
	outsider := privateText("om_outsider", "ou_y", "hello from another company")
	outsider.SenderTenant = "tenant_2"
	deliver(outsider)
	deliver(privateText("om_empty", "ou_a", "   "))

	if code, _ := w.call("PATCH", "/bots/"+id, testGroup, `{"direct":false}`); code != 200 {
		t.Fatal("patch")
	}
	deliver(privateText("om_direct_off", "ou_a", "hello"))
	deliver(groupText("om_group_on", "", "ou_a", "@_user_1 hello", atBot))
	waitFor(t, "the group message while private chat is off", func() bool { return len(w.server.posts(1)) == 1 })
	w.finish(1, 1, "Hi.")

	if code, _ := w.call("PATCH", "/bots/"+id, testGroup, `{"direct":true,"groups":false}`); code != 200 {
		t.Fatal("patch")
	}
	deliver(groupText("om_group_off", "om_group_on", "ou_a", "@_user_1 still there?", atBot))
	deliver(privateText("om_direct_on", "ou_a", "hello"))
	waitFor(t, "the private message while group chat is off", func() bool { return len(w.server.posts(2)) == 1 })

	for _, ignored := range []string{"om_bot", "om_outsider", "om_empty", "om_direct_off", "om_group_off"} {
		if w.stored(ignored) {
			t.Errorf("%s was taken as meant for the bot", ignored)
		}
	}
	if sent := w.feishu.sent(); len(sent) != 2 {
		t.Errorf("%d cards for two accepted messages", len(sent))
	}
}

func TestADeliveryRepeatedIsAnsweredOnce(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	for i := 0; i < 3; i++ {
		w.say("om_1", "ou_a", "hello")
	}
	waitFor(t, "the message to be posted", func() bool { return len(w.server.posts(1)) == 1 })
	w.finish(1, 1, "Hi.")
	// Feishu sends it again later, and again after a restart of the plugin.
	w.say("om_1", "ou_a", "hello")
	w.start()
	w.say("om_1", "ou_a", "hello")
	settle()
	if posts, cards := len(w.server.posts(1)), len(w.feishu.sent()); posts != 1 || cards != 1 || w.server.sessionCount() != 1 {
		t.Errorf("one message delivered five times: %d posts, %d cards, %d sessions", posts, cards, w.server.sessionCount())
	}

	// The insert is what decides: a second writer of the same message changes nothing.
	var bot string
	_ = w.svc.db.QueryRow("SELECT bot_id FROM plugin_feishu_messages WHERE message_id = 'om_1'").Scan(&bot)
	res, err := w.svc.db.Exec("INSERT IGNORE INTO plugin_feishu_messages (bot_id, conversation_id, message_id, sender_id, kind, body, state, created_at) VALUES (?, 1, 'om_1', 'ou_a', 'text', 'hello', 'new', 0)", bot)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 0 {
		t.Error("the same message was stored twice")
	}
}

func TestAMessageSentWhileATurnRunsJoinsIt(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.say("om_1", "ou_a", "first")
	waitFor(t, "the first turn", func() bool { return len(w.server.posts(1)) == 1 })
	w.server.emit(1, evRunning, evSay("Looking."), evTool("toolu_1", "bash", `{"command":"sleep 60"}`))
	waitFor(t, "the first card to show its step", func() bool { return strings.Contains(w.feishu.card(1), "处理中 · 正在运行 · 1 步") })

	// The second message goes to the Agent at once, and its card is the one any message gets.
	w.say("om_2", "ou_a", "second")
	waitFor(t, "the second message to reach the running session", func() bool { return len(w.server.posts(1)) == 2 })
	if card := w.feishu.card(2); !strings.Contains(card, "处理中") {
		t.Errorf("card of the second message: %s", card)
	}

	// The plugin stops before it wrote down that it posted the message, and is back before
	// the Agent takes the message in. Once it has, the first card closes and the second goes
	// on with the turn.
	w.svc.Close()
	if _, err := w.svc.db.Exec("UPDATE plugin_feishu_messages SET state = 'posting', start_seq = 0 WHERE message_id = 'om_2'"); err != nil {
		t.Fatal(err)
	}
	w.start()
	w.server.emit(1, evResult("toolu_1", false), evTake, evTool("toolu_2", "read", `{"path":"private"}`))
	waitFor(t, "the first card to close", func() bool { return strings.Contains(w.feishu.card(1), "已并入下一条") })
	waitFor(t, "the second card to show the turn", func() bool { return strings.Contains(w.feishu.card(2), "处理中 · 正在运行 · 1 步") })

	// The plugin restarts in the middle of the turn. A message from outside the chat is taken
	// in, which leaves the answer on the second card. A third message is taken in after the
	// Agent has answered, and the turn goes on for it.
	w.start()
	w.server.post(1, "a note from the API")
	w.server.emit(1, evTake)
	w.say("om_3", "ou_a", "third")
	waitFor(t, "the third message to reach the running session", func() bool { return len(w.server.posts(1)) == 4 })
	w.server.emit(1, evResult("toolu_2", false), evSay("Two done."), evTake, evSay("Three done."), evIdle("end_turn"))
	waitFor(t, "the answer", func() bool { return strings.Contains(w.feishu.card(3), "Three done.") })
	waitFor(t, "the second card to close", func() bool { return strings.Contains(w.feishu.card(2), "已并入下一条") })
	settle()

	cards := map[int][]string{
		1: {"已并入下一条", "Looking.", "运行命令"},
		2: {"已并入下一条", "Two done.", "读取文件"},
		3: {"已完成", "Three done."},
	}
	for n, wants := range cards {
		for _, want := range wants {
			if !strings.Contains(w.feishu.card(n), want) {
				t.Errorf("card %d lacks %q: %s", n, want, w.feishu.card(n))
			}
		}
	}
	for _, text := range []string{"Looking.", "Two done.", "Three done.", "运行命令", "读取文件"} {
		if n := w.feishu.showing(text); n != 1 {
			t.Errorf("%q was on %d cards", text, n)
		}
	}
	if sent, posts := w.feishu.sent(), w.server.posts(1); len(sent) != 3 || len(posts) != 4 {
		t.Errorf("%d cards and %d posts for three messages and a note", len(sent), len(posts))
	}
}

func TestAMessageTheTurnEndedWithoutGetsATurnOfItsOwn(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.say("om_1", "ou_a", "first")
	waitFor(t, "the first turn", func() bool { return len(w.server.posts(1)) == 1 })
	w.server.emit(1, evRunning, evTool("toolu_1", "bash", `{"command":"sleep 1"}`))
	w.say("om_2", "ou_a", "second")
	waitFor(t, "the second message to reach the running session", func() bool { return len(w.server.posts(1)) == 2 })

	// The turn ends before the Agent takes the message in.
	w.server.emit(1, evResult("toolu_1", false), evSay("First done."), evIdle("end_turn"))
	waitFor(t, "the first answer", func() bool { return strings.Contains(w.feishu.card(1), "First done.") })
	settle()
	if card := w.feishu.card(2); !strings.Contains(card, "处理中") || strings.Contains(card, "First done.") {
		t.Errorf("card of the message not taken in: %s", card)
	}

	// The plugin restarts, and then the session runs a turn for the message.
	w.start()
	w.server.emit(1, evRunning, evSay("Second done."), evIdle("end_turn"))
	waitFor(t, "the second answer", func() bool { return strings.Contains(w.feishu.card(2), "Second done.") })
	settle()
	for n, want := range []string{"First done.", "Second done."} {
		if card := w.feishu.card(n + 1); !strings.Contains(card, "已完成") || !strings.Contains(card, want) {
			t.Errorf("card %d: %s", n+1, card)
		}
		if shown := w.feishu.showing(want); shown != 1 {
			t.Errorf("%q was on %d cards", want, shown)
		}
	}
}

func TestStopStopsTheTurnAndWhatJoinedIt(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.say("om_stop_idle", "ou_a", " /stop ")
	waitFor(t, "the answer to a stop with nothing running", func() bool { return strings.Contains(w.feishu.card(1), "现在没有正在执行的任务") })

	w.say("om_1", "ou_a", "a long task")
	waitFor(t, "the turn", func() bool { return len(w.server.posts(1)) == 1 })
	w.server.emit(1, evRunning, evSay("Starting."), evTool("toolu_1", "bash", `{"command":"sleep 600"}`))
	w.say("om_2", "ou_a", "then this")
	waitFor(t, "the second message to reach the running session", func() bool { return len(w.server.posts(1)) == 2 })

	// Feishu's rich-text box may have formatted the command.
	w.say("om_stop", "ou_a", "**/stop**")
	waitFor(t, "the answer to the stop", func() bool { return strings.Contains(w.feishu.card(4), "已停止。") })
	// The Agent took the second message in as it stopped: the turn ends on its card.
	waitFor(t, "the turn's card to say it was stopped", func() bool { return strings.Contains(w.feishu.card(3), "已按要求停止") })
	waitFor(t, "the first card to close", func() bool { return strings.Contains(w.feishu.card(2), "已并入下一条") })
	if card := w.feishu.card(2); !strings.Contains(card, "Starting.") {
		t.Errorf("first card: %s", card)
	}
	settle()
	if n := w.server.count(1, "user.interrupt"); n != 1 {
		t.Errorf("%d interrupts for one stop", n)
	}

	// The conversation goes on in the same session.
	w.say("om_3", "ou_a", "now this")
	waitFor(t, "the next message in the same session", func() bool { return len(w.server.posts(1)) == 3 })
	if w.server.sessionCount() != 1 {
		t.Errorf("stop started a new session")
	}
}

func TestAMessageAfterAStopWaitsForTheStop(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.server.edit(func() { w.server.slowStop = true })
	w.say("om_1", "ou_a", "a long task")
	waitFor(t, "the turn", func() bool { return len(w.server.posts(1)) == 1 })
	w.server.emit(1, evRunning, evTool("toolu_1", "bash", `{"command":"sleep 600"}`))
	w.say("om_stop", "ou_a", "/stop")
	waitFor(t, "the answer to the stop", func() bool { return strings.Contains(w.feishu.card(2), "已停止。") })

	// Posted before the turn has stopped, the message could be taken into it and stopped too.
	w.say("om_2", "ou_a", "do this instead")
	w.start()
	settle()
	if posts := w.server.posts(1); len(posts) != 1 {
		t.Errorf("posted while the turn was stopping: %q", posts)
	}
	w.server.emit(1, evTake, evIdle("interrupted"))
	waitFor(t, "the turn to stop", func() bool { return strings.Contains(w.feishu.card(1), "已按要求停止") })
	waitFor(t, "the message after the stop", func() bool { return len(w.server.posts(1)) == 2 })
	w.finish(1, 3, "Done instead.")
}

func TestClearStartsANewSession(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.say("om_1", "ou_a", "remember the meetup")
	waitFor(t, "the turn", func() bool { return len(w.server.posts(1)) == 1 })
	w.server.emit(1, evRunning, evTool("toolu_1", "bash", `{"command":"sleep 600"}`))
	w.say("om_2", "ou_a", "and the venue")
	waitFor(t, "the second message to reach the running session", func() bool { return len(w.server.posts(1)) == 2 })

	w.say("om_clear", "ou_a", "/clear")
	waitFor(t, "the answer to the clear", func() bool { return strings.Contains(w.feishu.card(3), "已清空上下文") })
	waitFor(t, "the running turn to be stopped", func() bool { return strings.Contains(w.feishu.card(2), "已停止") })
	waitFor(t, "the first card to close", func() bool { return strings.Contains(w.feishu.card(1), "已并入下一条") })

	w.say("om_3", "ou_a", "what do you remember?")
	waitFor(t, "a new session", func() bool { return len(w.server.posts(2)) == 1 })
	if posts := w.server.posts(1); len(posts) != 2 {
		t.Errorf("the cleared session got %q", posts)
	}
	w.finish(2, 4, "Nothing yet.")
	w.say("om_4", "ou_a", "fine")
	waitFor(t, "the new session to be kept", func() bool { return len(w.server.posts(2)) == 2 })

	// In a group the topic stays; only its session is new.
	w.finish(2, 5, "Ok.")
	deliver := func(m Message) { w.feishu.deliver(t, testApp, m) }
	deliver(groupText("om_g1", "", "ou_a", "@_user_1 topic", atBot))
	waitFor(t, "the topic", func() bool { return len(w.server.posts(3)) == 1 })
	w.finish(3, 6, "Topic.")
	deliver(groupText("om_g2", "om_g1", "ou_a", "/clear"))
	waitFor(t, "the topic to be cleared", func() bool { return strings.Contains(w.feishu.card(7), "已清空这个话题的上下文") })
	deliver(groupText("om_g3", "om_g1", "ou_a", "again"))
	waitFor(t, "the topic's new session", func() bool { return len(w.server.posts(4)) == 1 })
	if sent := w.feishu.sent(); sent[7].To != "om_g1" || !sent[7].InThread {
		t.Errorf("after the clear the card left the topic: %+v", sent[7])
	}

	w.say("om_help", "ou_a", "/help")
	waitFor(t, "the help", func() bool {
		card := w.feishu.card(9)
		return strings.Contains(card, "/clear") && strings.Contains(card, "/stop") && strings.Contains(card, "/help")
	})
	settle()
	if n := w.server.sessionCount(); n != 4 {
		t.Errorf("%d sessions; commands must not reach the Agent", n)
	}
}

func TestARestartInTheMiddleOfATurnGoesOnWithTheSameCard(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.say("om_1", "ou_a", "do three things")
	waitFor(t, "the turn", func() bool { return len(w.server.posts(1)) == 1 })
	w.server.emit(1, evRunning, evSay("Let me see."), evTool("toolu_1", "bash", `{"command":"echo one"}`), evResult("toolu_1", false),
		evTool("toolu_2", "read", `{"path":"private"}`))
	waitFor(t, "the running card to show two steps", func() bool { return strings.Contains(w.feishu.card(1), "处理中 · 正在运行 · 2 步") })
	if card := w.feishu.card(1); !strings.Contains(card, "运行命令") || !strings.Contains(card, "读取文件") {
		t.Errorf("running card: %s", card)
	}

	w.svc.Close()
	// The turn goes on while the plugin is down.
	w.server.emit(1, evResult("toolu_2", false), evTool("toolu_3", "web_fetch", `{"url":"private"}`), evResult("toolu_3", false))
	w.start()
	w.server.emit(1, evSay("All three done."), evIdle("end_turn"))
	waitFor(t, "the same card to get the result", func() bool { return strings.Contains(w.feishu.card(1), "All three done.") })

	card := w.feishu.card(1)
	// Every step once: nothing read twice, nothing missed while the plugin was down.
	if !strings.Contains(card, "处理过程 · 3 步") {
		t.Errorf("final card: %s", card)
	}
	for _, step := range []string{"运行命令", "读取文件", "读取网页"} {
		if strings.Count(card, step) != 1 {
			t.Errorf("%q is %d times on the card", step, strings.Count(card, step))
		}
	}
	if sent := w.feishu.sent(); len(sent) != 1 {
		t.Errorf("%d cards for one message", len(sent))
	}
	if posts := w.server.posts(1); len(posts) != 1 {
		t.Errorf("the message was posted %d times", len(posts))
	}
}

func TestAPostWhoseAnswerWasLostIsNotRepeated(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.say("om_1", "ou_a", "hello")
	waitFor(t, "the turn", func() bool { return len(w.server.posts(1)) == 1 })
	// As if the plugin had stopped between posting the message and writing down that it had.
	w.svc.Close()
	if _, err := w.svc.db.Exec("UPDATE plugin_feishu_messages SET state = 'posting', start_seq = 0 WHERE message_id = 'om_1'"); err != nil {
		t.Fatal(err)
	}
	w.start()
	w.finish(1, 1, "Hi.")
	if posts := w.server.posts(1); len(posts) != 1 {
		t.Errorf("the message was posted %d times", len(posts))
	}

	// And if it had stopped before posting, the message is posted now.
	w.svc.Close()
	if _, err := w.svc.db.Exec("UPDATE plugin_feishu_messages SET state = 'posting', start_seq = 0, message_id = 'om_never_posted' WHERE message_id = 'om_1'"); err != nil {
		t.Fatal(err)
	}
	w.start()
	waitFor(t, "the message that never arrived to be posted", func() bool { return len(w.server.posts(1)) == 2 })
}

func TestFeishuOrTheServerNotAnsweringIsRetried(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.feishu.mu.Lock()
	w.feishu.failSend = errors.New("feishu is down")
	w.feishu.mu.Unlock()
	w.say("om_1", "ou_a", "hello")
	settle()
	// No card, so no turn: the person would never see its result.
	if w.server.sessionCount() != 0 || !w.stored("om_1") {
		t.Fatalf("with Feishu down: %d sessions, stored %v", w.server.sessionCount(), w.stored("om_1"))
	}
	down := func(err error) {
		w.feishu.mu.Lock()
		w.feishu.failSend = err
		w.feishu.mu.Unlock()
	}
	down(nil)
	waitFor(t, "the message to go through once Feishu answers", func() bool { return len(w.server.posts(1)) == 1 })
	// Feishu is away when the turn ends: the result is put on the card when it is back.
	down(errors.New("feishu is down"))
	w.server.emit(1, evRunning, evSay("Hi."), evIdle("end_turn"))
	w.say("om_next", "ou_a", "and then?")
	settle()
	if len(w.server.posts(1)) != 1 {
		t.Error("the next message was posted while the last result is not shown")
	}
	down(nil)
	waitFor(t, "the result once Feishu answers", func() bool { return strings.Contains(w.feishu.card(1), "Hi.") })
	waitFor(t, "the next message", func() bool { return len(w.server.posts(1)) == 2 })
	w.finish(1, 2, "Then this.")

	// The server not taking the plugin's token is a matter of configuration, not a verdict
	// on the message: it is waited out like the server being away.
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer denied.Close()
	if _, err := newOACClient(denied.URL, "old-token").postMessage(context.Background(), testGroup, "sess_1", []map[string]any{textBlock("x")}); err == nil || refused(err) != nil || !strings.Contains(err.Error(), "OAC_PLUGIN_TOKEN") {
		t.Errorf("a refused plugin token: %v", err)
	}

	// The session was deleted on the server: the conversation goes on in a new one.
	w.server.edit(func() { w.server.sessions["sess_1"].gone = true })
	w.say("om_2", "ou_a", "still there?")
	waitFor(t, "a new session in place of the deleted one", func() bool { return len(w.server.posts(2)) == 1 })
	const gone = 3 // the card of om_2, after those of om_1 and om_next
	// It is deleted in the middle of a turn: the card says so instead of waiting for ever.
	w.server.emit(2, evRunning)
	w.server.edit(func() { w.server.sessions["sess_2"].gone = true })
	waitFor(t, "the card of the turn whose session is gone", func() bool { return strings.Contains(w.feishu.card(gone), "执行失败") })
	if card := w.feishu.card(gone); !strings.Contains(card, "已经不存在了") {
		t.Errorf("card: %s", card)
	}
}

func TestAMessageThatCannotBeAnsweredDoesNotHoldUpTheRest(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	// The person recalled the message before the bot could reply to it.
	w.feishu.mu.Lock()
	w.feishu.recalled["om_recalled"] = true
	w.feishu.mu.Unlock()
	w.say("om_recalled", "ou_a", "never mind")
	w.say("om_2", "ou_a", "this instead")
	waitFor(t, "the message after the recalled one", func() bool { return len(w.server.posts(1)) == 1 })
	if posts := w.server.posts(1); !strings.HasSuffix(posts[0], "\nthis instead") {
		t.Errorf("a recalled message reached the Agent: %q", posts)
	}
	if sent := w.feishu.sent(); len(sent) != 1 || sent[0].To != "om_2" {
		t.Errorf("cards: %+v", sent)
	}
}

func TestAResultFeishuRefusesAsACardIsShownAsPlainText(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.feishu.mu.Lock()
	w.feishu.refuse = func(card string) bool {
		return strings.Contains(card, `"template":"green"`) && strings.Contains(card, `"markdown"`)
	}
	w.feishu.mu.Unlock()
	w.say("om_1", "ou_a", "hello")
	waitFor(t, "the turn", func() bool { return len(w.server.posts(1)) == 1 })
	w.server.emit(1, evRunning, evSay("The **answer**."), evIdle("end_turn"))
	waitFor(t, "the plain result", func() bool { return strings.Contains(w.feishu.card(1), "已完成") })
	if card := w.feishu.card(1); !strings.Contains(card, "The **answer**.") || !strings.Contains(card, "plain_text") || strings.Contains(card, `"markdown"`) {
		t.Errorf("fallback card: %s", card)
	}
	// The conversation is not stuck behind it.
	w.say("om_2", "ou_a", "next")
	waitFor(t, "the next message", func() bool { return len(w.server.posts(1)) == 2 })
}

func TestCardsOfATurn(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	turn := func(n int, events ...string) string {
		t.Helper()
		w.say(fmt.Sprintf("om_%d", n), "ou_a", fmt.Sprintf("message %d", n))
		waitFor(t, "the message to be posted", func() bool { return len(w.server.posts(1)) == n })
		w.server.emit(1, events...)
		waitFor(t, "the turn to end", func() bool { return !strings.Contains(w.feishu.card(n), `"template":"blue"`) })
		return w.feishu.card(n)
	}

	done := turn(1, evRunning, evSay("I will look."), evTool("toolu_1", "bash", `{"command":"ls -la"}`), evResult("toolu_1", false),
		`{"id":"mcp_1","type":"agent.mcp_tool_use","name":"search","mcp_server_name":"docs","input":{"query":"cards"}}`,
		evSay("Here is **the answer**."), evIdle("end_turn"))
	for _, want := range []string{`"template":"green"`, "已完成", "Here is **the answer**.", "处理过程 · 2 步", "运行命令", "调用工具", "collapsible_panel", `"schema":"2.0"`} {
		if !strings.Contains(done, want) {
			t.Errorf("done card lacks %q: %s", want, done)
		}
	}
	if strings.Contains(done, "I will look.") || strings.Contains(done, "ls -la") || strings.Contains(done, "cards") {
		t.Errorf("the done card repeats what was said before the tools: %s", done)
	}

	failed := turn(2, evRunning, evTool("toolu_2", "bash", `{"command":"make"}`), evResult("toolu_2", true),
		`{"type":"session.error","error":{"type":"unknown_error","message":"fetch failed"}}`, evIdle("retries_exhausted"))
	for _, want := range []string{`"template":"red"`, "执行失败", "调用模型没有成功", "直接再发一条消息即可重试", "失败"} {
		if !strings.Contains(failed, want) {
			t.Errorf("failed card lacks %q: %s", want, failed)
		}
	}

	if strings.Contains(failed, "fetch failed") {
		t.Error("the card echoed the upstream error")
	}
	// A resumed model can ask for approval without sending any text.
	confirm := turn(3, evRunning,
		`{"type":"agent.thinking","model":{"id":"first"},"thinking_level":"high"}`,
		`{"id":"toolu_3","type":"agent.tool_use","name":"bash","input":{"command":"rm -rf build"},"model":{"id":"first"},"fallback_model":{"id":"resumed"},"thinking_level":"low"}`,
		`{"id":"child_1","type":"agent.tool_use","name":"read","session_thread_id":"child","model":{"id":"other"},"thinking_level":"max"}`,
		`{"type":"session.status_idle","stop_reason":{"type":"requires_action","event_ids":["toolu_3"]}}`)
	for _, want := range []string{`"template":"orange"`, "需要先确认", "飞书里暂时无法审批", "运行命令", "模型 first（已切换到备用模型 resumed） · 思考 low"} {
		if !strings.Contains(confirm, want) {
			t.Errorf("waiting card lacks %q: %s", want, confirm)
		}
	}
	if strings.Contains(confirm, "rm -rf build") || strings.Contains(confirm, "直接回复") {
		t.Errorf("a chat reply cannot approve a tool: %s", confirm)
	}
	custom := turn(4, evRunning, `{"id":"toolu_4","type":"agent.custom_tool_use","name":"lookup_metric","input":{"metric":"latency"}}`,
		`{"type":"session.status_idle","stop_reason":{"type":"requires_action","event_ids":["toolu_4"]}}`)
	if !strings.Contains(custom, "自定义工具") || !strings.Contains(custom, "调用工具") || strings.Contains(custom, "latency") {
		t.Errorf("custom tool card: %s", custom)
	}
	for _, card := range []string{done, failed, confirm, custom} {
		if strings.Contains(card, "http://") || strings.Contains(card, "https://") {
			t.Errorf("a card sends people to a web page: %s", card)
		}
	}
	if limit := turn(5, evRunning, evIdle("max_turns")); !strings.Contains(limit, "步数到了上限") {
		t.Errorf("step limit card: %s", limit)
	}
}

func TestAConversationWhoseEngineWasRemovedIsToldToSendClear(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.say("om_1", "ou_a", "hello")
	waitFor(t, "the message to be posted", func() bool { return len(w.server.posts(1)) == 1 })
	w.server.emit(1, evTake, `{"type":"session.error","error":{"type":"harness_not_installed_error","message":"the harness old@1 this session runs with is no longer installed. Start a new session to continue."}}`,
		evIdle("retries_exhausted"))
	waitFor(t, "the turn to end", func() bool { return !strings.Contains(w.feishu.card(1), `"template":"blue"`) })
	card := w.feishu.card(1)
	for _, want := range []string{`"template":"red"`, "执行失败", "这个对话用的引擎已经下线。发送 /clear 开始新对话。"} {
		if !strings.Contains(card, want) {
			t.Errorf("the card lacks %q: %s", want, card)
		}
	}
	for _, not := range []string{"直接再发一条消息即可重试", "调用模型没有成功", "old@1"} {
		if strings.Contains(card, not) {
			t.Errorf("the card says %q: %s", not, card)
		}
	}
}

func TestReplyToQuestionCardStaysInTheTopic(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.posted(1, 1, groupText("first", "", "ou_a", "@_user_1 add this", atBot))
	w.server.emit(1, evRunning, evSay("## 需要你补充信息\n\n| 项目 | 内容 |\n|---|---|\n| 时间 | 14:00 |"), evIdle("end_turn"))
	waitFor(t, "an orange question", func() bool {
		return strings.Contains(w.feishu.card(1), "14:00") && !strings.Contains(w.feishu.card(1), `"template":"blue"`)
	})
	if c := w.feishu.card(1); !strings.Contains(c, `"template":"orange"`) || !strings.Contains(c, "直接回复") || strings.Contains(c, "##") {
		t.Errorf("question: %s", c)
	}
	reply := groupText("bystander", "", "ou_b", "ok")
	reply.ParentID = w.feishu.sent()[0].CardID
	send := func(m Message) { w.feishu.deliver(t, testApp, m) }
	send(reply)
	reply.MessageID, reply.SenderID, reply.ChatID = "elsewhere", "ou_a", "another"
	send(reply)
	if w.stored("elsewhere") || w.stored("bystander") {
		t.Fatal("a reply bypassed the topic's participant check")
	}
	// The opening mention had no thread ID. Feishu supplies it on the first reply.
	reply.MessageID, reply.ChatID, reply.ParentID, reply.ThreadID = "thread", "oc_group", "", "omt_first"
	w.start()
	w.posted(1, 2, reply)
	w.finish(1, 2, "thread reply")
	reply.MessageID, reply.ParentID, reply.ThreadID = "follow", w.feishu.sent()[0].CardID, ""
	if got := w.posted(1, 3, reply); !strings.Contains(got, "your answer to message first") {
		t.Fatal(got)
	}
	if sent := w.feishu.sent()[2]; !sent.InThread || sent.To != "first" {
		t.Fatal(sent)
	}
	w.finish(1, 3, "added")
	w.feishu.messages["not-for-bot"] = groupText("not-for-bot", "first", "ou_b", "comment")
	reply.MessageID, reply.ParentID, reply.ThreadID = "nested", "not-for-bot", "omt_first"
	w.posted(1, 4, reply)
	w.finish(1, 4, "nested reply")
	reply.MessageID, reply.ChatID, reply.ParentID = "otherThread", "elsewhere", ""
	send(reply)
	if w.stored("otherThread") {
		t.Fatal("thread ID crossed chats")
	}
	w.posted(2, 1, groupText("second", "", "ou_a", "@_user_1 new topic", atBot))
	reply.ChatID, reply.MessageID, reply.ParentID = "oc_group", "conflict", "second"
	send(reply)
	if w.stored("conflict") {
		t.Fatal("conflicting identifiers selected a topic")
	}
}

func TestLiveFooterTicksWhileAToolIsSilent(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.say("om_1", "ou_a", "look it up")
	waitFor(t, "the first turn", func() bool { return len(w.server.posts(1)) == 1 })
	// The server adds the resolved settings as it takes in the posted input.
	w.server.edit(func() {
		input := &w.server.sessions[w.server.order[0]].events[0]
		var body map[string]any
		_ = json.Unmarshal(input.json, &body)
		body["model"], body["thinking_level"] = map[string]string{"id": "example/model-1"}, "high"
		input.json, _ = json.Marshal(body)
	})
	const settings = "模型 example/model-1 · 思考 high"
	w.server.emit(1, evRunning, evTool("t1", "bash", `{"command":"echo private"}`))
	waitFor(t, "a running tool", func() bool { return strings.Contains(w.feishu.card(1), "正在运行") })
	first := w.feishu.card(1)
	waitFor(t, "elapsed time to advance without new events", func() bool { return w.feishu.card(1) != first })
	if got := w.feishu.card(1); !strings.Contains(got, settings) || !strings.Contains(got, "TPS — · 已用") || strings.Contains(got, "private") {
		t.Fatal(got)
	}
	// Show a switch before any reply arrives. A child's switch does not change the card.
	const switched = "模型 example/model-1（已切换到备用模型 example/model-2） · 思考 low"
	w.server.emit(1, evResult("t1", false),
		`{"type":"session.model_switched","model":{"id":"example/model-1"},"fallback_model":{"id":"example/model-2"},"thinking_level":"low","error":{"message":"private"}}`,
		`{"type":"session.model_switched","session_thread_id":"child","model":{"id":"other"},"fallback_model":{"id":"child-2"}}`)
	waitFor(t, "live model switch", func() bool { return strings.Contains(w.feishu.card(1), switched) })
	w.svc.Close()
	w.start()
	w.server.emit(1, evSay("done"), evIdle("end_turn"))
	waitFor(t, "one final card", func() bool { return strings.Contains(w.feishu.card(1), "已完成") })
	if got := w.feishu.card(1); len(w.feishu.sent()) != 1 || !strings.Contains(got, "done") || strings.Contains(got, "private") || strings.Count(got, switched) != 1 {
		t.Fatal(got)
	}
}

func TestLegacyTextCannotClaimAThread(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.posted(1, 1, groupText("root", "", "ou_a", "@_user_1 hi", atBot))
	w.finish(1, 1, "hello")
	if _, err := w.svc.db.Exec(`UPDATE plugin_feishu_messages SET kind='text',body='{"thread_id":"another"}' WHERE message_id='root'`); err != nil {
		t.Fatal(err)
	}
	// Restart on the previous schema. The upgrade must preserve the old row.
	w.svc.Close()
	if _, err := w.svc.db.Exec("ALTER TABLE plugin_feishu_messages DROP INDEX idx_pfm_thread, DROP COLUMN thread_id"); err != nil {
		t.Fatal(err)
	}
	w.start()
	if !w.stored("root") {
		t.Fatal("old message lost")
	}
	reply := groupText("other", "", "ou_a", "not addressed to this bot")
	reply.ThreadID = "another"
	w.feishu.deliver(t, testApp, reply)
	if w.stored("other") {
		t.Fatal("untrusted text routed a reply")
	}
}
