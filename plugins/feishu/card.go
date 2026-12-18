package feishu

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

// What a card says about its turn.
const (
	cardRunning   = "running"
	cardCompleted = "completed"
	cardFailed    = "failed"
	cardStartOver = "start_over"
	cardStopped   = "stopped"
	cardWaiting   = "waiting" // stopped for a tool confirmation or a custom tool result
	cardMerged    = "merged"  // a later message joined the turn, and its card goes on with it
	cardDropped   = "dropped" // not run: too old to answer, or Feishu refused the card
)

const (
	// Feishu rejects a card above about 30 KB of JSON.
	cardBudget = 28000
	bodyBudget = 12000
	// A running card folds the older rows and leaves the most recent ones open.
	recentSteps = 4
	// Steps kept for a turn. More than fit in a card anyway.
	maxSteps = 300
)

// view is what a turn has produced so far, built from its events in order.
type view struct {
	Preparing bool
	Metrics   string
	Text      string // the Agent's text since its last tool call
	Before    string // its text before that, shown while nothing follows
	Steps     []step // thinking markers and tool calls, oldest first
	Skipped   int    // older steps no longer in Steps

	Model, FallbackModel, ThinkingLevel string
}

type step struct {
	ID, Name                       string
	Start, End                     time.Time
	Thinking, Done, Failed, Custom bool
}

