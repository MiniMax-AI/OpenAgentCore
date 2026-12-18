package feishu

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/testmysql"
)

// fakeFeishu stands in for Feishu behind the two interfaces: it keeps the cards bots send,
// lets a test deliver message events to a connected bot, and serves the messages and the
// message resources a test gives it.
type fakeFeishu struct {
	mu        sync.Mutex
	apps      map[string]string // app ID -> the secret Feishu knows
	handlers  map[string]func(context.Context, Message) error
	replies   []fakeReply
	notices   []struct{ root, text string }
	noticeErr error // simulated lost answer, after the reply reached the topic
	dropAck   bool  // the next update reaches Feishu but its acknowledgement is lost
	byUUID    map[string]string
	cards     map[string][]string    // card message ID -> every version, oldest first
	failSend  error                  // makes ReplyCard and UpdateCard fail
	refuse    func(card string) bool // cards Feishu will not take as an update
	recalled  map[string]bool        // messages that can no longer be replied to
	messages  map[string]Message     // what Fetch returns, by message ID
	resources map[string][]byte      // what Resource returns, by "message ID/key/kind"
	failures  map[string]error       // what Fetch (by message ID) or Resource (by key) fails with
	asked     map[string]int         // how often each resource or message was asked for
	tokens    map[string]string      // the tenant token each app is given, by app ID
}

type fakeReply struct {
	To       string
	InThread bool
	CardID   string
}

func newFakeFeishu() *fakeFeishu {
	return &fakeFeishu{apps: map[string]string{}, handlers: map[string]func(context.Context, Message) error{}, byUUID: map[string]string{}, cards: map[string][]string{}, recalled: map[string]bool{},
		messages: map[string]Message{}, resources: map[string][]byte{}, failures: map[string]error{}, asked: map[string]int{}, tokens: map[string]string{}}
}

// has gives a message an image or a file to serve; kind is "image" or "file".
func (f *fakeFeishu) has(messageID, key, kind string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resources[messageID+"/"+key+"/"+kind] = data
}

// fails makes Fetch of a message, or Resource of a key, fail with err; nil ends that.
func (f *fakeFeishu) fails(id string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures[id] = err
}

func (f *fakeFeishu) connect(appID, appSecret, brand string) (Operations, Transport) {
	return &fakeBot{f: f, appID: appID, secret: appSecret}, &fakeBot{f: f, appID: appID, secret: appSecret}
}

type fakeBot struct {
	f             *fakeFeishu
	appID, secret string
}

func (b *fakeBot) BotInfo(context.Context) (string, string, error) {
	b.f.mu.Lock()
	defer b.f.mu.Unlock()
	if want, ok := b.f.apps[b.appID]; !ok || want != b.secret {
		return "", "", errors.New("app access denied")
	}
	return "Bot of " + b.appID, "ou_bot_" + b.appID, nil
}

func (b *fakeBot) TenantToken(context.Context) (string, error) {
	b.f.mu.Lock()
	defer b.f.mu.Unlock()
	if want, ok := b.f.apps[b.appID]; !ok || want != b.secret {
		return "", errors.New("app access denied")
	}
	if t := b.f.tokens[b.appID]; t != "" {
		return t, nil
	}
	return "t-" + b.appID, nil
}

func (b *fakeBot) ReplyCard(_ context.Context, messageID string, inThread bool, card, uuid string) (string, string, error) {
	threadID := ""
	if inThread {
		threadID = "omt_" + messageID
	}
	b.f.mu.Lock()
	defer b.f.mu.Unlock()
	if b.f.failSend != nil {
		return "", "", b.f.failSend
	}
	if id := b.f.byUUID[uuid]; id != "" {
		return id, threadID, nil
	}
	if b.f.recalled[messageID] {
		return "", "", fmt.Errorf("%w: code 230011", ErrRefused)
	}
	id := fmt.Sprintf("om_card_%d", len(b.f.replies)+1)
	b.f.byUUID[uuid] = id
	b.f.replies = append(b.f.replies, fakeReply{To: messageID, InThread: inThread, CardID: id})
	b.f.cards[id] = []string{card}
	return id, threadID, nil
}

