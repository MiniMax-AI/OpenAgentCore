// Binary fake-harness is a standalone Go out-of-process Harness speaking the exact
// bidirectional stdio JSON-RPC 2.0 Driver & AnswerPool protocol for multi-harness verification.
// -protocol and -capabilities set what it answers to ping, so that a test can give it
// another protocol or other capabilities than its manifest entry declares.
package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

type rpcFrame struct {
	JSONRPC string                  `json:"jsonrpc"`
	ID      json.RawMessage         `json:"id,omitempty"`
	Method  string                  `json:"method,omitempty"`
	Params  json.RawMessage         `json:"params,omitempty"`
	Result  any                     `json:"result,omitempty"`
	Error   *contracts.JSONRPCError `json:"error,omitempty"`
}

type driveState struct {
	scopeID   string
	sessionID string
	threadID  string
	mu        sync.Mutex
	cancelled bool
	ringCh    chan contracts.Ring
}

var (
	writeMu  sync.Mutex
	nextID   atomic.Int64
	pendMu   sync.Mutex
	pending  = make(map[string]chan rpcFrame)
	drvMu    sync.Mutex
	drives   = make(map[string]*driveState)
	hangPing atomic.Bool
)

func sendFrame(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	writeMu.Lock()
	defer writeMu.Unlock()
	_, err = os.Stdout.Write(b)
	return err
}

func callHost(ctx context.Context, method string, params any, out any) error {
	idNum := nextID.Add(1)
	idRaw := json.RawMessage(fmt.Sprintf("\"fh_%d\"", idNum))
	idKey := string(idRaw)
	ch := make(chan rpcFrame, 1)

	pendMu.Lock()
	pending[idKey] = ch
	pendMu.Unlock()

	if err := sendFrame(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  any             `json:"params"`
	}{
		JSONRPC: "2.0",
		ID:      idRaw,
		Method:  method,
		Params:  params,
	}); err != nil {
		pendMu.Lock()
		delete(pending, idKey)
		pendMu.Unlock()
		return err
	}

	select {
	case rep := <-ch:
		if rep.Error != nil {
			return &hostRPCError{err: rep.Error}
		}
		if out != nil && rep.Result != nil {
			raw, err := json.Marshal(rep.Result)
			if err != nil {
				return err
			}
			if string(raw) != "null" {
				return json.Unmarshal(raw, out)
			}
		}
		return nil
	case <-ctx.Done():
		pendMu.Lock()
		delete(pending, idKey)
		pendMu.Unlock()
		return ctx.Err()
	}
}

var (
	protocol     = flag.Int("protocol", contracts.HarnessProtocolVersion, "the driver protocol it says it speaks")
	capabilities = flag.String("capabilities", contracts.CapResumeByCallID+","+contracts.CapSubmitCustomToolResult, "the capabilities it says it has, comma-separated")
)

func main() {
	flag.Parse()
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var frame rpcFrame
		if err := json.Unmarshal(line, &frame); err != nil {
			continue
		}
		if frame.Method != "" {
			go handleIncoming(frame)
			continue
		}
		if len(frame.ID) > 0 {
			idKey := string(frame.ID)
			pendMu.Lock()
			ch := pending[idKey]
			delete(pending, idKey)
			pendMu.Unlock()
			if ch != nil {
				ch <- frame
			}
		}
	}
}

func handleIncoming(frame rpcFrame) {
	var res any
	var rpcErr *contracts.JSONRPCError

	switch frame.Method {
	case "ping":
		if hangPing.Load() {
			return
		}
		caps := []string{}
		for _, c := range strings.Split(*capabilities, ",") {
			if c = strings.TrimSpace(c); c != "" {
				caps = append(caps, c)
			}
		}
		res = contracts.PingResult{Protocol: *protocol, Capabilities: caps}

	case "cancel":
		var p contracts.CancelParams
		_ = json.Unmarshal(frame.Params, &p)
		drvMu.Lock()
		st := drives[p.ScopeID]
		drvMu.Unlock()
		if st == nil {
			res = map[string]any{"cancelled": false}
			break
		}
		if p.Reason != "" && os.Getenv("FAKE_HARNESS_HANG_CANCEL") == "1" {
			return
		}
		st.mu.Lock()
		st.cancelled = true
		st.mu.Unlock()
		select {
		case st.ringCh <- contracts.Ring{SessionID: st.sessionID, ThreadID: st.threadID, Types: []string{"user.interrupt"}}:
		default:
		}
		res = map[string]any{"cancelled": true}

	case "ring":
		var p contracts.RingParams
		_ = json.Unmarshal(frame.Params, &p)
		drvMu.Lock()
		for id, st := range drives {
			if (p.ScopeID != "" && id == p.ScopeID) || (p.ScopeID == "" && (p.Ring.SessionID == "" || st.sessionID == p.Ring.SessionID)) {
				select {
				case st.ringCh <- p.Ring:
				default:
				}
			}
		}
		drvMu.Unlock()
		res = map[string]any{"delivered": true}

	case "drive":
		var p contracts.DriveParams
		if err := json.Unmarshal(frame.Params, &p); err != nil {
			rpcErr = &contracts.JSONRPCError{Code: contracts.JSONRPCInvalidParams, Message: err.Error()}
		} else {
			out, err := runDrive(p)
			if err != nil {
				rpcErr = &contracts.JSONRPCError{Code: contracts.JSONRPCCodeOwnershipLost, Message: err.Error()}
			} else {
				res = out
			}
		}

	case "submitCustomToolResult":
		var p contracts.SubmitCustomToolResultParams
		if err := json.Unmarshal(frame.Params, &p); err != nil {
			rpcErr = &contracts.JSONRPCError{Code: contracts.JSONRPCInvalidParams, Message: err.Error()}
		} else {
			out, err := handleSubmitCustomToolResult(p)
			if err != nil {
				if he, ok := err.(*hostRPCError); ok && he.err != nil {
					rpcErr = he.err
				} else {
					rpcErr = &contracts.JSONRPCError{Code: contracts.JSONRPCCodeToolCallClosed, Message: err.Error()}
				}
			} else {
				res = out
			}
		}

	default:
		rpcErr = &contracts.JSONRPCError{Code: contracts.JSONRPCMethodNotFound, Message: "unknown method " + frame.Method}
	}

	if len(frame.ID) > 0 && string(frame.ID) != "null" {
		_ = sendFrame(rpcFrame{
			JSONRPC: "2.0",
			ID:      frame.ID,
			Result:  res,
			Error:   rpcErr,
		})
	}
}

