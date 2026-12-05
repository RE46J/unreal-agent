package localfile

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"

	"github.com/unreallabsai/unreal-agent/harness/session"
)

type appendCursor struct {
	file   os.FileInfo
	offset int64
	// archived is the archive path that resolved the record when it was last
	// read through readCommitted. Archived records are never moved again.
	archived string
}

func (c appendCursor) matches(info os.FileInfo) bool {
	return c.file != nil && os.SameFile(c.file, info) && c.file.Size() <= info.Size() &&
		(c.file.Size() != info.Size() || c.file.ModTime().Equal(info.ModTime()))
}

// readCommitted fixes an inode and size for one read. Only a processed,
// newline-terminated record advances the cursor. The optional header hook gets
// a second view of the same prefix, not of a reopened or growing log.
func (s *Store) readCommitted(ctx context.Context, id session.ID, cursor appendCursor, reset func(),
	header func(session.Session, io.Reader) error, visit func([]byte, int64) error, bytesRead *int64,
) (appendCursor, error) {
	// A fully processed record that has not changed needs no descriptor:
	// compare the inode OpenRecord would open with the processed prefix.
	if cursor.file != nil && cursor.offset == cursor.file.Size() {
		if info, err := s.statRecord(id, cursor.archived); err == nil && cursor.matches(info) && info.Size() == cursor.offset {
			return cursor, nil
		}
	}
	f, err := s.OpenRecord(id)
	if err != nil {
		return cursor, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return cursor, err
	}
	next, err := readCommittedFile(ctx, id, f, info, cursor, reset, header, visit, bytesRead)
	next.archived = ""
	if f.Name() != s.sessionPath(id) {
		next.archived = f.Name()
	}
	return next, err
}

// statRecord resolves the same inode as OpenRecord without opening it. The
// live path wins; archived is only consulted once the live path is gone.
func (s *Store) statRecord(id session.ID, archived string) (os.FileInfo, error) {
	info, err := os.Stat(s.sessionPath(id))
	if errors.Is(err, fs.ErrNotExist) && archived != "" {
		return os.Stat(archived)
	}
	return info, err
}

// committedContentError distinguishes a deterministic error in a snapshot
// from an interrupted read or transient filesystem error.
type committedContentError struct{ error }

func (e committedContentError) Unwrap() error { return e.error }

func readCommittedFile(ctx context.Context, id session.ID, f *os.File, info os.FileInfo, cursor appendCursor, reset func(),
	header func(session.Session, io.Reader) error, visit func([]byte, int64) error, bytesRead *int64,
) (appendCursor, error) {
	if !cursor.matches(info) {
		cursor = appendCursor{}
		if reset != nil {
			reset()
		}
	} else if cursor.offset == info.Size() {
		return cursor, nil // nothing appended; skip allocating a line reader
	}
	first := cursor.offset == 0
	var input io.Reader = io.NewSectionReader(f, cursor.offset, info.Size()-cursor.offset)
	if bytesRead != nil {
		input = countedLogReader{Reader: input, bytesRead: bytesRead}
	}
	for line, err := range committedLines(input) {
		if err != nil {
			return cursor, err
		}
		if err := context.Cause(ctx); err != nil {
			return cursor, err
		}
		if first {
			kind, value, err := decodeRecord(line)
			if err != nil || kind != recordSession {
				return cursor, committedContentError{fmt.Errorf("Session %q has no header", id)}
			}
			sessionValue, err := decodeSessionHeader(value)
			if err != nil {
				return cursor, committedContentError{err}
			}
			if sessionValue.ID != id {
				return cursor, committedContentError{fmt.Errorf("Session header identity mismatch for %q", id)}
			}
			if header != nil {
				start := int64(len(line))
				if err := header(sessionValue, io.NewSectionReader(f, start, info.Size()-start)); err != nil {
					return cursor, err
				}
			}
			first = false
		} else if err := visit(line, cursor.offset); err != nil {
			return cursor, err
		}
		cursor.offset += int64(len(line))
		cursor.file = info
	}
	if first {
		return cursor, committedContentError{fmt.Errorf("Session %q has no committed records", id)}
	}
	return cursor, nil
}

// Count bytes actually returned by the log reader, including buffered
// read-ahead and an uncommitted tail. Metadata lookups are not log reads.
type countedLogReader struct {
	io.Reader
	bytesRead *int64
}

func (r countedLogReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	*r.bytesRead += int64(n)
	return n, err
}

func committedLines(source io.Reader) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		input := bufio.NewReaderSize(source, 128<<10)
		var long []byte
		for {
			part, err := input.ReadSlice('\n')
			switch {
			case errors.Is(err, bufio.ErrBufferFull):
				long = append(long, part...)
				continue
			case errors.Is(err, io.EOF):
				return // the writer may still be appending the last record
			case err != nil:
				yield(nil, err)
				return
			}
			if len(long) != 0 {
				long = append(long, part...)
				part = long
			}
			if !yield(part, nil) {
				return
			}
			long = long[:0]
		}
	}
}