func (b *fakeBot) UpdateCard(_ context.Context, messageID, card string) error {
	b.f.mu.Lock()
	defer b.f.mu.Unlock()
	if b.f.failSend != nil {
		return b.f.failSend
	}
	if b.f.cards[messageID] == nil || (b.f.refuse != nil && b.f.refuse(card)) {
		return fmt.Errorf("%w: code 230099", ErrRefused)
	}
	b.f.cards[messageID] = append(b.f.cards[messageID], card)
	if b.f.dropAck {
		b.f.dropAck = false
		return errors.New("lost update acknowledgement")
	}
	return nil
}

func (b *fakeBot) ReplyText(_ context.Context, root, text, uuid string) (string, error) {
	b.f.mu.Lock()
	defer b.f.mu.Unlock()
	if b.f.byUUID[uuid] == "" {
		b.f.byUUID[uuid] = fmt.Sprintf("om_notice_%d", len(b.f.notices)+1)
		b.f.notices = append(b.f.notices, struct{ root, text string }{root, text})
	}
	return b.f.byUUID[uuid], b.f.noticeErr
}

func (b *fakeBot) Fetch(_ context.Context, messageID string) (Message, error) {
	b.f.mu.Lock()
	defer b.f.mu.Unlock()
	b.f.asked[messageID]++
	if err := b.f.failures[messageID]; err != nil {
		return Message{}, err
	}
	m, ok := b.f.messages[messageID]
	if !ok {
		return Message{}, fmt.Errorf("%w: code 230110", ErrRefused)
	}
	return m, nil
}

func (b *fakeBot) Resource(_ context.Context, messageID, key, kind string) ([]byte, error) {
	b.f.mu.Lock()
	defer b.f.mu.Unlock()
	b.f.asked[key]++
	if err := b.f.failures[key]; err != nil {
		return nil, err
	}
	data, ok := b.f.resources[messageID+"/"+key+"/"+kind]
	if !ok {
		// As Feishu: a key that is not of this message, or asked for as the wrong kind.
		return nil, fmt.Errorf("%w: code 234003", ErrRefused)
	}
	return data, nil
}

func (b *fakeBot) Run(ctx context.Context, handle func(context.Context, Message) error, state func(bool, error)) error {
	b.f.mu.Lock()
	b.f.handlers[b.appID] = handle
	b.f.mu.Unlock()
	state(true, nil)
	<-ctx.Done()
	b.f.mu.Lock()
	delete(b.f.handlers, b.appID)
	b.f.mu.Unlock()
	return ctx.Err()
}

// deliver hands a message event to the bot, as the long connection would.
func (f *fakeFeishu) deliver(t *testing.T, appID string, m Message) {
	t.Helper()
	var handle func(context.Context, Message) error
	waitFor(t, "the bot to connect", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		handle = f.handlers[appID]
		return handle != nil
	})
	if err := handle(context.Background(), m); err != nil {
		t.Fatalf("the event was not acknowledged: %v", err)
	}
}

// card returns the latest version of the nth card sent (from 1), as text to search in.
func (f *fakeFeishu) card(n int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n > len(f.replies) {
		return ""
	}
	versions := f.cards[f.replies[n-1].CardID]
	return versions[len(versions)-1]
}

// showing returns how many cards have said text, in any of their versions.
func (f *fakeFeishu) showing(text string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, versions := range f.cards {
		for _, card := range versions {
			if strings.Contains(card, text) {
				n++
				break
			}
		}
	}
	return n
}

func (f *fakeFeishu) sent() []fakeReply {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeReply(nil), f.replies...)
}

// fakeServer is the part of the OAC server's /v1 API the plugin uses. A test plays the
// Agent: it appends the events of a turn with emit.
type fakeServer struct {
	*httptest.Server
	mu       sync.Mutex
	agents   map[string][]named // by workspace
	envs     map[string][]named
	sessions map[string]*fakeSession
	order    []string // session IDs as created
	files    map[string]fakeFile
	uploads  int    // files ever uploaded
	images   *bool  // whether the one model reads images; nil: its record does not say
	sandbox  bool   // whether the installation has a sandbox online
	full     string // set: uploads are refused with this message
	down     int    // not 0: user messages are not taken, the server answers 503 and counts here
	reject   string // path on which to refuse a POST
	slowStop bool   // an interrupt stops the turn when the test emits it, not at once
}

type fakeFile struct {
	group, session, name string
	data                 []byte
}

