package tui

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
	"github.com/unreallabsai/unreal-agent/internal/usertext"
)

type glyph struct {
	text  string
	width int
	style style
	link  terminaltext.URL
}
type line []glyph

func textLine(text string, s style) line {
	return appendCleanGlyphs(nil, terminaltext.Clean(text), s, terminaltext.URL{})
}

// appendCleanGlyphs accepts already cleaned text or renderer-owned symbols.
func appendCleanGlyphs(result line, text string, s style, link terminaltext.URL) line {
	text = strings.ReplaceAll(text, "\t", "    ")
	// ASCII bytes bound the glyph count tightly. Non-ASCII may have many
	// code points per cluster, so let append grow as clusters are found.
	if len(text) > cap(result)-len(result) && isASCII(text) {
		result = slices.Grow(result, len(text))
	}
	// Glyphs need only grapheme boundaries and cell widths, not word, sentence, or line boundaries.
	state := -1
	for len(text) > 0 {
		cluster, rest, width, nextState := uniseg.FirstGraphemeClusterInString(text, state)
		result = append(result, glyph{text: cluster, width: width, style: s, link: link})
		text, state = rest, nextState
	}
	return result
}

func isASCII(text string) bool {
	for i := range len(text) {
		if text[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func (l line) width() int {
	n := 0
	for _, g := range l {
		n += g.width
	}
	return n
}
func (l line) plain() string {
	var b strings.Builder
	for _, g := range l {
		b.WriteString(g.text)
	}
	return b.String()
}
func (l line) clip(width int) line {
	end, n := 0, 0
	for i, g := range l {
		if n+g.width > width {
			break
		}
		n += g.width
		end = i + 1
	}
	return l[:end]
}
func (l line) paint(t Theme) string {
	var b strings.Builder
	current := normal
	var link terminaltext.URL
	for _, g := range l {
		if t.Hyperlinks && !t.Plain && g.link != link {
			if !link.IsZero() {
				b.WriteString(terminaltext.Close)
			}
			b.WriteString(g.link.Open())
			link = g.link
		}
		// Compare the entire style, including bg: changing only a background
		// must reset the previous section before applying the next SGR.
		if g.style != current && !t.Plain {
			if current != normal {
				b.WriteString("\x1b[0m")
			}
			b.WriteString(t.sgr(g.style))
			current = g.style
		}
		b.WriteString(g.text)
	}
	if !link.IsZero() {
		b.WriteString(terminaltext.Close)
	}
	if current != normal && !t.Plain {
		b.WriteString("\x1b[0m")
	}
	return b.String()
}
func joined(parts ...line) line {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	if n == 0 {
		return nil
	}
	l := make(line, 0, n)
	for _, p := range parts {
		l = append(l, p...)
	}
	return l
}

func middle(text string, width int, t Theme) string {
	l := textLine(strings.ReplaceAll(SafeText(text), "\n", " "), normal)
	if l.width() <= width {
		return l.plain()
	}
	if width < 2 {
		return l.clip(max(0, width)).plain()
	}
	mark := t.symbol("…", "~")
	left := l.clip((width - 1) / 2)
	n := width - 1 - left.width()
	start := len(l)
	for start > 0 && l[start-1].width <= n {
		start--
		n -= l[start].width
	}
	return left.plain() + mark + line(l[start:]).plain()
}

// tail truncates prose, titles and commands at grapheme boundaries. Reserve
// middle for paths and IDs, where retaining the end is useful.
func tail(text string, width int, t Theme) string {
	l := textLine(strings.ReplaceAll(SafeText(terminaltext.Clean(text)), "\n", " "), normal)
	if l.width() <= width {
		return l.plain()
	}
	if width <= 0 {
		return ""
	}
	mark := t.symbol("…", "~")
	return l.clip(width-textLine(mark, normal).width()).plain() + mark
}

const noStart = "、。，．）」』】〉》！？ー］〕｝・：；"
const noEnd = "（「『【〈《［〔｛"

func forbidden(g glyph, chars string) bool { return strings.ContainsAny(g.text, chars) }
func latin(g glyph) bool {
	for _, r := range g.text {
		return r < 0x2e80 && (unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("/_-.:,", r))
	}
	return false
}

// wrapLine works in grapheme cells, with Latin word boundaries and CJK kinsoku.
// Code uses hard wrapping, preserving indentation on every continuation.
// Rows may share glyphs with l; copy before modifying either.
func wrapLine(l line, width int, hard bool, indent int) []line {
	width = max(1, width)
	if len(l) == 0 {
		return []line{nil}
	}
	var out []line
	first := true
	for len(l) > 0 {
		padding := 0
		if !first && indent > 0 {
			padding = min(indent, max(0, width-max(1, l[0].width)))
		}
		room := width - padding
		n, cells := 0, 0
		for n < len(l) && cells+l[n].width <= room {
			cells += l[n].width
			n++
		}
		if n == 0 {
			out = append(out, textLine("�", normal))
			l = l[1:]
			first = false
			continue
		}
		if !hard && n < len(l) {
			cut := n
			for cut > 0 && ((latin(l[cut-1]) && latin(l[cut])) ||
				forbidden(l[cut], noStart) || forbidden(l[cut-1], noEnd)) {
				cut--
			}
			if cut < n {
				// Keep the width cut if the rules would leave an empty row.
				end := cut
				for end > 0 && l[end-1].text == " " {
					end--
				}
				if end > 0 {
					n = cut
				}
			}
		}
		end := n
		if !hard && n < len(l) {
			for end > 0 && l[end-1].text == " " {
				end--
			}
		}
		part := l[:end:end]
		if padding > 0 {
			part = joined(textLine(strings.Repeat(" ", padding), normal), part)
		}
		out = append(out, part)
		l = l[n:]
		if !hard {
			for len(l) > 0 && l[0].text == " " {
				l = l[1:]
			}
		}
		first = false
	}
	return out
}

type bodyLine struct {
	text line
	seam string
	role string
}

func cleanEntryText(e Entry) (string, bool) {
	text := e.Text
	if e.Role == "error" && e.Code != "user_message" {
		text = usertext.Failure(e.Code, e.Text, "")
	}
	if e.PeerID != "" {
		text = e.PeerID + " [" + e.PeerKind + "] " + text
	}
	if e.Role == "host" {
		text = strings.Join(strings.Fields(text), " ")
	}
	clean := terminaltext.Clean(text)
	return clean, e.UnsafeLinks || clean != text
}

func entryBody(e Entry, width int, t Theme) []bodyLine {
	if e.Role == "agent" || e.Role == "draft" {
		return parseMarkdownEntry(e).layout(width, t, e.Clipped)
	}
	clean, unsafeLinks := cleanEntryText(e)
	var result []bodyLine
	for raw := range strings.SplitSeq(clean, "\n") {
		l := webTextLine(raw, normal)
		if e.Role == "host" {
			l = textLine(raw, meta)
		}
		if unsafeLinks {
			clearLinks(l)
		}
		if e.PeerID != "" && len(result) == 0 {
			for i := range l {
				if i < len(textLine(e.PeerID, strong)) {
					l[i].style = strong
				} else if i < len(textLine(e.PeerID+" ["+e.PeerKind+"]", meta)) {
					l[i].style = meta
				}
			}
		}
		for _, wrapped := range wrapLine(l, width, false, 0) {
			result = append(result, bodyLine{text: wrapped})
		}
	}
	if e.Clipped {
		result = clippedBody(result, width)
	}
	return result
}

func clippedBody(result []bodyLine, width int) []bodyLine {
	for _, row := range wrapLine(textLine(clippedMessage, meta), width, false, 0) {
		result = append(result, bodyLine{text: row})
	}
	return result
}
