package markdown

import "strings"

// BlockKind identifies a structural Markdown element.
type BlockKind uint8

const (
	BlockParagraph BlockKind = iota
	BlockHeading
	BlockFence
	BlockQuote
	BlockList
	BlockListItem
	BlockTable
	BlockRule
	BlockBlank
)

// Block is a width-independent Markdown node. Lines holds one inline sequence
// per physical line of a paragraph or heading. Quotes, lists and list items
// hold their contents in Children; a list contains only list items.
type Block struct {
	Kind     BlockKind
	Children []Block
	Lines    [][]Inline
	Line     int    // Zero-based physical opening line of a fence.
	Level    int    // ATX heading level, 1–6.
	Marker   string // List item marker, including any original digits and delimiter.
	Fence    *Fence
	Table    *Table
}

// Fence holds literal code lines and the original fence lines, with enclosing
// quote and list prefixes removed. Close is empty for an unclosed fence.
type Fence struct {
	Open, Close string
	Language    string // Entire trimmed info string, not just its first word.
	Lines       []string
}

// Parse parses Markdown after the caller has applied terminaltext.Clean.
// It does not clean the input again or make any terminal layout decisions.
func Parse(clean string) []Block {
	var root Block
	p := blockParser{stack: []blockFrame{{block: &root}}}
	for line := range strings.SplitSeq(clean, "\n") {
		p.line(line)
		p.lineNumber++
	}
	return root.Children
}

type blockFrame struct {
	block  *Block
	indent int // Columns consumed by the first line's item marker and padding.
	quote  int // Index of the innermost quote in this path (zero if none).
}

type blockParser struct {
	stack      []blockFrame
	lineNumber int
	// A table delimiter can promote the immediately preceding paragraph line.
	lastParagraphLine string
	fenceMarker       string // Run of the only possible open fence, the last leaf.
}

func (p *blockParser) line(source string) {
	line := p.continueContainers(blockLine{rest: source})
	ruleMax := -1 // Maximum suffix length for a rule; computed on first candidate.
	for {
		parent := p.stack[len(p.stack)-1].block
		last := lastBlock(parent.Children)
		start := line.blockStart()
		if last != nil && last.Kind == BlockFence && last.Fence.Close == "" {
			run := fenceRun(start.rest)
			if strings.HasPrefix(run, p.fenceMarker) && strings.Trim(start.rest[len(run):], " \t") == "" {
				last.Fence.Close = line.literal()
			} else {
				last.Fence.Lines = append(last.Fence.Lines, line.literal())
			}
			return
		}

		if ruleMax < 0 && start.rest != "" && ruleMarker(start.rest[0]) {
			ruleMax = ruleTail(len(start.rest), source)
		}
		rule := len(start.rest) > 0 && len(start.rest) <= ruleMax && ruleMarker(start.rest[0])
		marker := ""
		if !rule {
			marker = listMarker(start.rest)
		}
		if parent.Kind == BlockList {
			// An item that didn't continue can be followed by a sibling.
			if marker == "" || orderedMarker(last.Marker) != orderedMarker(marker) {
				p.stack = p.stack[:len(p.stack)-1]
				continue
			}
		} else if child, ok := quoteContent(start); ok {
			p.push(parent, Block{Kind: BlockQuote}, 0)
			line = child
			continue
		} else if marker != "" {
			parent = p.push(parent, Block{Kind: BlockList}, 0)
		}
		if marker != "" {
			end := start.advance(len(marker))
			content := end.indent(5)
			if content.column-end.column == 5 || content.rest == "" {
				// Excess indent belongs to the text, not the item marker.
				content = end.indent(1)
			}
			indent := max(end.column+1, content.column) - line.column
			p.push(parent, Block{Kind: BlockListItem, Marker: marker}, indent)
			line = content
			continue
		}
		p.leaf(parent, last, line, start, rule)
		return
	}
}

// Match only the prefixes belonging to already open containers. Each match
// advances the cursor, so nested indentation is not scanned once per level.
func (p *blockParser) continueContainers(line blockLine) blockLine {
	for i := 1; i < len(p.stack); i++ {
		frame := p.stack[i]
		switch frame.block.Kind {
		case BlockQuote:
			content, ok := quoteContent(line.blockStart())
			if !ok {
				p.stack = p.stack[:i]
				return line
			}
			line = content
		case BlockListItem:
			content := line.indent(frame.indent)
			// Blank lines don't need the item's full indentation.
			if content.column-line.column < frame.indent && content.rest != "" {
				p.stack = p.stack[:i]
				return line
			}
			if content.rest == "" && content.pad == 0 && p.stack[len(p.stack)-1].quote < i {
				// All remaining frames are lists or items. Blank lines need
				// no more prefixes; don't visit their entire depth per blank.
				return content
			}
			line = content
		}
	}
	return line
}

