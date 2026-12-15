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
// An archived record stays in place but a continuation can append to it.
// Size and modification time identify the prefix a derived summary
// (analysis, spend or subscription) was built from.
type ArchivedAnalysisEnd struct {
	Size    int64
	ModTime time.Time
	Gzip    bool `json:",omitzero"`
}

// The analysis summary is derived data beside the archived record. Removing
// it only makes the next analysis read the record again.
const archivedAnalysisSuffix = ".analysis.json"

func (s *Store) archivedRecordPath(e ArchiveEntry) string {
	return filepath.Join(s.archiveChildDirectory(e), sessionFilename(e.ChildID))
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
	return s.readArchivedSummary(e, archivedAnalysisSuffix)
}

// WriteArchivedAnalysis replaces the analysis summary beside an archived
// record. A torn or stale summary is rebuilt from the record, so the file is
// renamed into place without being synced.
func (s *Store) WriteArchivedAnalysis(e ArchiveEntry, data []byte) error {
	return s.writeArchivedSummary(e, archivedAnalysisSuffix, ".analysis-*.tmp", data)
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
	_, info, err := statArchive(path)
	if err != nil {
		return ArchivedAnalysisEnd{}, false, err
	}
	if !c.log.complete() || !sameRecordFile(c.log.file, info) {
		return ArchivedAnalysisEnd{}, false, nil
	}
	return archiveIdentity(info), true, nil
}

// ResumeArchivedAnalysis places c at the end of an archived record that still
// has the identity end, without opening the record, and keeps facts as the
// prefix's context facts. If the record differs later, the next ReadAnalysis
// reads it again from its header instead of continuing from c.
func (s *Store) ResumeArchivedAnalysis(e ArchiveEntry, c *AnalysisCursor, end ArchivedAnalysisEnd, facts sessionstore.ContextFacts) (bool, error) {
	path, info, ok, err := s.archivedRecord(e, end)
	if !ok || err != nil {
		return false, err
	}
	*c = AnalysisCursor{id: e.ChildID, log: appendCursor{file: info, offset: info.Size(), archived: recordBase(path)}, facts: facts, sealed: true}
	return true, nil
}
