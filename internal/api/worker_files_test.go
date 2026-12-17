package api_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// A worker can list and read the files attached to its session, including one attached
// after its sandbox started, and no other file.
func TestWorkerReadsTheFilesAttachedToItsSession(t *testing.T) {
	ctx := context.Background()
	db := openConsoleTestDB(t)
	es := store.NewEventStore(db, nil)
	bell := store.NewLocalDoorbell()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	agents := store.NewAgentRegistry(db, nil)
	envs := store.NewEnvironmentStore(db, nil)
	sessions := store.NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	sessions.SetHarnessResolver(anyHarness)
	files, err := store.NewFileStore(db, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	sessions.SetFileStore(files)
	secret := []byte("0123456789abcdef0123456789abcdef")
	wq := store.NewWorkQueue(db, es, sl, bell, store.WorkQueueOptions{WorkSecret: secret})
	worker := httptest.NewServer(api.NewWorkerRPCServer(db, es, sl, bell, wq, secret))
	defer worker.Close()

	env, err := envs.Create(ctx, "g1", "env", "", "cloud", nil, contracts.RawJSON(`{"type":"unrestricted"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := agents.PutAgent(ctx, "g1", "ag_files", 1, contracts.RawJSON(`{"id":"ag_files","version":1,"name":"a1","harness":{"id":"minimax-code","version":"1"},"model":{"id":"default"}}`)); err != nil {
		t.Fatal(err)
	}
	sess, err := sessions.CreateSession(ctx, store.CreateSessionInput{GroupID: "g1", AgentRef: contracts.AgentRef{ID: "ag_files"}, EnvironmentID: env.EnvID, ModelAlias: "default"})
	if err != nil {
		t.Fatal(err)
	}
	sid := sess.SessionID
	if _, err := sl.Bind(contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}, nil).RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_1","name":"bash","tool_name":"bash","input":{"command":"ls"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	}); err != nil {
		t.Fatal(err)
	}
	item, err := wq.PollScoped(ctx, "disp-test", 100, 45_000, 30_000, contracts.WorkPollScope{GroupID: "g1"})
	if err != nil || item == nil {
		t.Fatalf("Poll: item=%+v err=%v", item, err)
	}
	call := func(method string, params ...any) (json.RawMessage, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req, _ := http.NewRequest("POST", worker.URL, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+item.Secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if out.Error != nil {
			return nil, out.Error.Message
		}
		return out.Result, ""
	}

	if list, msg := call("resources.resolve"); string(list) != "[]" {
		t.Fatalf("a session without files: %s %s", list, msg)
	}

	// The sandbox is running; a file larger than one piece is attached now.
	content := bytes.Repeat([]byte("0123456789abcdef"), (5<<20)/16)
	content = append(content, "the end"...)
	attached, err := files.UploadFile(ctx, "g1", "report.pdf", "", "", "", nil, content)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.AddSessionResource(ctx, "g1", sid, attached.FileID, "/mnt/session/uploads/om_1/report.pdf"); err != nil {
		t.Fatal(err)
	}
	other, err := files.UploadFile(ctx, "g1", "other.txt", "", "", "", nil, []byte("not attached"))
	if err != nil {
		t.Fatal(err)
	}

	raw, msg := call("resources.resolve")
	var list []struct {
		FileID    string `json:"file_id"`
		MountPath string `json:"mount_path"`
		SizeBytes int64  `json:"size_bytes"`
	}
	if err := json.Unmarshal(raw, &list); err != nil || len(list) != 1 || list[0].FileID != attached.FileID ||
		list[0].MountPath != "/mnt/session/uploads/om_1/report.pdf" || list[0].SizeBytes != int64(len(content)) || strings.Contains(string(raw), "blob") {
		t.Fatalf("the session's files: %s %s", raw, msg)
	}
	var got []byte
	for len(got) < len(content) {
		raw, msg := call("resources.read", attached.FileID, len(got))
		var piece struct {
			Data string `json:"data"`
		}
		_ = json.Unmarshal(raw, &piece)
		data, err := base64.StdEncoding.DecodeString(piece.Data)
		if err != nil || len(data) == 0 {
			t.Fatalf("read at %d: %s %s %v", len(got), raw, msg, err)
		}
		got = append(got, data...)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("read %d bytes that are not the file's %d", len(got), len(content))
	}

	if raw, msg := call("resources.read", other.FileID, 0); raw != nil || !strings.Contains(msg, "not attached to this session") {
		t.Errorf("a file of the workspace that is not attached: %s %q", raw, msg)
	}
	// A deleted file is no longer the session's.
	if err := files.DeleteFile(ctx, "g1", attached.FileID); err != nil {
		t.Fatal(err)
	}
	if raw, msg := call("resources.read", attached.FileID, 0); raw != nil || msg == "" {
		t.Errorf("a deleted file: %s %q", raw, msg)
	}
}