type fakeSession struct {
	group, agent, environment, title string
	metadata                         map[string]string
	events                           []fakeEvent
	posts                            []string           // the text of each user message
	contents                         [][]map[string]any // and all of its blocks
	mounted                          map[string]string  // sandbox path -> file ID
	gone                             bool
}

// The one model of the fake server, which every agent uses.
const testModel = "model_1"

type fakeEvent struct {
	id   string
	json []byte
	// posted marks a user message where it was posted. As on the real server, the stream
	// shows it only where the Agent takes it in (take), under the same ID; until then it is
	// waiting.
	posted, waiting bool
}

const testToken = "plugin-secret"

func newFakeServer(t *testing.T) *fakeServer {
	s := &fakeServer{agents: map[string][]named{}, envs: map[string][]named{}, sessions: map[string]*fakeSession{}, files: map[string]fakeFile{}, sandbox: true}
	mux := http.NewServeMux()
	list := func(from map[string][]named) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			defer s.mu.Unlock()
			writeJSON(w, 200, map[string]any{"data": append([]named{}, from[r.Header.Get("X-OAC-Group-Id")]...)})
		}
	}
	mux.HandleFunc("GET /v1/agents", list(s.agents))
	mux.HandleFunc("GET /v1/environments", list(s.envs))
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Agent       string            `json:"agent"`
			Environment string            `json:"environment_id"`
			Title       string            `json:"title"`
			Metadata    map[string]string `json:"metadata"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		defer s.mu.Unlock()
		id := fmt.Sprintf("sess_%d", len(s.order)+1)
		s.sessions[id] = &fakeSession{group: r.Header.Get("X-OAC-Group-Id"), agent: req.Agent, environment: req.Environment, title: req.Title, metadata: req.Metadata, mounted: map[string]string{}}
		s.order = append(s.order, id)
		writeJSON(w, 200, map[string]string{"id": id})
	})
	mux.HandleFunc("GET /v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		sess := s.session(w, r)
		if sess == nil {
			return
		}
		resources := []map[string]string{}
		for path, file := range sess.mounted {
			resources = append(resources, map[string]string{"type": "file", "file_id": file, "mount_path": path})
		}
		writeJSON(w, 200, map[string]any{"id": r.PathValue("id"), "agent": map[string]any{"id": sess.agent, "model": map[string]string{"id": testModel}}, "resources": resources})
	})
	mux.HandleFunc("POST /v1/sessions/{id}/resources", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Type      string `json:"type"`
			FileID    string `json:"file_id"`
			MountPath string `json:"mount_path"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		defer s.mu.Unlock()
		sess := s.session(w, r)
		if sess == nil {
			return
		}
		// The real server's rules for a file's place in the sandbox.
		path, err := contracts.ValidateSessionFileMountPath(req.MountPath)
		file, ok := s.files[req.FileID]
		switch {
		case err != nil || path == "" || req.Type != "file" || !ok || file.group != sess.group:
			writeError(w, &apiError{Status: 400, Message: fmt.Sprintf("bad resource %+v: %v", req, err)})
		case sess.mounted[path] != "":
			writeError(w, &apiError{Status: 409, Message: "mount_path conflicts"})
		default:
			sess.mounted[path] = req.FileID
			writeJSON(w, 200, map[string]string{"id": "sesrsc_1"})
		}
	})
	mux.HandleFunc("GET /v1/models/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.PathValue("id") != testModel {
			writeError(w, &apiError{Status: 404, Message: "Model not found."})
			return
		}
		var capabilities any
		if s.images != nil {
			capabilities = map[string]any{"image_input": map[string]bool{"supported": *s.images}, "thinking": nil}
		}
		writeJSON(w, 200, map[string]any{"id": testModel, "capabilities": capabilities})
	})
	mux.HandleFunc("GET /v1/console/sandbox", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"online": s.sandbox, "provider": "fake"})
	})
	mux.HandleFunc("POST /v1/files", func(w http.ResponseWriter, r *http.Request) {
		file, header, err := r.FormFile("file")
		if err != nil {
			writeError(w, &apiError{Status: 400, Message: "multipart 'file' field is required"})
			return
		}
		data, _ := io.ReadAll(file)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.full != "" || len(data) > store.MaxFileUploadBytes {
			writeError(w, &apiError{Status: 400, Message: s.full})
			return
		}
		s.uploads++
		id := fmt.Sprintf("file_%d", s.uploads)
		s.files[id] = fakeFile{group: r.Header.Get("X-OAC-Group-Id"), session: r.FormValue("scope_id"), name: header.Filename, data: data}
		writeJSON(w, 200, map[string]string{"id": id})
	})
	mux.HandleFunc("DELETE /v1/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.files, r.PathValue("id"))
		writeJSON(w, 200, map[string]string{"id": r.PathValue("id")})
	})
	mux.HandleFunc("POST /v1/sessions/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Events []json.RawMessage `json:"events"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		defer s.mu.Unlock()
		sess := s.session(w, r)
		if sess == nil {
			return
		}
		var ev sessionEvent
		_ = json.Unmarshal(req.Events[0], &ev)
		if s.down > 0 && ev.Type == "user.message" {
			s.down++
			writeError(w, &apiError{Status: 503, Message: "try again"})
			return
		}
		running := sess.running()
		id := s.append(sess, req.Events[0])
		if ev.Type == "user.message" {
			sess.posted(req.Events[0])
		}
		// The builtin engine stops a running turn on an interrupt, taking in what waits first.
		if ev.Type == "user.interrupt" && running && !s.slowStop {
			sess.take()
			s.append(sess, json.RawMessage(`{"type":"session.status_idle","stop_reason":{"type":"interrupted"}}`))
		}
		var echo map[string]any
		_ = json.Unmarshal(req.Events[0], &echo)
		echo["id"] = id
		writeJSON(w, 200, map[string]any{"data": []any{echo}})
	})
	mux.HandleFunc("GET /v1/sessions/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		sess := s.session(w, r)
		if sess == nil {
			return
		}
		out, seen := []json.RawMessage{}, map[string]bool{}
		for i := len(sess.events) - 1; i >= 0; i-- {
			if ev := sess.events[i]; strings.Contains(string(ev.json), `"user.message"`) && !seen[ev.id] {
				seen[ev.id] = true
				out = append(out, ev.json)
			}
		}
		writeJSON(w, 200, map[string]any{"data": out})
	})
	mux.HandleFunc("GET /v1/sessions/{id}/events/stream", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		sess := s.session(w, r)
		s.mu.Unlock()
		if sess == nil {
			return
		}
		// Like the real server, the stream starts at a log position; it does not know the
		// ID of an event of a turn that is still running.
		next, err := strconv.Atoi(r.URL.Query().Get("after_seq"))
		if err != nil || r.Header.Get("Last-Event-ID") != "" {
			writeError(w, &apiError{Status: 400, Message: "Unknown Last-Event-ID"})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		for r.Context().Err() == nil {
			s.mu.Lock()
			gone := sess.gone
			var batch []fakeEvent
			if next < len(sess.events) {
				batch = append(batch, sess.events[next:]...)
				next = len(sess.events)
			}
			s.mu.Unlock()
			if gone {
				return // a deleted session's stream ends
			}
			for _, ev := range batch {
				if !ev.posted {
					fmt.Fprintf(w, "id: %s\nevent: x\ndata: %s\n\n", ev.id, ev.json)
				}
			}
			fmt.Fprint(w, "event: ping\ndata: {}\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(5 * time.Millisecond)
		}
	})
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-OAC-Plugin-Token") != testToken || r.Header.Get("X-OAC-Group-Id") == "" {
			t.Errorf("the plugin called %s %s without its token or a workspace", r.Method, r.URL.Path)
			w.WriteHeader(401)
			return
		}
		s.mu.Lock()
		reject := r.Method == "POST" && s.reject == r.URL.Path
		s.mu.Unlock()
		if reject {
			writeError(w, &apiError{Status: 400, Message: "request refused"})
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// session finds the session of the request in the caller's workspace; s.mu is held.
func (s *fakeServer) session(w http.ResponseWriter, r *http.Request) *fakeSession {
	sess := s.sessions[r.PathValue("id")]
	if sess == nil || sess.gone || sess.group != r.Header.Get("X-OAC-Group-Id") {
		writeError(w, &apiError{Status: 404, Message: "session not found"})
		return nil
	}
	return sess
}

func (s *fakeServer) append(sess *fakeSession, raw json.RawMessage) string {
	var ev map[string]any
	_ = json.Unmarshal(raw, &ev)
	// An event's position in the log is its place in the session; only some IDs show it.
	id, _ := ev["id"].(string)
	if id == "" {
		id = fmt.Sprintf("sevt_%d", len(sess.events)+1)
		ev["id"] = id
	}
	b, _ := json.Marshal(ev)
	sess.events = append(sess.events, fakeEvent{id: id, json: b})
	return id
}

func (sess *fakeSession) running() bool {
	for i := len(sess.events) - 1; i >= 0; i-- {
		switch {
		case strings.Contains(string(sess.events[i].json), `"session.status_idle"`):
			return false
		case strings.Contains(string(sess.events[i].json), `"user.message"`):
			return true
		}
	}
	return false
}

// posted marks the user message just appended as posted, and keeps what it says.
func (sess *fakeSession) posted(raw json.RawMessage) {
	last := &sess.events[len(sess.events)-1]
	last.posted, last.waiting = true, true
	var ev sessionEvent
	var blocks struct {
		Content []map[string]any `json:"content"`
	}
	_ = json.Unmarshal(raw, &ev)
	_ = json.Unmarshal(raw, &blocks)
	sess.posts, sess.contents = append(sess.posts, ev.text()), append(sess.contents, blocks.Content)
}

// post sends a user message to the nth session from outside the chat, as through the API.
func (s *fakeServer) post(n int, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[s.order[n-1]]
	raw, _ := json.Marshal(map[string]any{"type": "user.message", "content": []any{textBlock(text)}})
	s.append(sess, raw)
	sess.posted(raw)
}

// take is the Agent taking in the user messages that wait.
func (sess *fakeSession) take() {
	for i := range sess.events {
		if sess.events[i].waiting {
			sess.events[i].waiting = false
			sess.events = append(sess.events, fakeEvent{id: sess.events[i].id, json: sess.events[i].json})
		}
	}
}

// edit changes what the server has, e.g. its agents, while the plugin may be calling it.
func (s *fakeServer) edit(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// emit appends events to the nth session created (from 1), as the Agent's turn would. A
// turn starts by taking in the messages that wait; evTake takes in those that came since.
func (s *fakeServer) emit(n int, events ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[s.order[n-1]]
	for _, ev := range events {
		if ev == evRunning || ev == evTake {
			sess.take()
		}
		if ev != evTake {
			s.append(sess, json.RawMessage(ev))
		}
	}
}

// count returns how many events of a type the nth session has.
func (s *fakeServer) count(n int, typ string) int {
	sess := s.sessionN(n)
	s.mu.Lock()
	defer s.mu.Unlock()
	c := 0
	for _, ev := range sess.events {
		if strings.Contains(string(ev.json), `"type":"`+typ+`"`) && !ev.posted {
			c++
		}
	}
	return c
}

func (s *fakeServer) sessionN(n int) *fakeSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n > len(s.order) {
		return nil
	}
	return s.sessions[s.order[n-1]]
}

// posts returns the user messages the nth session has received.
func (s *fakeServer) posts(n int) []string {
	sess := s.sessionN(n)
	if sess == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), sess.posts...)
}

