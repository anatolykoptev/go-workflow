package workflow

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync/atomic"
	"testing"
)

// costToolRunner reports a fixed cost per call via CostReportingToolRunner.
type costToolRunner struct {
	costPerCall float64
	cost        StepCost
	err         error
	calls       atomic.Int64
}

func (r *costToolRunner) Execute(_ context.Context, name string, _ map[string]any) (string, error) {
	return "result from " + name, nil
}

func (r *costToolRunner) ExecuteWithCost(_ context.Context, name string, args map[string]any) (string, StepCost, error) {
	r.calls.Add(1)
	cost := r.cost
	if cost == (StepCost{}) {
		cost = StepCost{USDEstimate: r.costPerCall}
	}
	return "result from " + name, cost, r.err
}

// 1. Two tool steps reporting $0.60 each against a $1.00 budget: the first
// completes, the second fails with ErrBudgetExceeded, and the workflow cost
// preserves the overrun total ($1.20) — mirroring the llm overrun path.
//
// Mutation: drop the type assertion in ToolExecutor (always call Execute) →
// no error is raised and the cost stays 0.
func TestToolExecutor_CostReportingRunner_BudgetExceeded(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	runner := &costToolRunner{costPerCall: 0.60}
	eng := NewEngine(store, WithToolRunner(runner), WithBudget(1.0))

	wf := NewWorkflow("wf-toolcost", "n", "o", []Step{
		{ID: "t1", Kind: StepTool, Config: map[string]any{"tool": "paid"}, State: StepPending},
		{ID: "t2", Kind: StepTool, Config: map[string]any{"tool": "paid"}, DependsOn: []string{"t1"}, State: StepPending},
	})
	if err := store.Save(wf); err != nil {
		t.Fatal(err)
	}

	err := eng.Start(context.Background(), "wf-toolcost")
	if err == nil {
		t.Fatal("expected error from budget overrun, got nil")
	}

	loaded, ok := store.Load("wf-toolcost")
	if !ok {
		t.Fatal("workflow not found in store")
	}
	if loaded.State != StateFailed {
		t.Errorf("workflow state = %s, want failed", loaded.State)
	}
	if got := loaded.GetStep("t2").State; got != StepFailed {
		t.Errorf("t2 state = %s, want failed", got)
	}
	if got := loaded.GetStep("t1").State; got != StepCompleted {
		t.Errorf("t1 state = %s, want completed", got)
	}
	if loaded.Cost == nil {
		t.Fatal("Cost not recorded")
	}
	if !floatNearlyEqual(loaded.Cost.USDEstimate, 1.20, 1e-9) {
		t.Errorf("USDEstimate = %f, want 1.20", loaded.Cost.USDEstimate)
	}
	if sc, ok := loaded.Cost.BySteps["t1"]; !ok || sc.Kind != StepTool {
		t.Errorf("BySteps[t1] = %+v (ok=%v), want Kind=%s", sc, ok, StepTool)
	}
	if got := runner.calls.Load(); got != 2 {
		t.Errorf("runner calls = %d, want 2", got)
	}
}

// 2. ErrBudgetExceeded is wrapped in the step failure, same as the llm path.
func TestToolExecutor_CostReportingRunner_ErrorIsBudgetExceeded(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	runner := &costToolRunner{costPerCall: 2.00}
	eng := NewEngine(store, WithToolRunner(runner), WithBudget(1.0))

	wf := NewWorkflow("wf-toolcost2", "n", "o", nil)
	step := &Step{ID: "t1", Kind: StepTool, Config: map[string]any{"tool": "paid"}}
	ex := eng.executors[StepTool].(*ToolExecutor)
	err := ex.Execute(context.Background(), step, wf)
	if err == nil {
		t.Fatal("expected ErrBudgetExceeded, got nil")
	}
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Errorf("expected ErrBudgetExceeded wrap, got %v", err)
	}
	if !floatNearlyEqual(wf.Cost.USDEstimate, 2.00, 1e-9) {
		t.Errorf("USDEstimate = %f, want 2.00 (partial cost preserved)", wf.Cost.USDEstimate)
	}
}

// 3. Regression: a plain ToolRunner (no CostReportingToolRunner) records no
// cost and runs unchanged even with a budget configured.
func TestToolExecutor_PlainRunner_NoCost(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	runner := &mockToolRunner{results: map[string]string{"echo": "hello"}}
	eng := NewEngine(store, WithToolRunner(runner), WithBudget(0.0001))

	wf := NewWorkflow("wf-plaincost", "n", "o", []Step{
		{ID: "t1", Kind: StepTool, Config: map[string]any{"tool": "echo"}, State: StepPending},
	})
	if err := store.Save(wf); err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(context.Background(), "wf-plaincost"); err != nil {
		t.Fatalf("plain runner should not trip budget: %v", err)
	}

	loaded, ok := store.Load("wf-plaincost")
	if !ok {
		t.Fatal("workflow not found in store")
	}
	if loaded.State != StateCompleted {
		t.Errorf("state = %s, want completed", loaded.State)
	}
	if loaded.Cost != nil && loaded.Cost.USDEstimate != 0 {
		t.Errorf("USDEstimate = %f, want 0 for plain runner", loaded.Cost.USDEstimate)
	}
	if loaded.Context["t1"] != "hello" {
		t.Errorf("context[t1] = %v, want hello", loaded.Context["t1"])
	}
}

