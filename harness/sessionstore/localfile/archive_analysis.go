package localfile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// ArchivedAnalysisEnd identifies a whole archived record without opening it.
// An archived record is never appended to or moved again, so its size (the
// end of its last committed record) and modification time identify the
// prefix that a derived analysis summary was built from.
type ArchivedAnalysisEnd struct {
	Size    int64
	ModTime time.Time
}

// The analysis summary is derived data beside the archived record. Removing
// it only makes the next analysis read the record again.
const archivedAnalysisSuffix = ".analysis.json"

func (s *Store) archivedRecordPath(e ArchiveEntry) string {
	return filepath.Join(s.archiveChildDirectory(e), sessionFilename(e.ChildID))
}

func (s *Store) archivedAnalysisPath(e ArchiveEntry) string {
	return filepath.Join(s.archiveChildDirectory(e), string(e.ChildID)+archivedAnalysisSuffix)
}

// archivedOnly reports whether e is a published index of a record that is no
// longer at its live path. Summaries are kept only for such records.
func (s *Store) archivedOnly(e ArchiveEntry) (bool, error) {
	if e.Pending || validateSessionID(e.ChildID) != nil || validateSessionID(e.ParentID) != nil {
		return false, nil
	}
	if _, err := os.Stat(s.sessionPath(e.ChildID)); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return true, nil
}

// ReadArchivedAnalysis returns the analysis summary kept beside an archived
// record. It does not open the record.
func (s *Store) ReadArchivedAnalysis(e ArchiveEntry) ([]byte, error) {
	if ok, err := s.archivedOnly(e); err != nil {
		return nil, err
	} else if !ok {
		return nil, fs.ErrNotExist
	}
	return os.ReadFile(s.archivedAnalysisPath(e))
}

// WriteArchivedAnalysis replaces the analysis summary beside an archived
// record. A torn or stale summary is rebuilt from the record, so the file is
// renamed into place without being synced.
func (s *Store) WriteArchivedAnalysis(e ArchiveEntry, data []byte) (err error) {
	if ok, err := s.archivedOnly(e); err != nil {
		return err
	} else if !ok {
		return fs.ErrNotExist
	}
	f, err := os.CreateTemp(s.archiveChildDirectory(e), ".analysis-*.tmp")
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
	return os.Rename(f.Name(), s.archivedAnalysisPath(e))
}

// ArchivedAnalysisEnd returns the identity of the archived record that c has
// read through its end. It reports false if c stopped before the end, read
// another file, or the record is live.
func (s *Store) ArchivedAnalysisEnd(e ArchiveEntry, c *AnalysisCursor) (ArchivedAnalysisEnd, bool, error) {
	if ok, err := s.archivedOnly(e); !ok || err != nil {
		return ArchivedAnalysisEnd{}, false, err
	}
	path := s.archivedRecordPath(e)
	if c.id != e.ChildID || c.sealed || c.log.file == nil || c.log.archived != path {
		return ArchivedAnalysisEnd{}, false, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return ArchivedAnalysisEnd{}, false, err
	}
	if !c.log.matches(info) || info.Size() != c.log.offset {
		return ArchivedAnalysisEnd{}, false, nil
	}
	return ArchivedAnalysisEnd{Size: info.Size(), ModTime: info.ModTime()}, true, nil
}

// ResumeArchivedAnalysis places c at the end of an archived record that still
// has the identity end, without opening the record, and keeps facts as the
// prefix's context facts. If the record differs later, the next ReadAnalysis
// reads it again from its header instead of continuing from c.
func (s *Store) ResumeArchivedAnalysis(e ArchiveEntry, c *AnalysisCursor, end ArchivedAnalysisEnd, facts sessionstore.ContextFacts) (bool, error) {
	if ok, err := s.archivedOnly(e); !ok || err != nil {
		return false, err
	}
	path := s.archivedRecordPath(e)
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() != end.Size || !info.ModTime().Equal(end.ModTime) {
		return false, nil
	}
	*c = AnalysisCursor{id: e.ChildID, log: appendCursor{file: info, offset: info.Size(), archived: path}, facts: facts, sealed: true}
	return true, nil
}
