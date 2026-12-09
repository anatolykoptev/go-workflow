package workflow

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

// The message text must never reach the log; only its length does. The text
// must still reach the user and the step result.
//
// Mutation: the tests below must fail by assertion when (1) either log call
// includes slog.String("text", content[:6]) or the full content, (2) the
// no-owner log call drops its workflow attribute, or (3) the no-owner branch
// publishes before logging.

const secretPayload = "SECRET-PAYLOAD-123"

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func swapDefaultLogger(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

func assertNoMessageText(t *testing.T, out string) {
	t.Helper()
	if strings.Contains(out, secretPayload) {
		t.Errorf("log contains message text: %s", out)
	}
	if prefix := secretPayload[:6]; strings.Contains(out, prefix) {
		t.Errorf("log contains message text prefix %q: %s", prefix, out)
	}
}

func assertSingleLogRecord(t *testing.T, out, message string) {
	t.Helper()
	quotedMessage := `msg="` + message + `"`
	matches := 0
	matchedLine := ""
	for line := range strings.Lines(strings.TrimSpace(out)) {
		if strings.Contains(line, quotedMessage) {
			matches++
			matchedLine = line
		}
	}
	if matches != 1 {
		t.Errorf("log contains %d records with %s, want exactly one: %s", matches, quotedMessage, out)
		return
	}
	for _, attr := range []string{"step=m1", "workflow=wf1"} {
		if !strings.Contains(matchedLine, attr) {
			t.Errorf("log record missing %s: %s", attr, matchedLine)
		}
	}
}

func TestMessageExecutor_NilBusLogsLengthNotText(t *testing.T) {
	buf := swapDefaultLogger(t)
	wf := &Workflow{ID: "wf1", Owner: "telegram:1", Context: map[string]any{}}
	step := &Step{ID: "m1", Config: map[string]any{"content": secretPayload}}
	if err := NewMessageExecutor(nil).Execute(context.Background(), step, wf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	assertNoMessageText(t, out)
	assertSingleLogRecord(t, out, "workflow message")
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
	assertNoMessageText(t, out)
	assertSingleLogRecord(t, out, "workflow message (no owner)")
	if !strings.Contains(out, "content_length=18") {
		t.Errorf("log missing content_length=18: %s", out)
	}
	if len(bus.msgs) != 0 {
		t.Errorf("published %d messages with empty owner, want none: %#v", len(bus.msgs), bus.msgs)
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
