package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

type requestSpan struct {
	ID, Alias, Outcome string
	StartMs, EndMs     int64
}

// String is the request's model config, attempt and outcome, as "down:2 error".
func (r requestSpan) String() string {
	return fmt.Sprintf("%s:%s %s", r.Alias, r.ID[strings.LastIndex(r.ID, ":")+1:], r.Outcome)
}

// modelRequests pairs the start and end span of each model request of the main thread by the
// request's id, in the order the requests were sent. It errs when a request has no start or no
// end, more than one of either, an end stored before its start, or starts before the request
// ahead of it ended. A compaction request has no start, and is left out.
func modelRequests(in *installation, sid string) ([]requestSpan, error) {
	db, err := store.OpenMySQL(context.Background(), in.dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(context.Background(),
		`SELECT seq, created_at, type, body FROM events
		 WHERE session_id = ? AND thread_id = 'main' AND type IN ('span.model_request_start', 'span.model_request_end') ORDER BY seq`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type side struct {
		seq, at        int64
		alias, outcome string
	}
	starts, ends := map[string][]side{}, map[string][]side{}
	var order []string
	for rows.Next() {
		var seq, at int64
		var typ, body string
		if err := rows.Scan(&seq, &at, &typ, &body); err != nil {
			return nil, err
		}
		var b struct {
			ID      string `json:"model_request_id"`
			Alias   string `json:"model_alias"`
			Outcome string `json:"outcome"`
			Scope   string `json:"scope"`
		}
		if err := json.Unmarshal([]byte(body), &b); err != nil {
			return nil, err
		}
		if b.Scope == "compaction" {
			continue
		}
		s := side{seq, at, b.Alias, b.Outcome}
		if typ == "span.model_request_start" {
			starts[b.ID] = append(starts[b.ID], s)
			order = append(order, b.ID)
		} else {
			ends[b.ID] = append(ends[b.ID], s)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for id, e := range ends {
		if len(starts[id]) == 0 {
			return nil, fmt.Errorf("request %s has %d ends and no start", id, len(e))
		}
	}
	var out []requestSpan
	for i, id := range order {
		s, e := starts[id], ends[id]
		if len(s) != 1 || len(e) != 1 {
			return nil, fmt.Errorf("request %s has %d starts and %d ends", id, len(s), len(e))
		}
		if e[0].seq < s[0].seq || e[0].at < s[0].at {
			return nil, fmt.Errorf("request %s ended (seq %d, %d ms) before it started (seq %d, %d ms)", id, e[0].seq, e[0].at, s[0].seq, s[0].at)
		}
		if s[0].alias != e[0].alias {
			return nil, fmt.Errorf("request %s started on %q and ended on %q", id, s[0].alias, e[0].alias)
		}
		if i > 0 && s[0].at < out[i-1].EndMs {
			return nil, fmt.Errorf("request %s started at %d ms, before the request ahead of it ended at %d ms", id, s[0].at, out[i-1].EndMs)
		}
		out = append(out, requestSpan{ID: id, Alias: e[0].alias, Outcome: e[0].outcome, StartMs: s[0].at, EndMs: e[0].at})
	}
	return out, nil
}

// waitModelRequests waits until the main thread has want model requests, each with its start and
// end, and gives them.
func waitModelRequests(t *testing.T, in *installation, sid string, want int) []requestSpan {
	t.Helper()
	var got []requestSpan
	var err error
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if got, err = modelRequests(in, sid); err == nil && len(got) >= want {
			return got
		}
	}
	t.Fatalf("want %d model requests, each with a start and an end: got %v, %v", want, got, err)
	return nil
}

func TestMcodeModelRequestStartAndEnd(t *testing.T) {
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	sid := mcodeAgentSession(in, modelURL, "[remember:SPANONE]")
	in.waitFor(sid, "Noted SPANONE.")
	waitModelRequests(t, in, sid, 1)
	in.send(sid, message("[flaky] [remember:SPANTWO]"))
	in.waitFor(sid, "Noted SPANTWO.")
	got := waitModelRequests(t, in, sid, 3)
	if want := "[scripted:1 success scripted:1 error scripted:2 success]"; fmt.Sprint(got) != want {
		t.Fatalf("model requests %v, want %s", got, want)
	}
	if retried, first := got[2].ID[:strings.LastIndex(got[2].ID, ":")], got[1].ID[:strings.LastIndex(got[1].ID, ":")]; retried != first {
		t.Fatalf("the retry %s is not an attempt of %s", got[2].ID, got[1].ID)
	}
}

// The time a model spent on a turn's requests leaves out the tools that ran between them.
func TestMcodeModelTimeLeavesOutTools(t *testing.T) {
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	sid := mcodeAgentSession(in, modelURL, "[bash:sleep 2]")
	in.waitFor(sid, "TOOL_RESULT")
	in.waitFor(sid, `"type":"session.status_idle"`)

	raw, err := json.Marshal(in.call("GET", "/v1/sessions/"+sid+"/trace?limit=5000", nil, 200)["spans"])
	if err != nil {
		t.Fatal(err)
	}
	var spans []struct {
		Kind, Name, Status, ThreadID string
		StartMs                      int64 `json:"start_ms"`
		EndMs                        int64 `json:"end_ms"`
		OutputTokens                 int64 `json:"output_tokens"`
	}
	if err := json.Unmarshal(raw, &spans); err != nil {
		t.Fatal(err)
	}
	var tool struct{ start, end int64 }
	for _, s := range spans {
		if s.Name == "tool.bash" {
			tool.start, tool.end = s.StartMs, s.EndMs
			// The card reads a sandbox tool from its kind: without one it says the sandbox was not used.
			if s.Kind != "sandbox_tool" {
				t.Errorf("the bash call, which ran in the sandbox, is a %q span", s.Kind)
			}
		}
	}
	if tool.end-tool.start < 2000 {
		t.Fatalf("the tool ran %d ms, want 2000 or more: %s", tool.end-tool.start, raw)
	}
	var requests int
	var modelMs, tokens int64
	for _, s := range spans {
		if s.Kind != "llm" {
			continue
		}
		requests++
		if s.Status != "ok" || s.OutputTokens != 11 || s.EndMs < s.StartMs {
			t.Errorf("model request %+v", s)
		}
		if s.StartMs < tool.end && s.EndMs > tool.start {
			t.Errorf("model request %d-%d overlaps the tool %d-%d", s.StartMs, s.EndMs, tool.start, tool.end)
		}
		modelMs += s.EndMs - s.StartMs
		tokens += s.OutputTokens
	}
	if requests != 2 {
		t.Fatalf("want 2 model requests in the trace, got %d: %s", requests, raw)
	}
	if modelMs >= tool.end-tool.start {
		t.Fatalf("the model took %d ms of a %d ms tool", modelMs, tool.end-tool.start)
	}
	t.Logf("%d output tokens in %d ms of model time: %.0f tokens/s", tokens, modelMs, float64(tokens)*1000/float64(max(modelMs, 1)))
}