func (p *blockParser) leaf(parent, last *Block, line, start blockLine, rule bool) {
	s := start.rest
	if strings.Trim(line.rest, " \t") == "" {
		appendBlock(parent, Block{Kind: BlockBlank})
		return
	}
	if run := fenceRun(s); run != "" {
		if info, ok := fenceInfo(s, run); ok {
			p.fenceMarker = run
			appendBlock(parent, Block{Kind: BlockFence, Line: p.lineNumber, Fence: &Fence{Open: line.literal(), Language: info}})
			return
		}
	}
	if level, text := heading(s); level != 0 {
		appendBlock(parent, Block{Kind: BlockHeading, Level: level, Lines: [][]Inline{parseInline(text)}})
		return
	}
	if rule {
		appendBlock(parent, Block{Kind: BlockRule})
		return
	}
	if s != "" && last != nil {
		if last.Kind == BlockTable {
			last.Table.Rows = append(last.Table.Rows, parseCells(splitCells(s)))
			return
		}
		if last.Kind == BlockParagraph && p.lastParagraphLine != "" && promoteTable(parent, last, p.lastParagraphLine, s) {
			return
		}
	}
	p.lastParagraphLine = s
	if last == nil || last.Kind != BlockParagraph {
		last = appendBlock(parent, Block{Kind: BlockParagraph})
	}
	text := line.literal()
	if s == "" {
		// Unsupported indentation and markup stay literal.
		last.Lines = append(last.Lines, scanInline(text, true))
	} else {
		last.Lines = append(last.Lines, parseInline(text))
	}
}

func (p *blockParser) push(parent *Block, block Block, indent int) *Block {
	child := appendBlock(parent, block)
	quote := p.stack[len(p.stack)-1].quote
	if block.Kind == BlockQuote {
		quote = len(p.stack)
	}
	p.stack = append(p.stack, blockFrame{block: child, indent: indent, quote: quote})
	return child
}

func appendBlock(parent *Block, block Block) *Block {
	parent.Children = append(parent.Children, block)
	return lastBlock(parent.Children)
}

func lastBlock(blocks []Block) *Block {
	if len(blocks) == 0 {
		return nil
	}
	return &blocks[len(blocks)-1]
}

// A cursor is a suffix of the physical line and its original column. pad is
// the unconsumed part of a tab bisected by a container's indentation.
type blockLine struct {
	rest        string
	column, pad int
}

func (l blockLine) indent(n int) blockLine {
	limit := l.column + n
	for l.column < limit {
		if l.pad == 0 {
			if l.rest == "" || !horizontalSpace(l.rest[0]) {
				break
			}
			l.pad = 1
			if l.rest[0] == '\t' {
				l.pad = 4 - l.column%4
			}
			l.rest = l.rest[1:]
		}
		step := min(l.pad, limit-l.column)
		l.pad -= step
		l.column += step
	}
	return l
}

func (l blockLine) blockStart() blockLine {
	start := l.indent(4)
	if start.column-l.column == 4 {
		// Four or more columns of unclaimed indent are literal text.
		start.rest = ""
	}
	return start
}

func (l blockLine) advance(n int) blockLine {
	l.rest = l.rest[n:]
	l.column += n
	return l
}

func (l blockLine) literal() string {
	if l.pad == 0 {
		return l.rest
	}
	return strings.Repeat(" ", l.pad) + l.rest
}

func horizontalSpace(c byte) bool { return c == ' ' || c == '\t' }

func quoteContent(start blockLine) (blockLine, bool) {
	if strings.HasPrefix(start.rest, ">") {
		return start.advance(1).indent(1), true
	}
	return start, false
}

func fenceRun(s string) string {
	if len(s) < 3 || (s[0] != '`' && s[0] != '~') {
		return ""
	}
	i := 1
	for i < len(s) && s[i] == s[0] {
		i++
	}
	if i < 3 {
		return ""
	}
	return s[:i]
}

func fenceInfo(s, run string) (string, bool) {
	info := strings.Trim(s[len(run):], " \t")
	return info, run[0] == '~' || !strings.Contains(info, "`")
}

func headingLevel(s string) int {
	if !strings.HasPrefix(s, "#") {
		return 0
	}
	level := 1
	for level < len(s) && level <= 6 && s[level] == '#' {
		level++
	}
	if level > 6 || !atLineEnd(s[level:]) && !horizontalSpace(s[level]) {
		return 0
	}
	return level
}

func heading(s string) (int, string) {
	level := headingLevel(s)
	if level == 0 {
		return 0, ""
	}
	text := strings.Trim(s[level:], " \t")
	end := len(text)
	for end > 0 && text[end-1] == '#' {
		end--
	}
	if end < len(text) && (end == 0 || horizontalSpace(text[end-1])) {
		text = strings.TrimRight(text[:end], " \t")
	}
	return level, text
}

func ruleMarker(c byte) bool { return c == '-' || c == '*' || c == '_' }

// ruleTail returns the longest suffix that can be a thematic break. Find it
// at most once per physical line: checking each nested "- " from start to
// end would walk the same text at every nesting level.
func ruleTail(limit int, line string) int {
	var marker byte
	count := 0
	first := len(line) - limit
	for i := len(line) - 1; i >= first; i-- {
		c := line[i]
		if horizontalSpace(c) {
			continue
		}
		if count == 0 && ruleMarker(c) {
			marker = c
		}
		if c != marker {
			if count < 3 {
				return 0
			}
			return len(line) - i - 1
		}
		count++
	}
	if count < 3 {
		return 0
	}
	return limit
}

func listMarker(s string) string {
	if s == "" {
		return ""
	}
	i := 1
	switch s[0] {
	case '-', '+', '*':
	default:
		i = 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == 0 || i == len(s) || (s[i] != '.' && s[i] != ')') {
			return ""
		}
		i++
	}
	if !atLineEnd(s[i:]) && !horizontalSpace(s[i]) {
		return ""
	}
	return s[:i]
}

func orderedMarker(s string) bool { return s[0] >= '0' && s[0] <= '9' }

func atLineEnd(s string) bool { return s == "" || s[0] == '\n' }
