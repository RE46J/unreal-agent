package native

import (
	"bytes"
	"context"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/harness/mutation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

const maxFileOutputBytes = 65_536

type ReadFile struct {
	Path   string      `json:"path"`
	Ranges []LineRange `json:"ranges,omitempty"`
}

type LineRange struct {
	StartLine int `json:"start_line,omitempty"`
	Lines     int `json:"lines,omitempty"`
}

type ReadFileResult struct {
	Path     string             `json:"path"`
	Code     string             `json:"code"`
	Reason   mutation.Reason    `json:"reason,omitempty"`
	Revision *mutation.Revision `json:"revision,omitempty"`
	Ranges   []ReadRangeResult  `json:"ranges,omitempty"`
}

type ReadRangeResult struct {
	StartLine int    `json:"start_line"`
	Content   string `json:"content,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

func (e Executor) readFile(ctx context.Context, path string) (Result, []byte) {
	result := Result{Version: Version, Path: path, Code: "ok"}
	snap, err := e.Files.Snapshot(ctx, path)
	if err != nil {
		result.Code = errorCode(ctx, err)
		result.Reason = mutation.FailureReason(err)
		result.Denial = permission.Failure(err)
		return result, nil
	}
	result.Revision = &snap.Revision
	if !snap.Revision.Exists {
		result.Code = "not_found"
		return result, nil
	}
	if !textFile(snap.Data) {
		result.Code, result.Binary = "binary", true
		return result, nil
	}
	return result, snap.Data
}

func (e Executor) readBatch(ctx context.Context, r Request) Result {
	out := Result{Version: Version, Code: "ok"}
	remaining := min(r.MaxBytes, maxFileOutputBytes)
	anyRead := false
	for _, file := range r.Files {
		if ctx.Err() != nil {
			out.Code = "canceled"
			return out
		}
		// Account for paths as well as content, as search does for matches.
		if remaining < len(file.Path) {
			out.Truncated = true
			break
		}
		remaining -= len(file.Path)
		result, text := e.readFile(ctx, file.Path)
		if result.Code == "canceled" {
			out.Code = "canceled"
			return out
		}
		entry := ReadFileResult{Path: file.Path, Code: result.Code, Reason: result.Reason, Revision: result.Revision}
		if result.Code == "ok" {
			lines := fileLines{data: text, indexed: len(file.Ranges) > 1}
			ranges := file.Ranges
			if len(ranges) == 0 {
				ranges = []LineRange{{}}
			}
			for _, requested := range ranges {
				// Empty excerpts still occupy space in the result.
				if remaining == 0 {
					out.Truncated = true
					break
				}
				remaining--
				part := lines.readRange(requested, remaining)
				entry.Ranges = append(entry.Ranges, part)
				remaining -= len(part.Content)
				if part.Truncated {
					out.Truncated = true
					break
				}
			}
		}
		anyRead = anyRead || result.Code == "ok" || result.Code == "binary"
		out.Files = append(out.Files, entry)
		if out.Truncated {
			break
		}
	}
	if !out.Truncated && !anyRead {
		out.Code = "read_failed"
	}
	return out
}

func textFile(data []byte) bool {
	return utf8.Valid(data) && bytes.IndexByte(data, 0) < 0
}

// Keep offsets only for repeated, possibly out-of-order ranges. A single
// excerpt needs neither a line table nor a string copy of the whole file.
type fileLines struct {
	data      []byte
	indexed   bool
	starts    []int // offsets after each LF
	exhausted bool
}

func (f *fileLines) fromLine(start int) []byte {
	if start <= 1 {
		return f.data
	}
	pos, line := 0, 1
	if n := len(f.starts); n > 0 {
		if start-2 < n {
			return f.data[f.starts[start-2]:]
		}
		pos, line = f.starts[n-1], n+1
	}
	if f.exhausted {
		return nil
	}
	for line < start {
		i := bytes.IndexByte(f.data[pos:], '\n')
		if i < 0 {
			f.exhausted = f.indexed
			return nil
		}
		pos += i + 1
		if f.indexed {
			f.starts = append(f.starts, pos)
		}
		line++
	}
	return f.data[pos:]
}

func (f *fileLines) readRange(requested LineRange, limit int) ReadRangeResult {
	start := max(1, requested.StartLine)
	data := f.fromLine(start)
	// Stop scanning as soon as the byte budget is exceeded. Include a
	// terminating LF when the last requested line ends exactly at the budget.
	if requested.Lines > 0 {
		end := 0
		for n := 1; n <= requested.Lines; n++ {
			if end >= len(data) || end >= limit {
				break
			}
			i := bytes.IndexByte(data[end:min(limit, len(data))], '\n')
			if i < 0 {
				break
			}
			end += i + 1
			if n == requested.Lines {
				data = data[:end]
			}
		}
	}
	content, cut := boundBytes(data, limit)
	return ReadRangeResult{StartLine: start, Content: content, Truncated: cut}
}

// All snapshots passed here were validated as UTF-8 before slicing.
func boundBytes(data []byte, limit int) (string, bool) {
	if len(data) <= limit {
		return string(data), false
	}
	for limit > 0 && !utf8.RuneStart(data[limit]) {
		limit--
	}
	return string(data[:limit]), true
}
