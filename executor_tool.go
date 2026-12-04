package workflow

import (
	"context"
	"encoding/json"
	"errors"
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
	if finishErr := e.finishToolCall(wf, step.ID, toolName, cost, reportsCost, err); finishErr != nil {
		return finishErr
	}

	step.Result = result
	// Auto-parse JSON so downstream $steps references can traverse fields
	if parsed := tryParseJSON(result); parsed != nil {
		wf.Context[step.ID] = parsed
	} else {
		wf.Context[step.ID] = result
	}
	return nil
}

func (e *ToolExecutor) finishToolCall(wf *Workflow, stepID, toolName string, cost StepCost, reportsCost bool, callErr error) error {
	costErr := e.recordToolCost(wf, stepID, cost, reportsCost)
	if costErr != nil {
		if callErr != nil {
			return errors.Join(fmt.Errorf("tool %s: %w", toolName, callErr), costErr)
		}
		return costErr
	}
	if callErr != nil {
		return fmt.Errorf("tool %s: %w", toolName, callErr)
	}
	return nil
}

func (e *ToolExecutor) recordToolCost(wf *Workflow, stepID string, cost StepCost, reportsCost bool) error {
	if !reportsCost || e.engine == nil || cost == (StepCost{}) {
		return nil
	}
	cost.StepID = stepID
	cost.Kind = StepTool
	return e.engine.recordStepCost(wf, cost)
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
