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

func TestCardModelSettings(t *testing.T) {
	v := view{Model: "vendor/model-v1", ThinkingLevel: "off", Metrics: "TPS 12.0"}
	for _, render := range []func(bool, string, view, string) string{turnCard, plainCard} {
		for _, status := range []string{cardRunning, cardWaiting, cardCompleted, cardStopped, cardFailed} {
			card := render(true, status, v, "")
			if !strings.Contains(card, `Model vendor/model-v1 · Thinking off\nTPS 12.0`) {
				t.Errorf("%s: %s", status, card)
			}
		}
		if strings.Contains(render(true, cardMerged, v, ""), v.Model) {
			t.Error("a merged card should only point to the next reply")
		}
	}
	if got := (view{Metrics: "TPS —"}).footer(false, cardCompleted); got != "TPS —" {
		t.Fatal("invented settings on a legacy event:", got)
	}
	// A message may join a turn after the switch or replay an older switch
	// that has the two model aliases but no effort.
	v = viewOf(`{"type":"user.message","model":{"id":"main"},"fallback_model":{"id":"backup"},"thinking_level":"high"}`)
	if got := plainCard(true, cardFailed, v, ""); !strings.Contains(got, "Model main (switched to fallback model backup) · Thinking high") {
		t.Fatal(got)
	}
	v = viewOf(`{"type":"session.model_switched","model":{"id":"main"},"fallback_model":{"id":"backup"}}`)
	if got := v.footer(false, cardRunning); got != "模型 main（已切换到备用模型 backup）" {
		t.Fatal(got)
	}
	prefix := "task-instruct-v1  " + strings.Repeat("字", 109)
	v.Model, v.FallbackModel = prefix+"A", prefix+"B"
	if got := v.footer(false, cardCompleted); got != "模型 "+v.Model+"（已切换到备用模型 "+v.FallbackModel+"）" {
		t.Fatal(got)
	}
	v.FallbackModel = "backup/sk-example-secret"
	v.Model = "a\n<at id=all></at>" + strings.Repeat("字", cardBudget)
	v.ThinkingLevel = "sk-example-secret"
	card := turnCard(false, cardCompleted, v, "")
	if len(card) > cardBudget || strings.Contains(card, v.ThinkingLevel) || !strings.Contains(card, `"tag":"plain_text","text_color":"grey"`) {
		t.Fatal("model label must be bounded plain text with secrets removed")
	}
}

func TestARunningCardGroupsCallsAndFoldsEarlierSteps(t *testing.T) {
	events := []string{evSay("Checking the build.")}
	for i := range 3 {
		events = append(events, `{"type":"agent.thinking","thinking":"private notes"}`)
		for j := range 2 {
			id := fmt.Sprintf("toolu_%d_%d", i, j)
			events = append(events, evTool(id, "bash", `{"command":"make private"}`))
			if i != 2 || j == 0 {
				events = append(events, evResult(id, i == 0))
			}
		}
	}
	card := turnCard(false, cardRunning, viewOf(events...), "")
	title, tags := cardShape(t, card)
	if title != "处理中 · 正在运行 · 9 步" || strings.Join(tags, ",") != "markdown,collapsible_panel,hr,markdown,collapsible_panel,markdown,collapsible_panel" || !strings.Contains(card, "Checking the build.") {
		t.Fatalf("running card: %s %v %s", title, tags, card)
	}
	if strings.Contains(card, "private") || !strings.Contains(card, "更早的步骤") || strings.Count(card, "运行 2 条命令") != 3 || !strings.Contains(card, "失败 2 次") {
		t.Errorf("progress: %s", card)
	}
	en := turnCard(true, cardRunning, viewOf(events...), "")
	if title, _ := cardShape(t, en); title != "Working · Running tools · 9 steps" || strings.Contains(en, "思考") || !strings.Contains(en, "Earlier steps") {
		t.Errorf("Lark: %s", en)
	}
	if _, tags := cardShape(t, turnCard(false, cardRunning, view{}, "")); len(tags) != 1 {
		t.Errorf("empty running card: %v", tags)
	}
}

func TestToolStepsShowDurationWithoutArgumentsOrOutput(t *testing.T) {
	v := viewOf(
		`{"id":"r","type":"agent.tool_use","name":"read","input":{"path":"/private/file"},"processed_at":"2026-01-01T00:00:01Z"}`,
		`{"type":"agent.tool_result","tool_use_id":"r","content":[{"type":"text","text":"private output"}],"processed_at":"2026-01-01T00:00:02.200Z"}`,
		evTool("w", "web_fetch", `{"url":"https://example.org/private"}`),
		`{"id":"m","type":"agent.mcp_tool_use","name":"search","mcp_server_name":"docs","input":{"query":"private"},"processed_at":"2026-01-01T00:00:02.300Z"}`,
		`{"type":"agent.mcp_tool_result","mcp_tool_use_id":"m","is_error":true,"processed_at":"2026-01-01T00:00:03.400Z"}`,
	)
	for _, status := range []string{cardRunning, cardCompleted, cardFailed, cardWaiting} {
		c := turnCard(false, status, v, "")
		if strings.Contains(c, "private") || !strings.Contains(c, "读取文件") || !strings.Contains(c, "1.2s") || !strings.Contains(c, "1.1s") || !strings.Contains(c, "读取网页") || !strings.Contains(c, "失败 1 次") {
			t.Fatal(c)
		}
	}
}