func handleSubmitCustomToolResult(p contracts.SubmitCustomToolResultParams) (contracts.SubmitCustomToolResultOutcome, error) {
	ctx := context.Background()
	ref := contracts.ThreadRef{SessionID: p.SessionID, ThreadID: p.ThreadID}
	if ref.ThreadID == "" {
		ref.ThreadID = contracts.MainThreadID
	}
	var body struct {
		CustomToolUseID string            `json:"custom_tool_use_id"`
		Content         contracts.RawJSON `json:"content"`
		IsError         bool              `json:"is_error"`
	}
	if err := json.Unmarshal(p.Input, &body); err != nil || body.CustomToolUseID == "" {
		return contracts.SubmitCustomToolResultOutcome{}, &hostRPCError{err: &contracts.JSONRPCError{
			Code:    contracts.JSONRPCInvalidParams,
			Message: "custom_tool_use_id is required",
			Data:    json.RawMessage(`{"name":"InvalidInputError"}`),
		}}
	}

	var head contracts.ThreadHead
	_ = callHost(ctx, "answer.log.context", map[string]any{"ref": ref}, &head)
	var useEv *contracts.StoredEvent
	if err := callHost(ctx, "answer.log.toolUse", map[string]any{"sessionId": p.SessionID, "toolUseId": body.CustomToolUseID}, &useEv); err != nil {
		return contracts.SubmitCustomToolResultOutcome{}, err
	}
	if useEv == nil {
		return contracts.SubmitCustomToolResultOutcome{}, &hostRPCError{err: &contracts.JSONRPCError{
			Code:    contracts.JSONRPCInvalidParams,
			Message: fmt.Sprintf("unknown custom tool use %s", body.CustomToolUseID),
			Data:    json.RawMessage(`{"name":"InvalidInputError"}`),
		}}
	}

	var existingRes *contracts.StoredToolResult
	_ = callHost(ctx, "answer.log.getToolResult", map[string]any{"sessionId": p.SessionID, "toolUseId": body.CustomToolUseID}, &existingRes)

	var claimBytes contracts.RawJSON
	if existingRes == nil {
		b, _ := json.Marshal(map[string]any{
			"result": map[string]any{
				"type":     "tool_result",
				"content":  body.Content,
				"is_error": body.IsError,
			},
		})
		claimBytes = contracts.RawJSON(b)
	}
	delivery := "tool_result"
	if existingRes != nil {
		delivery = "message"
	}

	var rec struct {
		Delivery string `json:"delivery"`
	}
	err := callHost(ctx, "answer.log.recordClientToolResult", map[string]any{
		"ref": ref,
		"write": contracts.ClientToolResultWrite{
			ToolUseID: body.CustomToolUseID,
			Body:      p.Input,
			Claim:     claimBytes,
			Otherwise: "message",
		},
	}, &rec)
	if err != nil {
		return contracts.SubmitCustomToolResultOutcome{}, err
	}
	if rec.Delivery != "" {
		delivery = rec.Delivery
	}
	return contracts.SubmitCustomToolResultOutcome{Delivery: delivery}, nil
}

