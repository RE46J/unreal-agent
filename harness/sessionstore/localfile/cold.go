package localfile

import (
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/session"
	"golang.org/x/sys/unix"
)

// ColdRecord describes the exact archived representation, including gzip
// member boundaries. It never points at a caller-controlled restore path.
type ColdRecord struct {
	// An independently downloaded file cannot be the inode published by export.
	ExportDevice, ExportInode uint64
	Child                     session.ID
	Parent                    session.ID
	SHA256, RecordSHA256      string
	End                       ArchivedAnalysisEnd
	Exported                  time.Time
	Verified                  time.Time `json:",omitzero"`
}

type ColdCandidate struct {
	Child      session.ID
	Parent     session.ID
	Modified   time.Time
	LastOpened time.Time `json:",omitzero"`
	Size       int64
	State      string
	SHA256     string `json:",omitempty"`
}

var ErrCold = errors.New("session stored externally")

func readCold(base string, id session.ID) (ColdRecord, error) {
	var ref ColdRecord
	data, err := os.ReadFile(base + ".cold.json")
	if err != nil {
		return ref, err
	}
	if err = json.Unmarshal(data, &ref); err != nil {
		return ref, err
	}
	if ref.Child != id || ref.End.Size <= 0 || !validColdHash(ref.SHA256) || !validColdHash(ref.RecordSHA256) {
		return ref, fmt.Errorf("invalid cold record for %s", id)
	}
	return ref, nil
}
func validColdHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func saveCold(base string, ref ColdRecord) error {
	data, err := json.Marshal(ref)
	if err != nil {
		return err
	}
	return publishFile(filepath.Dir(base), base+".cold.json", data)
}

// NoteArchiveRead updates an advisory access marker only for a successful,
// explicit L3 read. Usage scans, searches and compaction must not keep every
// child hot. A read-only archive remains readable without the marker.
func (s *Store) NoteArchiveRead(id session.ID) {
	e, err := s.ArchiveIndex(id)
	if err != nil || e.Pending {
		return
	}
	path := s.archivedRecordPath(e) + ".last-read"
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return
	}
	defer unix.Close(fd)
	_ = unix.Futimes(fd, nil)
}

// Walk only the published child location index. Selection by age is advisory;
// the writer and source are checked again when actually exporting or releasing.
func (s *Store) ColdCandidates(ctx context.Context, before time.Time, parent session.ID, emit func(ColdCandidate) error) error {
	entries, err := os.ReadDir(filepath.Join(s.archiveDirectory(), "index"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, f := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name, ok := strings.CutSuffix(f.Name(), ".json")
		if !ok || !f.Type().IsRegular() {
			continue
		}
		e, err := s.ArchiveIndex(session.ID(name))
		if err != nil {
			return err
		}
		if parent != "" && parent != e.ParentID {
			continue
		}
		ok, err = s.archivedOnly(e)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		base := s.archivedRecordPath(e)
		c := ColdCandidate{Child: e.ChildID, Parent: e.ParentID, State: "local"}
		ref, refErr := readCold(base, e.ChildID)
		if refErr != nil && !errors.Is(refErr, fs.ErrNotExist) {
			return refErr
		}
		_, info, err := statArchive(base)
		if err == nil {
			c.Modified, c.Size = info.ModTime(), info.Size()
			if refErr == nil && archiveIdentity(info).Equal(ref.End) {
				c.State, c.SHA256 = "exported", ref.SHA256
				if !ref.Verified.IsZero() {
					c.State = "verified-local"
				}
			}
		} else if errors.Is(err, fs.ErrNotExist) && refErr == nil && !ref.Verified.IsZero() {
			c.Modified, c.Size, c.SHA256, c.State = ref.End.ModTime, ref.End.Size, ref.SHA256, "external"
		} else {
			return fmt.Errorf("archive %s: %w", e.ChildID, err)
		}
		if marker, err := os.Lstat(base + ".last-read"); err == nil && marker.Mode().IsRegular() {
			c.LastOpened = marker.ModTime()
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if !before.IsZero() && (!c.LastOpened.Before(before) || !c.Modified.Before(before) || !e.EndedAt.Before(before) || !e.ArchivedAt.Before(before)) {
			continue
		}
		if err = emit(c); err != nil {
			return err
		}
	}
	return nil
}

// Serialize with archive conversions, then acquire only this child's writer
// lease. No store-wide lock spans compression, verification or transfer.
func (s *Store) coldLock(ctx context.Context, id session.ID) (ArchiveEntry, string, func(), error) {
	if err := ctx.Err(); err != nil {
		return ArchiveEntry{}, "", nil, err
	}
	e, err := s.ArchiveIndex(id)
	if err != nil {
		return e, "", nil, err
	}
	if ok, err := s.archivedOnly(e); err != nil || !ok {
		return e, "", nil, errors.Join(ErrWriterOwned, err)
	}
	base := s.archivedRecordPath(e)
	dir, err := os.Open(filepath.Dir(base))
	if err != nil {
		return e, "", nil, err
	}
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		dir.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			err = ErrWriterOwned
		}
		return e, "", nil, err
	}
	lease, err := s.AcquireWriter(id)
	if err != nil {
		dir.Close()
		return e, "", nil, err
	}
	return e, base, func() { lease.Close(); dir.Close() }, nil
}

