package lineedit

import (
	"fmt"
	"io"
	"math/rand"
	"strings"
	"testing"
)

func bufAt(text string, pos int) *buffer { return &buffer{runes: []rune(text), pos: pos} }

func TestInputWraps(t *testing.T) {
	tests := []struct {
		name, prompt, text string
		pos, width, rows   int
		want               string
		row, col           int
	}{
		{"short input is one row", "> ", "hello", 5, 20, 12, "> hello", 0, 7},
		{"breaks between words", "> ", "one two three four", 18, 14, 12, "> one two\n  three four", 1, 12},
		{"the breaking space stays behind", "> ", "aaaaa bbbbb cc", 14, 14, 12, "> aaaaa bbbbb\n  cc", 1, 4},
		{"a long word breaks inside", "> ", "abcdefghijklmnop", 16, 12, 12, "> abcdefghi\n  jklmnop", 1, 9},
		{"cursor inside an earlier row", "> ", "one two three four", 2, 14, 12, "> one two\n  three four", 0, 4},
		{"newlines start rows", "> ", "first\n\nthird", 7, 40, 12, "> first\n\n  third", 2, 2},
		{"wide characters count two cells", "> ", "世世世世世世", 6, 10, 12, "> 世世世\n  世世世", 1, 8},
		{"a wide prompt takes its own row", "model  1k|22k  . > ", "hello", 5, 24, 12, "model  1k|22k  . >\n  hello", 1, 7},
		{"a tab is drawn as spaces", "> ", "a\tb", 3, 20, 12, "> a    b", 0, 8},
		{"a pasted escape never reaches the terminal", "> ", "a\x1b[31mb", 7, 20, 12, "> a\ufffd[31mb", 0, 9},
		{"a long draft shows the rows around the cursor", "> ", "a\nb\nc\nd\ne\nf\ng", 6, 30, 4, "  c\n  d\n  e\n  rows 3-5 of 7", 1, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var blk block
			f := renderInput(tt.prompt, bufAt(tt.text, tt.pos), tt.width, tt.rows, "")
			s := screenOf(tt.width, 24, blk.draw(f, tt.width))
			if s.text() != tt.want {
				t.Errorf("screen:\n%s\nwant:\n%s", s.text(), tt.want)
			}
			if s.row != tt.row || s.col != tt.col {
				t.Errorf("cursor at row %d col %d, want row %d col %d", s.row, s.col, tt.row, tt.col)
			}
		})
	}
}

func TestMoveRow(t *testing.T) {
	const wrapped = "one two three four" // width 14 → "one two " / "three four"
	tests := []struct {
		name, text        string
		pos, width, delta int
		wantOK            bool
		wantPos           int
	}{
		{"up a wrapped row keeps the column", wrapped, 10, 14, -1, true, 2},
		{"down a wrapped row keeps the column", wrapped, 1, 14, 1, true, 9},
		{"up past a wrapped row's end stays on that row", wrapped, 18, 14, -1, true, 7},
		{"up a typed line", "abcd\nxy\nlonger", 10, 80, -1, true, 7},
		{"up clamps to a short line", "abcd\nxy\nlonger", 13, 80, -1, true, 7},
		{"down a typed line", "abcd\nxy\nlonger", 1, 80, 1, true, 6},
		{"up from the first row", "abcd\nxy", 2, 80, -1, false, 2},
		{"down from the last row", "abcd\nxy", 6, 80, 1, false, 6},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := bufAt(tt.text, tt.pos)
			if ok := b.moveRow(wrapInput(b.runes, 2, tt.width), tt.delta); ok != tt.wantOK || b.pos != tt.wantPos {
				t.Errorf("moved=%v pos=%d, want moved=%v pos=%d", ok, b.pos, tt.wantOK, tt.wantPos)
			}
		})
	}
}

