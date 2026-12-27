package lineedit

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func typeKeys(a *Anchor, keys string) {
	src := &sliceSource{data: []byte(keys)}
	for {
		ev, err := decodeKey(src)
		if err != nil {
			return
		}
		a.applyEvent(ev)
	}
}

func TestEnterQueuesDuringATurn(t *testing.T) {
	tests := []struct {
		name, keys string
		wantQueue  []string
		wantDraft  string
	}{
		{"enter queues and clears the input", "run tests\r", []string{"run tests"}, ""},
		{"messages keep their order", "one\rtwo\rthr", []string{"one", "two"}, "thr"},
		{"a blank line is not a message", "  \r", nil, "  "},
		{"alt-enter stays inside the message", "a\x1b\rb\r", []string{"a\nb"}, ""},
		{"up takes the newest back", "one\rtwo\r\x1b[A", []string{"one"}, "two"},
		{"up leaves a draft alone", "one\rdraft\x1b[A", []string{"one"}, "draft"},
		{"a message taken back can be sent again", "one\r\x1b[A!\r", []string{"one!"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, _ := newTestAnchor("> ", "", 60)
			typeKeys(a, tt.keys)
			if got := a.Queued(); len(got) != len(tt.wantQueue) || (len(got) > 0 && !reflect.DeepEqual(got, tt.wantQueue)) {
				t.Errorf("queue = %q, want %q", got, tt.wantQueue)
			}
			if a.buf.string() != tt.wantDraft {
				t.Errorf("draft = %q, want %q", a.buf.string(), tt.wantDraft)
			}
		})
	}
}

func TestQueueShowsAboveTheInputWhileOutputStreams(t *testing.T) {
	a, out := newTestAnchor("> ", "", 40)
	a.SetActivity("thinking...")
	typeKeys(a, "first\rsecond\n message\r")
	a.EmitLine("some output")
	typeKeys(a, strings.Repeat("draft ", 9))
	a.EmitLine("more output")
	want := "some output\nmore output\nthinking...\n  queued: first\n  queued: second\n  queued: message\n" +
		"> draft draft draft draft draft draft\n  draft draft draft"
	if got := screenOf(40, 24, out.String()).text(); got != want {
		t.Errorf("screen:\n%s\nwant:\n%s", got, want)
	}

	typeKeys(a, "\rfifth\r")
	got := screenOf(40, 24, out.String()).text()
	if !strings.Contains(got, "queued: message\n  2 more queued\n>") {
		t.Errorf("a long queue should be counted, not listed:\n%s", got)
	}
}

// TestPinnedBlockFitsAShortTerminal guards the cursor math: a block taller than
// the screen could not be erased, and would repeat itself up the scrollback.
func TestPinnedBlockFitsAShortTerminal(t *testing.T) {
	for h := 4; h <= 24; h++ {
		a, out := newTestAnchor("> ", "", 40)
		a.heightFn = func() int { return h }
		a.SetActivity("thinking...")
		typeKeys(a, "one\rtwo\rthree\rfour\rfive\r"+strings.Repeat("draft ", 200))
		a.EmitLine("output")
		if a.rows >= h {
			t.Errorf("height %d: block is %d rows", h, a.rows)
		}
		if s := screenOf(40, h, out.String()); strings.Count(s.all(), "thinking...") != 1 {
			t.Errorf("height %d: the block left copies behind:\n%s", h, s.all())
		}
	}
}

// TestTypingDoesNotAnswerAConfirmation: with Enter-to-queue the user is often
// mid-word when a risky command asks, and a "y" in that word must not run it.
func TestTypingDoesNotAnswerAConfirmation(t *testing.T) {
	now := testNow
	a, _ := newTestAnchor("> ", "", 60)
	a.nowFn = func() time.Time { return now }
	a.cancel = func() {}
	res := make(chan ConfirmChoice, 1)
	a.handleByte('t')
	a.confirm = &confirmState{ask: "run it?", res: res}
	now = now.Add(100 * time.Millisecond)
	a.handleByte('r')
	now = now.Add(100 * time.Millisecond)
	a.handleByte('y')
	select {
	case c := <-res:
		t.Fatalf("a letter typed mid-word answered %v", c)
	default:
	}
	if a.buf.string() != "try" {
		t.Errorf("draft = %q, want the typed word", a.buf.string())
	}
	now = now.Add(typingPause)
	a.handleByte('y')
	if c := <-res; c != ConfirmYes {
		t.Errorf("after a pause y answers: got %v", c)
	}
}
