package localfile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// Each reader of an archived record keeps its own summary beside the record,
// with its own layout and version. Like the analysis summary, a summary is
// derived data: removing it only makes the next reader read the record again.
const (
	archivedSpendSuffix        = ".spend.json"
	archivedSubscriptionSuffix = ".subscription.json"
)

func (s *Store) archivedSummaryPath(e ArchiveEntry, suffix string) string {
	return filepath.Join(s.archiveChildDirectory(e), string(e.ChildID)+suffix)
}

// Equal reports whether a and b identify the same archived record.
func (a ArchivedAnalysisEnd) Equal(b ArchivedAnalysisEnd) bool {
	return a.Gzip == b.Gzip && a.Size == b.Size && a.ModTime.Equal(b.ModTime)
}

func (s *Store) readArchivedSummary(e ArchiveEntry, suffix string) ([]byte, error) {
	if ok, err := s.archivedOnly(e); err != nil {
		return nil, err
	} else if !ok {
		return nil, fs.ErrNotExist
	}
	return os.ReadFile(s.archivedSummaryPath(e, suffix))
}

// writeArchivedSummary replaces a summary beside an archived record. A torn
// or stale summary is rebuilt from the record, so the file is renamed into
// place without being synced.
func (s *Store) writeArchivedSummary(e ArchiveEntry, suffix, temporary string, data []byte) (err error) {
	if ok, err := s.archivedOnly(e); err != nil {
		return err
	} else if !ok {
		return fs.ErrNotExist
	}
	return writeDerivedFile(s.archivedSummaryPath(e, suffix), temporary, data)
}

func writeDerivedFile(path, temporary string, data []byte) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), temporary)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(f.Name()))
		}
	}()
	if _, err = f.Write(data); err != nil {
		return errors.Join(err, f.Close())
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// archivedRecord stats, without opening it, the archived record of a
// published index if the record still has the identity end.
func (s *Store) archivedRecord(e ArchiveEntry, end ArchivedAnalysisEnd) (string, os.FileInfo, bool, error) {
	if ok, err := s.archivedOnly(e); !ok || err != nil {
		return "", nil, false, err
	}
	base := s.archivedRecordPath(e)
	path, info, err := statArchive(base)
	if errors.Is(err, fs.ErrNotExist) {
		// Derived summaries remain usable while the verified transcript is offline.
		// Pin the small local manifest, never interpret it as transcript bytes.
		if ref, x := readCold(base, e.ChildID); x == nil && ref.Parent == e.ParentID && !ref.Verified.IsZero() && ref.End.Equal(end) {
			marker, x := os.Stat(base + ".cold.json")
			if x == nil {
				return base, marker, true, nil
			}
		}
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, err
	}
	if !info.Mode().IsRegular() || !archiveIdentity(info).Equal(end) {
		return "", nil, false, nil
	}
	return path, info, true, nil
}

// archivedEnd returns the identity of the archived record of a published
// index if read, the record a reader has read through its end, is that file
// unchanged. The reader may have read it at its live path before the move.
func (s *Store) archivedEnd(e ArchiveEntry, read os.FileInfo) (ArchivedAnalysisEnd, bool, error) {
	if ok, err := s.archivedOnly(e); !ok || err != nil {
		return ArchivedAnalysisEnd{}, false, err
	}
	_, info, err := statArchive(s.archivedRecordPath(e))
	if errors.Is(err, fs.ErrNotExist) {
		return ArchivedAnalysisEnd{}, false, nil
	}
	if err != nil {
		return ArchivedAnalysisEnd{}, false, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(read, info) || read.Size() != info.Size() || !read.ModTime().Equal(info.ModTime()) {
		return ArchivedAnalysisEnd{}, false, nil
	}
	return archiveIdentity(info), true, nil
}

// ReadArchivedSpend returns the spend summary kept beside an archived record.
// It does not open the record.
func (s *Store) ReadArchivedSpend(e ArchiveEntry) ([]byte, error) {
	return s.readArchivedSummary(e, archivedSpendSuffix)
}

// WriteArchivedSpend replaces the spend summary beside an archived record.
func (s *Store) WriteArchivedSpend(e ArchiveEntry, data []byte) error {
	return s.writeArchivedSummary(e, archivedSpendSuffix, ".spend-*.tmp", data)
}

// ArchivedUsageEnd returns the identity of the archived record that c has
// read through its end, with no malformed or incomplete record. It reports
// false if c stopped before the end, read another file, or the record is live.
func (s *Store) ArchivedUsageEnd(e ArchiveEntry, c UsageCursor) (ArchivedAnalysisEnd, bool, error) {
	if c.checked == nil || c.checkedErr != nil || !c.complete() || !sameRecordFile(c.file, c.checked) {
		return ArchivedAnalysisEnd{}, false, nil
	}
	return s.archivedEnd(e, c.checked)
}

// ResumeArchivedUsage returns a cursor sealed at the end of an archived
// record that still has the identity end, without opening the record. The
// next ReadUsage only stats an unchanged record; if the record differs, it
// resets the projection and reads the record again from its header.
func (s *Store) ResumeArchivedUsage(e ArchiveEntry, end ArchivedAnalysisEnd) (UsageCursor, bool, error) {
	_, info, ok, err := s.archivedRecord(e, end)
	if !ok || err != nil {
		return UsageCursor{}, false, err
	}
	return UsageCursor{checked: info, inArchive: true}, true, nil
}

// ReadArchivedSubscription returns the subscription summary kept beside an
// archived record. It does not open the record.
func (s *Store) ReadArchivedSubscription(e ArchiveEntry) ([]byte, error) {
	return s.readArchivedSummary(e, archivedSubscriptionSuffix)
}

// WriteArchivedSubscription replaces the subscription summary beside an
// archived record.
func (s *Store) WriteArchivedSubscription(e ArchiveEntry, data []byte) error {
	return s.writeArchivedSummary(e, archivedSubscriptionSuffix, ".subscription-*.tmp", data)
}

// ArchivedSubscriptionEnd is ArchivedUsageEnd for a subscription cursor.
func (s *Store) ArchivedSubscriptionEnd(e ArchiveEntry, c *SubscriptionCursor) (ArchivedAnalysisEnd, bool, error) {
	if c.checked == nil || c.readErr != nil || !c.log.complete() || !sameRecordFile(c.log.file, c.checked) {
		return ArchivedAnalysisEnd{}, false, nil
	}
	return s.archivedEnd(e, c.checked)
}

// ResumeArchivedSubscription seals c at the end of an archived record that
// still has the identity end, without opening the record. The next
// ReadSubscription only stats an unchanged record; if the record differs, it
// resets the projection and reads the record again from its header.
func (s *Store) ResumeArchivedSubscription(e ArchiveEntry, c *SubscriptionCursor, end ArchivedAnalysisEnd) (bool, error) {
	_, info, ok, err := s.archivedRecord(e, end)
	if !ok || err != nil {
		return false, err
	}
	*c = SubscriptionCursor{checked: info, inArchive: true}
	return true, nil
}