func runDrive(p contracts.DriveParams) (contracts.DriveResult, error) {
	ctx := context.Background()
	ref := contracts.ThreadRef{SessionID: p.SessionID, ThreadID: p.ThreadID}
	if ref.ThreadID == "" {
		ref.ThreadID = contracts.MainThreadID
	}

	st := &driveState{
		scopeID:   p.ScopeID,
		sessionID: p.SessionID,
		threadID:  ref.ThreadID,
		ringCh:    make(chan contracts.Ring, 16),
	}
	drvMu.Lock()
	drives[p.ScopeID] = st
	drvMu.Unlock()
	defer func() {
		drvMu.Lock()
		delete(drives, p.ScopeID)
		drvMu.Unlock()
	}()

	isCancelled := func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.cancelled
	}

	var head contracts.ThreadHead
	if err := callHost(ctx, "runner.log.events.head", map[string]any{"scope_id": p.ScopeID, "ref": ref}, &head); err != nil {
		return contracts.DriveResult{}, err
	}
	var unconsumed []contracts.StoredEvent
	if err := callHost(ctx, "runner.log.unconsumedInputs", map[string]any{"scope_id": p.ScopeID, "ref": ref}, &unconsumed); err != nil {
		return contracts.DriveResult{}, err
	}
	var ctxHead contracts.ContextHead
	if err := callHost(ctx, "runner.log.context", map[string]any{"scope_id": p.ScopeID, "ref": ref}, &ctxHead); err != nil {
		return contracts.DriveResult{}, err
	}

	// interrupted ends the turn the way a user.interrupt does.
	interrupted := func() (contracts.DriveResult, error) {
		if err := callHost(ctx, "runner.writer.append", map[string]any{
			"scope_id": p.ScopeID,
			"ref":      ref,
			"events": []contracts.NewEvent{{
				Type: "session.status_idle",
				Body: contracts.RawJSON(`{"stop_reason":{"type":"end_turn"}}`),
			}},
			"opts": contracts.AppendOptions{},
		}, nil); err != nil {
			return contracts.DriveResult{}, err
		}
		return contracts.DriveResult{Closed: true}, nil
	}

	afterInt := head.SettledSeq
	if ctxHead.Revision > afterInt {
		afterInt = ctxHead.Revision
	}
	var interrupts []contracts.StoredEvent
	if err := callHost(ctx, "runner.log.events.read", map[string]any{
		"scope_id": p.ScopeID,
		"ref":      ref,
		"opts":     contracts.EventQuery{Types: []string{"user.interrupt"}, AfterSeq: afterInt},
	}, &interrupts); err == nil && len(interrupts) > 0 {
		return interrupted()
	}

	promptText := extractLatestPrompt(unconsumed)
	if promptText == "" && !hasSandboxToolResult(ctxHead.Records) {
		promptText = extractLatestUserRecordText(ctxHead.Records)
	}

	if strings.Contains(promptText, "[directive:hang_cancel]") {
		_ = callHost(ctx, "runner.writer.append", map[string]any{
			"scope_id": p.ScopeID,
			"ref":      ref,
			"events":   []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}},
			"opts":     contracts.AppendOptions{},
		}, nil)
		for {
			time.Sleep(50 * time.Millisecond)
			if isCancelled() && os.Getenv("FAKE_HARNESS_HANG_CANCEL") != "1" {
				return contracts.DriveResult{Lost: true}, nil
			}
		}
	}

	if strings.Contains(promptText, "[directive:crash_always]") {
		_ = callHost(ctx, "runner.writer.append", map[string]any{
			"scope_id": p.ScopeID,
			"ref":      ref,
			"events":   []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}},
			"opts":     contracts.AppendOptions{},
		}, nil)
		return contracts.DriveResult{Error: "simulated fatal driver crash"}, nil
	}

	if strings.Contains(promptText, "[directive:exit_process]") {
		if head.Status != contracts.ThreadStatusRunning {
			_ = callHost(ctx, "runner.writer.append", map[string]any{
				"scope_id": p.ScopeID,
				"ref":      ref,
				"events":   []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}},
				"opts":     contracts.AppendOptions{},
			}, nil)
		}
		time.Sleep(120 * time.Millisecond)
		os.Exit(1)
	}

	if strings.Contains(promptText, "[directive:hang_ping]") {
		if head.Status != contracts.ThreadStatusRunning {
			_ = callHost(ctx, "runner.writer.append", map[string]any{
				"scope_id": p.ScopeID,
				"ref":      ref,
				"events":   []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}},
				"opts":     contracts.AppendOptions{},
			}, nil)
		}
		hangPing.Store(true)
		for {
			time.Sleep(200 * time.Millisecond)
			if isCancelled() {
				return contracts.DriveResult{Lost: true}, nil
			}
		}
	}

	if final := strings.Contains(promptText, "[directive:fail_final]"); final || strings.Contains(promptText, "[directive:fail_always]") {
		if path := os.Getenv("FAKE_HARNESS_DRIVE_LOG"); path != "" {
			f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				return contracts.DriveResult{}, err
			}
			_, _ = fmt.Fprintln(f, p.ScopeID)
			_ = f.Close()
		}
		return contracts.DriveResult{Error: "upstream 400 deterministic error", Stop: final}, nil
	}

	if head.Status != contracts.ThreadStatusRunning {
		if err := callHost(ctx, "runner.writer.append", map[string]any{
			"scope_id": p.ScopeID,
			"ref":      ref,
			"events":   []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}},
			"opts":     contracts.AppendOptions{},
		}, nil); err != nil {
			return contracts.DriveResult{}, err
		}
		if err := callHost(ctx, "runner.log.context", map[string]any{"scope_id": p.ScopeID, "ref": ref}, &ctxHead); err != nil {
			return contracts.DriveResult{}, err
		}
	}

	rev := ctxHead.Revision
	rev, err := foldResolvedPendingCalls(ctx, p.ScopeID, ref, ctxHead.Records, rev)
	if err != nil {
		return contracts.DriveResult{}, err
	}
	for _, in := range unconsumed {
		inID := fmt.Sprintf("sevt_%d", in.Seq)
		dk := contracts.DedupeInputUse(ref.ThreadID, inID)
		rec, _ := json.Marshal(map[string]any{
			"message_id": "msg-user-v1-" + inID,
			"turn_id":    "turn_" + inID,
			"message": map[string]any{
				"role":      "user",
				"content":   extractContentForContext(in),
				"timestamp": in.CreatedAt,
			},
		})
		bodyBytes, _ := json.Marshal(map[string]any{
			"input_event_id": inID,
			"record":         json.RawMessage(rec),
		})
		var appended []contracts.StoredEvent
		if err := callHost(ctx, "runner.writer.appendContext", map[string]any{
			"scope_id":         p.ScopeID,
			"ref":              ref,
			"expectedRevision": rev,
			"events": []contracts.NewEvent{{
				Type:      in.Type,
				Affects:   "context",
				DedupeKey: dk,
				Body:      contracts.RawJSON(bodyBytes),
			}},
		}, &appended); err != nil {
			return contracts.DriveResult{}, err
		}
		if len(appended) > 0 {
			rev = appended[len(appended)-1].Seq
		}
	}

	// [directive:model_fails:<model>] fails each drive on that upstream model as a model
	// failure, and logs each drive's model to FAKE_HARNESS_DRIVE_LOG.
	if failing := directiveArgs(promptText, "model_fails"); len(failing) > 0 {
		if path := os.Getenv("FAKE_HARNESS_DRIVE_LOG"); path != "" {
			f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				return contracts.DriveResult{}, err
			}
			_, _ = fmt.Fprintf(f, "%s model=%s model_fallback=%t\n", p.ScopeID, p.LLM.Model, p.ModelFallback)
			_ = f.Close()
		}
		if slices.Contains(failing, p.LLM.Model) {
			return contracts.DriveResult{Error: "the model " + p.LLM.Model + " is down", ModelFailed: true, Stop: true}, nil
		}
	}

	// [directive:yield_once] yields the thread's first drive, and lets a later one answer.
	if strings.Contains(promptText, "[directive:yield_once]") {
		var yields []contracts.StoredEvent
		if err := callHost(ctx, "runner.log.events.read", map[string]any{
			"scope_id": p.ScopeID,
			"ref":      ref,
			"opts":     contracts.EventQuery{Types: []string{"session.status_yielded"}},
		}, &yields); err != nil {
			return contracts.DriveResult{}, err
		}
		if len(yields) == 0 {
			var nowMs int64
			if err := callHost(ctx, "runner.log.events.now", map[string]any{"scope_id": p.ScopeID}, &nowMs); err != nil {
				return contracts.DriveResult{}, err
			}
			yielded, _ := json.Marshal(map[string]any{"wake_at": nowMs})
			if err := callHost(ctx, "runner.writer.append", map[string]any{
				"scope_id": p.ScopeID,
				"ref":      ref,
				"events":   []contracts.NewEvent{{Type: "session.status_yielded", Body: contracts.RawJSON(yielded)}},
				"opts":     contracts.AppendOptions{},
			}, nil); err != nil {
				return contracts.DriveResult{}, err
			}
			return contracts.DriveResult{Yielded: true, WakeAt: &nowMs}, nil
		}
	}

	if strings.Contains(promptText, "[directive:slow_hold]") {
		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		for {
			if isCancelled() {
				return contracts.DriveResult{Lost: true}, nil
			}
			select {
			case ring := <-st.ringCh:
				if isCancelled() {
					return contracts.DriveResult{Lost: true}, nil
				}
				if slices.Contains(ring.Types, "user.interrupt") {
					return interrupted()
				}
			case <-timer.C:
				return finishWithText(ctx, p, ref, rev, "hold completed")
			}
		}
	}

	if strings.Contains(promptText, "[directive:hold_until_released]") {
		dir := os.Getenv("FAKE_HARNESS_HOLD_DIR")
		if dir == "" {
			return contracts.DriveResult{Error: "hold_until_released needs FAKE_HARNESS_HOLD_DIR"}, nil
		}
		if err := os.WriteFile(filepath.Join(dir, p.ScopeID), nil, 0o644); err != nil {
			return contracts.DriveResult{}, err
		}
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			if isCancelled() {
				return contracts.DriveResult{Lost: true}, nil
			}
			select {
			case <-st.ringCh:
				if isCancelled() {
					return contracts.DriveResult{Lost: true}, nil
				}
			case <-tick.C:
				if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
					return finishWithText(ctx, p, ref, rev, "hold released")
				}
			}
		}
	}

	// A stand-in for an engine whose tools are built from fine-grained operations: it requests a
	// sandbox_ops call, issues a few operations over runner.sandbox.op (timing each), writes the
	// call's result, and reports the measured per-operation latency in its reply. It is the U4
	// probe that measures the sandbox_ops.v1 channel end to end.
	if strings.Contains(promptText, "[directive:sandbox_ops_probe]") && !hasAssistantToolCall(ctxHead.Records) {
		callID := "call_probe_" + p.ScopeID
		tuBody, _ := json.Marshal(map[string]any{
			"tool_use_id":          callID,
			"name":                 "probe",
			"input":                map[string]any{},
			"evaluated_permission": "allow",
			"dispatch":             map[string]any{"kind": "sandbox_ops", "idempotent": false, "result_timeout_ms": 60000},
		})
		if err := callHost(ctx, "runner.writer.requestTool", map[string]any{
			"scope_id": p.ScopeID, "ref": ref,
			"event": contracts.NewEvent{Type: "agent.tool_use", DedupeKey: contracts.DedupeToolUse(callID), ToolUseID: callID, Body: contracts.RawJSON(tuBody)},
		}, nil); err != nil {
			return contracts.DriveResult{}, err
		}
		_ = callHost(ctx, "runner.writer.append", map[string]any{
			"scope_id": p.ScopeID, "ref": ref,
			"events": []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}},
			"opts":   contracts.AppendOptions{},
		}, nil)

		seq := 0
		issue := func(kind string, args map[string]any) (contracts.SandboxOpReply, time.Duration, error) {
			start := time.Now()
			mySeq := seq
			seq++
			for {
				if isCancelled() {
					return contracts.SandboxOpReply{}, time.Since(start), context.Canceled
				}
				var reply contracts.SandboxOpReply
				err := callHost(ctx, "runner.sandbox.op", map[string]any{
					"scope_id": p.ScopeID, "ref": ref,
					"op":      map[string]any{"tool_use_id": callID, "seq": mySeq, "kind": kind, "args": args},
					"wait_ms": 20000,
				}, &reply)
				if err != nil {
					return contracts.SandboxOpReply{}, time.Since(start), err
				}
				if reply.State != "pending" {
					return reply, time.Since(start), nil
				}
			}
		}

		marker := "mcode-probe-42"
		type opTiming struct {
			Kind string `json:"kind"`
			Ms   int64  `json:"ms"`
		}
		var timings []opTiming
		run := func(kind string, args map[string]any) (contracts.SandboxOpReply, error) {
			reply, took, err := issue(kind, args)
			if err != nil {
				return reply, err
			}
			timings = append(timings, opTiming{Kind: kind, Ms: took.Milliseconds()})
			fmt.Fprintf(os.Stderr, "[probe] op %s state=%s %dms\n", kind, reply.State, took.Milliseconds())
			return reply, nil
		}

		if _, err := run("writeFile", map[string]any{"path": "/workspace/probe.txt", "data": base64.StdEncoding.EncodeToString([]byte(marker)), "opts": map[string]any{"mkdirp": true}}); err != nil {
			return contracts.DriveResult{}, err
		}
		if _, err := run("readFileChunk", map[string]any{"path": "/workspace/probe.txt"}); err != nil {
			return contracts.DriveResult{}, err
		}
		execReply, err := run("exec", map[string]any{"command": "cat probe.txt; printf ' ran-in '; pwd", "timeoutMs": 30000})
		if err != nil {
			return contracts.DriveResult{}, err
		}
		if _, err := run("stat", map[string]any{"path": "/workspace/probe.txt", "opts": map[string]any{"sha256": true}}); err != nil {
			return contracts.DriveResult{}, err
		}

		var execResult struct {
			Stdout string `json:"stdout"`
		}
		_ = json.Unmarshal(execReply.Result, &execResult)
		resultBody, _ := json.Marshal(map[string]any{
			"content":  []map[string]any{{"type": "text", "text": execResult.Stdout}},
			"is_error": false,
		})
		if err := callHost(ctx, "runner.writer.putToolResult", map[string]any{
			"scope_id": p.ScopeID, "ref": ref, "toolUseId": callID, "result": contracts.RawJSON(resultBody),
		}, nil); err != nil {
			return contracts.DriveResult{}, err
		}
		summary, _ := json.Marshal(map[string]any{"marker_seen": strings.Contains(execResult.Stdout, marker), "stdout": execResult.Stdout, "ops": timings})
		return finishWithText(ctx, p, ref, rev, "sandbox ops probe completed "+string(summary))
	}

	if strings.Contains(promptText, "[directive:sandbox_ask]") && !hasAssistantToolCall(ctxHead.Records) {
		callID := "call_sb_" + p.ScopeID
		tuBody, _ := json.Marshal(map[string]any{
			"tool_use_id":          callID,
			"name":                 "bash",
			"input":                map[string]any{"command": "echo hi"},
			"evaluated_permission": "ask",
			"dispatch":             map[string]any{"result_timeout_ms": 60000},
		})
		if err := callHost(ctx, "runner.writer.requestTool", map[string]any{
			"scope_id": p.ScopeID,
			"ref":      ref,
			"event": contracts.NewEvent{
				Type:      "agent.tool_use",
				DedupeKey: contracts.DedupeToolUse(callID),
				ToolUseID: callID,
				Body:      contracts.RawJSON(tuBody),
			},
		}, nil); err != nil {
			return contracts.DriveResult{}, err
		}
		rec, _ := json.Marshal(map[string]any{
			"message_id": "msg-asst-" + callID,
			"turn_id":    "turn_" + p.ScopeID,
			"message": map[string]any{
				"role": "assistant",
				"content": []map[string]any{{
					"type":      "toolCall",
					"id":        callID,
					"name":      "bash",
					"arguments": map[string]any{"command": "echo hi"},
				}},
				"timestamp": time.Now().UnixMilli(),
			},
		})
		msgBody, _ := json.Marshal(map[string]any{"record": json.RawMessage(rec)})
		var app []contracts.StoredEvent
		if err := callHost(ctx, "runner.writer.appendContext", map[string]any{
			"scope_id":         p.ScopeID,
			"ref":              ref,
			"expectedRevision": rev,
			"events":           []contracts.NewEvent{{Type: "agent.message", Affects: "context", Body: contracts.RawJSON(msgBody)}},
		}, &app); err != nil {
			return contracts.DriveResult{}, err
		}
		if len(app) > 0 {
			rev = app[len(app)-1].Seq
		}
		idleBody, _ := json.Marshal(map[string]any{
			"stop_reason": map[string]any{
				"type":      "requires_action",
				"event_ids": []string{callID},
			},
		})
		if err := callHost(ctx, "runner.writer.append", map[string]any{
			"scope_id": p.ScopeID,
			"ref":      ref,
			"events": []contracts.NewEvent{{
				Type: "session.status_idle",
				Body: contracts.RawJSON(idleBody),
			}},
			"opts": contracts.AppendOptions{},
		}, nil); err != nil {
			return contracts.DriveResult{}, err
		}
		return contracts.DriveResult{Closed: true}, nil
	}

	if calls := sandboxCallsOf(promptText, ctxHead.Records); len(calls) > 0 {
		return runSandboxCalls(ctx, p, ref, rev, ctxHead.Records, calls)
	}

	if strings.Contains(promptText, "[directive:ask_user]") && len(ctxHead.Records) == 0 {
		callID := "call_ask_" + p.ScopeID
		tuBody, _ := json.Marshal(map[string]any{
			"tool_use_id": callID,
			"name":        "ask_user",
			"input":       map[string]any{"question": "Confirm proceed?"},
		})
		if err := callHost(ctx, "runner.writer.requestTool", map[string]any{
			"scope_id": p.ScopeID,
			"ref":      ref,
			"event": contracts.NewEvent{
				Type:      "agent.custom_tool_use",
				DedupeKey: contracts.DedupeToolUse(callID),
				ToolUseID: callID,
				Body:      contracts.RawJSON(tuBody),
			},
		}, nil); err != nil {
			return contracts.DriveResult{}, err
		}
		rec, _ := json.Marshal(map[string]any{
			"message_id": "msg-asst-" + callID,
			"turn_id":    "turn_" + p.ScopeID,
			"message": map[string]any{
				"role": "assistant",
				"content": []map[string]any{{
					"type":      "toolCall",
					"id":        callID,
					"name":      "ask_user",
					"arguments": map[string]any{"question": "Confirm proceed?"},
				}},
				"timestamp": time.Now().UnixMilli(),
			},
		})
		msgBody, _ := json.Marshal(map[string]any{"record": json.RawMessage(rec)})
		var app []contracts.StoredEvent
		if err := callHost(ctx, "runner.writer.appendContext", map[string]any{
			"scope_id":         p.ScopeID,
			"ref":              ref,
			"expectedRevision": rev,
			"events":           []contracts.NewEvent{{Type: "agent.message", Affects: "context", Body: contracts.RawJSON(msgBody)}},
		}, &app); err != nil {
			return contracts.DriveResult{}, err
		}
		askIdleBody, _ := json.Marshal(map[string]any{
			"stop_reason": map[string]any{
				"type":      "requires_action",
				"event_ids": []string{callID},
			},
		})
		if err := callHost(ctx, "runner.writer.append", map[string]any{
			"scope_id": p.ScopeID,
			"ref":      ref,
			"events": []contracts.NewEvent{{
				Type: "session.status_idle",
				Body: contracts.RawJSON(askIdleBody),
			}},
			"opts": contracts.AppendOptions{},
		}, nil); err != nil {
			return contracts.DriveResult{}, err
		}
		return contracts.DriveResult{Yielded: true}, nil
	}

	// The reply names the program, so a test that installs copies of it under other names
	// sees which one answered.
	replyText := filepath.Base(os.Args[0]) + " reply: " + promptText
	if len(unconsumed) == 0 && hasSandboxToolResult(ctxHead.Records) {
		replyText = "sandbox ask completed"
	}
	if strings.HasPrefix(p.LLM.Model, "http-") && p.LLM.BaseURL != "" {
		if txt, err := callRealMockLLM(ctx, p.LLM, promptText); err == nil && txt != "" {
			replyText = txt
		}
	}
	return finishWithText(ctx, p, ref, rev, replyText)
}

