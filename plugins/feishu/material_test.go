package feishu

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// The first bytes are what says which kind of file each is.
var (
	pngBytes = []byte("\x89PNG\r\n\x1a\n-one-picture")
	pdfBytes = []byte("%PDF-1.7\n-two-pages-")
)

// private is a private message of any type from a person of the bot's tenant.
func private(messageID, kind, content string) Message {
	m := privateText(messageID, "ou_a", "")
	m.Kind, m.Content = kind, content
	return m
}

func replyingTo(parent string, m Message) Message {
	m.ParentID, m.RootID = parent, parent
	return m
}

// modelReadsImages sets what the model's record says about images.
func (w *world) modelReadsImages(yes bool) {
	w.server.edit(func() { w.server.images = &yes })
}

// posted delivers a message and returns what the Agent got for it: the text of the nth user
// message of the session.
func (w *world) posted(session, n int, m Message) string {
	w.t.Helper()
	w.feishu.deliver(w.t, testApp, m)
	waitFor(w.t, "message "+m.MessageID+" to be posted", func() bool { return len(w.server.posts(session)) == n })
	return w.server.posts(session)[n-1]
}

// body is what follows the sentence that says where a message came from.
func body(posted string) string {
	_, rest, _ := strings.Cut(posted, "automatically.\n")
	return rest
}

func (w *world) noteCount() int {
	n := 0
	for i := range w.feishu.sent() {
		if strings.Contains(w.feishu.card(i+1), "没有转交给 Agent") {
			n++
		}
	}
	return n
}

func TestAnImageIsSavedForTheAgentAndShownToAModelThatReadsImages(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.feishu.has("om_1", "img_a", "image", pngBytes)
	w.feishu.has("om_2", "img_b", "image", pngBytes)
	w.feishu.has("om_3", "img_c", "image", pngBytes)

	w.modelReadsImages(true)
	got := w.posted(1, 1, private("om_1", "image", `{"image_key":"img_a"}`))
	want := "This message was sent to you in a Feishu private chat (message om_1, from ou_a). Ask follow-up questions in plain text with 'Input needed' on its own first line. Do not call ask_user. Your final reply is delivered there automatically.\n" +
		"This message carries:\n- image 1 (image/png, 20 bytes): /mnt/session/uploads/om_1/image-1.png, also attached here as an image"
	if got != want {
		t.Errorf("posted:\n%s\nwant:\n%s", got, want)
	}
	if shown := w.server.shown(1); !reflect.DeepEqual(shown, []string{"image base64 image/png, the file /mnt/session/uploads/om_1/image-1.png: " + string(pngBytes)}) {
		t.Errorf("shown to the model: %q", shown)
	}
	if files := w.server.mounted(1); !reflect.DeepEqual(files, map[string]string{"/mnt/session/uploads/om_1/image-1.png": string(pngBytes)}) {
		t.Errorf("the session's files: %q", files)
	}
	// The file is the workspace's and marked as the session's; the session is named after it.
	w.server.edit(func() {
		if f := w.server.files["file_1"]; f.group != testGroup || f.session != "sess_1" || f.name != "image-1.png" {
			t.Errorf("uploaded file: %+v", f)
		}
	})
	if sess := w.server.sessionN(1); sess.title != "图片 1" {
		t.Errorf("session title %q", sess.title)
	}
	w.finish(1, 1, "A picture.")

	// A model that does not read images, and one whose record does not say: the file and
	// where it is, and nothing the model cannot read.
	for i, known := range []bool{true, false} {
		w.server.edit(func() { no := false; w.server.images = map[bool]*bool{true: &no, false: nil}[known] })
		id := fmt.Sprintf("om_%d", i+2)
		got := w.posted(1, i+2, private(id, "image", fmt.Sprintf(`{"image_key":"img_%c"}`, 'b'+i)))
		if want := "This message carries:\n- image 1 (image/png, 20 bytes): /mnt/session/uploads/" + id + "/image-1.png"; body(got) != want {
			t.Errorf("posted to a model that does not read images (record says so: %v):\n%s", known, got)
		}
		if shown := w.server.shown(1); len(shown) != 0 {
			t.Errorf("shown to a model that does not read images: %q", shown)
		}
		w.finish(1, i+2, "Looked at the file.")
	}
	if files := w.server.mounted(1); len(files) != 3 || files["/mnt/session/uploads/om_3/image-1.png"] != string(pngBytes) {
		t.Errorf("the session's files: %q", files)
	}
	if n, cards := w.noteCount(), len(w.feishu.sent()); n != 0 || cards != 3 {
		t.Errorf("%d notes and %d cards for three images that were passed on", n, cards)
	}
}

