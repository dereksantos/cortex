package lineedit

import (
	"strings"

	"github.com/mattn/go-runewidth"
)

// screen is just enough of a terminal to check what the user ends up looking
// at: the cursor moves and clears this package emits, deferred wrap at the last
// column, and scrolling at the bottom.
type screen struct {
	w, h, row, col int
	cells          [][]rune
	scrolled       []string // rows pushed off the top
	pending        bool     // a glyph filled the last column
}

func screenOf(w, h int, out string) *screen {
	s := &screen{w: w, h: h}
	for i := 0; i < h; i++ {
		s.cells = append(s.cells, blankRow(w))
	}
	s.write(out)
	return s
}

func blankRow(w int) []rune { return []rune(strings.Repeat(" ", w)) }

func (s *screen) newline() {
	s.pending = false
	if s.row < s.h-1 {
		s.row++
		return
	}
	s.scrolled = append(s.scrolled, rowText(s.cells[0]))
	s.cells = append(s.cells[1:], blankRow(s.w))
}

func (s *screen) write(out string) {
	rs := []rune(out)
	for i := 0; i < len(rs); i++ {
		switch r := rs[i]; r {
		case '\r':
			s.col, s.pending = 0, false
		case '\n':
			s.newline()
		case 0x1b:
			i += 2 // ESC [
			n := 0
			for ; rs[i] < 0x40; i++ {
				if rs[i] >= '0' && rs[i] <= '9' {
					n = n*10 + int(rs[i]-'0')
				}
			}
			s.control(rs[i], n)
		default:
			c := runewidth.RuneWidth(r)
			if s.pending || s.col+c > s.w {
				s.newline()
				s.col = 0
			}
			for k := 0; k < c; k++ {
				s.cells[s.row][s.col+k] = 0
			}
			if c > 0 {
				s.cells[s.row][s.col] = r
			}
			s.col += c
			if s.col >= s.w {
				s.col, s.pending = s.w-1, true
			}
		}
	}
}

func (s *screen) control(final rune, n int) {
	if final == 'm' {
		return
	}
	s.pending = false
	switch final {
	case 'A':
		s.row = max(s.row-max(n, 1), 0)
	case 'B':
		s.row = min(s.row+max(n, 1), s.h-1)
	case 'C':
		s.col = min(s.col+max(n, 1), s.w-1)
	case 'K', 'J':
		for c := s.col; c < s.w; c++ {
			s.cells[s.row][c] = ' '
		}
		for r := s.row + 1; final == 'J' && r < s.h; r++ {
			s.cells[r] = blankRow(s.w)
		}
	default:
		panic("screen: unhandled control " + string(final))
	}
}

func rowText(row []rune) string {
	return strings.TrimRight(strings.ReplaceAll(string(row), "\x00", ""), " ")
}

// text is the visible screen without trailing blank rows.
func (s *screen) text() string {
	var rows []string
	for _, r := range s.cells {
		rows = append(rows, rowText(r))
	}
	return strings.TrimRight(strings.Join(rows, "\n"), "\n")
}

// all is everything ever left on the terminal: scrollback, then the screen.
func (s *screen) all() string {
	return strings.Join(append(append([]string{}, s.scrolled...), s.text()), "\n")
}