func finishWithText(ctx context.Context, p contracts.DriveParams, ref contracts.ThreadRef, rev int64, text string) (contracts.DriveResult, error) {
	msgID := "msg-" + p.ScopeID
	previewDelta, _ := json.Marshal(map[string]any{
		"msg_id": msgID,
		"index":  0,
		"type":   "thinking_delta",
		"delta":  "pondering step 1",
	})
	previewText, _ := json.Marshal(map[string]any{
		"msg_id": msgID,
		"index":  1,
		"type":   "text_delta",
		"delta":  text,
	})
	_ = callHost(ctx, "runner.previews.append", map[string]any{
		"scope_id":  p.ScopeID,
		"sessionId": p.SessionID,
		"previews":  []contracts.RawJSON{contracts.RawJSON(previewDelta), contracts.RawJSON(previewText)},
	}, nil)

	rec, _ := json.Marshal(map[string]any{
		"message_id": msgID,
		"turn_id":    "turn_" + p.ScopeID,
		"message": map[string]any{
			"role": "assistant",
			"content": []map[string]any{
				{"type": "thinking", "thinking": "pondering step 1"},
				{"type": "text", "text": text},
			},
			"timestamp": time.Now().UnixMilli(),
		},
	})
	msgBody, _ := json.Marshal(map[string]any{"record": json.RawMessage(rec)})
	if err := callHost(ctx, "runner.writer.appendContext", map[string]any{
		"scope_id":         p.ScopeID,
		"ref":              ref,
		"expectedRevision": rev,
		"events": []contracts.NewEvent{{
			Type:    "agent.message",
			Affects: "context",
			Body:    contracts.RawJSON(msgBody),
		}},
	}, nil); err != nil {
		return contracts.DriveResult{}, err
	}

	// What the reply "used": one input token, and one output token per byte of the reply.
	usage, _ := json.Marshal(map[string]any{
		"model_request_id": "mr-" + p.ScopeID,
		"model":            p.LLM.Model,
		"model_usage":      map[string]int{"input_tokens": 1, "output_tokens": len(text)},
	})
	if err := callHost(ctx, "runner.writer.append", map[string]any{
		"scope_id": p.ScopeID,
		"ref":      ref,
		"events": []contracts.NewEvent{
			{Type: "span.model_request_end", Body: contracts.RawJSON(usage)},
			{Type: "session.status_idle", Body: contracts.RawJSON(`{"stop_reason":{"type":"end_turn"}}`)},
		},
		"opts": contracts.AppendOptions{},
	}, nil); err != nil {
		return contracts.DriveResult{}, err
	}
	return contracts.DriveResult{Closed: true}, nil
}

