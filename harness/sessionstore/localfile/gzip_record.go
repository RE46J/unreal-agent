package localfile

import (
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"
	"sync"
)

// RecordFile is a pinned read-only transcript. Read and ReadAt use canonical
// byte offsets; Stat describes the physical inode for cache invalidation.
type RecordFile interface {
	io.Reader
	io.ReaderAt
	io.Closer
	Name() string
	Stat() (os.FileInfo, error)
}

func isGzip(info os.FileInfo) bool { return strings.HasSuffix(info.Name(), ".gz") }

func recordBase(path string) string { return strings.TrimSuffix(path, ".gz") }

func archiveIdentity(info os.FileInfo) ArchivedAnalysisEnd {
	return ArchivedAnalysisEnd{Size: info.Size(), ModTime: info.ModTime(), Gzip: isGzip(info)}
}

// A conversion publishes its target before removing the source. Prefer the
// plain file when both exist and recheck it across a concurrent restore.
func resolveArchive[T any](base string, lookup func(string) (T, error)) (string, T, error) {
	for _, path := range []string{base, base + ".gz", base} {
		v, err := lookup(path)
		if !errors.Is(err, fs.ErrNotExist) {
			return path, v, err
		}
	}
	var zero T
	return base, zero, fs.ErrNotExist
}

func statArchive(base string) (string, os.FileInfo, error) { return resolveArchive(base, os.Stat) }

func openArchivedRecord(base string) (RecordFile, error) {
	path, f, err := resolveArchive(base, os.Open)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// An indexed archive is distinct from a start with no executor.
			return nil, fmt.Errorf("archived record %s missing (neither JSONL nor gzip)", base)
		}
		return nil, err
	}
	if path == base {
		return f, nil
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &gzipRecord{file: f, size: info.Size()}, nil
}

// gzipPoint identifies a member header and its position in the uncompressed
// stream. Ordinary gzip has just the origin. Learn subsequent boundaries only
// after passing the preceding member's CRC and length checks.
type gzipPoint struct{ Raw, Packed int64 }

func validMembers(points []gzipPoint, size int64) bool {
	if len(points) == 0 || points[0] != (gzipPoint{}) {
		return false
	}
	for i := 1; i < len(points); i++ {
		a, b := points[i-1], points[i]
		if b.Raw < a.Raw || b.Packed <= a.Packed || b.Packed >= size {
			return false
		}
	}
	return true
}

type gzipRecord struct {
	file                 *os.File
	size                 int64
	mu                   sync.Mutex
	members              []gzipPoint
	source               *io.SectionReader
	buffered             *bufio.Reader
	decoder              *gzip.Reader
	pos, sequential, end int64
}

func (z *gzipRecord) Name() string { return z.file.Name() }

func (z *gzipRecord) Stat() (os.FileInfo, error) { return z.file.Stat() }

func (z *gzipRecord) Close() error {
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.decoder != nil {
		z.decoder.Close()
	}
	return z.file.Close()
}

func (z *gzipRecord) Read(p []byte) (int, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	n, err := z.readAt(p, z.sequential)
	z.sequential += int64(n)
	return n, err
}

func (z *gzipRecord) ReadAt(p []byte, off int64) (int, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.readAt(p, off)
}

func (z *gzipRecord) readAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative gzip offset %d", off)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(z.members) == 0 {
		z.members = []gzipPoint{{}}
	}
	i := sort.Search(len(z.members), func(i int) bool { return z.members[i].Raw > off }) - 1
	point := z.members[i]
	if z.source == nil || off < z.pos || point.Raw > z.pos {
		z.source = io.NewSectionReader(z.file, point.Packed, z.size-point.Packed)
		if z.buffered == nil {
			z.buffered = bufio.NewReader(z.source)
		} else {
			z.buffered.Reset(z.source)
		}
		z.pos = point.Raw
		if err := z.startMember(); err != nil {
			return 0, err
		}
	}
	if off > z.pos {
		// CopyN discards an error accompanying the last requested byte.
		n, err := io.Copy(io.Discard, io.LimitReader(memberStream{z}, off-z.pos))
		if err != nil {
			return 0, err
		}
		if n == 0 || z.pos != off {
			return 0, io.EOF
		}
	}
	// io.ReadFull can hide a checksum failure on the last byte of a buffer.
	var n int
	for n < len(p) {
		m, err := (memberStream{z}).Read(p[n:])
		n += m
		if err == io.EOF && n == len(p) {
			return n, nil
		}
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

func (z *gzipRecord) startMember() error {
	var err error
	if z.decoder == nil {
		z.decoder, err = gzip.NewReader(z.buffered)
	} else {
		err = z.decoder.Reset(z.buffered)
	}
	if err != nil {
		return z.failure(err)
	}
	z.decoder.Multistream(false)
	return nil
}

func (z *gzipRecord) failure(err error) error {
	z.source = nil
	// Neither a missing gzip header nor a truncated body is a clean JSONL EOF.
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("read gzip record %s at byte %d: %w", z.Name(), z.pos, err)
}

// memberStream runs with z.mu held and is separate from the public Read
// cursor. The bufio.Reader implements ReadByte, so gzip never loses the
// following member's header to read-ahead.
type memberStream struct{ z *gzipRecord }

func (s memberStream) Read(p []byte) (int, error) {
	z := s.z
	for {
		n, err := z.decoder.Read(p)
		z.pos += int64(n)
		if err == nil {
			return n, nil
		}
		if err != io.EOF {
			return n, z.failure(err)
		}
		at, _ := z.source.Seek(0, io.SeekCurrent)
		packed := z.size - (z.source.Size() - at) - int64(z.buffered.Buffered())
		if packed == z.size {
			z.end = z.pos
			return n, io.EOF
		}
		if err := z.startMember(); err != nil {
			return n, err
		}
		if z.members[len(z.members)-1].Packed < packed {
			z.members = append(z.members, gzipPoint{z.pos, packed})
		}
		if n != 0 {
			return n, nil
		}
	}
}
