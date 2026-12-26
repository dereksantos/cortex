package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dereksantos/cortex/internal/lineedit"
)

// trialStage is a picker over two models on this machine whose test request is
// try. The picker function sees the live view.
func trialStage(t *testing.T, try func(ctx context.Context, model string) error, picker func(*serverPicker)) (localServerStage, *strings.Builder) {
	t.Helper()
	orig := smokeOffer
	smokeOffer = func(ctx context.Context, _ *http.Client, o localOffer) error { return try(ctx, o.BaseModel) }
	t.Cleanup(func() { smokeOffer = orig })
	spec := localServerSpec{Kind: kindOpenAI, Name: "a model server", Root: "http://localhost:8000", Origin: "this machine"}
	offer := localOffer{Spec: spec, BaseModel: "big-coder", Model: "big-coder", Window: 32768}
	var out strings.Builder
	return localServerStage{
		Detection:   localDetection{Servers: []localServer{{Spec: spec, Models: []localModel{{ID: "big-coder", ParamsB: 14}, {ID: "small-coder", ParamsB: 3}}}}, Offer: &offer},
		Interactive: true, Out: &out, Client: &http.Client{}, Tier: mediumTier(),
		Picker: func(v lineedit.View) error { picker(v.(*serverPicker)); return nil },
	}, &out
}

func choose(p *serverPicker, needle string) {
	for i, l := range plainLines(p) {
		if strings.Contains(l, needle) {
			p.SetCursor(i)
			p.Accept()
			return
		}
	}
}

func waitForLine(t *testing.T, p *serverPicker, needle string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if strings.Contains(strings.Join(plainLines(p), "\n"), needle) {
			return
		}
	}
	t.Fatalf("never showed %q:\n%s", needle, strings.Join(plainLines(p), "\n"))
}

// TestPickerOpensBeforeTheModelAnswers: the list is on screen while the
// recommended model's test runs, the row follows it, and a pick after it
// passed sends nothing more.
func TestPickerOpensBeforeTheModelAnswers(t *testing.T) {
	answer := make(chan struct{})
	var calls atomic.Int32
	stage, _ := trialStage(t, func(context.Context, string) error { calls.Add(1); <-answer; return nil }, func(p *serverPicker) {
		waitForLine(t, p, "recommended · testing… 0s")
		close(answer)
		waitForLine(t, p, "recommended · ok ")
		choose(p, "big-coder")
	})
	if rb, ok := stage.Probe(); !ok || rb.Model != "big-coder" {
		t.Fatalf("seated %+v, %v", rb, ok)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d test requests, want 1", n)
	}
}

// TestPickDuringTheTestWaitsForIt: Enter while the test runs waits for that
// same request instead of sending a second one.
func TestPickDuringTheTestWaitsForIt(t *testing.T) {
	answer := make(chan struct{})
	var calls atomic.Int32
	stage, _ := trialStage(t, func(context.Context, string) error { calls.Add(1); <-answer; return nil }, func(p *serverPicker) {
		waitForLine(t, p, "testing…")
		choose(p, "big-coder")
		time.AfterFunc(20*time.Millisecond, func() { close(answer) })
	})
	if rb, ok := stage.Probe(); !ok || rb.Model != "big-coder" {
		t.Fatalf("seated %+v, %v", rb, ok)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d test requests, want 1", n)
	}
}

// TestFailedTestShowsAndCanBeRetried: a background failure marks its row; the
// other model still works, and picking the failed one tries it again.
func TestFailedTestShowsAndCanBeRetried(t *testing.T) {
	for _, pick := range []string{"small-coder", "big-coder"} {
		var calls atomic.Int32
		stage, out := trialStage(t, func(_ context.Context, m string) error {
			if m == "big-coder" && calls.Add(1) == 1 {
				return errors.New("out of memory")
			}
			return nil
		}, func(p *serverPicker) {
			waitForLine(t, p, "failed: out of memory")
			choose(p, pick)
		})
		if rb, ok := stage.Probe(); !ok || rb.Model != pick {
			t.Errorf("picked %s, seated %+v, %v\n%s", pick, rb, ok, out.String())
		}
	}
}

// TestLeavingThePickerCancelsTheTest: nobody is waiting for the model any more,
// so the request that is loading it stops.
func TestLeavingThePickerCancelsTheTest(t *testing.T) {
	stopped := make(chan struct{})
	stage, _ := trialStage(t, func(ctx context.Context, _ string) error { <-ctx.Done(); close(stopped); return ctx.Err() }, func(p *serverPicker) {
		waitForLine(t, p, "testing…") // then ESC
	})
	if _, ok := stage.Probe(); ok {
		t.Error("ESC must not seat a backend")
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("the test request was still running after ESC")
	}
}
