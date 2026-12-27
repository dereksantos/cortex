package lineedit

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/mattn/go-runewidth"

	"github.com/dereksantos/cortex/internal/style"
)

// contIndent is how far wrapped rows sit in from the left edge: enough to read
// as one message, little enough to keep the terminal's width for text.
const contIndent = 2

// tabCells is how wide a tab is drawn. A raw tab would move the cursor by an
// amount that depends on its column, which the row math can't see.
const tabCells = 4

// rowSpan is one screen row of the input: runes[start:end], drawn from column
// indent. A newline belongs to no row.
type rowSpan struct{ start, end, indent int }

func runeCells(r rune) int {
	switch {
	case r == '\t':
		return tabCells
	case isControl(r):
		return 1
	}
	return runewidth.RuneWidth(r)
}

func isControl(r rune) bool { return r < 0x20 || (r >= 0x7f && r < 0xa0) }

// cellText is rs as drawn: tabs become spaces, and any other control character
// (a pasted escape byte) becomes a visible stand-in instead of reaching the
// terminal.
func cellText(rs []rune) string {
	var b strings.Builder
	for _, r := range rs {
		switch {
		case r == '\t':
			b.WriteString(strings.Repeat(" ", tabCells))
		case isControl(r):
			b.WriteRune('\ufffd')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// wrapInput splits the input into screen rows for a terminal width columns
// wide, the first starting after a prompt promptW columns wide. Rows break
// after a space when they can and mid-word when they must. The last column
// stays free on every row, so the cursor always has a cell and the terminal
// never wraps a row itself.
func wrapInput(runes []rune, promptW, width int) []rowSpan {
	var rows []rowSpan
	indent, start, w, brk := promptW, 0, 0, -1
	next := func(end, from int) {
		rows = append(rows, rowSpan{start, end, indent})
		indent, start, w, brk = contIndent, from, 0, -1
	}
	for i := 0; i < len(runes); {
		r := runes[i]
		if r == '\n' {
			next(i, i+1)
			i++
			continue
		}
		c := runeCells(r)
		if w+c > max(width-indent-1, 1) && i > start {
			switch {
			case r == ' ':
				// The space that would start the next row ends this one instead.
				next(i+1, i+1)
				i++
			case brk > start:
				at := brk
				next(at, at)
				for _, moved := range runes[at:i] {
					w += runeCells(moved)
				}
			default:
				next(i, i)
			}
			continue
		}
		w += c
		i++
		if r == ' ' || r == '\t' {
			brk = i
		}
	}
	return append(rows, rowSpan{start, len(runes), indent})
}

// cursorRow is the row that shows rune position pos. A position where a row
// was wrapped belongs to the row it starts.
func cursorRow(rows []rowSpan, pos int) int {
	for i := len(rows) - 1; i > 0; i-- {
		if pos >= rows[i].start {
			return i
		}
	}
	return 0
}

// moveRow moves the cursor delta screen rows, keeping its column as nearly as
// the target row allows. It reports false when there is no such row.
func (b *buffer) moveRow(rows []rowSpan, delta int) bool {
	from := cursorRow(rows, b.pos)
	to := from + delta
	if to < 0 || to >= len(rows) {
		return false
	}
	col := rows[from].indent
	for _, r := range b.runes[rows[from].start:b.pos] {
		col += runeCells(r)
	}
	t := rows[to]
	last := t.end
	if to+1 < len(rows) && rows[to+1].start == t.end {
		last = max(t.end-1, t.start) // t.end itself shows on the row after
	}
	b.pos = t.start
	for at := t.indent; b.pos < last; b.pos++ {
		at += runeCells(b.runes[b.pos])
		if at > col {
			break
		}
	}
	return true
}

// inputWidths settles the geometry for a prompt: when it would leave too
// little room beside it, the prompt takes a row of its own and the text starts
// on the next.
func inputWidths(prompt string, width int) (promptW int, ownRow bool) {
	promptW = displayWidth(prompt)
	if width-promptW-1 < min(10, width/2) {
		return contIndent, true
	}
	return promptW, false
}

// maxInputRows caps how much of a terminal height rows tall the input may
// take, so a long draft never pushes the conversation off the screen.
func maxInputRows(height int) int { return max(2, min(12, height/2)) }

// frame is a set of screen rows plus where the cursor rests among them.
type frame struct {
	lines    []string
	row, col int
}

// renderInput lays the prompt and the input out over as many rows as they
// need, up to maxRows; a longer draft shows the rows around the cursor and
// says which. ghost is an optional dim hint drawn after a one-row input (a
// completion preview) when it fits; it never moves the cursor.
func renderInput(prompt string, buf *buffer, width, maxRows int, ghost string) frame {
	if width < 1 {
		width = 80
	}
	promptW, ownRow := inputWidths(prompt, width)
	rows := wrapInput(buf.runes, promptW, width)
	cur := cursorRow(rows, buf.pos)

	top, end := 0, len(rows)
	if len(rows) > maxRows {
		shown := max(maxRows-1, 1) // one row goes to the position note
		top = min(max(cur-shown/2, 0), len(rows)-shown)
		end = top + shown
	}
	var f frame
	if ownRow {
		f.lines = append(f.lines, truncate(prompt, width-1))
	}
	for i := top; i < end; i++ {
		r := rows[i]
		lead := strings.Repeat(" ", r.indent)
		if i == 0 && !ownRow {
			lead = prompt
		}
		text := cellText(buf.runes[r.start:r.end])
		if r.indent+runewidth.StringWidth(text) >= width {
			text = strings.TrimSuffix(text, " ") // the space a wrap left hanging
		}
		if i == cur {
			f.row = len(f.lines)
			f.col = r.indent + runewidth.StringWidth(cellText(buf.runes[r.start:buf.pos]))
		}
		f.lines = append(f.lines, lead+text)
	}
	if end-top < len(rows) {
		note := fmt.Sprintf("  rows %d-%d of %d", top+1, end, len(rows))
		f.lines = append(f.lines, dim(truncate(note, width-1)))
	} else if len(rows) == 1 && ghost != "" {
		last := len(f.lines) - 1
		if room := width - 1 - displayWidth(f.lines[last]); room > 0 {
			if hint := truncate(ghost, room); hint != "" {
				f.lines[last] += dim(hint)
			}
		}
	}
	return f
}

// block is a frame on the screen: what it takes to erase it again.
type block struct {
	width    int
	widths   []int // each row's drawn width
	row, col int   // where the cursor rests
}

// draw returns the bytes that put f on screen from the cursor's row down and
// park the cursor in it.
func (b *block) draw(f frame, width int) string {
	b.width, b.row, b.col = width, f.row, f.col
	b.widths = b.widths[:0]
	var out strings.Builder
	for i, l := range f.lines {
		if i > 0 {
			out.WriteString("\r\n")
		}
		out.WriteString("\r\033[K" + l)
		b.widths = append(b.widths, displayWidth(l))
	}
	if up := len(f.lines) - 1 - f.row; up > 0 {
		fmt.Fprintf(&out, "\033[%dA", up)
	}
	out.WriteString("\r")
	if f.col > 0 {
		fmt.Fprintf(&out, "\033[%dC", f.col)
	}
	return out.String()
}

// erase returns the bytes that clear the block and leave the cursor at its
// top-left; "" when nothing is drawn. A terminal narrowed since the draw has
// re-wrapped the rows, so each may now cover several.
func (b *block) erase(width int) string {
	if len(b.widths) == 0 {
		return ""
	}
	up := b.row
	if width > 0 && width < b.width {
		up = b.col / width
		for _, w := range b.widths[:b.row] {
			up += max(1, (w+width-1)/width)
		}
	}
	b.widths = b.widths[:0]
	if up > 0 {
		return fmt.Sprintf("\033[%dA\r\033[J", up)
	}
	return "\r\033[J"
}

// leave returns the bytes that move the cursor to the block's last row, so
// what prints next lands below it. The rows stay in scrollback.
func (b *block) leave() string {
	down := len(b.widths) - 1 - b.row
	b.widths = b.widths[:0]
	if down > 0 {
		return fmt.Sprintf("\033[%dB", down)
	}
	return ""
}

// truncate cuts s to at most w display columns, appending "…" if shortened.
// Escape sequences are copied through without counting (they occupy no
// cells), and when the cut clips a styled s the result ends with a reset so
// the styling can't bleed onto whatever renders below (the status row is
// always dim, and a clipped dim row with a missing reset would dim the
// input row beneath it).
func truncate(s string, w int) string {
	if displayWidth(s) <= w {
		return s
	}
	if w <= 1 {
		return ""
	}
	var b strings.Builder
	used, styled := 0, false
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			j := i + 1
			if j < len(s) && s[j] == '[' {
				j++
			}
			for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
				j++
			}
			if j < len(s) {
				j++ // consume the final byte
			}
			b.WriteString(s[i:j])
			styled = true
			i = j
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		rw := runewidth.RuneWidth(r)
		if used+rw > w-1 {
			break
		}
		b.WriteRune(r)
		used += rw
		i += size
	}
	b.WriteRune('…')
	if styled {
		b.WriteString(ansiReset)
	}
	return b.String()
}

// displayWidth measures visible columns, ignoring ANSI escape sequences (the
// prompt carries color codes that occupy no cells).
func displayWidth(s string) int { return style.Width(s) }

// stripANSI removes CSI escape sequences so width math counts only visible
// glyphs.
func stripANSI(s string) string { return style.Strip(s) }
