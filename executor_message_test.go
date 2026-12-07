package workflow

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

// The message text must never reach the log; only its length does. The text
// must still reach the user and the step result.
//
// Mutation: put slog.String("text", content) back into either log call in
// executor_message.go — the tests below must then fail by assertion.

const secretPayload = "SECRET-PAYLOAD-123"

func swapDefaultLogger(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestMessageExecutor_NilBusLogsLengthNotText(t *testing.T) {
	buf := swapDefaultLogger(t)
	wf := &Workflow{ID: "wf1", Owner: "telegram:1", Context: map[string]any{}}
	step := &Step{ID: "m1", Config: map[string]any{"content": secretPayload}}
	if err := NewMessageExecutor(nil).Execute(context.Background(), step, wf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, secretPayload) {
		t.Errorf("log contains message text: %s", out)
	}
	if !strings.Contains(out, "content_length=18") {
		t.Errorf("log missing content_length=18: %s", out)
	}
	if step.Result != secretPayload {
		t.Errorf("step.Result = %v, want full text %q (behaviour must not change)", step.Result, secretPayload)
	}
}

func TestMessageExecutor_NoOwnerLogsLengthNotText(t *testing.T) {
	buf := swapDefaultLogger(t)
	bus := &captureBus{}
	wf := &Workflow{ID: "wf1", Owner: "", Context: map[string]any{}}
	step := &Step{ID: "m1", Config: map[string]any{"content": secretPayload}}
	if err := NewMessageExecutor(bus).Execute(context.Background(), step, wf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, secretPayload) {
		t.Errorf("log contains message text: %s", out)
	}
	if !strings.Contains(out, "content_length=18") {
		t.Errorf("log missing content_length=18: %s", out)
	}
	if step.Result != secretPayload {
		t.Errorf("step.Result = %v, want full text %q (behaviour must not change)", step.Result, secretPayload)
	}
}

func TestMessageExecutor_DeliveryUnchanged(t *testing.T) {
	swapDefaultLogger(t)
	bus := &captureBus{}
	wf := &Workflow{ID: "wf1", Owner: "telegram:1", Context: map[string]any{}}
	step := &Step{ID: "m1", Config: map[string]any{"content": secretPayload}}
	if err := NewMessageExecutor(bus).Execute(context.Background(), step, wf); err != nil {
		t.Fatal(err)
	}
	if len(bus.msgs) != 1 || bus.msgs[0].Content != secretPayload {
		t.Fatalf("published = %#v, want one message with full content %q", bus.msgs, secretPayload)
	}
	if step.Result != "delivered" {
		t.Errorf("step.Result = %v, want %q", step.Result, "delivered")
	}
}