// shown returns the blocks after the text of the nth session's latest user message: what
// the model is shown directly.
func (s *fakeServer) shown(n int) []string {
	sess := s.sessionN(n)
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	if sess == nil || len(sess.contents) == 0 {
		return nil
	}
	for _, block := range sess.contents[len(sess.contents)-1][1:] {
		source, _ := block["source"].(map[string]any)
		data, _ := base64.StdEncoding.DecodeString(fmt.Sprint(source["data"]))
		out = append(out, fmt.Sprintf("%v %v %v: %s", block["type"], source["type"], source["media_type"], data))
	}
	return out
}

// mounted returns the nth session's files: where each is in the sandbox and what is in it.
func (s *fakeServer) mounted(n int) map[string]string {
	sess := s.sessionN(n)
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	if sess == nil {
		return out
	}
	for path, id := range sess.mounted {
		out[path] = string(s.files[id].data)
	}
	return out
}

func (s *fakeServer) sessionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.order)
}

// Events of a turn, as the real server sends them.
func evTool(id, name, input string) string {
	return fmt.Sprintf(`{"id":%q,"type":"agent.tool_use","name":%q,"input":%s}`, id, name, input)
}
func evResult(toolID string, failed bool) string {
	return fmt.Sprintf(`{"type":"agent.tool_result","tool_use_id":%q,"is_error":%v,"content":[{"type":"text","text":"out"}]}`, toolID, failed)
}
func evSay(text string) string {
	b, _ := json.Marshal(text)
	return fmt.Sprintf(`{"type":"agent.message","content":[{"type":"text","text":%s}]}`, b)
}
func evIdle(stop string) string {
	return fmt.Sprintf(`{"type":"session.status_idle","stop_reason":{"type":%q}}`, stop)
}

