package tui

import (
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/markdown"
	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
)

// The cleaned source is retained for Plain mode, which doesn't reconstruct text from blocks.
type markdownDocument struct {
	source      string
	blocks      []markdown.Block
	unsafeLinks bool
}

func parseMarkdownEntry(e Entry) markdownDocument {
	clean, unsafeLinks := cleanEntryText(e)
	return markdownDocument{source: clean, blocks: markdown.Parse(clean), unsafeLinks: unsafeLinks}
}

func (doc markdownDocument) layout(width int, t Theme, clipped bool) []bodyLine {
	r := markdownLayout{width: max(1, width), theme: t, unsafeLinks: doc.unsafeLinks}
	if t.Plain {
		r.plain(doc.source, doc.blocks)
	} else {
		r.blocks(doc.blocks, markdownPrefix{}, 0)
	}
	if clipped {
		return clippedBody(r.rows, width)
	}
	return r.rows
}

// A container can have different first and continuation prefixes (list markers
// hang in the first row). Keep the widths equal so both wrap at the same column.
type markdownPrefix struct {
	first, rest line
	start       int
}

func (p markdownPrefix) at(row int) line {
	if row == p.start {
		return p.first
	}
	return p.rest
}

type markdownLayout struct {
	width       int
	theme       Theme
	unsafeLinks bool
	rows        []bodyLine
	blank       bool
}

func (r *markdownLayout) add(text line, p markdownPrefix, hard bool, indent int) {
	room := r.width - p.rest.width()
	for i, wrapped := range wrapLine(text, room, hard, indent) {
		seam := ""
		if i > 0 && hard {
			seam = r.theme.symbol("↪", ">")
		}
		if prefix := p.at(len(r.rows)); len(prefix) != 0 {
			wrapped = joined(prefix, wrapped)
		}
		r.rows = append(r.rows, bodyLine{text: wrapped, seam: seam})
	}
	r.blank = false
}

func (r *markdownLayout) literal(text string, s style, p markdownPrefix) {
	r.add(appendCleanGlyphs(nil, text, s, terminaltext.URL{}), p, false, 0)
}

func (r *markdownLayout) code(raw string, p markdownPrefix) {
	s := normal
	if !r.theme.NoColor && !r.theme.Plain {
		s.fg = codeColor
	}
	text := appendCleanGlyphs(nil, raw, s, terminaltext.URL{})
	indent := 0
	for _, g := range text {
		if g.text != " " {
			break
		}
		indent += g.width
	}
	r.add(text, p, true, indent)
}

func (r *markdownLayout) blocks(blocks []markdown.Block, p markdownPrefix, depth int) {
	for _, b := range blocks {
		switch b.Kind {
		case markdown.BlockBlank:
			prefix := p.at(len(r.rows))
			for len(prefix) > 0 && prefix[len(prefix)-1].text == " " {
				prefix = prefix[:len(prefix)-1]
			}
			if !r.blank || !slices.Equal(r.rows[len(r.rows)-1].text, prefix) {
				r.rows = append(r.rows, bodyLine{text: prefix})
			}
			r.blank = true
		case markdown.BlockParagraph, markdown.BlockHeading:
			s := markdownHeadingStyle(b.Level)
			for _, in := range b.Lines {
				r.add(r.inlines(nil, in, s, terminaltext.URL{}, false), p, false, 0)
			}
		case markdown.BlockRule:
			r.literal(strings.Repeat(r.theme.symbol("─", "-"), r.width-p.rest.width()), meta, p)
		case markdown.BlockFence:
			if r.theme.NoColor {
				r.literal(b.Fence.Open, meta, p)
			} else if language := b.Fence.Language; language != "" {
				if end := strings.IndexAny(language, " \t"); end >= 0 {
					language = language[:end]
				}
				r.literal(language, meta, p)
			}
			for _, raw := range b.Fence.Lines {
				r.code(raw, p)
			}
			if r.theme.NoColor && b.Fence.Close != "" {
				r.literal(b.Fence.Close, meta, p)
			}
		case markdown.BlockQuote:
			prefix := p
			if room := r.width - p.rest.width(); room > 2 {
				marker := r.theme.symbol("│", "|")
				if room > 3 {
					marker += " "
				}
				mark := appendCleanGlyphs(nil, marker, meta, terminaltext.URL{})
				prefix = markdownPrefix{first: joined(p.at(len(r.rows)), mark), rest: joined(p.rest, mark), start: len(r.rows)}
			}
			r.blocks(b.Children, prefix, depth)
		case markdown.BlockList:
			r.list(b.Children, p, depth)
		case markdown.BlockTable:
			r.table(b.Table, p)
		}
	}
}

func markdownHeadingStyle(level int) style {
	switch level {
	case 1:
		return style{bold: true, underline: true}
	case 2:
		return strong
	case 3:
		return style{bold: true, italic: true}
	case 4, 5, 6:
		return style{italic: true}
	default:
		return normal
	}
}

