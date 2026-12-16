package feishu

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// What a card says about its turn.
const (
	cardQueued    = "queued"
	cardRunning   = "running"
	cardCompleted = "completed"
	cardFailed    = "failed"
	cardStopped   = "stopped"
	cardWaiting   = "waiting" // stopped for a tool confirmation or a custom tool result
	cardDropped   = "dropped" // cancelled before it started
)

const (
	// Feishu rejects a card above about 30 KB of JSON.
	cardBudget = 28000
	bodyBudget = 12000
	// A running card shows only the latest steps; the full list comes with the result.
	recentSteps = 4
	// Steps kept for a turn. More than fit in a card anyway.
	maxSteps    = 300
	lineColumns = 60
)

// view is what a turn has produced so far, built from its events in order.
type view struct {
	Text    string // the Agent's text since its last tool call
	Before  string // its text before that, shown while nothing follows
	Steps   []step // tool calls, oldest first
	Skipped int    // older steps no longer in Steps
	Error   string // the last error the session reported
}

type step struct {
	ID     string
	Line   string
	Failed bool
	Custom bool // a custom tool: its result has to come from outside
}

func (v *view) apply(ev sessionEvent) {
	switch ev.Type {
	case "agent.message":
		if t := ev.text(); t != "" {
			v.Text = strings.TrimSpace(v.Text + "\n\n" + t)
		}
	case "agent.tool_use", "agent.mcp_tool_use", "agent.custom_tool_use":
		if v.Text != "" {
			v.Before, v.Text = v.Text, ""
		}
		v.Steps = append(v.Steps, step{ID: ev.ID, Line: toolLine(ev), Custom: ev.Type == "agent.custom_tool_use"})
		if len(v.Steps) > maxSteps {
			v.Steps, v.Skipped = v.Steps[1:], v.Skipped+1
		}
	case "agent.tool_result", "agent.mcp_tool_result":
		for i := len(v.Steps) - 1; i >= 0 && ev.IsError; i-- {
			if id := v.Steps[i].ID; id == ev.ToolUseID || id == ev.MCPToolUseID {
				v.Steps[i].Failed = true
				break
			}
		}
	case "session.error":
		if ev.Error != nil {
			v.Error = ev.Error.Message
		}
	}
}

// toolLine is a tool call on one line: the tool, then its command or first argument.
func toolLine(ev sessionEvent) string {
	name := ev.Name
	if ev.MCPServer != "" {
		name = ev.MCPServer + " · " + name
	}
	var args map[string]json.RawMessage
	_ = json.Unmarshal(ev.Input, &args)
	arg := args["command"]
	if arg == nil {
		// The first argument as the model wrote it; a map would lose that order.
		dec := json.NewDecoder(bytes.NewReader(ev.Input))
		if _, err := dec.Token(); err == nil && dec.More() {
			if _, err := dec.Token(); err == nil {
				_ = dec.Decode(&arg)
			}
		}
	}
	detail := string(arg)
	var s string
	if json.Unmarshal(arg, &s) == nil {
		detail = s
	}
	// Markdown and Feishu tags stay literal inside a line.
	detail = strings.NewReplacer("<", "", ">", "", "`", "'").Replace(clip(detail, lineColumns-columns(name)))
	return strings.TrimSpace("<font color='grey'>" + name + "</font> " + detail)
}

// Wide (CJK and full-width) characters take two columns in a card.
func columns(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x1100 && !(r >= 0x2000 && r <= 0x206f) {
			n++
		}
		n++
	}
	return n
}

// clip puts s on one line of at most limit columns.
func clip(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if columns(s) <= limit {
		return s
	}
	var b strings.Builder
	used := 0
	for _, r := range s {
		used += columns(string(r))
		if used > limit-1 {
			break
		}
		b.WriteRune(r)
	}
	return b.String() + "…"
}

