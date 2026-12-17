package tui

import (
	"fmt"
	"strings"
)

// Renderer replaces changed rows in place. It never clears the whole screen,
// writes the right margin, or inserts a printable substitute for the cursor.
type Renderer struct {
	previous         []string
	width, height    int
	cursorX, cursorY int
	hidden           bool
}

func (r *Renderer) Draw(f Frame) string {
	if f.Height == 0 {
		return ""
	}
	var b strings.Builder
	// A terminal may paint a partial write (notably over a PTY/ConPTY
	// bridge). Hide the cursor before moving it through changed rows and
	// show it only after positioning it at the composer. Idle frames and
	// cursor-only movement do not toggle visibility.
	beginPaint := func() {
		if b.Len() == 0 && !r.hidden {
			b.WriteString("\x1b[?25l")
		}
	}
	resize := r.width != f.Width || r.height != f.Height
	for i, text := range f.Lines {
		if !resize && i < len(r.previous) && r.previous[i] == text {
			continue
		}
		beginPaint()
		fmt.Fprintf(&b, "\x1b[%d;1H%s\x1b[K", i+1, text)
	}
	for i := len(f.Lines); i < min(len(r.previous), f.Height); i++ {
		beginPaint()
		fmt.Fprintf(&b, "\x1b[%d;1H\x1b[K", i+1)
	}
	if f.HideCursor {
		beginPaint()
	} else if resize || b.Len() > 0 || r.hidden || r.cursorX != f.CursorX || r.cursorY != f.CursorY {
		show := resize || b.Len() > 0 || r.hidden
		fmt.Fprintf(&b, "\x1b[%d;%dH", max(1, f.CursorY+1), max(1, f.CursorX+1))
		if show {
			b.WriteString("\x1b[?25h")
		}
	}
	if len(f.Lines) < len(r.previous) {
		clear(r.previous[len(f.Lines):])
	}
	r.previous = append(r.previous[:0], f.Lines...)
	r.width = f.Width
	r.height = f.Height
	r.cursorX, r.cursorY = f.CursorX, f.CursorY
	r.hidden = f.HideCursor
	return b.String()
}
