package feishu

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// oacClient calls the server's public /v1 API as the workspace named in each call.
type oacClient struct {
	base, token string
	http        *http.Client
}

// errPluginToken is not about the request it answers: nothing works until the token is put
// right, and then everything does, so it is treated like the server being away.
var errPluginToken = errors.New("the OAC server does not accept this plugin's token: OAC_PLUGIN_TOKEN must be the same for the server and the plugin")

// apiError is a refusal by the server. Anything else (no answer, 5xx, 429) is worth trying again.
type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return e.Message }

// newOACClient reaches the server directly. A proxy set in the environment is for reaching
// Feishu; the server is beside the plugin.
func newOACClient(base, token string) *oacClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &oacClient{base: strings.TrimRight(base, "/"), token: token, http: &http.Client{Transport: transport}}
}

func refused(err error) *apiError {
	var ae *apiError
	if errors.As(err, &ae) && ae.Status < 500 && ae.Status != http.StatusTooManyRequests {
		return ae
	}
	return nil
}

// request sends body, of the given content type, and returns the answer when it is not a refusal.
func (c *oacClient) request(ctx context.Context, group, method, path, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-OAC-Plugin-Token", c.token)
	req.Header.Set("X-OAC-Group-Id", group)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the OAC server at %s is not answering: %w", c.base, err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		resp.Body.Close()
		return nil, errPluginToken
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		var env struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if json.Unmarshal(raw, &env) != nil || env.Error.Message == "" {
			env.Error.Message = fmt.Sprintf("the OAC server answered %d", resp.StatusCode)
		}
		return nil, &apiError{Status: resp.StatusCode, Message: env.Error.Message}
	}
	return resp, nil
}

// call makes a JSON request and decodes the answer into out.
func (c *oacClient) call(ctx context.Context, group, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	return c.send(ctx, group, method, path, "application/json", rd, out)
}

