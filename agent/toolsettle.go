package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// Norma answers every unfinished tool call with interruptedToolText as soon as
// the run's time budget or its context ends, without waiting for the call. The
// budget usually runs out while the model is streaming, so a write-back that
// takes milliseconds was reported as interrupted although it reached the
// database. The tracker below follows each call, so captureRunSession can record
// what really happened to it.
const interruptedToolText = "tool execution interrupted"

// operatorQuestionDelivered is the result of an ask_operator call that paused its
// own run: the question is posted before the pause starts.
const operatorQuestionDelivered = "Question delivered to the operator. The intent is paused until the operator replies; the reply arrives as the next input."

const (
	// writeBackGrace bounds how long a write-back may run past the run budget.
	writeBackGrace = 30 * time.Second
	// writeBackStartGrace covers the hooks that run before a write-back starts.
	writeBackStartGrace = 3 * time.Second
	// interruptedGrace lets a cancelled call return its partial output.
	interruptedGrace = 3 * time.Second
	// interruptedOutputMax caps the partial output kept, like Norma's own cap.
	interruptedOutputMax = 30000
)

// isWriteBackTool reports whether a tool only persists what the agent already
// knows, so finishing it past the run's time budget is wanted.
func isWriteBackTool(name string) bool {
	switch name {
	case "record_fact", "insert_assets", "report_finding", "update_finding_report", "record_coverage",
		"record_capability", "upsert_hypothesis", "save_task_credential",
		"prove_goal", "goal_met", "add_intent", "add_hint", "set_goals", "set_constraints", "report_planning_wait":
		return true
	default:
		return false
	}
}

func isWriteBackCall(name, input string) bool {
	if name == actool.ExecuteExtraToolName {
		var in struct {
			ToolName string `json:"tool_name"`
		}
		_ = json.Unmarshal([]byte(input), &in)
		name = in.ToolName
	}
	return isWriteBackTool(name)
}

func isInterruptedResult(b *llm.ContentBlock) bool {
	return b.IsError && len(b.Content) == 1 && b.Content[0].Text == interruptedToolText
}

type callState int

const (
	callNotStarted callState = iota
	callRunning
	callFinished
)

type callOutcome struct {
	state   callState
	text    string
	isError bool
	write   bool
	asked   bool // an ask_operator call
}

type trackedCall struct {
	started   chan struct{}
	done      chan struct{}
	begun     bool
	abandoned bool
	cut       bool // the call's context had ended when it returned
	text      string
	isError   bool
}

type toolTracker struct {
	// runCtx is the run's context without the time budget: it ends only on a
	// real cancellation (pause, kill, shutdown). Set before the run starts.
	runCtx context.Context

	mu          sync.Mutex
	calls       map[string]*trackedCall
	interrupted time.Time
}

func newToolTracker() *toolTracker { return &toolTracker{calls: map[string]*trackedCall{}} }

type toolTrackerKey struct{}

func withToolTracker(ctx context.Context, t *toolTracker) context.Context {
	return context.WithValue(ctx, toolTrackerKey{}, t)
}

func (t *toolTracker) callLocked(id string) *trackedCall {
	c := t.calls[id]
	if c == nil {
		c = &trackedCall{started: make(chan struct{}), done: make(chan struct{})}
		t.calls[id] = c
	}
	return c
}

// begin registers the start of a call. It is false when the call was already
// reported as not executed, or when startCtx ended before the call could start
// (Norma starts queued calls without looking at the budget).
func (t *toolTracker) begin(id string, startCtx context.Context) (*trackedCall, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.callLocked(id)
	if !c.begun && startCtx.Err() != nil {
		c.abandoned = true
	}
	if c.abandoned {
		return nil, false
	}
	if !c.begun {
		c.begun = true
		close(c.started)
	}
	return c, true
}

// settle waits a bounded time for an interrupted call and reports its outcome.
// All calls interrupted together share the same waiting time. ask_operator is
// never waited for: it returns only after this run has exited.
func (t *toolTracker) settle(id, name, input string) callOutcome {
	write := isWriteBackCall(name, input)
	t.mu.Lock()
	c := t.callLocked(id)
	begun := c.begun
	if t.interrupted.IsZero() {
		t.interrupted = time.Now()
	}
	since := t.interrupted
	t.mu.Unlock()

	budgetOnly := t.runCtx.Err() == nil
	if !begun && write && budgetOnly {
		waitUntil(t.runCtx, c.started, since.Add(writeBackStartGrace))
	}
	t.mu.Lock()
	if !c.begun {
		c.abandoned = true
		t.mu.Unlock()
		return callOutcome{state: callNotStarted, write: write}
	}
	t.mu.Unlock()
	if name == "ask_operator" {
		return callOutcome{state: callRunning, asked: true}
	}

	finished := false
	if write && budgetOnly {
		finished = waitUntil(t.runCtx, c.done, since.Add(writeBackGrace))
	}
	if !finished {
		finished = waitUntil(context.Background(), c.done, time.Now().Add(min(interruptedGrace, max(0, time.Until(since.Add(interruptedGrace))))))
	}
	if !finished {
		return callOutcome{state: callRunning, write: write}
	}
	return callOutcome{state: callFinished, text: c.text, isError: c.isError, write: write}
}