func TestRichTextKeepsItsStructureLinksAndImages(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.modelReadsImages(true)
	w.feishu.has("om_post", "img_1", "image", pngBytes)
	w.feishu.has("om_post", "img_2", "image", []byte("GIF89a-moving-"))
	post := private("om_post", "post", `{"title":"Plan","content":[
		[{"tag":"text","text":"Read "},{"tag":"a","text":"the spec","href":"https://example.feishu.cn/docx/AbCdEf123?from=chat"},{"tag":"text","text":" and "},{"tag":"text","text":"reply","style":["bold","italic"]},{"tag":"at","user_id":"@_user_1"},{"tag":"at","user_id":"@_user_2"}],
		[{"tag":"a","text":"https://example.feishu.cn/sheets/Sh33t","href":"https://example.feishu.cn/sheets/Sh33t"},{"tag":"emotion","emoji_type":"SMILE"}],
		[{"tag":"img","image_key":"img_1"},{"tag":"img","image_key":"img_2"}],
		[{"tag":"hr"}],
		[{"tag":"code_block","language":"GO","text":"x := 1"}],
		[{"tag":"later"}]]}`)
	post.Mentions = []Mention{atBot, atJelly}
	got := w.posted(1, 1, post)
	want := "# Plan\n" +
		"Read [the spec](https://example.feishu.cn/docx/AbCdEf123?from=chat) and ***reply***@Jelly\n" +
		"https://example.feishu.cn/sheets/Sh33t:SMILE:\n" +
		"[image 1][image 2]\n---\n```go\nx := 1\n```\n[later]\n" +
		"This message carries:\n" +
		"- image 1 (image/png, 20 bytes): /mnt/session/uploads/om_post/image-1.png, also attached here as an image\n" +
		"- image 2 (image/gif, 14 bytes): /mnt/session/uploads/om_post/image-2.gif, also attached here as an image"
	if body(got) != want {
		t.Errorf("posted:\n%s\nwant:\n%s", body(got), want)
	}
	if shown := w.server.shown(1); len(shown) != 2 || !strings.HasPrefix(shown[1], "image base64 image/gif, the file /mnt/session/uploads/om_post/image-2.gif: GIF89a") {
		t.Errorf("shown to the model: %q", shown)
	}
	if sess := w.server.sessionN(1); sess.title != "# Plan" {
		t.Errorf("session title %q", sess.title)
	}
	w.finish(1, 1, "Read.")

	// A link in plain text is the text. The platform does not open the document.
	got = w.posted(1, 2, privateText("om_text", "ou_a", "看一下 https://example.feishu.cn/wiki/W1k1?table=tbl1 和 https://example.feishu.cn/base/B4se"))
	if body(got) != "看一下 https://example.feishu.cn/wiki/W1k1?table=tbl1 和 https://example.feishu.cn/base/B4se" {
		t.Errorf("posted: %s", got)
	}
}

