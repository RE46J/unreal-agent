package tui

import (
	"cmp"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/markdown"
	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
)

const tableSeparatorWidth = 3 // space, rail, space

func (r *markdownLayout) table(table *markdown.Table, p markdownPrefix) {
	columns := len(table.Align)
	for _, row := range table.Rows {
		columns = max(columns, len(row))
	}
	natural := make([]int, columns)
	cells := make([][]line, len(table.Rows))
	for i, row := range table.Rows {
		base := normal
		if i == 0 {
			base = strong
		}
		cells[i] = make([]line, len(row))
		for j, cell := range row {
			text := r.inlines(nil, cell, base, terminaltext.URL{}, false)
			cells[i][j] = text
			natural[j] = max(natural[j], text.width())
		}
	}

	width := r.width - p.rest.width()
	room := width - tableSeparatorWidth*(columns-1)
	total := 0
	for _, w := range natural {
		total += w
	}
	sep := appendCleanGlyphs(nil, " "+r.theme.symbol("│", "|")+" ", meta, terminaltext.URL{})
	if total <= room {
		r.add(tableRow(cells[0], natural, table.Align, sep), p, false, 0)
		r.add(r.tableRule(natural), p, false, 0)
		for _, row := range cells[1:] {
			r.add(tableRow(row, natural, table.Align, sep), p, false, 0)
		}
		return
	}

	if widths := tableShrink(natural, total, room); widths != nil {
		if rows, folded := tableFold(cells, widths); rows != nil {
			r.tableGrid(rows, widths, table.Align, sep, p, folded)
			return
		}
	}
	r.tableVertical(cells, columns, width, sep, p)
}

// The caller has already checked that the natural widths do not fit.
func tableShrink(natural []int, total, room int) []int {
	if room < 0 {
		return nil
	}
	widths := make([]int, len(natural))
	order := make([]int, len(natural))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(i, j int) int { return cmp.Compare(natural[j], natural[i]) })
	// Set aside narrow columns at their natural size, recomputing the
	// average for the columns that still need to share the remaining room.
	for len(order) > 0 {
		i := order[len(order)-1]
		w := natural[i]
		if int64(w)*int64(len(order)) >= int64(room) {
			break
		}
		widths[i] = w
		room -= w
		total -= w
		order = order[:len(order)-1]
	}
	used := 0
	for _, i := range order {
		widths[i] = int(int64(room) * int64(natural[i]) / int64(total))
		used += widths[i]
	}
	// Rounding leaves fewer than len(order) cells. Give them to the wider
	// columns first, in source order for columns of the same natural width.
	for _, i := range order[:room-used] {
		widths[i]++
	}
	return widths
}

// The minimum column width uses the same word boundaries as wrapLine.
func tableWordWidth(cell line) int {
	longest, run := 0, 0
	for _, g := range cell {
		if latin(g) {
			run += g.width
			if run >= 16 {
				return 16
			}
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return longest
}

func tableFold(cells [][]line, widths []int) ([][][]line, bool) {
	rows := make([][][]line, len(cells))
	folded := false
	for i, row := range cells {
		rows[i] = make([][]line, len(row))
		for j, text := range row {
			if text.width() <= widths[j] {
				rows[i][j] = []line{text}
				continue
			}
			// This cell is wider than the column. Reject the allocation
			// if it falls below the six-cell floor or the capped word size.
			if widths[j] < 6 || (widths[j] < 16 && tableWordWidth(text) > widths[j]) {
				return nil, false
			}
			wrapped := wrapLine(text, widths[j], false, 0)
			if len(wrapped) > 4 {
				return nil, false
			}
			folded = folded || len(wrapped) > 1
			rows[i][j] = wrapped
		}
	}
	return rows, folded
}

func (r *markdownLayout) tableGrid(rows [][][]line, widths []int, align []markdown.Alignment, sep line, p markdownPrefix, folded bool) {
	rule := r.tableRule(widths)
	row := make([]line, len(widths))
	for i, cells := range rows {
		if i == 1 || (i > 1 && folded) {
			r.add(rule, p, false, 0)
		}
		height := 1
		for _, cell := range cells {
			height = max(height, len(cell))
		}
		for y := range height {
			clear(row)
			for j, cell := range cells {
				if y < len(cell) {
					row[j] = cell[y]
				}
			}
			r.add(tableRow(row, widths, align, sep), p, false, 0)
		}
	}
	if len(rows) == 1 {
		r.add(rule, p, false, 0)
	}
}

func (r *markdownLayout) tableVertical(cells [][]line, columns, width int, sep line, p markdownPrefix) {
	head := cells[0]
	rows := cells[1:]
	if len(rows) == 0 {
		rows = [][]line{nil} // Keep header-only tables visible when squeezed.
	}
	nameWidth := 0
	for _, name := range head {
		nameWidth = max(nameWidth, name.width())
	}
	nameWidth = min(nameWidth, width/3)
	widths := []int{nameWidth, max(1, width-tableSeparatorWidth-nameWidth)}
	names := make([][]line, len(head))
	for i, name := range head {
		names[i] = wrapLine(name, nameWidth, false, 0)
	}
	rule := r.tableRule(widths)
	for i, row := range rows {
		if i != 0 {
			r.add(rule, p, false, 0)
		}
		for j := range columns {
			var name, value []line
			if j < len(names) {
				name = names[j]
			}
			if j < len(row) {
				value = wrapLine(row[j], widths[1], false, 0)
			}
			for y := range max(1, len(name), len(value)) {
				var pair [2]line
				if y < len(name) {
					pair[0] = name[y]
				}
				if y < len(value) {
					pair[1] = value[y]
				}
				r.add(tableRow(pair[:], widths, nil, sep), p, false, 0)
			}
		}
	}
}

func tableRow(cells []line, widths []int, align []markdown.Alignment, sep line) line {
	n := max(0, len(widths)-1) * len(sep)
	for i, w := range widths {
		var cell line
		if i < len(cells) {
			cell = cells[i]
		}
		n += len(cell)
		// The default alignment omits trailing padding in the last column.
		if i < len(widths)-1 || (i < len(align) && (align[i] == markdown.AlignCenter || align[i] == markdown.AlignRight)) {
			n += max(0, w-cell.width())
		}
	}
	if n == 0 {
		return nil
	}
	out := make(line, 0, n)
	for i, w := range widths {
		if i > 0 {
			out = append(out, sep...)
		}
		var cell line
		if i < len(cells) {
			cell = cells[i]
		}
		padding := w - cell.width()
		left, right := 0, padding
		a := markdown.AlignLeft
		if i < len(align) {
			a = align[i]
		}
		switch a {
		case markdown.AlignCenter:
			left, right = padding/2, padding-padding/2
		case markdown.AlignRight:
			left, right = padding, 0
		default:
			if i == len(widths)-1 {
				right = 0
			}
		}
		out = tablePad(out, left)
		out = append(out, cell...)
		out = tablePad(out, right)
	}
	return out
}

func tablePad(out line, n int) line {
	for range n {
		out = append(out, glyph{text: " ", width: 1})
	}
	return out
}

func (r *markdownLayout) tableRule(widths []int) line {
	var text strings.Builder
	dash, cross := r.theme.symbol("─", "-"), r.theme.symbol("┼", "+")
	for i, w := range widths {
		if i > 0 {
			text.WriteString(dash)
			text.WriteString(cross)
			text.WriteString(dash)
		}
		text.WriteString(strings.Repeat(dash, w))
	}
	return appendCleanGlyphs(nil, text.String(), meta, terminaltext.URL{})
}