func (r *markdownLayout) list(items []markdown.Block, p markdownPrefix, depth int) {
	ordered := len(items) != 0 && items[0].Marker[0] >= '0' && items[0].Marker[0] <= '9'
	markerWidth := 1
	if ordered {
		for _, item := range items {
			markerWidth = max(markerWidth, len(item.Marker))
		}
	}
	for _, item := range items {
		start := len(r.rows)
		first, rest := p.at(start), p.rest
		// A wrapped item uses the text column. When placing a deeper marker,
		// stop increasing the indent after half the body width. Trim only
		// trailing padding, not active parent markers or quote rails.
		for len(rest) > r.width/2 && len(first) > 0 && rest[len(rest)-1].text == " " && first[len(first)-1].text == " " {
			if len(first) > 1 && first[len(first)-2].text != " " {
				break // Keep the separator after an active parent marker.
			}
			first, rest = first[:len(first)-1], rest[:len(rest)-1]
		}
		marker := item.Marker
		if !ordered {
			marker = r.theme.symbol([3]string{"•", "◦", "▪"}[depth%3], [3]string{"-", "*", "+"}[depth%3])
		}
		mark := appendCleanGlyphs(nil, marker, normal, terminaltext.URL{})
		room := r.width - rest.width()
		if mark.width()+2 >= room {
			// A number can be wider than the pane. Wrap rather than dropping
			// digits or squeezing the rest of the item into an empty column.
			r.add(mark, markdownPrefix{first: first, rest: rest, start: start}, false, 0)
			r.blocks(item.Children, markdownPrefix{first: rest, rest: rest, start: len(r.rows)}, depth+1)
			continue
		}
		padding := min(markerWidth-mark.width(), room-mark.width()-3)
		left := appendCleanGlyphs(nil, strings.Repeat(" ", padding), normal, terminaltext.URL{})
		space := appendCleanGlyphs(nil, " ", normal, terminaltext.URL{})
		indent := appendCleanGlyphs(nil, strings.Repeat(" ", padding+mark.width()+1), normal, terminaltext.URL{})
		prefix := markdownPrefix{first: joined(first, left, mark, space), rest: joined(rest, indent), start: start}
		r.blocks(item.Children, prefix, depth+1)
		if len(r.rows) == start {
			r.add(nil, prefix, false, 0)
		}
	}
}

func (r *markdownLayout) url(target string) terminaltext.URL {
	if r.unsafeLinks {
		return terminaltext.URL{}
	}
	u, _ := terminaltext.ParseURL(target)
	return u
}

func (r *markdownLayout) inlines(out line, in []markdown.Inline, base style, target terminaltext.URL, label bool) line {
	for _, span := range in {
		s := base
		switch span.Kind {
		case markdown.InlineText:
			out = appendCleanGlyphs(out, span.Text, s, target)
		case markdown.InlineCode:
			text := span.Text
			if r.theme.NoColor {
				text = span.Marker + text + span.Marker
			} else {
				s.fg = codeColor
			}
			out = appendCleanGlyphs(out, text, s, target)
		case markdown.InlineAutoLink:
			u := target
			if !label {
				u = r.url(span.Target)
			}
			out = appendCleanGlyphs(out, span.Text, s, u)
		case markdown.InlineLink, markdown.InlineImage:
			u := target
			if !label {
				u = r.url(span.Target)
			}
			start := len(out)
			out = r.inlines(out, span.Children, s, u, true)
			if out[start:].plain() != span.Target {
				out = appendCleanGlyphs(out, " (", s, target)
				s.faint = true
				out = appendCleanGlyphs(out, span.Target, s, u)
				out = appendCleanGlyphs(out, ")", base, target)
			}
		default:
			s.bold = s.bold || span.Kind == markdown.InlineStrong || span.Kind == markdown.InlineStrongEmphasis
			s.italic = s.italic || span.Kind == markdown.InlineEmphasis || span.Kind == markdown.InlineStrongEmphasis
			s.strike = s.strike || span.Kind == markdown.InlineStrike
			out = r.inlines(out, span.Children, s, target, label)
		}
	}
	return out
}

// Plain still uses the parsed fence boundaries for hard wrapping, but never
// reconstructs visible text from the tree: all physical source lines survive.
func (r *markdownLayout) plain(clean string, blocks []markdown.Block) {
	var fences []markdown.Block
	var collect func([]markdown.Block)
	collect = func(nodes []markdown.Block) {
		for _, b := range nodes {
			if b.Kind == markdown.BlockFence {
				fences = append(fences, b)
			}
			collect(b.Children)
		}
	}
	collect(blocks)
	row := 0
	for raw := range strings.SplitSeq(clean, "\n") {
		if len(fences) > 0 && row > fences[0].Line+len(fences[0].Fence.Lines) {
			fences = fences[1:]
		}
		if len(fences) > 0 && row > fences[0].Line {
			r.code(raw, markdownPrefix{})
		} else {
			r.literal(raw, normal, markdownPrefix{})
		}
		row++
	}
}