func (c *oacClient) send(ctx context.Context, group, method, path, contentType string, body io.Reader, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := c.request(ctx, group, method, path, contentType, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// named is an agent or an environment.
type named struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (c *oacClient) list(ctx context.Context, group, kind string) ([]named, error) {
	var page struct {
		Data []named `json:"data"`
	}
	err := c.call(ctx, group, http.MethodGet, "/v1/"+kind+"?limit=1000", nil, &page)
	return page.Data, err
}

func (c *oacClient) createSession(ctx context.Context, group, agentID, environmentID, title, chatType string) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	err := c.call(ctx, group, http.MethodPost, "/v1/sessions", map[string]any{
		"agent":          agentID,
		"environment_id": environmentID,
		"title":          title,
		"metadata":       map[string]string{"source": "feishu", "feishu_chat_type": chatType},
	}, &out)
	return out.ID, err
}

// sessionInfo is what the plugin reads of a session before it hands it a message's files.
type sessionInfo struct {
	Model    string          // the model of the session's agent
	Attached map[string]bool // where in the sandbox the session's files are
}

func (c *oacClient) session(ctx context.Context, group, sessionID string) (sessionInfo, error) {
	var out struct {
		Agent struct {
			Model struct {
				ID string `json:"id"`
			} `json:"model"`
		} `json:"agent"`
		Resources []struct {
			MountPath string `json:"mount_path"`
		} `json:"resources"`
	}
	err := c.call(ctx, group, http.MethodGet, "/v1/sessions/"+url.PathEscape(sessionID), nil, &out)
	info := sessionInfo{Model: out.Agent.Model.ID, Attached: map[string]bool{}}
	for _, res := range out.Resources {
		info.Attached[res.MountPath] = true
	}
	return info, err
}

// readsImages reports whether a model is known to take images. A model whose record does
// not say, or that is gone, is not.
func (c *oacClient) readsImages(ctx context.Context, group, model string) (bool, error) {
	var out struct {
		Capabilities struct {
			ImageInput struct {
				Supported bool `json:"supported"`
			} `json:"image_input"`
		} `json:"capabilities"`
	}
	err := c.call(ctx, group, http.MethodGet, "/v1/models/"+url.PathEscape(model), nil, &out)
	if ae := refused(err); ae != nil && ae.Status == http.StatusNotFound {
		return false, nil
	}
	return out.Capabilities.ImageInput.Supported, err
}

// sandboxOnline reports whether the installation has a sandbox to run sessions' commands in.
func (c *oacClient) sandboxOnline(ctx context.Context, group string) (bool, error) {
	var out struct {
		Online bool `json:"online"`
	}
	err := c.call(ctx, group, http.MethodGet, "/v1/console/sandbox", nil, &out)
	return out.Online, err
}

// upload saves data as a file of the workspace, marked as the session's, and returns its ID.
func (c *oacClient) upload(ctx context.Context, group, sessionID, name string, data []byte) (string, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	_ = form.WriteField("scope_type", "session")
	_ = form.WriteField("scope_id", sessionID)
	part, err := form.CreateFormFile("file", name)
	if err != nil {
		return "", err
	}
	_, _ = part.Write(data)
	_ = form.Close()
	var out struct {
		ID string `json:"id"`
	}
	err = c.send(ctx, group, http.MethodPost, "/v1/files", form.FormDataContentType(), &body, &out)
	return out.ID, err
}

// attach puts an uploaded file into the session's sandbox at path.
func (c *oacClient) attach(ctx context.Context, group, sessionID, fileID, path string) error {
	return c.call(ctx, group, http.MethodPost, "/v1/sessions/"+url.PathEscape(sessionID)+"/resources",
		map[string]string{"type": "file", "file_id": fileID, "mount_path": path}, nil)
}

func (c *oacClient) deleteFile(ctx context.Context, group, fileID string) error {
	return c.call(ctx, group, http.MethodDelete, "/v1/files/"+url.PathEscape(fileID), nil, nil)
}

// sessionEvent is a session event, reduced to the fields a card is drawn from.
type sessionEvent struct {
	At           time.Time `json:"processed_at"`
	PreviewBytes int64     `json:"-"` // count bytes without forwarding any draft text
	ID           string    `json:"id"`
	Type         string    `json:"type"`
	Name         string    `json:"name"`
	Content      []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	ToolUseID    string `json:"tool_use_id"`
	MCPToolUseID string `json:"mcp_tool_use_id"`
	IsError      bool   `json:"is_error"`
	StopReason   *struct {
		Type     string   `json:"type"`
		EventIDs []string `json:"event_ids"`
	} `json:"stop_reason"`
	Error *struct {
		Type string `json:"type"`
	} `json:"error"`

	Model         named  `json:"model"`
	FallbackModel named  `json:"fallback_model"`
	ThinkingLevel string `json:"thinking_level"`
	ThreadID      string `json:"session_thread_id"`
}

func (e *sessionEvent) text() string {
	var parts []string
	for _, c := range e.Content {
		if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
			parts = append(parts, strings.TrimSpace(c.Text))
		}
	}
	return strings.Join(parts, "\n")
}

type eventPage struct {
	Data []sessionEvent `json:"data"`
}

// seqOf reads the log position out of an event ID of the form sevt_<seq>, which is what user
// messages and status events have.
func seqOf(eventID string) int64 {
	var seq int64
	if _, err := fmt.Sscanf(eventID, "sevt_%d", &seq); err != nil {
		return 0
	}
	return seq
}

func textBlock(text string) map[string]any { return map[string]any{"type": "text", "text": text} }

// postMessage sends one user message and returns its position in the session's log, the
// point it is followed from. A session that is running may take the message into the turn it
// is in; the log shows the message again where it was taken in, under the same ID.
func (c *oacClient) postMessage(ctx context.Context, group, sessionID string, content []map[string]any) (int64, error) {
	var out eventPage
	if err := c.call(ctx, group, http.MethodPost, "/v1/sessions/"+sessionID+"/events", map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": content}},
	}, &out); err != nil {
		return 0, err
	}
	if len(out.Data) == 0 || seqOf(out.Data[0].ID) == 0 {
		return 0, &apiError{Status: http.StatusBadRequest, Message: "the OAC server accepted the message without saying where it is in the session"}
	}
	return seqOf(out.Data[0].ID), nil
}