func TestAFileIsSavedUnderItsOwnName(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.modelReadsImages(true)
	w.feishu.has("om_1", "file_a", "file", pdfBytes)
	got := w.posted(1, 1, private("om_1", "file", `{"file_key":"file_a","file_name":"季度 报告 (终版).pdf"}`))
	if want := "This message carries:\n- 季度 报告 (终版).pdf (20 bytes): /mnt/session/uploads/om_1/季度_报告__终版_.pdf"; body(got) != want {
		t.Errorf("posted:\n%s\nwant:\n%s", body(got), want)
	}
	// A PDF is a file like any other: nothing but text and images is put before the model.
	if shown := w.server.shown(1); len(shown) != 0 {
		t.Errorf("shown to the model: %q", shown)
	}
	if files := w.server.mounted(1); !reflect.DeepEqual(files, map[string]string{"/mnt/session/uploads/om_1/季度_报告__终版_.pdf": string(pdfBytes)}) {
		t.Errorf("the session's files: %q", files)
	}
	w.finish(1, 1, "Two pages.")

	// A recording and a video are files too; the recording has no name of its own.
	w.feishu.has("om_2", "file_b", "file", []byte("OggS\x00-speech-"))
	if got := w.posted(1, 2, private("om_2", "audio", `{"file_key":"file_b","duration":2000}`)); body(got) != "This message carries:\n- audio 1 (application/ogg, 13 bytes): /mnt/session/uploads/om_2/audio-1.ogg" {
		t.Errorf("a recording:\n%s", got)
	}
	w.finish(1, 2, "Heard.")
	w.feishu.has("om_3", "file_c", "file", []byte("-frames-"))
	if got := w.posted(1, 3, private("om_3", "media", `{"file_key":"file_c","image_key":"img_cover","file_name":"demo.mp4","duration":2000}`)); body(got) != "This message carries:\n- demo.mp4 (8 bytes): /mnt/session/uploads/om_3/demo.mp4" {
		t.Errorf("a video:\n%s", got)
	}

	// A name is one path segment whatever Feishu sent, and stays readable.
	for name, want := range map[string]string{
		"../../etc/passwd":                "_.._etc_passwd",
		"a b\n$(rm -rf ~)`x`;'\".txt":     "a_b___rm_-rf____x____.txt",
		".bashrc":                         "bashrc",
		"...":                             "file",
		`C:\Users\me\报告 v2.docx`:          "C__Users_me_报告_v2.docx",
		strings.Repeat("长", 150) + ".pdf": strings.Repeat("长", 96) + ".pdf",
	} {
		if got := safeName(name); got != want || strings.ContainsAny(got, "/\\ \n") {
			t.Errorf("safeName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestAReplyCarriesTheMessageItRepliesTo(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.modelReadsImages(true)
	w.feishu.messages["om_said"] = Message{MessageID: "om_said", SenderID: "ou_b", SenderType: "user", Kind: "text",
		Content: `{"text":"@_user_1 the budget is 40k\nper quarter"}`, Mentions: []Mention{{Key: "@_user_1", OpenID: "ou_jelly", Name: "Jelly"}}}
	w.feishu.messages["om_pic"] = Message{MessageID: "om_pic", ParentID: "om_older", SenderID: "ou_b", SenderType: "user", Kind: "image", Content: `{"image_key":"img_p"}`}
	w.feishu.messages["om_bundle"] = Message{MessageID: "om_bundle", SenderID: "ou_b", SenderType: "user", Kind: "merge_forward", Content: `{"content":"Merged and Forwarded Message"}`}
	w.feishu.has("om_pic", "img_p", "image", pngBytes)

	// A text message: quoted, marked, before the person's own words.
	got := w.posted(1, 1, replyingTo("om_said", privateText("om_1", "ou_a", "is that right?")))
	if want := "It replies to message om_said from ou_b, which says:\n> @Jelly the budget is 40k\n> per quarter\nThe reply itself:\nis that right?"; body(got) != want {
		t.Errorf("a reply to text:\n%s\nwant:\n%s", body(got), want)
	}
	w.finish(1, 1, "Yes.")

	// An image message: its image is handled as the person's own would be. What that
	// message replies to in turn is not read.
	got = w.posted(1, 2, replyingTo("om_pic", privateText("om_2", "ou_a", "what is this?")))
	want := "It replies to message om_pic from ou_b, itself a reply to an earlier message that is not included.\n" +
		"The message replied to carries:\n- image 1 (image/png, 20 bytes): /mnt/session/uploads/om_pic/image-1.png, also attached here as an image\n" +
		"The reply itself:\nwhat is this?"
	if body(got) != want {
		t.Errorf("a reply to an image:\n%s\nwant:\n%s", body(got), want)
	}
	if shown, files := w.server.shown(1), w.server.mounted(1); len(shown) != 1 || files["/mnt/session/uploads/om_pic/image-1.png"] != string(pngBytes) {
		t.Errorf("the quoted image: shown %q, files %q", shown, files)
	}
	w.feishu.mu.Lock()
	if n := w.feishu.asked["om_older"]; n != 0 {
		t.Errorf("the message before the quoted one was read %d times", n)
	}
	w.feishu.mu.Unlock()
	w.finish(1, 2, "A picture.")

	// The same message quoted again: its file is the session's already.
	w.posted(1, 3, replyingTo("om_pic", privateText("om_3", "ou_a", "and the corner?")))
	if n := w.server.uploads; n != 1 {
		t.Errorf("%d uploads for one image quoted twice", n)
	}
	w.finish(1, 3, "A logo.")

	// What the session has is named, not fetched: the Agent's own answer, and a message above.
	card := w.feishu.sent()[0].CardID
	if got := w.posted(1, 4, replyingTo(card, privateText("om_4", "ou_a", "why?"))); body(got) != "It replies to your answer to message om_1.\nwhy?" {
		t.Errorf("a reply to the Agent's answer:\n%s", got)
	}
	w.finish(1, 4, "Because.")
	if got := w.posted(1, 5, replyingTo("om_2", privateText("om_5", "ou_a", "this one"))); body(got) != "It replies to message om_2, which is above in this conversation.\nthis one" {
		t.Errorf("a reply to an earlier message of the conversation:\n%s", got)
	}
	w.finish(1, 5, "I see.")
	if n := w.noteCount(); n != 0 {
		t.Errorf("%d notes although everything was passed on", n)
	}

	// A message the bot cannot read, and one of a type that is not passed on: both sides are told.
	got = w.posted(1, 6, replyingTo("om_gone", privateText("om_6", "ou_a", "see above")))
	if want := "see above\nNot passed on to you:\n- the message replied to: Feishu refused it (code 230110)"; body(got) != want {
		t.Errorf("a reply to a message the bot cannot read:\n%s", body(got))
	}
	waitFor(t, "the note about the unreadable message", func() bool {
		return strings.Contains(w.feishu.card(7), "· 被回复的消息：飞书拒绝提供（code 230110）")
	})
	w.finish(1, 6, "I cannot see it.")
	got = w.posted(1, 7, replyingTo("om_bundle", privateText("om_7", "ou_a", "summarise")))
	if !strings.HasSuffix(got, "summarise\nNot passed on to you:\n- the message replied to: messages of the type merge_forward are not passed on") {
		t.Errorf("a reply to a merged forward:\n%s", got)
	}
	waitFor(t, "the note about the type", func() bool {
		return strings.Contains(w.feishu.card(9), "暂不支持转交 merge_forward 类型的消息")
	})

	// After /clear the earlier answers are another session's: they are fetched like any message.
	w.finish(1, 8, "I cannot.")
	w.say("om_clear", "ou_a", "/clear")
	got = w.posted(2, 1, replyingTo(card, privateText("om_8", "ou_a", "again?")))
	if !strings.Contains(got, "Not passed on to you:\n- the message replied to:") {
		t.Errorf("a reply to an answer of a cleared conversation:\n%s", got)
	}
}

func TestInATopicOnlyAForeignFirstMessageIsQuoted(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.feishu.messages["om_theirs"] = Message{MessageID: "om_theirs", SenderID: "ou_c", SenderType: "user", Kind: "file", Content: `{"file_key":"file_r","file_name":"report.pdf"}`}
	w.feishu.has("om_theirs", "file_r", "file", pdfBytes)
	deliver := func(m Message) { w.feishu.deliver(t, testApp, m) }
	asked := func(id string) int {
		w.feishu.mu.Lock()
		defer w.feishu.mu.Unlock()
		return w.feishu.asked[id]
	}

	// Someone's file, and a reply to it that mentions the bot and says nothing else.
	deliver(replyingTo("om_theirs", groupText("om_1", "", "ou_a", "@_user_1", atBot)))
	waitFor(t, "the mention under the file", func() bool { return len(w.server.posts(1)) == 1 })
	want := "It replies to message om_theirs from ou_c.\nThe message replied to carries:\n- report.pdf (20 bytes): /mnt/session/uploads/om_theirs/report.pdf"
	if got := body(w.server.posts(1)[0]); got != want {
		t.Errorf("a mention under a file:\n%s\nwant:\n%s", got, want)
	}
	if sent := w.feishu.sent(); len(sent) != 1 || sent[0].To != "om_theirs" || !sent[0].InThread {
		t.Errorf("cards: %+v", sent)
	}
	w.finish(1, 1, "It is a report.")
	// Every later message of the topic replies to the file as well; that says nothing new.
	deliver(replyingTo("om_theirs", groupText("om_2", "", "ou_a", "and page two?")))
	waitFor(t, "the follow-up", func() bool { return len(w.server.posts(1)) == 2 })
	if got := body(w.server.posts(1)[1]); got != "and page two?" || asked("om_theirs") != 1 {
		t.Errorf("a follow-up in the topic: %q, the first message read %d times", got, asked("om_theirs"))
	}
	w.finish(1, 2, "A table.")
	// A mention alone in a topic that exists says nothing at all.
	deliver(replyingTo("om_theirs", groupText("om_3", "", "ou_a", "@_user_1", atBot)))
	settle()
	if w.stored("om_3") {
		t.Error("an empty mention in an existing topic was taken")
	}

	// A topic the bot was mentioned into: its first message is the person's own.
	deliver(groupText("om_mine", "", "ou_a", "@_user_1 hello", atBot))
	waitFor(t, "the second topic", func() bool { return len(w.server.posts(2)) == 1 })
	w.finish(2, 3, "Hi.")
	deliver(replyingTo("om_mine", groupText("om_5", "", "ou_a", "more")))
	waitFor(t, "its follow-up", func() bool { return len(w.server.posts(2)) == 2 })
	if got := body(w.server.posts(2)[1]); got != "more" || asked("om_mine") != 0 {
		t.Errorf("a follow-up in the person's own topic: %q, the first message read %d times", got, asked("om_mine"))
	}
}

func TestWhatCannotBePassedOnIsSaidToBothSides(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.modelReadsImages(false)
	turn := 0
	// send delivers a message, then returns what the Agent was told and the note the person got.
	send := func(m Message) (agent, person string) {
		t.Helper()
		turn++
		cards := len(w.feishu.sent())
		agent = w.posted(1, turn, m)
		waitFor(t, "the note for "+m.MessageID, func() bool { return len(w.feishu.sent()) == cards+2 })
		sent := w.feishu.sent()
		if sent[cards+1].To != m.MessageID {
			t.Errorf("the note for %s answers %s", m.MessageID, sent[cards+1].To)
		}
		var note struct {
			Body struct {
				Elements []struct {
					Text struct{ Tag, Content string }
				}
			}
		}
		_ = json.Unmarshal([]byte(w.feishu.card(cards+2)), &note)
		if len(note.Body.Elements) != 1 || note.Body.Elements[0].Text.Tag != "plain_text" {
			t.Errorf("the note is not plain text: %s", w.feishu.card(cards+2))
			return agent, ""
		}
		w.finish(1, cards+1, "Noted.")
		return body(agent), note.Body.Elements[0].Text.Content
	}
	file := func(id, key, name string) Message {
		return private(id, "file", fmt.Sprintf(`{"file_key":%q,"file_name":%q}`, key, name))
	}

	// Larger than a file of a session may be.
	w.feishu.has("om_big", "file_big", "file", make([]byte, 33<<20))
	agent, person := send(file("om_big", "file_big", "big.zip"))
	if agent != "Not passed on to you:\n- big.zip: it is 33.0 MB, and a file of a session may be 32 MB at most" ||
		person != "以下内容没有转交给 Agent：\n· big.zip：大小为 33.0 MB，超过了 32 MB 的上限" {
		t.Errorf("a file over the server's limit:\n%s\n%s", agent, person)
	}
	// Larger than Feishu lets a bot download.
	w.feishu.fails("file_huge", fmt.Errorf("%w: code 234037", ErrTooLarge))
	agent, person = send(file("om_huge", "file_huge", "huge.iso"))
	if agent != "Not passed on to you:\n- huge.iso: it is 100 MB or more, which Feishu does not let a bot download" || !strings.Contains(person, "· huge.iso：不小于 100 MB，飞书不允许机器人下载") {
		t.Errorf("a file over Feishu's limit:\n%s\n%s", agent, person)
	}
	// A download that fails is tried three times, and then said to have failed.
	w.feishu.fails("file_flaky", errors.New("connection reset"))
	agent, person = send(file("om_flaky", "file_flaky", "notes.txt"))
	if agent != "Not passed on to you:\n- notes.txt: the download failed (connection reset)" || !strings.Contains(person, "· notes.txt：下载失败（connection reset）") {
		t.Errorf("a failed download:\n%s\n%s", agent, person)
	}
	w.feishu.mu.Lock()
	if n := w.feishu.asked["file_flaky"]; n != 3 {
		t.Errorf("a failing download was tried %d times", n)
	}
	w.feishu.mu.Unlock()
	// The app has no scope for it.
	w.feishu.fails("img_x", fmt.Errorf("%w: code 99991672", ErrNoPermission))
	agent, person = send(private("om_scope", "image", `{"image_key":"img_x"}`))
	if agent != "Not passed on to you:\n- image 1: the bot's Feishu app lacks the permission to read messages (im:message:readonly)" ||
		!strings.Contains(person, "· 图片 1：机器人的飞书应用没有读取消息的权限（im:message:readonly），请在飞书开放平台为应用开通") {
		t.Errorf("a missing scope:\n%s\n%s", agent, person)
	}
	// A type that is not passed on.
	agent, person = send(private("om_sticker", "sticker", `{"file_key":"file_s"}`))
	if agent != "Not passed on to you:\n- this message: messages of the type sticker are not passed on" || !strings.Contains(person, "· 这条消息：暂不支持转交 sticker 类型的消息") {
		t.Errorf("a sticker:\n%s\n%s", agent, person)
	}
	// The server does not take the file.
	w.feishu.has("om_full", "file_f", "file", pdfBytes)
	w.server.edit(func() { w.server.full = "The space has used all of its storage." })
	agent, person = send(file("om_full", "file_f", "a.pdf"))
	if agent != "Not passed on to you:\n- a.pdf: the server did not take it (The space has used all of its storage.)" || !strings.Contains(person, "· a.pdf：服务端没有接收（The space has used all of its storage.）") {
		t.Errorf("a file the server refuses:\n%s\n%s", agent, person)
	}
	w.server.edit(func() { w.server.full = "" })

	// What does arrive is not held back by what does not: the text and the image of a post
	// whose second image cannot be downloaded.
	w.feishu.has("om_mixed", "img_ok", "image", pngBytes)
	agent, person = send(private("om_mixed", "post", `{"title":"","content":[[{"tag":"text","text":"compare"},{"tag":"img","image_key":"img_ok"},{"tag":"img","image_key":"img_lost"}]]}`))
	want := "compare[image 1][image 2]\nThis message carries:\n- image 1 (image/png, 20 bytes): /mnt/session/uploads/om_mixed/image-1.png\n" +
		"Not passed on to you:\n- image 2: Feishu refused it (code 234003)"
	if agent != want || person != "以下内容没有转交给 Agent：\n· 图片 2：飞书拒绝提供（code 234003）" {
		t.Errorf("a post with one image lost:\n%s\n%s", agent, person)
	}
	if files := w.server.mounted(1); len(files) != 1 || w.server.uploads != 1 {
		t.Errorf("the session's files: %q after %d uploads", files, w.server.uploads)
	}
}

func TestWithoutASandboxAnImageIsOnlyShownAndAFileIsRefused(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.server.edit(func() { w.server.sandbox = false })
	w.modelReadsImages(true)
	w.feishu.has("om_1", "img_a", "image", pngBytes)
	w.feishu.has("om_2", "file_a", "file", pdfBytes)
	w.feishu.has("om_3", "img_b", "image", pngBytes)

	got := w.posted(1, 1, private("om_1", "image", `{"image_key":"img_a"}`))
	if want := "This message carries:\n- image 1 (image/png, 20 bytes): attached here as an image. It is not saved as a file: this installation has no sandbox running for the Agent to open files in"; body(got) != want {
		t.Errorf("an image without a sandbox:\n%s", body(got))
	}
	// It is no file of the session, so the image names none.
	if shown := w.server.shown(1); !reflect.DeepEqual(shown, []string{"image base64 image/png: " + string(pngBytes)}) {
		t.Errorf("shown to the model: %q", shown)
	}
	w.finish(1, 1, "A picture.")
	if n := w.noteCount(); n != 0 {
		t.Errorf("%d notes for an image the model was shown", n)
	}

	got = w.posted(1, 2, private("om_2", "file", `{"file_key":"file_a","file_name":"a.pdf"}`))
	if want := "Not passed on to you:\n- a.pdf: this installation has no sandbox running for the Agent to open files in"; body(got) != want {
		t.Errorf("a file without a sandbox:\n%s", body(got))
	}
	waitFor(t, "the note about the file", func() bool {
		return strings.Contains(w.feishu.card(3), "· a.pdf：此安装没有正在运行的沙箱，Agent 打不开文件")
	})
	w.finish(1, 2, "I cannot open it.")

	// Neither a sandbox nor a model that reads images: the image cannot be passed on at all.
	w.modelReadsImages(false)
	got = w.posted(1, 3, private("om_3", "image", `{"image_key":"img_b"}`))
	if want := "Not passed on to you:\n- image 1: this installation has no sandbox running for the Agent to open files in"; body(got) != want {
		t.Errorf("an image with neither:\n%s", body(got))
	}
	if w.server.uploads != 0 || len(w.server.shown(1)) != 0 {
		t.Errorf("%d uploads, shown %q", w.server.uploads, w.server.shown(1))
	}
}

// An image is shown to the model while the message's images fit; the rest are files only.
func TestOnlySoMuchIsShownToTheModelDirectly(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.modelReadsImages(true)
	image := func(mb int) []byte { return append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, mb<<20)...) }
	w.feishu.has("om_1", "img_3", "image", image(3))
	w.feishu.has("om_1", "img_6", "image", image(6))
	w.feishu.has("om_1", "img_4", "image", image(4))
	w.feishu.has("om_1", "img_2", "image", image(2))
	w.feishu.has("om_1", "img_bmp", "image", []byte("BM-a-bitmap-"))
	got := w.posted(1, 1, private("om_1", "post", `{"content":[[{"tag":"img","image_key":"img_3"},{"tag":"img","image_key":"img_6"},{"tag":"img","image_key":"img_4"},{"tag":"img","image_key":"img_2"},{"tag":"img","image_key":"img_bmp"}]]}`))
	var shown []string
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "- ") {
			shown = append(shown, fmt.Sprint(strings.HasSuffix(line, "also attached here as an image")))
		}
	}
	// 3 MB fits, 6 MB is more than one image may be, 3+4 fits, 2 more would not, and a
	// bitmap is not a type a model is shown.
	if want := []string{"true", "false", "true", "false", "false"}; !reflect.DeepEqual(shown, want) || len(w.server.shown(1)) != 2 || len(w.server.mounted(1)) != 5 {
		t.Errorf("shown %v, want %v; %d image blocks, %d files", shown, want, len(w.server.shown(1)), len(w.server.mounted(1)))
	}
}

