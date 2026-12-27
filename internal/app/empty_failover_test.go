package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

func TestIsUsableClientEvent(t *testing.T) {
	usable := []aistudio.Event{
		{Kind: aistudio.EventText, Part: aistudio.Part{Text: "hello"}},
		{Kind: aistudio.EventText, Part: aistudio.Part{Transcript: &aistudio.TranscriptMetadata{Text: "hi"}}},
		{Kind: aistudio.EventToolCall},
		{Kind: aistudio.EventServerToolCall},
		{Kind: aistudio.EventExecutableCode},
		{Kind: aistudio.EventCodeExecutionResult},
		{Kind: aistudio.EventMedia},
	}
	for _, ev := range usable {
		if !isUsableClientEvent(ev) {
			t.Fatalf("expected %s to be usable client event", ev.Kind)
		}
	}

	nonUsable := []aistudio.Event{
		{Kind: aistudio.EventText},
		{Kind: aistudio.EventReasoning, Part: aistudio.Part{Text: "thinking..."}},
		{Kind: aistudio.EventThoughtSignature},
		{Kind: aistudio.EventUsage},
		{Kind: aistudio.EventGrounding},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}
	for _, ev := range nonUsable {
		if isUsableClientEvent(ev) {
			t.Fatalf("expected %s not to be usable client event", ev.Kind)
		}
	}
}

func TestIsNoRetryEmptyFinish(t *testing.T) {
	noRetry := []string{
		"safety", "SAFETY", "recitation", "language", "blocklist",
		"prohibited_content", "spii", "image_safety", "image_prohibited_content",
		"image_recitation", "content_filter", "content-filter",
	}
	for _, reason := range noRetry {
		if !isNoRetryEmptyFinish(reason) {
			t.Fatalf("expected finish reason %q to be non-retryable", reason)
		}
	}

	retryable := []string{"", "stop", "malformed_function_call", "other", "unspecified", "max_tokens", "unexpected_tool_call"}
	for _, reason := range retryable {
		if isNoRetryEmptyFinish(reason) {
			t.Fatalf("expected finish reason %q to be retryable", reason)
		}
	}
}

func TestCheckBufferedEmptyStream(t *testing.T) {
	t.Run("reasoning only then malformed_function_call fails over", func(t *testing.T) {
		replay := make(chan aistudio.Event, 2)
		replay <- aistudio.Event{Kind: aistudio.EventReasoning, Part: aistudio.Part{Text: "step 2"}}
		replay <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "malformed_function_call"}
		close(replay)

		_, err := checkBufferedEmptyStream(aistudio.Event{Kind: aistudio.EventReasoning, Part: aistudio.Part{Text: "step 1"}}, replay)
		var emptyErr *EmptyStreamError
		if !errors.As(err, &emptyErr) {
			t.Fatalf("expected EmptyStreamError, got %v", err)
		}
		if !emptyErr.SawReasoning || emptyErr.FinishReason != "malformed_function_call" {
			t.Fatalf("unexpected EmptyStreamError fields: %+v", emptyErr)
		}
	})

	t.Run("safety block does not fail over", func(t *testing.T) {
		replay := make(chan aistudio.Event, 1)
		replay <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "safety"}
		close(replay)

		out, err := checkBufferedEmptyStream(aistudio.Event{Kind: aistudio.EventReasoning, Part: aistudio.Part{Text: "step 1"}}, replay)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(out) != 1 {
			t.Fatalf("expected 1 buffered event, got %d", len(out))
		}
	})

	t.Run("usable text succeeds", func(t *testing.T) {
		replay := make(chan aistudio.Event, 1)
		replay <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
		close(replay)

		out, err := checkBufferedEmptyStream(aistudio.Event{Kind: aistudio.EventText, Part: aistudio.Part{Text: "ok"}}, replay)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(out) != 1 {
			t.Fatalf("expected 1 buffered event, got %d", len(out))
		}
	})
}