// TestWrapKeepsEveryRune checks the row math on arbitrary input: nothing lost
// or drawn twice, no row reaching the last column, the cursor always on screen.
func TestWrapKeepsEveryRune(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	alphabet := []rune("ab c d世é\t\n ")
	for n := 0; n < 3000; n++ {
		rs := make([]rune, rng.Intn(80))
		for i := range rs {
			rs[i] = alphabet[rng.Intn(len(alphabet))]
		}
		width := 8 + rng.Intn(40)
		buf := &buffer{runes: rs, pos: rng.Intn(len(rs) + 1)}
		promptW, _ := inputWidths("> ", width)
		rows := wrapInput(rs, promptW, width)
		at := 0
		for i, r := range rows {
			if r.start != at && (r.start != at+1 || rs[at] != '\n') {
				t.Fatalf("%q width %d: row %d starts at %d after %d", string(rs), width, i, r.start, at)
			}
			at = r.end
		}
		if at != len(rs) {
			t.Fatalf("%q width %d: rows end at %d of %d", string(rs), width, at, len(rs))
		}
		f := renderInput("> ", buf, width, 6, "")
		if len(f.lines) > 7 || f.row >= len(f.lines) || f.col >= width {
			t.Fatalf("%q width %d: cursor %d,%d in %d rows", string(rs), width, f.row, f.col, len(f.lines))
		}
		for _, l := range f.lines {
			if displayWidth(l) >= width {
				t.Fatalf("%q width %d: row %q reaches the last column", string(rs), width, l)
			}
		}
	}
}

// TestRedrawsLeaveNoResidue types, deletes and moves through a wrapped draft at
// the bottom of a small screen; only the final state may remain.
func TestRedrawsLeaveNoResidue(t *testing.T) {
	out := &strings.Builder{}
	term := &Terminal{out: out}
	long := strings.Repeat("word ", 40) // three rows at the fallback 80 columns
	keys := long + strings.Repeat("\x1b[A", 2) + strings.Repeat("\x7f", 3) + "\x1b[B" + "\x05\x15" + "done"
	lead := strings.Repeat("earlier\r\n", 30) // the prompt starts on the last row
	if _, err := term.readLineWith("> ", "", &sliceSource{data: []byte(keys)}, nil); err != io.EOF {
		t.Fatalf("err = %v, want EOF", err)
	}
	s := screenOf(80, 24, lead+out.String())
	if got := strings.Count(s.all(), "earlier"); got != 30 {
		t.Errorf("redraws ate %d rows of the conversation", 30-got)
	}
	if got := s.text(); !strings.HasSuffix(got, "earlier\n> done") {
		t.Errorf("residue left on screen:\n%s", got)
	}
}

func TestAcceptedLineReplacesAWrappedDraft(t *testing.T) {
	out := &strings.Builder{}
	term := &Terminal{out: out}
	text := strings.TrimSpace(strings.Repeat("word ", 40))
	home := strings.Repeat("\x1b[A", 2) // submit with the cursor on the first row
	if _, err := term.readLineWith("> ", "", &sliceSource{data: []byte(text + home + "\r")}, func(string, int) string { return "sent" }); err != nil {
		t.Fatal(err)
	}
	if got := screenOf(80, 24, out.String()+"next").text(); got != "sent\nnext" {
		t.Errorf("screen:\n%s", got)
	}

	out.Reset()
	if _, err := term.readLineWith("> ", "", &sliceSource{data: []byte(text + home + "\r")}, nil); err != nil {
		t.Fatal(err)
	}
	s := screenOf(80, 24, out.String()+"next")
	if got := s.text(); !strings.HasSuffix(got, "word\nnext") || strings.Count(got, "word") != 40 {
		t.Errorf("a plain read must leave the draft whole and print below it:\n%s", got)
	}
}

func TestEraseAfterTheTerminalNarrows(t *testing.T) {
	var blk block
	f := renderInput("> ", bufAt("one two three four five six", 27), 20, 12, "")
	blk.draw(f, 20)
	above := 0 // rows above the cursor once a 10-column terminal re-wraps them
	for _, l := range f.lines[:f.row] {
		above += (displayWidth(l) + 9) / 10
	}
	above += f.col / 10
	if got, want := blk.erase(10), fmt.Sprintf("\033[%dA\r\033[J", above); got != want {
		t.Errorf("erase = %q, want %q", got, want)
	}
}
