package workflow

import (
	"context"
	"encoding/json"
	"fmt"
)

// ToolRunner is the interface for executing tools (satisfied by tools.ToolRegistry).
type ToolRunner interface {
	Execute(ctx context.Context, name string, args map[string]any) (string, error)
}

// CostReportingToolRunner is an optional extension of ToolRunner for runners
// that know the dollar cost of a tool call (e.g. a paid API). The executor
// probes for this interface — mirroring how vision probes VisionCapable — and
// feeds the returned StepCost into the same recordStepCost path used by llm
// and image steps, so Workflow.Cost and WithBudget accounting apply to tool
// steps as well. Runners that do not implement it execute unchanged with zero
// recorded cost. The executor overrides StepID and Kind on the returned cost;
// the runner only needs to fill in USDEstimate (and optionally tokens/model).
type CostReportingToolRunner interface {
	ExecuteWithCost(ctx context.Context, name string, args map[string]any) (string, StepCost, error)
}

// ToolExecutor calls a registered tool and stores the result in workflow context.
type ToolExecutor struct {
	runner   ToolRunner
	breakers *breakerRegistry // nil = disabled (e.g. in unit tests)
	engine   *Engine          // back-reference for cost recording (set by NewEngine)
}

func NewToolExecutor(runner ToolRunner) *ToolExecutor {
	return &ToolExecutor{runner: runner}
}

func (e *ToolExecutor) Execute(ctx context.Context, step *Step, wf *Workflow) error {
	toolName, _ := step.Config["tool"].(string)
	if toolName == "" {
		return fmt.Errorf("step %s: missing 'tool' in config", step.ID)
	}

	args := make(map[string]any)
	if a, ok := step.Config["args"].(map[string]any); ok {
		// Resolve context references: "$steps.{id}.result" -> actual value
		for k, v := range a {
			args[k] = resolveRef(v, wf)
		}
	} else if a, ok := step.Config["input"].(map[string]any); ok {
		// "input" is an alias for "args" — common in n8n-style templates
		for k, v := range a {
			args[k] = resolveRef(v, wf)
		}
	}

	callCtx := ctx
	if runAs, _ := step.Config["run_as"].(string); runAs != runAsOperator {
		callCtx = withMCPIdentity(ctx, wf.Owner)
	}

	var result string
	var cost StepCost
	costRunner, reportsCost := e.runner.(CostReportingToolRunner)
	err := e.breakers.call("tool:"+toolName, func() error {
		var callErr error
		if reportsCost {
			result, cost, callErr = costRunner.ExecuteWithCost(callCtx, toolName, args)
		} else {
			result, callErr = e.runner.Execute(callCtx, toolName, args)
		}
		return callErr
	})
	if err != nil {
		return fmt.Errorf("tool %s: %w", toolName, err)
	}

	step.Result = result
	// Auto-parse JSON so downstream $steps references can traverse fields
	if parsed := tryParseJSON(result); parsed != nil {
		wf.Context[step.ID] = parsed
	} else {
		wf.Context[step.ID] = result
	}

	if reportsCost && e.engine != nil {
		cost.StepID = step.ID
		cost.Kind = StepTool
		if costErr := e.engine.recordStepCost(wf, cost); costErr != nil {
			return costErr
		}
	}
	return nil
}

// tryParseJSON attempts to parse s as a JSON object or array.
// Returns parsed value on success, nil on failure or non-object/array.
func tryParseJSON(s string) any {
	if len(s) < 2 {
		return nil
	}
	// Only try if it looks like JSON object or array
	if s[0] != '{' && s[0] != '[' {
		return nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(s), &parsed); err != nil {
		return nil
	}
	return parsed
}
