package feishu

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// viewOf builds what a turn has shown from its events.
func viewOf(events ...string) view {
	var v view
	for _, raw := range events {
		var ev sessionEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			panic(err)
		}
		v.apply(ev)
	}
	return v
}

// elements returns the tags of a card's body and its header title.
func cardShape(t *testing.T, card string) (title string, tags []string) {
	t.Helper()
	var c struct {
		Schema string
		Header struct{ Title struct{ Content string } }
		Body   struct{ Elements []struct{ Tag string } }
	}
	if err := json.Unmarshal([]byte(card), &c); err != nil || c.Schema != "2.0" || len(c.Body.Elements) == 0 {
		t.Fatalf("not a card with a body: %v %s", err, card)
	}
	for _, el := range c.Body.Elements {
		tags = append(tags, el.Tag)
	}
	return c.Header.Title.Content, tags
}

func TestARunningCardShowsTheLatestSteps(t *testing.T) {
	events := []string{evSay("Checking the build.")}
	for i := 1; i <= 6; i++ {
		events = append(events, evTool(fmt.Sprintf("toolu_%d", i), "bash", fmt.Sprintf(`{"command":"make step-%d","description":"build"}`, i)))
	}
	card := turnCard(false, cardRunning, viewOf(events...), "")
	title, tags := cardShape(t, card)
	// The text said before the tools stays visible while nothing newer was said.
	if title != "处理中 · 6 步" || strings.Join(tags, ",") != "markdown,markdown,markdown,markdown,markdown" || !strings.Contains(card, "Checking the build.") {
		t.Errorf("running card: %s %v %s", title, tags, card)
	}
	for i := 1; i <= 6; i++ {
		if got, want := strings.Contains(card, fmt.Sprintf("make step-%d", i)), i > 2; got != want {
			t.Errorf("step %d on the running card: %v", i, got)
		}
	}
	if title, _ := cardShape(t, turnCard(true, cardRunning, viewOf(events...), "")); title != "Working · 6 steps" {
		t.Errorf("a Lark bot's running card is titled %q", title)
	}
	// Nothing to show yet is still a card Feishu takes.
	if _, tags := cardShape(t, turnCard(false, cardRunning, view{}, "")); len(tags) != 1 {
		t.Errorf("empty running card: %v", tags)
	}
}

func TestAToolCallIsOneLine(t *testing.T) {
	for _, c := range []struct{ event, want string }{
		{evTool("t", "bash", `{"description":"list","command":"ls\n  -la   /tmp"}`), "<font color='grey'>bash</font> ls -la /tmp"},
		// Without a command, the first argument as the model wrote it.
		{evTool("t", "read", `{"path":"/workspace/a.txt","limit":20}`), "<font color='grey'>read</font> /workspace/a.txt"},
		{evTool("t", "grep", `{"limit":20,"pattern":"x"}`), "<font color='grey'>grep</font> 20"},
		{evTool("t", "noargs", `{}`), "<font color='grey'>noargs</font>"},
		// Markup in an argument stays text.
		{evTool("t", "bash", "{\"command\":\"echo `id` <b>\"}"), "<font color='grey'>bash</font> echo 'id' b"},
		{`{"id":"t","type":"agent.mcp_tool_use","name":"search","mcp_server_name":"docs","input":{"query":"q"}}`, "<font color='grey'>docs · search</font> q"},
	} {
		if got := viewOf(c.event).Steps[0].Line; got != c.want {
			t.Errorf("%s\n got %q\nwant %q", c.event, got, c.want)
		}
	}
	long := viewOf(evTool("t", "bash", `{"command":"`+strings.Repeat("好", 200)+`"}`)).Steps[0].Line
	if !strings.HasSuffix(long, "…") || columns(long) > lineColumns+len("<font color='grey'></font>")+1 {
		t.Errorf("a long command is not clipped to one line: %d columns", columns(long))
	}
}