const (
	evRunning = `{"type":"session.status_running"}`
	evTake    = "the Agent takes in the messages that wait"
)

// world is a plugin wired to a fake Feishu and a fake server, on a database of its own.
type world struct {
	t      *testing.T
	feishu *fakeFeishu
	server *fakeServer
	reg    *fakeRegistration
	dsn    string
	svc    *Service
	api    *httptest.Server
}

const (
	testGroup = "grp_a"
	testApp   = "cli_0123456789abcdef"
)

func newWorld(t *testing.T) *world {
	w := &world{t: t, feishu: newFakeFeishu(), server: newFakeServer(t), reg: newFakeRegistration(t), dsn: testmysql.New(t, "oac_feishu_test_")}
	w.server.agents[testGroup] = []named{{ID: "agent_1", Name: "Assistant"}}
	w.server.envs[testGroup] = []named{{ID: "env_1", Name: "cpu"}}
	w.feishu.apps[testApp] = "app-secret-value"
	w.start()
	t.Cleanup(func() { w.svc.Close() })
	return w
}

// start runs a plugin instance; with one already running it is a restart.
func (w *world) start() {
	w.t.Helper()
	if w.svc != nil {
		w.svc.Close()
		w.api.Close()
	}
	db, err := store.OpenMySQL(context.Background(), w.dsn)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { db.Close() })
	svc, err := New(Config{DB: db, ServerURL: w.server.URL, PluginToken: testToken, MasterKey: []byte(strings.Repeat("k", 32)), Connect: w.feishu.connect})
	if err != nil {
		w.t.Fatal(err)
	}
	svc.cardEvery, svc.sweepEvery, svc.pollEvery = 20*time.Millisecond, 50*time.Millisecond, 10*time.Millisecond
	svc.reg = registrar{feishu: w.reg.feishu.URL, lark: w.reg.lark.URL}
	if err := svc.Start(context.Background()); err != nil {
		w.t.Fatal(err)
	}
	w.svc, w.api = svc, httptest.NewServer(svc.Handler())
	w.t.Cleanup(w.api.Close)
}