// findPosted looks among the session's latest user messages for one that carries marker and
// returns its position, or 0. Every message carries its Feishu message_id, so a post whose
// answer was lost is recognised by what it says, however long ago that was.
func (c *oacClient) findPosted(ctx context.Context, group, sessionID, marker string) (int64, error) {
	var out eventPage
	if err := c.call(ctx, group, http.MethodGet, "/v1/sessions/"+sessionID+"/events?types=user.message&order=desc&limit=20", nil, &out); err != nil {
		return 0, err
	}
	for _, ev := range out.Data {
		if strings.Contains(ev.text(), marker) {
			return seqOf(ev.ID), nil
		}
	}
	return 0, nil
}

func (c *oacClient) interrupt(ctx context.Context, group, sessionID string) error {
	return c.call(ctx, group, http.MethodPost, "/v1/sessions/"+sessionID+"/events", map[string]any{
		"events": []map[string]string{{"type": "user.interrupt"}},
	}, nil)
}

// A stream that stays silent this long, pings included, counts as lost. The server pings
// every 15 seconds.
const streamIdle = 45 * time.Second

// streamStart is delivered, in place of an event, each time stream begins again from the start.
const streamStart = "stream.start"

// stream delivers the session's events after position afterSeq, in order, until ctx ends.
//
// The server cannot take a stream up again in the middle of a running turn: it knows an
// event ID only once the turn has ended, and most events do not say where they are in the
// log. So after a lost connection the events are read again from afterSeq, each time
// preceded by streamStart, and the receiver starts over. What it has at any moment is thus
// the events from afterSeq on, each once.
//
// stream returns early only when the server refuses, for example because the session is gone.
func (c *oacClient) stream(ctx context.Context, group, sessionID string, afterSeq int64, deliver func(sessionEvent)) error {
	for ctx.Err() == nil {
		err := c.streamOnce(ctx, group, sessionID, afterSeq, deliver)
		if ae := refused(err); ae != nil {
			return ae
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	return ctx.Err()
}

func (c *oacClient) streamOnce(ctx context.Context, group, sessionID string, afterSeq int64, deliver func(sessionEvent)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/v1/sessions/%s/events/stream?after_seq=%d&event_deltas=agent.message&event_deltas=agent.thinking", c.base, url.PathEscape(sessionID), afterSeq), nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-OAC-Plugin-Token", c.token)
	req.Header.Set("X-OAC-Group-Id", group)
	watchdog := time.AfterFunc(streamIdle, cancel)
	defer watchdog.Stop()
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return errPluginToken
	}
	if resp.StatusCode != http.StatusOK {
		return &apiError{Status: resp.StatusCode, Message: fmt.Sprintf("the OAC server refused to stream the session's events (%d)", resp.StatusCode)}
	}
	deliver(sessionEvent{Type: streamStart})
	rd := bufio.NewReader(resp.Body)
	var id, data string
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return err
		}
		watchdog.Reset(streamIdle)
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, "id: "):
			id = line[4:]
		case strings.HasPrefix(line, "data: "):
			data = line[6:]
		case line == "":
			// Only frames with an ID are committed events. For a live TPS estimate
			// count the bytes of the current draft, including thinking deltas.
			var ev sessionEvent
			if id != "" && json.Unmarshal([]byte(data), &ev) == nil {
				deliver(ev)
			} else if id == "" {
				var p struct {
					Type  string
					ID    string `json:"event_id"`
					Delta struct {
						Thinking string
						Content  struct{ Text string }
					}
				}
				if json.Unmarshal([]byte(data), &p) == nil && p.Type == "event_delta" {
					// A request's thinking and text blocks share the message ID.
					msg, _, _ := strings.Cut(p.ID, ":")
					if n := len(p.Delta.Thinking) + len(p.Delta.Content.Text); n > 0 && msg != "" {
						deliver(sessionEvent{ID: msg, Type: p.Type, PreviewBytes: int64(n)})
					}
				}
			}
			id, data = "", ""
		}
	}
}