// directiveArgs gives the argument of each [directive:<name>:<arg>] in text.
func directiveArgs(text, name string) []string {
	var args []string
	marker := "[directive:" + name + ":"
	for rest := text; ; {
		i := strings.Index(rest, marker)
		if i < 0 {
			return args
		}
		rest = rest[i+len(marker):]
		end := strings.Index(rest, "]")
		if end < 0 {
			return args
		}
		args = append(args, rest[:end])
		rest = rest[end:]
	}
}

func extractLatestPrompt(unconsumed []contracts.StoredEvent) string {
	var parts []string
	for _, ev := range unconsumed {
		var b struct {
			Text    string `json:"text"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(ev.Body, &b) == nil {
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
			for _, c := range b.Content {
				if c.Text != "" {
					parts = append(parts, c.Text)
				}
			}
		}
	}
	return strings.Join(parts, " | ")
}

func extractContentForContext(in contracts.StoredEvent) any {
	var b struct {
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(in.Body, &b) == nil && len(b.Content) > 0 && string(b.Content) != "null" {
		return json.RawMessage(b.Content)
	}
	return []map[string]any{{"type": "text", "text": b.Text}}
}

func callRealMockLLM(ctx context.Context, llm contracts.DriverLLMConfig, prompt string) (string, error) {
	url := strings.TrimRight(llm.BaseURL, "/") + "/v1/messages"
	payload, _ := json.Marshal(map[string]any{
		"model":      llm.Model,
		"max_tokens": 128,
		"messages":   []map[string]any{{"role": "user", "content": prompt}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(payload)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if llm.APIKey != "" {
		req.Header.Set("x-api-key", llm.APIKey)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var parsed struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &parsed) == nil {
		for _, c := range parsed.Content {
			if c.Type == "text" && c.Text != "" {
				return c.Text, nil
			}
		}
	}
	return "", fmt.Errorf("no text from llm")
}

func foldResolvedPendingCalls(ctx context.Context, scopeID string, ref contracts.ThreadRef, recs []contracts.LocatedRecord, rev int64) (int64, error) {
	settled := map[string]bool{}
	for _, lr := range recs {
		var m struct {
			Message struct {
				Role       string `json:"role"`
				ToolCallID string `json:"toolCallId"`
			} `json:"message"`
		}
		if json.Unmarshal(lr.Record, &m) == nil && m.Message.Role == "toolResult" && m.Message.ToolCallID != "" {
			settled[m.Message.ToolCallID] = true
		}
	}
	for _, lr := range recs {
		var m struct {
			Message struct {
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(lr.Record, &m) != nil || m.Message.Role != "assistant" {
			continue
		}
		for _, blk := range m.Message.Content {
			if blk.Type != "toolCall" || blk.ID == "" || settled[blk.ID] {
				continue
			}
			var res *contracts.StoredToolResult
			if err := callHost(ctx, "runner.log.getToolResult", map[string]any{"scope_id": scopeID, "sessionId": ref.SessionID, "toolUseId": blk.ID}, &res); err != nil || res == nil {
				continue
			}
			var rBody struct {
				Content      json.RawMessage `json:"content"`
				IsError      bool            `json:"isError"`
				IsErrorSnake bool            `json:"is_error"`
			}
			_ = json.Unmarshal(res.Result, &rBody)
			if len(rBody.Content) == 0 {
				rBody.Content = json.RawMessage(`[{"type":"text","text":"done"}]`)
			}
			trRec, _ := json.Marshal(map[string]any{
				"message_id": "msg-tr-" + blk.ID,
				"turn_id":    "turn_" + scopeID,
				"message": map[string]any{
					"role":       "toolResult",
					"toolCallId": blk.ID,
					"toolName":   blk.Name,
					"content":    rBody.Content,
					"isError":    rBody.IsError || rBody.IsErrorSnake,
					"timestamp":  time.Now().UnixMilli(),
				},
			})
			evBody, _ := json.Marshal(map[string]any{"record": json.RawMessage(trRec)})
			var app []contracts.StoredEvent
			if err := callHost(ctx, "runner.writer.appendContext", map[string]any{
				"scope_id":         scopeID,
				"ref":              ref,
				"expectedRevision": rev,
				"events":           []contracts.NewEvent{{Type: "agent.tool_result", Affects: "context", ToolUseID: blk.ID, Body: contracts.RawJSON(evBody)}},
			}, &app); err != nil {
				return rev, err
			}
			if len(app) > 0 {
				rev = app[len(app)-1].Seq
			}
			settled[blk.ID] = true
		}
	}
	return rev, nil
}

type hostRPCError struct {
	err *contracts.JSONRPCError
}

func (e *hostRPCError) Error() string { return e.err.Message }

func hasSandboxToolResult(recs []contracts.LocatedRecord) bool {
	for _, lr := range recs {
		var m struct {
			Message struct {
				Role       string `json:"role"`
				ToolCallID string `json:"toolCallId"`
			} `json:"message"`
		}
		if json.Unmarshal(lr.Record, &m) == nil && m.Message.Role == "toolResult" && strings.HasPrefix(m.Message.ToolCallID, "call_sb_") {
			return true
		}
	}
	return false
}

func extractLatestUserRecordText(recs []contracts.LocatedRecord) string {
	for i := len(recs) - 1; i >= 0; i-- {
		var m struct {
			Message struct {
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(recs[i].Record, &m) == nil && m.Message.Role == "user" {
			var parts []string
			for _, c := range m.Message.Content {
				if c.Text != "" {
					parts = append(parts, c.Text)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, " | ")
			}
		}
	}
	return ""
}

func hasAssistantToolCall(recs []contracts.LocatedRecord) bool {
	for _, lr := range recs {
		var m struct {
			Message struct {
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(lr.Record, &m) == nil && m.Message.Role == "assistant" {
			for _, b := range m.Message.Content {
				if b.Type == "toolCall" {
					return true
				}
			}
		}
	}
	return false
}

func sandboxCallsOf(promptText string, records []contracts.LocatedRecord) []sandboxCall {
	if strings.Contains(promptText, sandboxCallsMarker) {
		return parseSandboxCalls(promptText)
	}
	if lastAssistantCallsTools(records) {
		return parseSandboxCalls(newestUserText(records, sandboxCallsMarker))
	}
	return nil
}

func runSandboxCalls(ctx context.Context, p contracts.DriveParams, ref contracts.ThreadRef, rev int64, records []contracts.LocatedRecord, calls []sandboxCall) (contracts.DriveResult, error) {
	var results []string
	for _, c := range calls {
		if text, ok := toolResultText(records, c.ID); ok {
			results = append(results, text)
			continue
		}
		timeoutMs := p.ResultTimeoutMs
		if timeoutMs <= 0 {
			timeoutMs = 60_000
		}
		tuBody, _ := json.Marshal(map[string]any{
			"tool_use_id":          c.ID,
			"name":                 c.Name,
			"tool_name":            c.Name,
			"input":                c.Input,
			"evaluated_permission": "allow",
			"dispatch":             map[string]any{"kind": "sandbox", "result_timeout_ms": timeoutMs},
		})
		if err := callHost(ctx, "runner.writer.requestTool", map[string]any{
			"scope_id": p.ScopeID,
			"ref":      ref,
			"event": contracts.NewEvent{
				Type:      "agent.tool_use",
				DedupeKey: contracts.DedupeToolUse(c.ID),
				ToolUseID: c.ID,
				Body:      contracts.RawJSON(tuBody),
			},
		}, nil); err != nil {
			return contracts.DriveResult{}, err
		}
		rec, _ := json.Marshal(map[string]any{
			"message_id": "msg-asst-" + c.ID,
			"turn_id":    "turn_" + p.ScopeID,
			"message": map[string]any{
				"role":      "assistant",
				"content":   []map[string]any{{"type": "toolCall", "id": c.ID, "name": c.Name, "arguments": c.Input}},
				"timestamp": time.Now().UnixMilli(),
			},
		})
		msgBody, _ := json.Marshal(map[string]any{"record": json.RawMessage(rec)})
		if err := callHost(ctx, "runner.writer.appendContext", map[string]any{
			"scope_id":         p.ScopeID,
			"ref":              ref,
			"expectedRevision": rev,
			"events":           []contracts.NewEvent{{Type: "agent.message", Affects: "context", Body: contracts.RawJSON(msgBody)}},
		}, nil); err != nil {
			return contracts.DriveResult{}, err
		}
		var nowMs int64
		if err := callHost(ctx, "runner.log.events.now", map[string]any{"scope_id": p.ScopeID}, &nowMs); err != nil {
			return contracts.DriveResult{}, err
		}
		yielded, _ := json.Marshal(map[string]any{"wake_at": nowMs + timeoutMs})
		if err := callHost(ctx, "runner.writer.append", map[string]any{
			"scope_id": p.ScopeID,
			"ref":      ref,
			"events":   []contracts.NewEvent{{Type: "session.status_yielded", Body: contracts.RawJSON(yielded)}},
			"opts":     contracts.AppendOptions{},
		}, nil); err != nil {
			return contracts.DriveResult{}, err
		}
		return contracts.DriveResult{Yielded: true, WaitingSandbox: true}, nil
	}
	return finishWithText(ctx, p, ref, rev, "sandbox calls completed: "+strings.Join(results, " | "))
}

const sandboxCallsMarker = "[directive:sandbox_calls]"

type sandboxCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

func parseSandboxCalls(text string) []sandboxCall {
	_, rest, ok := strings.Cut(text, sandboxCallsMarker)
	if !ok {
		return nil
	}
	var calls []sandboxCall
	if err := json.NewDecoder(strings.NewReader(rest)).Decode(&calls); err != nil {
		return nil
	}
	return calls
}

func lastAssistantCallsTools(recs []contracts.LocatedRecord) bool {
	for i := len(recs) - 1; i >= 0; i-- {
		var m struct {
			Message struct {
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(recs[i].Record, &m) != nil || m.Message.Role != "assistant" {
			continue
		}
		return slices.ContainsFunc(m.Message.Content, func(c struct {
			Type string `json:"type"`
		}) bool {
			return c.Type == "toolCall"
		})
	}
	return false
}

func newestUserText(recs []contracts.LocatedRecord, marker string) string {
	for i := len(recs) - 1; i >= 0; i-- {
		var m struct {
			Message struct {
				Role    string `json:"role"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(recs[i].Record, &m) != nil || m.Message.Role != "user" {
			continue
		}
		for _, c := range m.Message.Content {
			if strings.Contains(c.Text, marker) {
				return c.Text
			}
		}
	}
	return ""
}

func toolResultText(recs []contracts.LocatedRecord, id string) (string, bool) {
	for _, lr := range recs {
		var m struct {
			Message struct {
				Role       string `json:"role"`
				ToolCallID string `json:"toolCallId"`
				Content    []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(lr.Record, &m) != nil || m.Message.Role != "toolResult" || m.Message.ToolCallID != id {
			continue
		}
		var parts []string
		for _, c := range m.Message.Content {
			parts = append(parts, c.Text)
		}
		return strings.Join(parts, "\n"), true
	}
	return "", false
}