// The server does not take the message for a while. Posting is tried again without
// downloading again, and after a restart without attaching again.
func TestPostingAgainDoesNotFetchOrAttachAgain(t *testing.T) {
	w := newWorld(t)
	w.addBot()
	w.feishu.has("om_1", "file_a", "file", pdfBytes)
	w.server.edit(func() { w.server.down = 1 })
	w.feishu.deliver(t, testApp, private("om_1", "post", `{"content":[[{"tag":"text","text":"two things"},{"tag":"media","file_key":"file_a"},{"tag":"img","image_key":"img_lost"}]]}`))
	turnedAway := func(n int) func() bool {
		return func() bool {
			w.server.mu.Lock()
			defer w.server.mu.Unlock()
			return w.server.down > n
		}
	}
	asked := func() int {
		w.feishu.mu.Lock()
		defer w.feishu.mu.Unlock()
		return w.feishu.asked["file_a"]
	}
	waitFor(t, "posting to be tried three times", turnedAway(3))
	if n := asked(); n != 1 {
		t.Errorf("the file was downloaded %d times while posting was tried again", n)
	}
	// What was composed is gone with the plugin; that the file is attached is not.
	w.start()
	waitFor(t, "posting to be tried after the restart", turnedAway(5))
	w.server.edit(func() { w.server.down = 0 })
	waitFor(t, "the message to be posted", func() bool { return len(w.server.posts(1)) == 1 })
	settle()
	if files := w.server.mounted(1); asked() != 2 || w.server.uploads != 1 || len(files) != 1 || len(w.server.posts(1)) != 1 || w.server.sessionCount() != 1 {
		t.Errorf("%d downloads, %d uploads, files %q, %d posts, %d sessions", asked(), w.server.uploads, files, len(w.server.posts(1)), w.server.sessionCount())
	}
	if got := body(w.server.posts(1)[0]); !strings.Contains(got, "two things[video 1][image 1]\nThis message carries:\n- video 1 (application/pdf, 20 bytes): /mnt/session/uploads/om_1/video-1") {
		t.Errorf("posted:\n%s", got)
	}
	if n, cards := w.noteCount(), len(w.feishu.sent()); n != 1 || cards != 2 {
		t.Errorf("%d notes and %d cards for one message", n, cards)
	}
}