func TestPeekStreamForContent(t *testing.T) {
	t.Run("reasoning then text replays all events", func(t *testing.T) {
		src := make(chan aistudio.Event, 3)
		src <- aistudio.Event{Kind: aistudio.EventReasoning, Part: aistudio.Part{Text: "more thinking"}}
		src <- aistudio.Event{Kind: aistudio.EventText, Part: aistudio.Part{Text: "answer"}}
		src <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
		close(src)

		out, err := peekStreamForContent(context.Background(), aistudio.Event{Kind: aistudio.EventReasoning, Part: aistudio.Part{Text: "think"}}, src, nil, time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var kinds []aistudio.EventKind
		for ev := range out {
			kinds = append(kinds, ev.Kind)
		}
		if len(kinds) != 3 || kinds[0] != aistudio.EventReasoning || kinds[1] != aistudio.EventText || kinds[2] != aistudio.EventFinish {
			t.Fatalf("unexpected replayed kinds: %v", kinds)
		}
	})

	t.Run("reasoning then close triggers EmptyStreamError", func(t *testing.T) {
		src := make(chan aistudio.Event)
		close(src)

		_, err := peekStreamForContent(context.Background(), aistudio.Event{Kind: aistudio.EventReasoning, Part: aistudio.Part{Text: "think"}}, src, nil, time.Second)
		var emptyErr *EmptyStreamError
		if !errors.As(err, &emptyErr) {
			t.Fatalf("expected EmptyStreamError, got %v", err)
		}
	})

	t.Run("first EventFinish without content triggers EmptyStreamError", func(t *testing.T) {
		src := make(chan aistudio.Event)
		close(src)

		_, err := peekStreamForContent(context.Background(), aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "malformed_function_call"}, src, nil, time.Second)
		var emptyErr *EmptyStreamError
		if !errors.As(err, &emptyErr) {
			t.Fatalf("expected EmptyStreamError, got %v", err)
		}
	})

	t.Run("safety finish does not trigger EmptyStreamError", func(t *testing.T) {
		src := make(chan aistudio.Event, 1)
		src <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "safety"}
		close(src)

		out, err := peekStreamForContent(context.Background(), aistudio.Event{Kind: aistudio.EventReasoning, Part: aistudio.Part{Text: "think"}}, src, nil, time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var count int
		for range out {
			count++
		}
		if count != 1 {
			t.Fatalf("expected 1 event, got %d", count)
		}
	})

	t.Run("deadline fails open", func(t *testing.T) {
		src := make(chan aistudio.Event, 1)
		out, err := peekStreamForContent(context.Background(), aistudio.Event{Kind: aistudio.EventReasoning, Part: aistudio.Part{Text: "slow think"}}, src, nil, 25*time.Millisecond)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		src <- aistudio.Event{Kind: aistudio.EventText, Part: aistudio.Part{Text: "late text"}}
		close(src)
		ev := <-out
		if ev.Kind != aistudio.EventText || ev.Text != "late text" {
			t.Fatalf("expected late text after fail-open, got %+v", ev)
		}
	})
}

func TestRetryableEmptyAndAbnormalErrors(t *testing.T) {
	ctx := context.Background()
	if !retryableGenerateAccountError(ctx, &EmptyStreamError{FinishReason: "stop"}) {
		t.Fatal("expected EmptyStreamError to be retryable")
	}
	if !retryableGenerateAccountError(ctx, &aistudio.AbnormalFinishError{Reason: "malformed_function_call"}) {
		t.Fatal("expected AbnormalFinishError(malformed_function_call) to be retryable")
	}
	if retryableGenerateAccountError(ctx, &aistudio.AbnormalFinishError{Reason: "safety"}) {
		t.Fatal("expected AbnormalFinishError(safety) not to be retryable")
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if retryableGenerateAccountError(canceled, &EmptyStreamError{FinishReason: "stop"}) {
		t.Fatal("expected EmptyStreamError not to be retryable when context canceled")
	}
}
