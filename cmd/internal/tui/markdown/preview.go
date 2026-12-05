package markdown

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// Preview removes heading and recognized inline markers from the visible start
// of clean (terminaltext.Clean output). It returns at most the prefix through
// the first complete grapheme over width, so the caller can choose its own
// truncation marker. Newlines become spaces; foldSpace instead uses the same
// whitespace folding as strings.Fields joined by spaces. Tabs are four cells.
func Preview(clean string, width int, foldSpace bool) string {
	out := previewText{width: max(0, width), fold: foldSpace}
	blocks := previewBlocks{}
	for clean != "" {
		rest := blocks.line(clean, &out)
		if out.full || rest == "" {
			break
		}
		out.write(" ")
		if out.full {
			break
		}
		clean = rest[1:]
	}
	out.flush(true)
	return out.text.String()
}

// Preserve container prefixes, but use the same start/indent, heading and fence
// recognition as the body. A fence and its contents stay literal in a preview.
type previewBlocks struct {
	fence      string
	containers []previewContainer
}

type previewContainer struct {
	quote  bool
	indent int
}

// line returns the unconsumed suffix beginning at the physical newline, unless
// the output is already full. Ordinary prose needs no line-end search up front.
func (b *previewBlocks) line(source string, out *previewText) string {
	line := blockLine{rest: source}
	for i, frame := range b.containers {
		if frame.quote {
			if content, ok := quoteContent(line.blockStart()); ok {
				line = content
				continue
			}
		} else {
			content := line.indent(frame.indent)
			if content.column-line.column == frame.indent || atLineEnd(content.rest) {
				line = content
				continue
			}
		}
		b.fence = ""
		b.containers = b.containers[:i]
		break
	}
	start := line.blockStart()
	if b.fence != "" {
		raw := previewPhysicalLine(start.rest)
		run := fenceRun(raw)
		if strings.HasPrefix(run, b.fence) && strings.Trim(raw[len(run):], " \t") == "" {
			b.fence = ""
		}
		return source[out.writeLine(source):]
	}
	// Recognize explicit list/quote prefixes without rewriting any byte.
	ruleMax := -1
	for {
		if child, ok := quoteContent(start); ok {
			b.containers = append(b.containers, previewContainer{quote: true})
			line, start = child, child.blockStart()
			continue
		}
		s := start.rest
		marker := listMarker(s)
		if marker == "" {
			break
		}
		if ruleMarker(s[0]) {
			// A rule cannot contain text after its first marker. Avoid
			// searching to the line end on ordinary list items.
			if ruleMax < 0 && possiblePreviewRule(s) {
				raw := previewPhysicalLine(s)
				ruleMax = len(s) - len(raw) + ruleTail(len(raw), raw)
			}
			if len(s) <= ruleMax {
				return source[out.writeLine(source):]
			}
		}
		end := start.advance(len(marker))
		content := end.indent(5)
		if content.column-end.column == 5 || atLineEnd(content.rest) {
			content = end.indent(1)
		}
		b.containers = append(b.containers, previewContainer{indent: max(end.column+1, content.column) - line.column})
		line, start = content, content.blockStart()
	}
	if start.rest == "" {
		return source[out.writeLine(source):]
	}
	if run := fenceRun(start.rest); run != "" {
		if _, ok := fenceInfo(previewPhysicalLine(start.rest), run); ok {
			b.fence = run
			return source[out.writeLine(source):]
		}
	}
	out.write(source[:len(source)-len(line.rest)])
	if headingLevel(start.rest) != 0 {
		raw := previewPhysicalLine(start.rest)
		_, text := heading(raw)
		previewInlineLine(text, out)
		return start.rest[len(raw):]
	}
	return previewInlineLine(line.rest, out)
}

func possiblePreviewRule(s string) bool {
	for i := 1; i < len(s); i++ {
		if !horizontalSpace(s[i]) {
			return s[i] == s[0]
		}
	}
	return false
}

func previewPhysicalLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// The scanner records only edits to the source. Until an opener is resolved,
// nothing after it is stable: a successful closer may change the output before
// the width boundary. Plain text, even between distant delimiters, is never
// materialized as a separate full-sized string or AST.
type previewEdit struct {
	start, end      int
	pending, remove bool
}

type previewLine struct {
	edits                []previewEdit
	base, first, written int
}

func (p *previewLine) open(start, end int) int {
	p.edits = append(p.edits, previewEdit{start: start, end: end, pending: true})
	return p.base + len(p.edits) - 1
}

func (p *previewLine) resolve(edit int) {
	if edit >= p.base {
		p.edits[edit-p.base].pending = false
	}
}

func (p *previewLine) remove(start, end int) {
	p.edits = append(p.edits, previewEdit{start: start, end: end, remove: true})
}

func (p *previewLine) close(edit, start, end int, image bool) {
	edit -= p.base
	p.edits[edit].pending = false
	if image {
		// Keep the entire unmodified image source, ignoring edits in its label.
		p.edits[edit].end = end
		return
	}
	p.edits[edit].remove = true
	p.remove(start, end)
}

func (p *previewLine) flush(source string, end int, atEnd bool, out *previewText) {
	for p.first < len(p.edits) && !out.full {
		e := p.edits[p.first]
		if e.start < p.written {
			p.first++
			continue
		}
		out.write(source[p.written:e.start])
		p.written = e.start
		if e.pending && !atEnd {
			return
		}
		if !e.remove {
			out.write(source[e.start:e.end])
		}
		p.written = e.end
		p.first++
	}
	out.write(source[p.written:end])
	p.written = end
	if p.first == len(p.edits) {
		p.base += p.first
		p.first = 0
		p.edits = p.edits[:0]
	}
}

func previewInlineLine(source string, out *previewText) string {
	line := previewLine{}
	p := inlineParser{line: source, preview: &line}
	i := 0
	for !out.full && !atLineEnd(source[i:]) {
		i = p.step(i, false)
		line.flush(source, i, false, out)
	}
	if !out.full {
		line.flush(source, i, true, out)
	}
	return source[i:]
}

// Keep the last grapheme uncommitted until its boundary is known: removing a
// marker can join a following combining mark or emoji component to it. Most
// writes contain only one rune or an ordinary source slice; pending normally
// contains just one grapheme and a rune of lookahead.
type previewText struct {
	text                    strings.Builder
	pending                 []byte
	state, cells, width     int
	probeAt                 int
	fold, space, seen, full bool
}

func (p *previewText) write(s string) { p.writeLine(s) }

func (p *previewText) writeLine(s string) int {
	i := 0
	for !p.full && !atLineEnd(s[i:]) {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		if p.fold && unicode.IsSpace(r) {
			p.space = p.seen
			continue
		}
		if p.space {
			p.pending = append(p.pending, ' ')
			p.flush(false)
			p.space = false
		}
		if !p.full {
			p.seen = true
			if r == '\t' {
				p.pending = append(p.pending, "    "...)
			} else {
				p.pending = append(p.pending, s[i-n:i]...)
			}
			p.flush(false)
		}
	}
	return i
}

func (p *previewText) flush(final bool) {
	if p.full || len(p.pending) == 0 || !final && len(p.pending) < p.probeAt {
		return
	}
	state := p.state - 1 // Zero value, or previous transition plus one.
	pending := p.pending
	for len(pending) != 0 {
		cluster, rest, width, next := uniseg.FirstGraphemeCluster(pending, state)
		if len(rest) == 0 && !final {
			// A cluster can contain arbitrarily many code points. Grow the
			// next probe with the current cluster instead of re-segmenting
			// all of it for every following combining mark.
			p.probeAt = len(pending) + 1
			if len(pending) > utf8.UTFMax {
				p.probeAt += len(pending) / 2
			}
			break
		}
		p.cells += width
		p.text.Write(cluster)
		p.full = p.cells > p.width
		p.state = next + 1
		state = next
		if p.full {
			break
		}
		pending = rest
	}
	copy(p.pending, pending)
	p.pending = p.pending[:len(pending)]
}