// endedEarly covers the calls Norma did not answer itself: refused because the
// run was already over, or returned after the run's budget or context ended.
func (t *toolTracker) endedEarly(id string) (callState, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.calls[id]
	switch {
	case c == nil:
		return callNotStarted, false
	case c.abandoned:
		return callNotStarted, true
	default:
		return callFinished, c.cut
	}
}

func waitUntil(ctx context.Context, ch <-chan struct{}, deadline time.Time) bool {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-ctx.Done():
	case <-timer.C:
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// describe renders the outcome for the activity trace.
func (o callOutcome) describe(ctx context.Context) (text string, isError bool, meta json.RawMessage) {
	code, reason := "run_budget", "this run's time budget (run_seconds or the task deadline) ran out"
	if ctx.Err() != nil {
		if c, short, _, ok := AbortReason(ctx); ok {
			code, reason = c, short
		}
	}
	if o.asked && code == AbortOperatorHandoff.Code {
		meta, _ = json.Marshal(map[string]any{"cause": code, "state": "finished"})
		return operatorQuestionDelivered, false, meta
	}
	state := "finished"
	switch o.state {
	case callNotStarted:
		state, isError = "not_started", true
		text = interruptedToolText + ": the call was not executed, nothing was changed; " + reason
	case callRunning:
		state, isError = "unknown", true
		text = interruptedToolText + ": the call started but did not return in time, so its effect is unknown; check before repeating it; " + reason
	case callFinished:
		if o.write {
			text, isError = o.text, o.isError
			break
		}
		isError = true
		text = interruptedToolText + ": the run stopped while this call was running, so its output may be incomplete; " + reason
		if strings.TrimSpace(o.text) != "" {
			text += "\nOutput before the interruption:\n" + o.text
		}
	}
	meta, _ = json.Marshal(map[string]any{"interrupted": true, "cause": code, "state": state})
	return text, isError, meta
}

// modelText is what the conversation keeps when Norma has not yet replaced its
// placeholder with the call's own result. Tool output is left out here because
// it has not been framed as untrusted data.
func (o callOutcome) modelText(shown string) string {
	if o.state == callFinished && !o.write {
		line, _, _ := strings.Cut(shown, "\n")
		return line
	}
	return shown
}

// trackedTool reports a tool's start and result to the run's toolTracker.
type trackedTool struct{ actool.CoreTool }

func trackTools(tools []actool.CoreTool) []actool.CoreTool {
	out := make([]actool.CoreTool, len(tools))
	for i, t := range tools {
		out[i] = &trackedTool{CoreTool: t}
	}
	return out
}

// AcceptsRawInput forwards the tool's opt-out of the harness schema check; the
// embedded interface alone would hide it.
func (t *trackedTool) AcceptsRawInput() bool {
	r, ok := t.CoreTool.(interface{ AcceptsRawInput() bool })
	return ok && r.AcceptsRawInput()
}

func (t *trackedTool) Call(ctx context.Context, input json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	tr, _ := ctx.Value(toolTrackerKey{}).(*toolTracker)
	if tr == nil || tc == nil || tc.ToolUseID == "" {
		return t.CoreTool.Call(ctx, input, tc)
	}
	write := isWriteBackCall(t.Name(), string(input))
	startCtx := ctx
	if write {
		startCtx = tr.runCtx
	}
	c, ok := tr.begin(tc.ToolUseID, startCtx)
	if !ok {
		return actool.Errorf(interruptedToolText + ": the call was not executed"), nil
	}
	if write {
		var cancel context.CancelFunc
		ctx, cancel = writeBackContext(ctx, tr.runCtx)
		defer cancel()
	}
	res, err := t.CoreTool.Call(ctx, input, tc)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	select {
	case <-c.done:
	default:
		c.cut = ctx.Err() != nil
		c.text, c.isError = clipInterruptedOutput(blocksText(res.Content)), res.IsError
		if err != nil {
			c.text, c.isError = "Error: "+err.Error(), true
		}
		close(c.done)
	}
	return res, err
}

// writeBackContext outlives the run's time budget by writeBackGrace but still
// ends at once when the run itself is cancelled.
func writeBackContext(ctx, runCtx context.Context) (context.Context, context.CancelFunc) {
	out, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stopRun := context.AfterFunc(runCtx, func() { cancel(context.Cause(runCtx)) })
	stopBudget := context.AfterFunc(ctx, func() {
		timer := time.NewTimer(writeBackGrace)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel(context.DeadlineExceeded)
		case <-out.Done():
		}
	})
	return out, func() {
		stopRun()
		stopBudget()
		cancel(nil)
	}
}

func clipInterruptedOutput(s string) string {
	if len(s) <= interruptedOutputMax {
		return s
	}
	end := interruptedOutputMax
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "\n[output truncated]"
}