// 4. MultiToolRunner forwards cost reporting to an inner cost-reporting runner.
func TestMultiToolRunner_ForwardsCost(t *testing.T) {
	t.Parallel()
	inner := &costToolRunner{costPerCall: 0.25}
	multi := NewMultiToolRunner()
	multi.Register(inner, "paid")
	multi.Register(&mockToolRunner{})

	store := newTestStore(t)
	eng := NewEngine(store, WithToolRunner(multi), WithBudget(1.0))
	wf := NewWorkflow("wf-multicost", "n", "o", nil)
	step := &Step{ID: "t1", Kind: StepTool, Config: map[string]any{"tool": "paid"}}
	ex := eng.executors[StepTool].(*ToolExecutor)
	if err := ex.Execute(context.Background(), step, wf); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if wf.Cost == nil || !floatNearlyEqual(wf.Cost.USDEstimate, 0.25, 1e-9) {
		t.Errorf("USDEstimate = %+v, want 0.25", wf.Cost)
	}
}

// Mutation: remove the ErrBudgetExceeded terminal branch in handleStepError →
// retry re-runs the paid call (4 calls) or on_error=skip hides the budget failure.
func TestToolExecutor_BudgetExceededIsTerminal(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	runner := &costToolRunner{costPerCall: 2.00}
	eng := NewEngine(store, WithToolRunner(runner), WithBudget(1.0))

	wf := NewWorkflow("wf-toolcost-terminal", "n", "o", []Step{
		{ID: "t1", Kind: StepTool, Config: map[string]any{
			"tool":     "paid",
			"on_error": OnErrorSkip,
			"retry": map[string]any{
				"max":      float64(3),
				"delay_ms": float64(1),
			},
		}, State: StepPending},
	})
	if err := store.Save(wf); err != nil {
		t.Fatal(err)
	}

	err := eng.Start(context.Background(), "wf-toolcost-terminal")
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("Start error = %v, want ErrBudgetExceeded", err)
	}
	if got := runner.calls.Load(); got != 1 {
		t.Errorf("runner calls = %d, want 1 (budget errors must not retry)", got)
	}

	loaded, ok := store.Load("wf-toolcost-terminal")
	if !ok {
		t.Fatal("workflow not found in store")
	}
	if loaded.State != StateFailed {
		t.Errorf("workflow state = %s, want failed", loaded.State)
	}
	if !strings.Contains(loaded.Error, ErrBudgetExceeded.Error()) {
		t.Errorf("workflow error = %q, want ErrBudgetExceeded", loaded.Error)
	}
	if got := loaded.GetStep("t1").State; got != StepFailed {
		t.Errorf("t1 state = %s, want failed", got)
	}
}

// Mutation: restore token-price precedence for tool steps in recordStepCost →
// the runner's explicit $2.00 charge is repriced to about $0.001.
func TestToolExecutor_RunnerUSDOverridesTokenPricing(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	runner := &costToolRunner{cost: StepCost{
		Model:       "claude-haiku-4-5",
		InputTokens: 1000,
		USDEstimate: 2.00,
	}}
	eng := NewEngine(store, WithToolRunner(runner))

	wf := NewWorkflow("wf-tool-usd-precedence", "n", "o", nil)
	step := &Step{ID: "t1", Kind: StepTool, Config: map[string]any{"tool": "paid"}}
	ex := eng.executors[StepTool].(*ToolExecutor)
	if err := ex.Execute(context.Background(), step, wf); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if wf.Cost == nil {
		t.Fatal("Cost not recorded")
	}
	if !floatNearlyEqual(wf.Cost.USDEstimate, 2.00, 1e-9) {
		t.Errorf("USDEstimate = %f, want runner-reported 2.00", wf.Cost.USDEstimate)
	}
	if got := wf.Cost.BySteps["t1"].USDEstimate; !floatNearlyEqual(got, 2.00, 1e-9) {
		t.Errorf("BySteps[t1].USDEstimate = %f, want runner-reported 2.00", got)
	}
}

