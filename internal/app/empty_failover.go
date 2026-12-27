package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

const emptyPeekDeadline = 15 * time.Second

// EmptyStreamError indicates that an upstream stream finished without emitting any usable client content.
type EmptyStreamError struct {
	FinishReason string
	SawReasoning bool
}

func (e *EmptyStreamError) Error() string {
	reason := strings.TrimSpace(e.FinishReason)
	if reason == "" {
		reason = "stream_closed"
	}
	if e.SawReasoning {
		return fmt.Sprintf("upstream stream finished with reasoning only and no usable client content (%s)", reason)
	}
	return fmt.Sprintf("upstream stream finished without usable client content (%s)", reason)
}

func (e *EmptyStreamError) HTTPStatus() int {
	return http.StatusBadGateway
}

func isEmptyStreamError(err error) bool {
	var emptyErr *EmptyStreamError
	if errors.As(err, &emptyErr) {
		return true
	}
	var abnormal *aistudio.AbnormalFinishError
	return errors.As(err, &abnormal)
}

// isUsableClientEvent returns true only for events that carry actual client-consumable output.
// Reasoning, thought signatures, usage, grounding, and terminal events do not count.
func isUsableClientEvent(event aistudio.Event) bool {
	switch event.Kind {
	case aistudio.EventText:
		return event.Text != "" || event.Transcript != nil
	case aistudio.EventToolCall,
		aistudio.EventServerToolCall,
		aistudio.EventExecutableCode,
		aistudio.EventCodeExecutionResult,
		aistudio.EventMedia:
		return true
	default:
		return false
	}
}

// isNoRetryEmptyFinish returns true when an empty finish reason represents a legitimate
// safety, policy, or content-filter block that should not be retried on another account.
func isNoRetryEmptyFinish(finishReason string) bool {
	switch strings.ToLower(strings.TrimSpace(finishReason)) {
	case "safety",
		"recitation",
		"language",
		"blocklist",
		"prohibited_content",
		"spii",
		"image_safety",
		"image_prohibited_content",
		"image_recitation",
		"content_filter",
		"content-filter":
		return true
	default:
		return false
	}
}

type emptyStreamTracker struct {
	sawContent   bool
	sawReasoning bool
	finishReason string
}

func (t *emptyStreamTracker) observe(event aistudio.Event) {
	if isUsableClientEvent(event) {
		t.sawContent = true
		return
	}
	if event.Kind == aistudio.EventReasoning && event.Text != "" {
		t.sawReasoning = true
	}
	if event.Kind == aistudio.EventFinish && event.FinishReason != "" {
		t.finishReason = event.FinishReason
	}
}

func (t *emptyStreamTracker) shouldFailover(streamEnded bool) *EmptyStreamError {
	if !streamEnded || t.sawContent || isNoRetryEmptyFinish(t.finishReason) {
		return nil
	}
	return &EmptyStreamError{
		FinishReason: t.finishReason,
		SawReasoning: t.sawReasoning,
	}
}

// checkBufferedEmptyStream inspects a completed unary replay channel for empty-stream failure.
func checkBufferedEmptyStream(first aistudio.Event, replay <-chan aistudio.Event) (<-chan aistudio.Event, error) {
	tracker := emptyStreamTracker{}
	tracker.observe(first)
	var buffered []aistudio.Event
	for ev := range replay {
		tracker.observe(ev)
		buffered = append(buffered, ev)
	}
	if emptyErr := tracker.shouldFailover(true); emptyErr != nil {
		return nil, emptyErr
	}
	out := make(chan aistudio.Event, len(buffered))
	for _, ev := range buffered {
		out <- ev
	}
	close(out)
	return out, nil
}

// peekStreamForContent buffers non-content leading events until usable client content arrives,
// the stream ends empty (returning *EmptyStreamError when retryable), or deadline elapses (fail-open).
func peekStreamForContent(
	ctx context.Context,
	first aistudio.Event,
	source <-chan aistudio.Event,
	speed *streamSpeedTracker,
	deadline time.Duration,
) (<-chan aistudio.Event, error) {
	if isUsableClientEvent(first) {
		return source, nil
	}
	tracker := emptyStreamTracker{}
	tracker.observe(first)
	if first.Kind == aistudio.EventFinish {
		if emptyErr := tracker.shouldFailover(true); emptyErr != nil {
			return nil, emptyErr
		}
		return source, nil
	}
	if deadline <= 0 {
		deadline = emptyPeekDeadline
	}
	timer := time.NewTimer(deadline)
	defer timer.Stop()

	var buffered []aistudio.Event
	for {
		select {
		case ev, ok := <-source:
			if !ok {
				if emptyErr := tracker.shouldFailover(true); emptyErr != nil {
					return nil, emptyErr
				}
				return replayBufferedStream(ctx, buffered, nil), nil
			}
			speed.observe(ev, time.Now())
			tracker.observe(ev)
			if ev.Kind == aistudio.EventError {
				return nil, ev.Err
			}
			buffered = append(buffered, ev)
			if tracker.sawContent {
				return replayBufferedStream(ctx, buffered, source), nil
			}
			if ev.Kind == aistudio.EventFinish {
				if emptyErr := tracker.shouldFailover(true); emptyErr != nil {
					return nil, emptyErr
				}
				return replayBufferedStream(ctx, buffered, source), nil
			}
		case <-timer.C:
			return replayBufferedStream(ctx, buffered, source), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func replayBufferedStream(ctx context.Context, buffered []aistudio.Event, tail <-chan aistudio.Event) <-chan aistudio.Event {
	out := make(chan aistudio.Event, len(buffered)+8)
	if tail == nil {
		for _, ev := range buffered {
			out <- ev
		}
		close(out)
		return out
	}
	go func() {
		defer close(out)
		for _, ev := range buffered {
			select {
			case out <- ev:
			case <-ctx.Done():
				return
			}
		}
		for {
			select {
			case ev, ok := <-tail:
				if !ok {
					return
				}
				select {
				case out <- ev:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}
