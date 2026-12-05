package tui

import (
	"bufio"
	"encoding/base64"
	"io"
	"strings"
)

func writeClipboard(w io.Writer, text string) error {
	return writeClipboardFrom(w, strings.NewReader(text))
}

// Keep the render loop's exclusive output ownership while encoding directly
// into bounded buffers, rather than allocating the entire OSC 52 payload.
func writeClipboardFrom(w io.Writer, source io.Reader) error {
	out := bufio.NewWriterSize(w, 32*1024)
	if _, err := out.WriteString("\x1b]52;c;"); err != nil {
		return err
	}
	encoder := base64.NewEncoder(base64.StdEncoding, out)
	// Hide WriterTo (e.g. strings.Reader's whole-string write) to keep writes bounded.
	if _, err := io.CopyBuffer(encoder, struct{ io.Reader }{source}, make([]byte, 24*1024)); err != nil {
		return err
	}
	if err := encoder.Close(); err != nil {
		return err
	}
	if err := out.WriteByte('\x07'); err != nil {
		return err
	}
	return out.Flush()
}

// clipboardSequence asks the terminal to put text on the system clipboard
// (OSC 52). Windows Terminal and most modern terminals honor it, including
// through a remote shell such as sbx exec, so no local clipboard tool is needed.
func clipboardSequence(text string) string {
	return "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(text)) + "\x07"
}