// toJSON encodes a card. Cards are full of <font> tags; left unescaped they take a sixth of
// the room, which is room for more steps.
func toJSON(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

// jsonSize is the room s takes inside a card.
func jsonSize(s string) int { return len(toJSON(s)) - 2 }

// excerpt cuts s to limit bytes of JSON and says so when it had to.
func excerpt(s string, limit int, english bool) string {
	if jsonSize(s) <= limit {
		return s
	}
	note := pick(english, "\n\n…（内容较长，已截取）", "\n\n… (long reply, cut here)")
	cut, size := 0, 0
	for i, r := range s {
		size += jsonSize(string(r))
		if size > limit-jsonSize(note) {
			break
		}
		cut = i + utf8.RuneLen(r)
	}
	return s[:cut] + note
}

// Feishu reads a Markdown image as an image key and rejects the whole card for one it does
// not know, so an image becomes its description.
var markdownImage = regexp.MustCompile(`!\[([^\]\n]*)\]\([^)\n]*\)`)

func pick(english bool, zh, en string) string {
	if english {
		return en
	}
	return zh
}

func grey(s string) string { return "<font color='grey'>" + s + "</font>" }

// cardText is a turn's status line, its colour, and what it has to say. reason is the cause
// of a failure in plain words, or for a waiting card what the turn waits for.
func cardText(english bool, status string, v view, reason string) (title, color, body string) {
	total := v.Skipped + len(v.Steps)
	text := v.Text
	if text == "" {
		text = v.Before
	}
	text = markdownImage.ReplaceAllStringFunc(text, func(m string) string {
		alt := markdownImage.FindStringSubmatch(m)[1]
		return pick(english, "（图片："+alt+"）", "(image: "+alt+")")
	})
	switch status {
	case cardQueued:
		title, color = pick(english, "排队中", "Queued"), "grey"
		body = pick(english, "前一条消息处理完后开始。", "Starts when the previous message is done.")
	case cardRunning:
		title, color = pick(english, "处理中", "Working"), "blue"
		if total > 0 {
			title += pick(english, fmt.Sprintf(" · %d 步", total), fmt.Sprintf(" · %d steps", total))
		}
		body = text
		if body == "" && total == 0 {
			// A card needs a body.
			body = grey(pick(english, "正在处理，请稍候。", "Working on it."))
		}
	case cardCompleted:
		title, color = pick(english, "已完成", "Done"), "green"
		body = text
		if body == "" {
			body = pick(english, "已完成处理。", "Finished.")
		}
	case cardStopped:
		title, color = pick(english, "已停止", "Stopped"), "grey"
		body = strings.TrimSpace(text + "\n\n" + grey(pick(english, "已按要求停止。", "Stopped as asked.")))
	case cardDropped:
		title, color = pick(english, "已取消", "Cancelled"), "grey"
		body = pick(english, "这条消息还没开始处理就被取消了。", "This message was cancelled before it started.")
	case cardWaiting:
		title, color = pick(english, "需要处理", "Needs a change"), "orange"
		body = strings.TrimSpace(text + "\n\n" + reason)
	default:
		title, color = pick(english, "执行失败", "Failed"), "red"
		body = strings.TrimSpace(text + "\n\n" + pick(english, "这次没有完成。原因：", "This did not finish. Reason: ") + reason +
			"\n\n" + grey(pick(english, "直接再发一条消息即可重试。", "Send another message to try again.")))
	}
	return title, color, excerpt(body, bodyBudget, english)
}

// turnCard draws the one card of a turn: a coloured status line, the Agent's text, and its
// tool calls, the latest few while it runs and all of them, folded, once it has ended.
func turnCard(english bool, status string, v view, reason string) string {
	title, color, body := cardText(english, status, v, reason)
	total := v.Skipped + len(v.Steps)

	lines := make([]string, len(v.Steps))
	for i, st := range v.Steps {
		lines[i] = st.Line
		if st.Failed {
			lines[i] += " <font color='red'>" + pick(english, "失败", "failed") + "</font>"
		}
	}
	skipped := v.Skipped
	build := func() string {
		var elements []any
		if body != "" {
			elements = append(elements, map[string]any{"tag": "markdown", "content": body})
		}
		shown := lines
		if skipped > 0 {
			shown = append([]string{grey(pick(english, fmt.Sprintf("更早的 %d 步已省略", skipped), fmt.Sprintf("%d earlier steps left out", skipped)))}, lines...)
		}
		switch {
		case len(lines) == 0 || status == cardQueued || status == cardDropped:
		case status == cardRunning:
			for _, line := range lines[max(0, len(lines)-recentSteps):] {
				elements = append(elements, map[string]any{"tag": "markdown", "content": line})
			}
		default:
			elements = append(elements, map[string]any{"tag": "hr"}, panel(
				grey(pick(english, fmt.Sprintf("处理过程（%d 步）", total), fmt.Sprintf("Steps (%d)", total))), strings.Join(shown, "\n")))
		}
		return toJSON(map[string]any{
			"schema": "2.0",
			// update_multi lets the card be updated in place.
			"config": map[string]any{"update_multi": true, "summary": map[string]string{"content": title}},
			"header": map[string]any{"title": map[string]string{"tag": "plain_text", "content": title}, "template": color},
			"body":   map[string]any{"padding": "12px 16px 12px 16px", "vertical_spacing": "6px", "elements": elements},
		})
	}
	card := build()
	// Too large: the oldest steps go first, and the card says how many.
	for over := len(card) - cardBudget; over > 0 && len(lines) > 0; over = len(card) - cardBudget {
		freed := 0
		for len(lines) > 0 && freed < over+200 {
			freed += jsonSize(lines[0]) + 2
			lines, skipped = lines[1:], skipped+1
		}
		card = build()
	}
	return card
}

// panel is a folded, tinted block: the steps of a finished turn.
func panel(title, content string) map[string]any {
	return map[string]any{
		"tag": "collapsible_panel", "expanded": false, "vertical_spacing": "4px", "padding": "0px 12px 8px 12px",
		"background_color": "grey-50", "border": map[string]string{"color": "grey-50", "corner_radius": "8px"},
		"header": map[string]any{
			"title": map[string]string{"tag": "markdown", "content": title},
			"width": "fill", "padding": "8px 12px 8px 12px",
			"icon":          map[string]string{"tag": "standard_icon", "token": "down-small-ccm_outlined", "size": "16px 16px"},
			"icon_position": "right", "icon_expanded_angle": -180,
		},
		"elements": []any{map[string]string{"tag": "markdown", "content": content}},
	}
}

var fontTag = regexp.MustCompile(`</?font[^>]*>`)

// plainCard is a turn's result with nothing Feishu has to parse: no Markdown and no steps.
// It is what a person gets when Feishu does not take the full card.
func plainCard(english bool, status string, v view, reason string) string {
	title, color, body := cardText(english, status, v, reason)
	return toJSON(map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{"title": map[string]string{"tag": "plain_text", "content": title}, "template": color},
		"body":   map[string]any{"elements": []any{map[string]any{"tag": "div", "text": map[string]string{"tag": "plain_text", "content": fontTag.ReplaceAllString(body, "")}}}},
	})
}

