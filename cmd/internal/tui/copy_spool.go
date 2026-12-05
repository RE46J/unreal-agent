package tui

import (
	"context"
	"errors"
	"io"
	"os"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// A complete private file is the handoff to the render loop. History failures
// cannot expose a prefix of the conversation as a clipboard update.
func prepareConversationCopy(ctx context.Context, r Reader, id session.ID, through sessionstore.Sequence, picker bool) (source io.ReadCloser, runes int, err error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, exportFailure(ctx, err, "copy_unavailable")
	}
	var index conversationIndex
	if !picker {
		index, err = indexFullConversation(ctx, r, id, through)
		if err != nil {
			return nil, 0, err
		}
	}
	file, err := os.CreateTemp("", ".unreal-copy-*") // 0600 before umask
	if err != nil {
		return nil, 0, exportFailure(ctx, err, "copy_unavailable")
	}
	spool := &conversationCopyFile{File: file, named: os.Remove(file.Name()) != nil}
	defer func() {
		if source == nil {
			_ = spool.Close()
		}
	}()

	var start int
	if picker {
		start, err = writePickerConversation(ctx, r, id, through, spool)
	} else {
		err = writeConversation(ctx, r, id, through, index, spool)
	}
	if err != nil {
		return nil, 0, exportFailure(ctx, err, "copy_unavailable")
	}
	if _, err = spool.Seek(int64(start), io.SeekStart); err != nil {
		return nil, 0, exportFailure(ctx, err, "copy_unavailable")
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, exportFailure(ctx, err, "copy_unavailable")
	}
	// Only a single-message picker's ASCII heading can be skipped.
	return spool, spool.runes - start, nil
}

type conversationCopyFile struct {
	*os.File
	named bool
	runes int
}

// Both formatters write complete UTF-8 strings, including fmt's metadata writes.
func (f *conversationCopyFile) Write(p []byte) (int, error) {
	n, err := f.File.Write(p)
	f.runes += utf8.RuneCount(p[:n])
	return n, err
}

func (f *conversationCopyFile) WriteString(s string) (int, error) {
	n, err := f.File.WriteString(s)
	f.runes += utf8.RuneCountInString(s[:n])
	return n, err
}

func (f *conversationCopyFile) Close() error {
	err := f.File.Close()
	if f.named {
		// Filesystems that cannot unlink an open file can do so after close.
		err = errors.Join(err, os.Remove(f.Name()))
	}
	return err
}