// Mutation: remove the negative/non-finite USDEstimate validation in
// recordStepCost → invalid runner charges are recorded and return no error.
func TestToolExecutor_RejectsInvalidUSDEstimate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		usd  float64
	}{
		{"negative", -0.01},
		{"nan", math.NaN()},
		{"positive-infinity", math.Inf(1)},
		{"negative-infinity", math.Inf(-1)},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			runner := &costToolRunner{cost: StepCost{USDEstimate: tc.usd}}
			eng := NewEngine(store, WithToolRunner(runner))

			wf := NewWorkflow("wf-tool-invalid-usd-"+tc.name, "n", "o", nil)
			step := &Step{ID: "t1", Kind: StepTool, Config: map[string]any{"tool": "paid"}}
			ex := eng.executors[StepTool].(*ToolExecutor)
			if err := ex.Execute(context.Background(), step, wf); err == nil {
				t.Fatalf("Execute with USDEstimate %v succeeded, want validation error", tc.usd)
			}
			if wf.Cost != nil {
				t.Errorf("Cost = %+v, want nil after rejecting invalid USDEstimate", wf.Cost)
			}
		})
	}
}

// Mutation: drop ErrInvalidStepCost from the terminalCostError condition in
// handleStepError → the malformed post-call charge is retried (4 calls) and
// on_error routing skips the step instead of failing it terminally.
func TestToolExecutor_InvalidUSDEstimateIsTerminal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		usd  float64
	}{
		{"nan", math.NaN()},
		{"negative", -1},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			runner := &costToolRunner{cost: StepCost{USDEstimate: tc.usd}}
			eng := NewEngine(store, WithToolRunner(runner))

			wfID := "wf-tool-invalid-terminal-" + tc.name
			wf := NewWorkflow(wfID, "n", "o", []Step{
				{ID: "t1", Kind: StepTool, Config: map[string]any{
					"tool":     "paid",
					"on_error": OnErrorSkip,
					"retry": map[string]any{
						"max":      float64(3),
						"delay_ms": float64(1),
					},
				}, State: StepPending},
			})
			if err := store.Save(wf); err != nil {
				t.Fatal(err)
			}

			err := eng.Start(context.Background(), wfID)
			if !errors.Is(err, ErrInvalidStepCost) {
				t.Fatalf("Start error = %v, want ErrInvalidStepCost", err)
			}
			if got := runner.calls.Load(); got != 1 {
				t.Errorf("runner calls = %d, want 1 (invalid cost must not retry)", got)
			}

			loaded, ok := store.Load(wfID)
			if !ok {
				t.Fatal("workflow not found in store")
			}
			step := loaded.GetStep("t1")
			if step == nil {
				t.Fatal("step t1 not found in stored workflow")
			}
			if got := step.State; got != StepFailed {
				t.Errorf("t1 state = %s, want failed", got)
			}
		})
	}
}

// Mutation: return immediately when ExecuteWithCost reports an error → the
// charge returned with that error is never recorded and wf.Cost stays nil.
func TestToolExecutor_RecordsCostWhenCallErrors(t *testing.T) {
	t.Parallel()
	callErr := errors.New("paid call failed")
	store := newTestStore(t)
	runner := &costToolRunner{costPerCall: 0.75, err: callErr}
	eng := NewEngine(store, WithToolRunner(runner))

	wf := NewWorkflow("wf-tool-cost-error", "n", "o", nil)
	step := &Step{ID: "t1", Kind: StepTool, Config: map[string]any{"tool": "paid"}}
	ex := eng.executors[StepTool].(*ToolExecutor)
	err := ex.Execute(context.Background(), step, wf)
	if !errors.Is(err, callErr) {
		t.Fatalf("Execute error = %v, want wrapped call error", err)
	}
	if wf.Cost == nil {
		t.Fatal("Cost not recorded for a paid call that returned an error")
	}
	if !floatNearlyEqual(wf.Cost.USDEstimate, 0.75, 1e-9) {
		t.Errorf("USDEstimate = %f, want 0.75", wf.Cost.USDEstimate)
	}
}

// Mutation: remove the zero-cost guard in ToolExecutor → MultiToolRunner's
// zero StepCost for a plain runner creates a non-nil Cost with an empty charge.
func TestMultiToolRunner_PlainRunnerZeroCostNotRecorded(t *testing.T) {
	t.Parallel()
	multi := NewMultiToolRunner(&mockToolRunner{results: map[string]string{"echo": "hello"}})
	store := newTestStore(t)
	eng := NewEngine(store, WithToolRunner(multi))

	wf := NewWorkflow("wf-multi-zero-cost", "n", "o", nil)
	step := &Step{ID: "t1", Kind: StepTool, Config: map[string]any{"tool": "echo"}}
	ex := eng.executors[StepTool].(*ToolExecutor)
	if err := ex.Execute(context.Background(), step, wf); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if wf.Cost != nil {
		t.Errorf("Cost = %+v, want nil for a zero-valued StepCost", wf.Cost)
	}
}