// noteCard is a short answer that is not a turn: a command's reply or a refusal.
func noteCard(text string) string {
	return toJSON(map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"body":   map[string]any{"elements": []any{map[string]string{"tag": "markdown", "content": text}}},
	})
}

// plainNote is a note that names things in Feishu's own words, such as files: nothing in it
// is read as Markdown.
func plainNote(text string) string {
	return toJSON(map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"body":   map[string]any{"elements": []any{map[string]any{"tag": "div", "text": map[string]string{"tag": "plain_text", "content": text}}}},
	})
}

// waitingReason says what a turn stopped for and what to change, since this version cannot
// answer from the chat.
func waitingReason(english bool, v view, eventIDs []string) string {
	for _, st := range v.Steps {
		for _, id := range eventIDs {
			if st.ID == id && st.Custom {
				return pick(english,
					"Agent 调用了一个自定义工具，要由外部程序把结果交回来，聊天里暂时做不到。要在飞书里使用这个 Agent，请从它的工具里去掉自定义工具，然后重新发送消息。",
					"The Agent called a custom tool, whose result has to be sent back by a program of yours; that cannot be done from this chat yet. To use this Agent here, remove the custom tool from its tools and send your message again.")
			}
		}
	}
	return pick(english,
		"Agent 要执行的工具需要先确认，聊天里暂时还不能确认。请把这个 Agent 的工具权限改成“始终允许”，然后重新发送消息。",
		"The Agent asked for confirmation before running a tool, and that cannot be given from this chat yet. Set the Agent's tool permission to always allow, then send your message again.")
}

// failureReason turns the way a turn stopped into plain words.
func failureReason(english bool, stop string, v view) string {
	switch {
	case stop == "retries_exhausted":
		return strings.TrimSpace(pick(english, "调用模型没有成功，重试后仍然失败。", "the model call failed, also after retrying.") + " " + v.Error)
	case stop == "max_turns":
		return pick(english, "步数到了上限，Agent 在完成前停下了。", "the Agent reached its step limit before finishing.")
	case v.Error != "":
		return v.Error
	}
	return pick(english, "对话以 "+stop+" 结束。", "the session stopped with "+stop+".")
}
