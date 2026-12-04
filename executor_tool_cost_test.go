package workflow

import (
	"context"
	"errors"
	"testing"
)

// costToolRunner reports a fixed USD cost per call via CostReportingToolRunner.
type costToolRunner struct {
	costPerCall float64
	calls       int
}

func (r *costToolRunner) Execute(_ context.Context, name string, _ map[string]any) (string, error) {
	return "result from " + name, nil
}

func (r *costToolRunner) ExecuteWithCost(_ context.Context, name string, args map[string]any) (string, StepCost, error) {
	r.calls++
	return "result from " + name, StepCost{USDEstimate: r.costPerCall}, nil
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
	if runner.calls != 2 {
		t.Errorf("runner calls = %d, want 2", runner.calls)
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
