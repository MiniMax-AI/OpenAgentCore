package store

import (
	"encoding/json"
	"testing"
)

func TestAddJSONFieldAddsOneMemberAndKeepsTheOtherBytes(t *testing.T) {
	content := json.RawMessage(`[{"type":"text","text":"hi"}]`)
	for _, c := range []struct{ body, want string }{
		{`{"input_event_id":"sevt_3","record":{"message":{"content":[]}}}`, `{"input_event_id":"sevt_3","record":{"message":{"content":[]}},"content":[{"type":"text","text":"hi"}]}`},
		{"{\"a\" : 1 }\n\t ", "{\"a\" : 1 ,\"content\":[{\"type\":\"text\",\"text\":\"hi\"}]}\n\t "},
		{`{}`, `{"content":[{"type":"text","text":"hi"}]}`},
		{` { } `, ` { "content":[{"type":"text","text":"hi"}]} `},
	} {
		got, ok := addJSONField([]byte(c.body), "content", content)
		if !ok || string(got) != c.want || !json.Valid(got) {
			t.Errorf("addJSONField(%q) = %q, %v; want %q", c.body, got, ok, c.want)
		}
	}
	for _, body := range []string{`{"content":"posted","record":{}}`, `{"content":null}`, `[1]`, `null`, `{"a":`} {
		if got, ok := addJSONField([]byte(body), "content", content); ok || string(got) != body {
			t.Errorf("addJSONField(%q) = %q, %v; want it unchanged", body, got, ok)
		}
	}
}