// call makes a request to the plugin's API the way the server forwards one.
func (w *world) call(method, path, group, body string) (int, map[string]any) {
	w.t.Helper()
	return callAPI(w.t, w.api.URL, method, path, map[string]string{"X-OAC-Plugin-Token": testToken, "X-OAC-Group-Id": group}, body)
}

func callAPI(t *testing.T, base, method, path string, headers map[string]string, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, base+path, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// addBot adds the test app as a bot and returns its ID.
func (w *world) addBot() string {
	w.t.Helper()
	code, out := w.call("POST", "/bots", testGroup, `{"app_id":"`+testApp+`","app_secret":"app-secret-value"}`)
	if code != 200 {
		w.t.Fatalf("add bot: %d %v", code, out)
	}
	return out["id"].(string)
}

// say delivers a private text message from a person of the bot's tenant.
func (w *world) say(messageID, sender, text string) {
	w.t.Helper()
	w.feishu.deliver(w.t, testApp, privateText(messageID, sender, text))
}

func privateText(messageID, sender, text string) Message {
	content, _ := json.Marshal(map[string]string{"text": text})
	return Message{TenantKey: "tenant_1", SenderTenant: "tenant_1", SenderType: "user", SenderID: sender, MessageID: messageID,
		ChatID: "oc_dm_" + sender, ChatType: "p2p", Kind: "text", Content: string(content)}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// settle gives the plugin time to do something it should not do.
func settle() { time.Sleep(150 * time.Millisecond) }
