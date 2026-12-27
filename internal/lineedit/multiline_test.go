package lineedit

import (
	"bytes"
	"strings"
	"testing"
)

func TestAltEnterInsertsNewline(t *testing.T) {
	line, err := readLineWithNoTTY(t, "first\x1b\rsecond\r", "", nil)
	if err != nil {
		t.Fatalf("readLineWith: %v", err)
	}
	if line != "first\nsecond" {
		t.Errorf("line = %q, want %q", line, "first\nsecond")
	}
}

func TestCtrlOOpensDetailFromTheMainPromptOnly(t *testing.T) {
	opened := 0
	var out bytes.Buffer
	term := &Terminal{out: &out}
	term.SetDetail(func() { opened++ })
	echo := func(line string, _ int) string { return line }

	if _, err := term.readLineWith("> ", "", &sliceSource{data: []byte("\x0f\r")}, echo); err != nil {
		t.Fatal(err)
	}
	if opened != 1 {
		t.Errorf("Ctrl-O at the main prompt should open the detail view once, opened %d", opened)
	}
	if _, err := term.readLineWith("> ", "", &sliceSource{data: []byte("\x0f\r")}, nil); err != nil {
		t.Fatal(err)
	}
	if opened != 1 {
		t.Errorf("a plain read (a y/N answer) must not open it, opened %d", opened)
	}
}

func TestQuestionMarkShowsKeyHints(t *testing.T) {
	run := func(data string, echo bool) (string, string) {
		var out bytes.Buffer
		term := &Terminal{out: &out}
		term.SetKeyHints("tab complete · ctrl-o last turn")
		var accepted func(string, int) string
		if echo {
			accepted = func(l string, _ int) string { return l }
		}
		line, err := term.readLineWith("> ", "", &sliceSource{data: []byte(data)}, accepted)
		if err != nil {
			t.Fatal(err)
		}
		return line, out.String()
	}
	line, out := run("?\r", true)
	if line != "?" {
		t.Errorf("the ? is still typed: line = %q", line)
	}
	if !strings.Contains(out, "tab complete · ctrl-o last turn") {
		t.Errorf("hints not shown: %q", out)
	}
	if _, out := run("a?\r", true); strings.Contains(out, "tab complete") {
		t.Errorf("hints only for a leading ?: %q", out)
	}
	if _, out := run("?\r", false); strings.Contains(out, "tab complete") {
		t.Errorf("a plain read must not show hints: %q", out)
	}
}

func TestLineKeysStayOnTheCursorsLine(t *testing.T) {
	tests := []struct {
		name     string
		op       func(*buffer)
		wantText string
		wantPos  int
	}{
		{"ctrl-k cuts to the end of this line only", (*buffer).killToEnd, "one\ntw\nthree", 6},
		{"ctrl-u cuts to the start of this line only", (*buffer).killToStart, "one\no\nthree", 4},
		{"home goes to this line's start", (*buffer).home, "one\ntwo\nthree", 4},
		{"end goes to this line's end", (*buffer).end, "one\ntwo\nthree", 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &buffer{runes: []rune("one\ntwo\nthree"), pos: 6} // "tw|o"
			tt.op(b)
			if b.string() != tt.wantText || b.pos != tt.wantPos {
				t.Errorf("got %q pos %d, want %q pos %d", b.string(), b.pos, tt.wantText, tt.wantPos)
			}
		})
	}
	single := &buffer{runes: []rune("hello world"), pos: 5}
	single.killToEnd()
	if single.string() != "hello" {
		t.Errorf("single-line ctrl-k unchanged behavior: got %q", single.string())
	}
}
