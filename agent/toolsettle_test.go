package agent

import (
	"context"
	"encoding/json"
	"iter"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"

	"github.com/Autumn-27/artex/db"
)

type settleCall struct{ id, name string }

// settleProvider streams one turn of tool calls, optionally taking modelTime to
// do so, then answers every later request with plain text.
type settleProvider struct {
	captureUsageProvider
	mu       sync.Mutex
	requests []llm.CompletionRequest
}

func newSettleProvider(modelTime time.Duration, calls ...settleCall) *settleProvider {
	p := &settleProvider{}
	var turn atomic.Int32
	p.stream = func(_ context.Context, yield func(llm.StreamEvent, error) bool) {
		if turn.Add(1) > 1 {
			yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "wrapped up"}, nil)
			return
		}
		time.Sleep(modelTime)
		for _, c := range calls {
			if !yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: c.id, ToolName: c.name}, nil) ||
				!yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{}`}, nil) {
				return
			}
		}
	}
	return p
}

func (p *settleProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	return p.captureUsageProvider.Stream(ctx, req)
}

func settleTool(name string, run func(context.Context) (actool.Result, error)) actool.CoreTool {
	return writeTool(name, name, obj(map[string]any{}), func(ctx context.Context, _ json.RawMessage) (actool.Result, error) {
		return run(ctx)
	})
}

func runSettle(t *testing.T, ctx context.Context, p *settleProvider, budget time.Duration, tools ...actool.CoreTool) (map[string]db.Activity, harness.TerminalReason) {
	t.Helper()
	results := map[string]db.Activity{}
	_, reason, _ := captureRun(ctx, agentcore.Options{
		Provider: p, Tools: tools, PermissionMode: permission.ModeBypass, WorkingDir: t.TempDir(),
		MaxDuration: budget, Settlement: &harness.Settlement{Prompt: "wrap up", MaxTurns: 2},
	}, "go", func(a db.Activity) {
		if a.Kind == "tool_result" {
			results[a.ToolUseID] = a
		}
	})
	return results, reason
}

// The run's time budget often expires while the model is still streaming. The
// write-back the model then asks for takes milliseconds and must be executed and
// reported as it happened, not as "interrupted".
func TestWriteBackSurvivesBudgetExpiredDuringModelStream(t *testing.T) {
	var writes atomic.Int32
	p := newSettleProvider(60*time.Millisecond, settleCall{"w1", "record_fact"})
	results, reason := runSettle(t, context.Background(), p, 20*time.Millisecond,
		settleTool("record_fact", func(ctx context.Context) (actool.Result, error) {
			time.Sleep(20 * time.Millisecond)
			if err := ctx.Err(); err != nil {
				return actool.Result{}, err
			}
			writes.Add(1)
			return actool.Text("fact recorded: 7"), nil
		}))

	if writes.Load() != 1 {
		t.Fatalf("writes=%d, want 1", writes.Load())
	}
	got := results["w1"]
	if got.IsError || got.Detail != "fact recorded: 7" {
		t.Fatalf("trace result = error:%v %q, want the real result", got.IsError, got.Detail)
	}
	if reason != harness.ReasonTimeout {
		t.Fatalf("reason=%q, want the run to still settle on its time budget", reason)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) < 2 {
		t.Fatalf("model requests=%d, want a wrap-up turn", len(p.requests))
	}
	raw, _ := json.Marshal(p.requests[1].Messages)
	if !strings.Contains(string(raw), "fact recorded: 7") {
		t.Fatalf("the model was not told the fact was saved: %s", raw)
	}
}

func TestInterruptedToolKeepsPartialOutputAndReason(t *testing.T) {
	p := newSettleProvider(0, settleCall{"b1", "Bash"})
	results, _ := runSettle(t, context.Background(), p, 50*time.Millisecond,
		settleTool("Bash", func(ctx context.Context) (actool.Result, error) {
			<-ctx.Done()
			return actool.Text("80/tcp open"), nil
		}))
	got := results["b1"]
	for _, want := range []string{interruptedToolText, "time budget", "80/tcp open"} {
		if !strings.Contains(got.Detail, want) {
			t.Fatalf("trace detail %q does not contain %q", got.Detail, want)
		}
	}
	if !strings.Contains(string(got.Metadata), `"run_budget"`) {
		t.Fatalf("error=%v metadata=%s", got.IsError, got.Metadata)
	}
}

// A call reported as not executed must never run afterwards.
func TestInterruptedQueuedToolIsReportedNotExecutedAndNeverRuns(t *testing.T) {
	var ran atomic.Bool
	p := newSettleProvider(0, settleCall{"b1", "Bash"}, settleCall{"q1", "Write"})
	results, _ := runSettle(t, context.Background(), p, 50*time.Millisecond,
		settleTool("Bash", func(ctx context.Context) (actool.Result, error) {
			<-ctx.Done()
			return actool.Text("partial"), nil
		}),
		settleTool("Write", func(context.Context) (actool.Result, error) {
			ran.Store(true)
			return actool.Text("written"), nil
		}))
	if got := results["q1"]; !got.IsError || !strings.Contains(got.Detail, "was not executed") {
		t.Fatalf("trace result = %+v", got)
	}
	time.Sleep(50 * time.Millisecond)
	if ran.Load() {
		t.Fatal("a tool reported as not executed ran")
	}
}

func TestInterruptedToolNamesTheUserPause(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	p := newSettleProvider(0, settleCall{"b1", "Bash"})
	results, _ := runSettle(t, ctx, p, 0,
		settleTool("Bash", func(ctx context.Context) (actool.Result, error) {
			cancel(AbortPausedByUser)
			<-ctx.Done()
			return actool.Text("partial"), nil
		}))
	got := results["b1"]
	if !strings.Contains(got.Detail, AbortPausedByUser.Short) || !strings.Contains(string(got.Metadata), AbortPausedByUser.Code) {
		t.Fatalf("detail=%q metadata=%s", got.Detail, got.Metadata)
	}
}

func TestToolTrackerAbandonedCallIsRefused(t *testing.T) {
	tr := newToolTracker()
	tr.runCtx = context.Background()
	if o := tr.settle("x", "Bash", "{}"); o.state != callNotStarted {
		t.Fatalf("state=%v", o.state)
	}
	ran := false
	tool := trackTools([]actool.CoreTool{settleTool("Bash", func(context.Context) (actool.Result, error) {
		ran = true
		return actool.Text("ok"), nil
	})})[0]
	res, err := tool.Call(withToolTracker(context.Background(), tr), json.RawMessage(`{}`), &actool.ToolContext{ToolUseID: "x"})
	if err != nil || !res.IsError || ran {
		t.Fatalf("res=%+v err=%v ran=%v", res, err, ran)
	}
}

// ask_operator pauses its own run and returns only after that run has exited, so
// the trace must report the delivered question without waiting for the call.
func TestAskOperatorPauseIsNotAnError(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	exited := make(chan struct{})
	p := newSettleProvider(0, settleCall{"a1", "ask_operator"})
	start := time.Now()
	results, reason := runSettle(t, ctx, p, 0,
		settleTool("ask_operator", func(context.Context) (actool.Result, error) {
			cancel(AbortOperatorHandoff)
			<-exited
			return actool.Text("late"), nil
		}))
	close(exited)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("the pause took %v: it waited for ask_operator", took)
	}
	got := results["a1"]
	if got.IsError || got.Detail != operatorQuestionDelivered || strings.Contains(got.Detail, interruptedToolText) {
		t.Fatalf("trace result = error:%v %q", got.IsError, got.Detail)
	}
	if !strings.Contains(string(got.Metadata), AbortOperatorHandoff.Code) {
		t.Fatalf("metadata=%s", got.Metadata)
	}
	if reason != harness.ReasonAbortedTools {
		t.Fatalf("reason=%q, want the run to stop for the pause", reason)
	}
}

func TestAskOperatorCutOffByTheUserIsStillAnError(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	exited := make(chan struct{})
	p := newSettleProvider(0, settleCall{"a1", "ask_operator"})
	results, _ := runSettle(t, ctx, p, 0,
		settleTool("ask_operator", func(context.Context) (actool.Result, error) {
			cancel(AbortPausedByUser)
			<-exited
			return actool.Text("late"), nil
		}))
	close(exited)
	if got := results["a1"]; !got.IsError || !strings.Contains(got.Detail, AbortPausedByUser.Short) {
		t.Fatalf("trace result = error:%v %q", got.IsError, got.Detail)
	}
}