func TestALargeCardIsClippedAndSaysSo(t *testing.T) {
	var events []string
	for i := 1; i <= 400; i++ {
		events = append(events, evTool(fmt.Sprintf("toolu_%d", i), "bash", fmt.Sprintf(`{"command":"echo %d %s"}`, i, strings.Repeat("长", 40))))
	}
	events = append(events, evSay(strings.Repeat("很长的回复。", 3000)))
	v := viewOf(events...)
	for _, status := range []string{cardRunning, cardCompleted, cardFailed, cardStopped, cardWaiting} {
		card := turnCard(false, status, v, "原因")
		if len(card) > cardBudget {
			t.Errorf("%s card is %d bytes, over Feishu's limit", status, len(card))
		}
		cardShape(t, card)
	}
	card := turnCard(false, cardCompleted, v, "")
	// The reply is cut with a note; the step count stays true; the oldest steps go first.
	if !strings.Contains(card, "内容较长，已截取") || !strings.Contains(card, "处理过程（400 步）") {
		t.Errorf("clipped card lacks its notes: %.300s", card)
	}
	if !strings.Contains(card, "echo 400 ") || strings.Contains(card, "echo 1 ") {
		t.Error("the newest step must stay and the oldest go")
	}
	var left int
	if _, err := fmt.Sscanf(card[strings.Index(card, "更早的 "):], "更早的 %d 步已省略", &left); err != nil || left < 100 || left >= 400 {
		t.Errorf("the card does not say how many steps were left out: %d %v", left, err)
	}
	if kept := strings.Count(card, "echo "); kept+left != 400 {
		t.Errorf("%d steps shown and %d said to be left out, of 400", kept, left)
	}
}

func TestMarkdownImagesNeverReachACard(t *testing.T) {
	v := viewOf(evSay("See ![the chart](outputs/chart.png) and ![](https://example.com/x.png)."))
	card := turnCard(false, cardCompleted, v, "")
	if strings.Contains(card, "![") || !strings.Contains(card, "（图片：the chart）") {
		t.Errorf("Feishu rejects a card with a Markdown image it has no key for: %s", card)
	}
}

func TestStoppedMergedAndPlainCards(t *testing.T) {
	v := viewOf(evSay("Half way."), evTool("toolu_1", "bash", `{"command":"sleep 9"}`), evResult("toolu_1", true))
	stopped := turnCard(false, cardStopped, v, "")
	if title, tags := cardShape(t, stopped); title != "已停止" || strings.Join(tags, ",") != "markdown,hr,collapsible_panel" || !strings.Contains(stopped, "Half way.") || !strings.Contains(stopped, "已按要求停止") {
		t.Errorf("stopped card: %s", stopped)
	}
	if !strings.Contains(stopped, "<font color='red'>失败</font>") {
		t.Errorf("a failed step is not marked: %s", stopped)
	}
	// A card whose turn a later message joined keeps what it showed, and says nothing more
	// unless it showed nothing.
	merged := turnCard(false, cardMerged, v, "")
	if title, tags := cardShape(t, merged); title != "已并入下一条" || strings.Join(tags, ",") != "markdown,hr,collapsible_panel" || !strings.Contains(merged, "Half way.") || strings.Contains(merged, "结果见下一条回复") {
		t.Errorf("merged card: %s", merged)
	}
	silent := viewOf(evTool("toolu_1", "bash", `{"command":"sleep 9"}`))
	if title, tags := cardShape(t, turnCard(false, cardMerged, silent, "")); title != "已并入下一条" || strings.Join(tags, ",") != "collapsible_panel" {
		t.Errorf("merged card of steps only: %s %v", title, tags)
	}
	if empty := turnCard(false, cardMerged, view{}, ""); !strings.Contains(empty, "结果见下一条回复。") {
		t.Errorf("merged card of nothing: %s", empty)
	}
	en := turnCard(true, cardFailed, v, failureReason(true, "retries_exhausted", view{Error: "fetch failed"}))
	for _, want := range []string{"Failed", "This did not finish. Reason: the model call failed, also after retrying. fetch failed", "Send another message to try again.", "Steps (1)"} {
		if !strings.Contains(en, want) {
			t.Errorf("English failed card lacks %q: %s", want, en)
		}
	}
	if got := waitingReason(true, v, []string{"toolu_1"}); !strings.Contains(got, "always allow") {
		t.Errorf("waiting reason: %s", got)
	}
	// The plain card carries the same result with nothing for Feishu to parse.
	plain := plainCard(false, cardStopped, v, "")
	if _, tags := cardShape(t, plain); strings.Join(tags, ",") != "div" || strings.Contains(plain, "font") || !strings.Contains(plain, "Half way.") || !strings.Contains(plain, "已按要求停止") {
		t.Errorf("plain card: %s", plain)
	}
}

func TestCommandsAreRecognisedExactly(t *testing.T) {
	for _, text := range []string{"/clear", " /clear\n", "**/clear**", "`/stop`", "~~/stop~~", "_/help_"} {
		if command(text) == "" {
			t.Errorf("%q is not taken as a command", text)
		}
	}
	for _, text := range []string{"/clear now", "please /stop", "/answer x", "**重点** 明天开会", "/"} {
		if got := command(text); got != "" {
			t.Errorf("%q is taken as the command %s", text, got)
		}
	}
}