// A crashed conversion can leave two copies. Let the converter settle them
// before binding a digest or retiring either source.
func coldSource(base, key string) (*os.File, os.FileInfo, error) {
	path, info, err := statArchive(base)
	if err != nil {
		return nil, nil, err
	}
	if path == base {
		if err = checkArchivePath(base+".gz", nil); err != nil {
			return nil, nil, err
		}
	}
	f, err := coldFile(path)
	if err != nil {
		return nil, nil, err
	}
	actual, err := f.Stat()
	if err != nil || !sameRecordFile(info, actual) {
		f.Close()
		return nil, nil, errors.Join(ErrWriterOwned, err)
	}
	keyInfo, err := os.Stat(key)
	if err != nil || os.SameFile(actual, keyInfo) {
		f.Close()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, errors.New("archive key must be separate from the archived record")
	}
	return f, actual, nil
}

func (s *Store) ExportCold(ctx context.Context, id session.ID, storage, key string) (ColdRecord, error) {
	var ref ColdRecord
	e, base, unlock, err := s.coldLock(ctx, id)
	if err != nil {
		return ref, err
	}
	defer unlock()
	f, info, err := coldSource(base, key)
	if err != nil {
		return ref, err
	}
	defer f.Close()
	ref = ColdRecord{Child: id, Parent: e.ParentID, End: archiveIdentity(info), Exported: time.Now().UTC()}
	if ref.RecordSHA256, err = coldHash(ctx, f); err != nil {
		return ref, err
	}
	if ref.SHA256, err = sealCold(ctx, f, storage, key); err != nil {
		return ref, err
	}
	bundle := filepath.Join(storage, ref.SHA256+".zip")
	var st unix.Stat_t
	if err = unix.Lstat(bundle, &st); err != nil {
		return ref, err
	}
	ref.ExportDevice, ref.ExportInode = uint64(st.Dev), uint64(st.Ino)
	if err = verifyCold(ctx, bundle, key, ref, io.Discard); err != nil {
		return ref, err
	}
	if err = checkArchivePath(f.Name(), info); err != nil {
		return ref, err
	}
	return ref, saveCold(base, ref)
}

// ReleaseCold accepts the independent readback itself. A local copy receipt
// is not evidence of cloud storage. Neither a ZIP nor a key is ever removed.
func (s *Store) ReleaseCold(ctx context.Context, id session.ID, returned, key string, confirmed bool) error {
	if !confirmed {
		return errors.New("confirm the origin of an independent cloud download with --cloud-verified")
	}
	e, base, unlock, err := s.coldLock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	ref, err := readCold(base, id)
	if err != nil {
		return err
	}
	if ref.Parent != e.ParentID {
		return errors.New("cold record parent mismatch")
	}
	f, info, err := coldSource(base, key)
	if err != nil {
		return err
	}
	defer f.Close()
	if !ref.End.Equal(archiveIdentity(info)) {
		return fmt.Errorf("%s changed since export", id)
	}
	var st unix.Stat_t
	if err = unix.Lstat(returned, &st); err != nil {
		return err
	}
	if ref.ExportDevice == uint64(st.Dev) && ref.ExportInode == uint64(st.Ino) {
		return errors.New("the staging file is not an independent cloud download")
	}
	if err = verifyCold(ctx, returned, key, ref, io.Discard); err != nil {
		return err
	}
	digest, err := coldHash(ctx, f)
	if err != nil {
		return err
	}
	if digest != ref.RecordSHA256 {
		return errors.New("record changed since export")
	}
	if err = checkArchivePath(f.Name(), info); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	ref.Verified = time.Now().UTC()
	if err = saveCold(base, ref); err != nil {
		return err
	}
	s.ReleaseWriteHead(id)
	return retireArchiveCopy(f.Name())
}

// A continuation can only append after restoration to the original directory.
// Publish without replacement. A failed restore leaves the reference intact.
func (s *Store) RecallCold(ctx context.Context, id session.ID, from, key string) error {
	e, base, unlock, err := s.coldLock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	ref, err := readCold(base, id)
	if err != nil {
		return err
	}
	if ref.Parent != e.ParentID || ref.Verified.IsZero() {
		return errors.New("no released archive for this child")
	}
	if _, _, err = statArchive(base); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			return fs.ErrExist
		}
		return err
	}
	if info, err := os.Stat(from); err == nil && info.IsDir() {
		from = filepath.Join(from, ref.SHA256+".zip")
	}
	path := base
	if ref.End.Gzip {
		path += ".gz"
	}
	tmp, err := os.CreateTemp(filepath.Dir(base), ".cold-recall-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err = verifyCold(ctx, from, key, ref, tmp); err != nil {
		return err
	}
	if err = os.Chtimes(tmp.Name(), ref.End.ModTime, ref.End.ModTime); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	digest, err := coldHash(ctx, tmp)
	if err != nil {
		return err
	}
	if digest != ref.RecordSHA256 {
		return errors.New("restored record SHA-256 mismatch")
	}
	if err = os.Link(tmp.Name(), path); err != nil {
		return err
	}
	s.ReleaseWriteHead(id)
	s.NoteArchiveRead(id)
	return syncDirectory(filepath.Dir(base))
}