func (v *view) apply(ev sessionEvent) {
	if ev.Model.ID != "" && ev.ThreadID == "" {
		v.Model, v.FallbackModel, v.ThinkingLevel = ev.Model.ID, ev.FallbackModel.ID, ev.ThinkingLevel
	}
	switch ev.Type {
	case "agent.message":
		if t := ev.text(); t != "" {
			v.Text = strings.TrimSpace(v.Text + "\n\n" + t)
		}
	case "agent.thinking":
		// Only the fact that the model thought, never what it thought.
		v.Steps = append(v.Steps, step{Thinking: true})
	case "agent.tool_use", "agent.mcp_tool_use", "agent.custom_tool_use":
		if v.Text != "" {
			v.Before, v.Text = v.Text, ""
		}
		v.Steps = append(v.Steps, step{ID: ev.ID, Name: ev.Name, Start: ev.At, Custom: ev.Type == "agent.custom_tool_use"})
	case "agent.tool_result", "agent.mcp_tool_result":
		for i := len(v.Steps) - 1; i >= 0; i-- {
			st := &v.Steps[i]
			if st.ID != "" && (st.ID == ev.ToolUseID || st.ID == ev.MCPToolUseID) {
				st.Failed, st.Done, st.End = ev.IsError, true, ev.At
				break
			}
		}
	}
	if len(v.Steps) > maxSteps {
		v.Steps, v.Skipped = v.Steps[1:], v.Skipped+1
	}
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

func (v view) answer() string {
	if v.Text == "" {
		return v.Before
	}
	return v.Text
}

// Use the same signal for the orange question card and the next reply in its topic.
// A question is a normal answer. It grants no tool permissions.
func questionBody(text string) (string, bool) {
	head, rest, _ := strings.Cut(text, "\n")
	switch strings.Trim(head, " #*：:「」\r") {
	case "需要你补充信息", "Input needed":
		rest = strings.TrimSpace(rest)
		return rest, rest != ""
	}
	return "", false
}

// cardText is a turn's status line, its colour, and what it has to say. reason is the cause
// of a failure in plain words, or for a waiting card what the turn waits for.
func cardText(english bool, status string, v view, reason string) (title, color, body string) {
	total := v.Skipped + len(v.Steps)
	var notice string
	text := v.answer()
	text = markdownImage.ReplaceAllStringFunc(text, func(m string) string {
		alt := markdownImage.FindStringSubmatch(m)[1]
		return pick(english, "（图片："+alt+"）", "(image: "+alt+")")
	})
	switch status {
	case cardRunning:
		title, color = pick(english, "处理中", "Working"), "blue"
		stage := pick(english, "正在思考", "Thinking")
		switch {
		case v.Preparing:
			stage = pick(english, "正在准备工作环境", "Preparing the environment")
		case v.Text != "":
			stage = pick(english, "正在整理回复", "Writing a reply")
		case len(v.Steps) > 0 && !v.Steps[len(v.Steps)-1].Thinking:
			stage = pick(english, "正在整理结果", "Reviewing results")
			for _, st := range v.Steps {
				if !st.Thinking && !st.Done {
					stage = pick(english, "正在运行", "Running tools")
					break
				}
			}
		}
		body = text
		if total > 0 {
			title += " · " + stage + " · " + stepCount(english, total)
		} else if body == "" {
			body = "**" + stage + "**"
		}
	case cardCompleted:
		title, color = pick(english, "已完成", "Done"), "green"
		body = text
		if question, ok := questionBody(text); ok {
			title, color = pick(english, "需要你补充信息", "Input needed"), "orange"
			body, notice = question, grey(pick(english, "直接回复这条消息即可继续。", "Reply here to continue."))
		}
		if body == "" {
			body = pick(english, "已完成处理。", "Finished.")
		}
	case cardStopped:
		title, color = pick(english, "已停止", "Stopped"), "grey"
		body, notice = text, grey(pick(english, "已按要求停止。", "Stopped as asked."))
	case cardMerged:
		title, color = pick(english, "已并入下一条", "Merged into the next message"), "grey"
		body = text
		if body == "" && total == 0 {
			body = grey(pick(english, "结果见下一条回复。", "The result is in the next reply."))
		}
	case cardWaiting:
		title, color = pick(english, "需要处理", "Needs a change"), "orange"
		body, notice = text, reason
	case cardStartOver:
		title, color = pick(english, "执行失败", "Failed"), "red"
		body, notice = text, reason
	default:
		title, color = pick(english, "执行失败", "Failed"), "red"
		body = text
		notice = excerpt(reason, bodyBudget/2, english) +
			"\n\n" + grey(pick(english, "直接再发一条消息即可重试。", "Send another message to try again."))
	}
	// Reserve space for the action the sender can take, even on the plain fallback.
	if notice != "" {
		body = excerpt(body, bodyBudget-jsonSize(notice)-4, english)
		return title, color, strings.TrimSpace(body + "\n\n" + notice)
	}
	return title, color, excerpt(body, bodyBudget, english)
}

func stepCount(english bool, n int) string {
	if english && n == 1 {
		return "1 step"
	}
	return fmt.Sprintf(pick(english, "%d 步", "%d steps"), n)
}

func markdown(text string) map[string]string {
	return map[string]string{"tag": "markdown", "content": text}
}

// Consecutive tool calls share one row. Keep arguments and results out of
// the card, including the part that is initially folded in a group chat.
func actions(english, running bool, calls []step) any {
	var lines []string
	var failed int
	var lastEnd time.Time
	bash, done := true, true
	for _, st := range calls {
		bash = bash && st.Name == "bash"
		if st.End.After(lastEnd) {
			lastEnd = st.End
		}
		line := pick(english, "调用工具", "Tool call")
		switch st.Name {
		case "bash":
			line = pick(english, "运行命令", "Run command")
		case "read":
			line = pick(english, "读取文件", "Read file")
		case "web_fetch":
			line = pick(english, "读取网页", "Fetch page")
		case "write", "edit":
			line = pick(english, "编辑文件", "Edit file")
		case "grep", "glob":
			line = pick(english, "搜索文件", "Search files")
		}
		line = grey(line)
		switch {
		case st.Failed:
			failed++
			line += " <font color='red'>" + pick(english, "失败", "Failed") + "</font>"
		case !st.Done:
			done = false
			label := pick(english, "未完成", "Incomplete")
			if running {
				label = pick(english, "进行中", "In progress")
			}
			line += " " + grey(label)
		}
		if st.Done && !st.Start.IsZero() && !st.End.Before(st.Start) {
			line += " " + grey(fmt.Sprintf("%.1fs", st.End.Sub(st.Start).Seconds()))
		}
		lines = append(lines, line)
	}
	if len(lines) == 1 {
		return markdown(lines[0])
	}
	label := pick(english, "调用 %d 次工具", "%d tool calls")
	if bash {
		label = pick(english, "运行 %d 条命令", "%d commands")
	}
	title := grey(fmt.Sprintf(label, len(lines)))
	if failed > 0 {
		title += fmt.Sprintf(" <font color='red'>"+pick(english, "失败 %d 次", "%d failed")+"</font>", failed)
	}
	if !done && running {
		title += " " + grey(pick(english, "进行中", "In progress"))
	} else if done && !calls[0].Start.IsZero() && !lastEnd.Before(calls[0].Start) {
		title += " " + grey(fmt.Sprintf("%.1fs", lastEnd.Sub(calls[0].Start).Seconds()))
	}
	if n := len(lines) - 16; n > 0 {
		lines = append([]string{omitted(english, n)}, lines[n:]...)
	}
	return panel(title, []any{markdown(strings.Join(lines, "\n"))}, false)
}

func omitted(english bool, n int) string {
	return grey(fmt.Sprintf(pick(english, "更早的 %d 步已省略", "%d earlier steps left out"), n))
}

func (v view) footer(english bool, status string) string {
	if status == cardMerged {
		return ""
	}
	label := func(s string) string {
		r := []rune(strings.TrimSpace(telemetry.ScrubModelLabel(s)))
		for i, c := range r {
			if unicode.IsControl(c) || c == '\u2028' || c == '\u2029' {
				r[i] = ' '
			}
		}
		if len(r) > 128 {
			return string(r[:127]) + "…"
		}
		return string(r)
	}
	var parts []string
	if model := label(v.Model); model != "" {
		if fallback := label(v.FallbackModel); fallback != "" {
			model += fmt.Sprintf(pick(english, "（已切换到备用模型 %s）", " (switched to fallback model %s)"), fallback)
		}
		parts = append(parts, pick(english, "模型 ", "Model ")+model)
	}
	if level := label(v.ThinkingLevel); level != "" {
		parts = append(parts, pick(english, "思考 ", "Thinking ")+level)
	}
	return strings.TrimSpace(strings.Join(parts, " · ") + "\n" + v.Metrics)
}

// turnCard updates one card in place. Give the answer and footer priority
// over older steps, leaving room for the header and both levels of panels.
func turnCard(english bool, status string, v view, reason string) string {
	title, color, body := cardText(english, status, v, reason)
	footer := v.footer(english, status)
	running := status == cardRunning
	var rows []any
	budget := cardBudget - jsonSize(body) - jsonSize(footer) - 2400
	end := len(v.Steps)
	for end > 0 && len(rows) < 40 {
		i := end - 1
		var row any
		if v.Steps[i].Thinking {
			row = markdown(grey(pick(english, "思考", "Thinking")))
		} else {
			for i > 0 && !v.Steps[i-1].Thinking {
				i--
			}
			row = actions(english, running, v.Steps[i:end])
		}
		budget -= len(toJSON(row)) + 1
		if budget < 0 {
			break
		}
		rows = append(rows, row)
		end = i
	}
	slices.Reverse(rows)
	if n := end + v.Skipped; n > 0 {
		rows = append([]any{markdown(omitted(english, n))}, rows...)
	}

	var elements []any
	if body != "" {
		elements = append(elements, markdown(body))
	}
	rule := map[string]string{"tag": "hr"}
	if running {
		if n := len(rows) - recentSteps; n > 0 {
			elements = append(elements, panel(grey(pick(english, "更早的步骤", "Earlier steps")), rows[:n], true), rule)
			rows = rows[n:]
		}
		elements = append(elements, rows...)
		if footer != "" {
			elements = append(elements, rule)
		}
	} else {
		if body != "" && (len(rows) > 0 || footer != "") {
			elements = append(elements, rule)
		}
		if status == cardFailed {
			for i := len(v.Steps) - 1; i >= 0; i-- {
				if v.Steps[i].Failed {
					elements = append(elements, actions(english, false, v.Steps[i:i+1]))
					break
				}
			}
		}
		if len(rows) > 0 {
			label := pick(english, "处理过程 · ", "Progress · ") + stepCount(english, len(v.Steps)+v.Skipped)
			elements = append(elements, panel(grey(label), rows, true))
		}
	}
	if footer != "" {
		// Model names and provider-defined levels are literal text, not card markup.
		elements = append(elements, map[string]any{"tag": "div", "text": map[string]string{
			"tag": "plain_text", "content": footer, "text_size": "notation", "text_color": "grey",
		}})
	}
	return toJSON(map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true, "summary": map[string]string{"content": title}},
		"header": map[string]any{"title": map[string]string{"tag": "plain_text", "content": title}, "template": color},
		"body":   map[string]any{"padding": "12px 16px 12px 16px", "vertical_spacing": "6px", "elements": elements},
	})
}