func TestALargeCardIsClippedAndSaysSo(t *testing.T) {
	var events []string
	for i := range 400 {
		name := "bash"
		if i == 0 {
			name = "read"
		}
		if i == 399 {
			name = "web_fetch"
		}
		events = append(events, evTool(fmt.Sprintf("toolu_%d", i), name, `{"command":"private"}`))
	}
	events = append(events, evSay(strings.Repeat("很长的回复。", 3000)))
	v := viewOf(events...)
	card := turnCard(false, cardCompleted, v, "")
	if !strings.Contains(card, "内容较长，已截取") || !strings.Contains(card, "处理过程 · 400 步") || !strings.Contains(card, "读取网页") || strings.Contains(card, "读取文件") {
		t.Errorf("clipped card lacks its notes or latest step: %.300s", card)
	}
	if strings.Count(card, "运行命令") != 15 || !strings.Contains(card, "更早的 100 步已省略") || !strings.Contains(card, "更早的 284 步已省略") {
		t.Error("the card does not account for all omitted steps")
	}
	for i := range v.Steps {
		v.Steps[i].Thinking = i%3 == 0
	}
	for _, status := range []string{cardRunning, cardCompleted, cardStopped, cardFailed, cardWaiting, cardMerged} {
		got := turnCard(false, status, v, "原因")
		if len(got) > cardBudget || strings.Contains(got, "private") {
			t.Errorf("%s card: %d bytes", status, len(got))
		}
		cardShape(t, got)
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
	en := turnCard(true, cardFailed, v, failureReason(true, "retries_exhausted"))
	for _, want := range []string{"Failed", "The model call failed. Check the model and session in OAC.", "Send another message to try again.", "Progress · 1 step"} {
		if !strings.Contains(en, want) {
			t.Errorf("English failed card lacks %q: %s", want, en)
		}
	}
	if got := waitingReason(true, v, []string{"toolu_1"}); !strings.Contains(got, "Chat replies cannot grant") {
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

func TestQuestionHeadingOnlyChangesTheCompletedCard(t *testing.T) {
	v := viewOf(evSay("Input needed\n\nWhich team?"))
	for _, render := range []func(bool, string, view, string) string{turnCard, plainCard} {
		c := render(true, cardCompleted, v, "")
		if title, _ := cardShape(t, c); title != "Input needed" || !strings.Contains(c, "Reply here to continue.") || !strings.Contains(c, "Which team?") {
			t.Fatal(c)
		}
		if title, _ := cardShape(t, render(true, cardWaiting, v, "review")); title != "Needs a change" {
			t.Fatal("a heading displaced a permission request")
		}
	}
	for _, reply := range []string{"Input needed", "The heading is Input needed\nThanks.", "All done.\n需要你补充信息"} {
		if title, _ := cardShape(t, turnCard(false, cardCompleted, viewOf(evSay(reply)), "")); title != "已完成" {
			t.Fatal(reply)
		}
	}
}

func TestLongBodyKeepsTheActionNeeded(t *testing.T) {
	v := viewOf(evSay("Input needed\n" + strings.Repeat("很长", 4000)))
	for _, tc := range []struct{ status, reason, want string }{
		{cardCompleted, "", "直接回复"},
		{cardWaiting, waitingReason(false, v, nil), "飞书里暂时无法审批"},
		{cardFailed, "网络超时", "网络超时"},
		{cardStopped, "", "已按要求停止"},
	} {
		for _, render := range []func(bool, string, view, string) string{turnCard, plainCard} {
			got := render(false, tc.status, v, tc.reason)
			if !strings.Contains(got, tc.want) || len(got) > cardBudget {
				t.Errorf("%s lost %q", tc.status, tc.want)
			}
		}
	}
}

func TestAskUserDoesNotInviteToolApprovalInChat(t *testing.T) {
	v := viewOf(`{"id":"ask","type":"agent.custom_tool_use","name":"ask_user","input":{"question":"private"}}`)
	c := turnCard(false, cardWaiting, v, waitingReason(false, v, []string{"ask"}))
	if !strings.Contains(c, "OAC") || strings.Contains(c, "去掉") || strings.Contains(c, "直接回复") || strings.Contains(c, "private") {
		t.Fatal(c)
	}
}

func TestAQuestionAndAnApprovalCanBePendingTogether(t *testing.T) {
	v := viewOf(`{"id":"ask","type":"agent.custom_tool_use","name":"ask_user"}`, evTool("bash", "bash", "{}"))
	v.Metrics = "TPS 40.0 · 沙箱 — · 总耗时 6.00s"
	for _, render := range []func(bool, string, view, string) string{turnCard, plainCard} {
		c := render(false, cardWaiting, v, waitingReason(false, v, []string{"ask", "bash"}))
		if !strings.Contains(c, "需要先确认") || !strings.Contains(c, "等待回答") || !strings.Contains(c, v.Metrics) || strings.Contains(c, "直接回复") {
			t.Fatal(c)
		}
	}
}
