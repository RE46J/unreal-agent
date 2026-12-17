package localfile

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/session"
	"golang.org/x/sys/unix"
)

// ArchiveConversion reports one entry from the published archive index.
// ErrWriterOwned means a concurrent user or converter won; retry later.
type ArchiveConversion struct {
	Child         session.ID
	Changed       bool
	Before, After int64
	Err           error
}

// ConvertArchives works one record at a time. The verified destination is
// itself the progress marker, including after a restart in the opposite mode.
func (s *Store) ConvertArchives(ctx context.Context, compress bool, mibPerSec float64, report func(ArchiveConversion)) error {
	if mibPerSec < 0 || math.IsInf(mibPerSec, 0) || math.IsNaN(mibPerSec) {
		return fmt.Errorf("invalid MiB/s: %g", mibPerSec)
	}
	entries, err := os.ReadDir(filepath.Join(s.archiveDirectory(), "index"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var result error
	for _, file := range entries {
		if err := context.Cause(ctx); err != nil {
			return errors.Join(result, err)
		}
		name, ok := strings.CutSuffix(file.Name(), ".json")
		if !ok || !file.Type().IsRegular() {
			continue
		}
		r := ArchiveConversion{Child: session.ID(name)}
		r.Err = s.convertArchive(ctx, &r, compress, mibPerSec)
		if report != nil {
			report(r)
		}
		if r.Err != nil && !errors.Is(r.Err, ErrWriterOwned) {
			result = errors.Join(result, fmt.Errorf("archive %q: %w", name, r.Err))
		}
	}
	return result
}

// CompressArchive converts a single settled child, not its attachments,
// captures or writer lock. This does not enumerate other archived children.
func (s *Store) CompressArchive(ctx context.Context, id session.ID) error {
	return s.convertArchive(ctx, &ArchiveConversion{Child: id}, true, 0)
}

// Hold the exclusive layout lock only for the metadata checks or publication.
// AcquireWriter takes it shared, so no new writer can enter and no recovery
// probe can mistake our brief check for a surviving executor.
func (s *Store) conversionLock(id session.ID) (*os.File, error) {
	layout, err := s.layoutLock(true)
	if err != nil {
		return nil, err
	}
	lease, err := s.acquireWriter(id)
	if err != nil {
		layout.Close()
		return nil, err
	}
	lease.Close()
	return layout, nil
}

func (s *Store) convertArchive(ctx context.Context, r *ArchiveConversion, compress bool, rate float64) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	e, err := s.ArchiveIndex(r.Child)
	if err != nil {
		return err
	}
	if ok, err := s.archivedOnly(e); err != nil {
		return err
	} else if !ok {
		return ErrWriterOwned
	}
	base := s.archivedRecordPath(e)
	// Serialize converters on the child directory, not the layout or the
	// writer lock. A throttled CLI cannot monopolize a continuation's lease.
	dir, err := os.Open(filepath.Dir(base))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err = unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return ErrWriterOwned
		}
		return err
	}
	tmp := base + ".convert.tmp"
	// An abrupt exit before publication can leave just this private scratch
	// name. It is never a readable record and no other converter can own it.
	if err = os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	source, target := base, base+".gz"
	if !compress {
		source, target = target, source
	}
	layout, err := s.conversionLock(r.Child)
	if err != nil {
		return err
	}
	original, srcErr := os.Lstat(source)
	existing, dstErr := os.Lstat(target)
	layout.Close()
	if dstErr != nil && !errors.Is(dstErr, fs.ErrNotExist) {
		return dstErr
	}
	if existing != nil && !existing.Mode().IsRegular() {
		return fmt.Errorf("not a regular file: %s", target)
	}
	if errors.Is(srcErr, fs.ErrNotExist) && errors.Is(dstErr, fs.ErrNotExist) {
		if ref, err := readCold(base, r.Child); err == nil && !ref.Verified.IsZero() {
			return nil
		}
	}
	if errors.Is(srcErr, fs.ErrNotExist) && existing != nil {
		return nil
	}
	if srcErr != nil {
		return srcErr
	}
	if !original.Mode().IsRegular() {
		return fmt.Errorf("not a regular file: %s", source)
	}
	r.Before = original.Size()
	// Interrupted after publication? Verify both copies again before deciding
	// which one may be removed. Never overwrite a conflicting survivor.
	candidate := target
	if existing == nil {
		candidate = tmp
		defer os.Remove(tmp)
	}
	if err = prepareArchive(ctx, source, candidate, compress, existing == nil, rate); err != nil {
		return err
	}
	if err = context.Cause(ctx); err != nil {
		return err
	}
	// A writer may have appended or restored the child in the meantime.
	// Exclude new writers and publish only if both paths still match.
	layout, err = s.conversionLock(r.Child)
	if err != nil {
		return err
	}
	defer layout.Close()
	if err = checkArchivePath(source, original); err != nil {
		return err
	}
	if err = checkArchivePath(target, existing); err != nil {
		return err
	}
	info, err := os.Stat(candidate)
	if err != nil {
		return err
	}
	r.After = info.Size()
	if existing == nil {
		if err = os.Rename(tmp, target); err != nil {
			return err
		}
	}
	if err = retireArchiveCopy(source); err != nil {
		return err
	}
	r.Changed = true
	return nil
}

func checkArchivePath(path string, expected os.FileInfo) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		if expected == nil {
			return nil
		}
		return ErrWriterOwned
	}
	if err != nil {
		return err
	}
	if expected == nil || !sameRecordFile(expected, info) {
		return ErrWriterOwned
	}
	return nil
}

// Separate standard gzip members allow an indexed read to seek without
// decompressing the whole child. A JSONL line may cross any boundary.
const archiveMemberSize = 1 << 20

func encodeArchive(ctx context.Context, out io.Writer, path string, rate float64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	src := newTranscriptReader(ctx, f, rate)
	z := gzip.NewWriter(out)
	for {
		n, err := io.Copy(z, io.LimitReader(src, archiveMemberSize))
		if err != nil {
			return err
		}
		if err = z.Close(); err != nil {
			return err
		}
		if n < archiveMemberSize {
			return nil
		}
		z.Reset(out)
	}
}

// Pace decoded bytes on every pass (including verification). The budget is
// per pass, not a delay while holding the store or writer lock.
type transcriptReader struct {
	ctx   context.Context
	r     io.Reader
	rate  float64
	start time.Time
	bytes int64
}

func newTranscriptReader(ctx context.Context, src io.Reader, rate float64) *transcriptReader {
	return &transcriptReader{ctx: ctx, r: src, rate: rate, start: time.Now()}
}

func (r *transcriptReader) Read(p []byte) (int, error) {
	if err := context.Cause(r.ctx); err != nil {
		return 0, err
	}
	n, err := r.r.Read(p)
	if n > 0 && r.rate > 0 {
		r.bytes += int64(n)
		due := time.Duration(float64(r.bytes) * float64(time.Second) / (r.rate * (1 << 20)))
		if delay := due - time.Since(r.start); delay > 0 {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-r.ctx.Done():
				return 0, context.Cause(r.ctx)
			case <-timer.C:
			}
		}
	}
	return n, err
}