func panel(title string, children []any, block bool) map[string]any {
	p := map[string]any{
		"tag": "collapsible_panel", "expanded": false, "vertical_spacing": "4px",
		"padding": pick(block, "0px 0px 4px 0px", "0px 12px 8px 12px"),
		"header": map[string]any{
			"title": map[string]string{"tag": "markdown", "content": title},
			"width": "fill", "padding": pick(block, "2px 0px 2px 0px", "8px 12px 8px 12px"),
			"icon":          map[string]string{"tag": "standard_icon", "token": "down-small-ccm_outlined", "size": "16px 16px"},
			"icon_position": "right", "icon_expanded_angle": -180,
		},
		"elements": children,
	}
	if block {
		p["background_color"] = "grey-50"
		p["border"] = map[string]string{"color": "grey-50", "corner_radius": "8px"}
	}
	return p
}

var fontTag = regexp.MustCompile(`</?font[^>]*>`)

// plainCard is a turn's result with nothing Feishu has to parse: no Markdown and no steps.
// It is what a person gets when Feishu does not take the full card.
func plainCard(english bool, status string, v view, reason string) string {
	title, color, body := cardText(english, status, v, reason)
	body = fontTag.ReplaceAllString(body, "")
	if footer := v.footer(english, status); footer != "" {
		body = strings.TrimSpace(body + "\n\n" + footer)
	}
	return toJSON(map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{"title": map[string]string{"tag": "plain_text", "content": title}, "template": color},
		"body":   map[string]any{"elements": []any{map[string]any{"tag": "div", "text": map[string]string{"tag": "plain_text", "content": body}}}},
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

// A single stop may ask for both tool approvals and client-supplied results.
func waitingReason(english bool, v view, eventIDs []string) string {
	var questions, custom int
	for _, st := range v.Steps {
		if st.Custom && slices.Contains(eventIDs, st.ID) {
			if st.Name == "ask_user" {
				questions++
			} else {
				custom++
			}
		}
	}
	var reasons []string
	if len(eventIDs) == 0 || len(eventIDs) > questions+custom {
		reasons = append(reasons, pick(english, "工具调用需要先确认，飞书里暂时无法审批。", "A tool call needs approval. Chat replies cannot grant it."))
	}
	if questions > 0 {
		reasons = append(reasons, pick(english, "Agent 正在等待回答，飞书无法提交该工具的结果。", "The agent needs an answer through a tool that chat cannot respond to."))
	}
	if custom > 0 {
		reasons = append(reasons, pick(english, "自定义工具正在等待外部程序返回结果。", "A custom tool is waiting for a result from an external program."))
	}
	return strings.Join(append(reasons, pick(english, "请在 OAC 中查看这个会话。", "Check the session in OAC.")), " ")
}

func engineRemovedReason(english bool) string {
	return pick(english, "这个对话用的引擎已经下线。发送 /clear 开始新对话。", "The engine this conversation ran on was removed. Send /clear to start a new conversation.")
}

// A provider error can echo requests. Only local explanations belong in a chat.
func failureReason(english bool, stop string) string {
	switch stop {
	case "retries_exhausted":
		return pick(english, "调用模型没有成功，请在 OAC 中检查模型配置和会话记录。", "The model call failed. Check the model and session in OAC.")
	case "max_turns":
		return pick(english, "步数到了上限，Agent 在完成前停下了。", "The agent reached its step limit before finishing.")
	default:
		return pick(english, "会话意外结束，请在 OAC 中查看详情。", "The session ended unexpectedly. Check the session in OAC.")
	}
}
