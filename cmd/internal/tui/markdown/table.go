package markdown

import "strings"

// Alignment is the alignment requested by a table delimiter cell.
type Alignment uint8

const (
	AlignLeft Alignment = iota
	AlignCenter
	AlignRight
)

// Table holds delimiter alignments and inline sequences per cell. Rows[0] is
// the header. Body rows preserve their original cell counts, including surplus
// cells, so layout can handle ragged rows without losing text.
type Table struct {
	Align []Alignment
	Rows  [][][]Inline
}

// Promote only the immediately preceding physical line, leaving the rest of
// its paragraph (if any) untouched.
func promoteTable(parent, paragraph *Block, header, delimiter string) bool {
	align := tableAlignment(delimiter)
	if align == nil {
		return false
	}
	cells := splitCells(header)
	if len(cells) != len(align) {
		return false
	}
	paragraph.Lines = paragraph.Lines[:len(paragraph.Lines)-1]
	if len(paragraph.Lines) == 0 {
		parent.Children = parent.Children[:len(parent.Children)-1]
	}
	appendBlock(parent, Block{Kind: BlockTable, Table: &Table{
		Align: align, Rows: [][][]Inline{parseCells(cells)},
	}})
	return true
}

func tableAlignment(line string) []Alignment {
	// Rule lines were handled already. A delimiter must contain only these
	// ASCII characters; screen out ordinary paragraph lines before splitting.
	if line[0] != '|' && line[0] != ':' && line[0] != '-' {
		return nil
	}
	for i := range len(line) {
		switch line[i] {
		case '|', ':', '-', ' ', '\t':
		default:
			return nil
		}
	}
	if !strings.ContainsAny(line, "|:") {
		return nil
	}
	cells := splitCells(line)
	align := make([]Alignment, len(cells))
	for i, cell := range cells {
		left := strings.HasPrefix(cell, ":")
		if left {
			cell = cell[1:]
		}
		right := strings.HasSuffix(cell, ":")
		if right {
			cell = cell[:len(cell)-1]
		}
		if cell == "" || strings.Trim(cell, "-") != "" {
			return nil
		}
		if right {
			if left {
				align[i] = AlignCenter
			} else {
				align[i] = AlignRight
			}
		}
	}
	return align
}

func splitCells(line string) []string {
	line = strings.TrimPrefix(strings.Trim(line, " \t"), "|")
	var cells []string
	start := 0
	escaped := false
	for i := range len(line) {
		if line[i] == '\\' {
			escaped = !escaped
			continue
		}
		if line[i] == '|' && !escaped {
			cells = append(cells, strings.Trim(line[start:i], " \t"))
			start = i + 1
		}
		escaped = false
	}
	if start < len(line) || len(cells) == 0 {
		cells = append(cells, strings.Trim(line[start:], " \t"))
	}
	return cells
}

func parseCells(cells []string) [][]Inline {
	row := make([][]Inline, len(cells))
	for i, cell := range cells {
		row[i] = parseInline(unescapeCellPipes(cell))
	}
	return row
}

// Pipe escaping belongs to the table grammar, including inside code spans.
// Remove just the backslash that protected each pipe before inline parsing.
func unescapeCellPipes(cell string) string {
	if !strings.Contains(cell, `\|`) {
		return cell
	}
	var out strings.Builder
	start := 0
	escaped := false
	for i := range len(cell) {
		if cell[i] == '\\' {
			escaped = !escaped
			continue
		}
		if cell[i] == '|' && escaped {
			out.WriteString(cell[start : i-1])
			start = i
		}
		escaped = false
	}
	out.WriteString(cell[start:])
	return out.String()
}
