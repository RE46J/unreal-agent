package localfile

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
)

const recordIndexSuffix = ".record-index"
const recordIndexVersion = 1

// FileSize includes a possible partial last line. Index.Size never does.
// As in appendCursor, the same inode may grow, including in the archive
// after a continuation. Forks and new Sessions are published by rename.
type savedRecordIndex struct {
	Version            int
	ID                 session.ID
	Device, Inode      uint64
	FileSize, Modified int64
	Index              recordQueryIndex
	Members            []gzipPoint
}

// Decode the validation head only to extend the index. In particular an
// unchanged archive need not rebuild the sets of all turn and receipt IDs.
type recordIndexHead struct {
	Latest                  session.TurnID
	Turns, Owned, Responded map[session.TurnID]struct{}
	Calls                   []checkpointToolCall
}

func (c *savedRecordIndex) matches(id session.ID, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if isGzip(info) {
		if c.FileSize != info.Size() || !validMembers(c.Members, c.FileSize) {
			return false
		}
	} else if len(c.Members) != 0 || c.Index.Size > c.FileSize {
		return false
	}
	return ok && c.Version == recordIndexVersion && c.ID == id &&
		c.Device == uint64(st.Dev) && c.Inode == uint64(st.Ino) &&
		c.Index.Size > 0 && c.FileSize <= info.Size() &&
		(c.FileSize < info.Size() || c.Modified == info.ModTime().UnixNano())
}

func readRecordIndex(path string, id session.ID, info os.FileInfo) (*savedRecordIndex, *gob.Decoder) {
	data, err := os.ReadFile(recordBase(path) + recordIndexSuffix)
	if err != nil || len(data) <= sha256.Size {
		return nil, nil
	}
	body := data[:len(data)-sha256.Size]
	sum := sha256.Sum256(body)
	if !bytes.Equal(sum[:], data[len(body):]) {
		return nil, nil
	}
	d := gob.NewDecoder(bytes.NewReader(body))
	var c savedRecordIndex
	if d.Decode(&c) != nil || !c.matches(id, info) || !c.Index.valid() {
		return nil, nil
	}
	return &c, d
}

func (idx *recordQueryIndex) valid() bool {
	count := sessionstore.Sequence(len(idx.Items))
	if idx.Inherited > count {
		return false
	}
	inside := func(span recordQuerySpan) bool {
		return span.Offset > 0 && span.Size > 0 && span.Offset <= idx.Size-span.Size
	}
	var end int64
	for _, item := range idx.Items {
		if !inside(item.Span) || item.Span.Offset < end || item.At.IsZero() {
			return false
		}
		end = item.Span.Offset + item.Span.Size
	}
	for _, seq := range idx.Configurations {
		if seq == 0 || seq > count || !idx.Items[seq-1].CheckAccess {
			return false
		}
	}
	for _, op := range idx.Operations {
		if op.ID == "" || op.Intent > count || op.Intent == 0 && !inside(op.Span) {
			return false
		}
	}
	var previous int64
	for _, c := range idx.Checkpoints {
		if c.Position < 0 || c.Position >= len(idx.Operations) || !inside(c.Span) || c.Span.Offset <= previous {
			return false
		}
		previous = c.Span.Offset
		end = max(end, c.Span.Offset+c.Span.Size)
	}
	return end == 0 || end == idx.Size
}

func (c *savedRecordIndex) history(d *gob.Decoder) (historyHead, bool) {
	var h recordIndexHead
	if d.Decode(&h) != nil || h.Turns == nil || h.Owned == nil || h.Responded == nil {
		return historyHead{}, false
	}
	head := historyHead{itemSequence: sessionstore.Sequence(len(c.Index.Items)), latestTurnID: h.Latest,
		turns: h.Turns, ownedTurns: h.Owned, respondedTurns: h.Responded, toolCallStatuses: make(map[toolCallStatusKey]struct{}, len(h.Calls))}
	for _, call := range h.Calls {
		head.toolCallStatuses[toolCallStatusKey{turnID: call.TurnID, callID: call.CallID}] = struct{}{}
	}
	return head, true
}

func (v *RecordQueryView) saveIndex(info os.FileInfo, head historyHead) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	c := savedRecordIndex{
		Version: recordIndexVersion, ID: v.ID, Device: uint64(st.Dev), Inode: uint64(st.Ino),
		FileSize: info.Size(), Modified: info.ModTime().UnixNano(), Index: v.index,
	}
	if z, ok := v.file.(*gzipRecord); ok {
		c.Members = z.members
	}
	h := recordIndexHead{Latest: head.latestTurnID, Turns: head.turns, Owned: head.ownedTurns, Responded: head.respondedTurns}
	for call := range head.toolCallStatuses {
		h.Calls = append(h.Calls, checkpointToolCall{TurnID: call.turnID, CallID: call.callID})
	}
	var buf bytes.Buffer
	e := gob.NewEncoder(&buf)
	if e.Encode(c) != nil || e.Encode(h) != nil {
		return
	}
	sum := sha256.Sum256(buf.Bytes())
	buf.Write(sum[:])
	// A late reader may race a rename or a longer-prefix publisher. Never
	// require a sidecar for a successful read or participate in writer locking.
	if current, err := os.Stat(v.file.Name()); err == nil && os.SameFile(info, current) {
		_ = writeDerivedFile(recordBase(v.file.Name())+recordIndexSuffix, ".record-index-*.tmp", buf.Bytes())
	}
}

// RecordParentHint looks up a route, never permission. A live child may not
// yet have an archive entry. Use its indexed configuration when available;
// do not open or index an unverified target just to discover its parent.
func (s *Store) RecordParentHint(id session.ID) session.ID {
	if e, err := s.ArchiveIndex(id); err == nil && identity.ChildID(e.ParentID, e.OperationID) == id {
		return e.ParentID
	}
	if validateSessionID(id) != nil {
		return ""
	}
	path := s.sessionPath(id)
	if info, err := os.Stat(path); err == nil {
		if c, _ := readRecordIndex(path, id, info); c != nil && c.FileSize == info.Size() {
			return c.Index.ConfigParent
		}
	}
	return ""
}

// SelectRecordQuery returns the ordered start handles even when no evidence
// in this Session is wanted. A nil view means only the lineage was needed or
// the query could not match. The caller closes any non-nil view.
func (s *Store) SelectRecordQuery(ctx context.Context, id session.ID, visit bool, q record.Query, handle operation.ID) (*RecordQueryView, []operation.ID, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, nil, err
	}
	var cache *savedRecordIndex
	var decoder *gob.Decoder
	// Stat for pruning only. On a miss (including a concurrent archive
	// rename), resolve again through OpenRecord and check the pinned inode.
	if path, info, err := s.statRecordPath(id); err == nil {
		cache, decoder = readRecordIndex(path, id, info)
		if cache != nil && info.Size() == cache.FileSize && (!visit || !cache.Index.matches(q, handle)) {
			return nil, cache.Index.starts(), context.Cause(ctx)
		}
	}
	f, err := s.OpenRecord(id)
	if err != nil {
		return nil, nil, err
	}
	v := &RecordQueryView{ID: id, file: f}
	info, err := f.Stat()
	if err == nil {
		err = v.loadIndex(ctx, info, cache, decoder)
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	starts := v.index.starts()
	if !visit || !v.index.matches(q, handle) {
		f.Close()
		return nil, starts, nil
	}
	return v, starts, nil
}

func (v *RecordQueryView) loadIndex(ctx context.Context, info os.FileInfo, cache *savedRecordIndex, decoder *gob.Decoder) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	var cursor appendCursor
	var head historyHead
	if cache != nil && cache.matches(v.ID, info) {
		if cache.FileSize == info.Size() {
			v.index = cache.Index
			if z, ok := v.file.(*gzipRecord); ok {
				z.members = cache.Members
			}
		} else if saved, ok := cache.history(decoder); ok {
			v.index, head = cache.Index, saved
			cursor = appendCursor{file: info, offset: v.index.Size}
		}
	}
	v.positions = make(map[operation.ID]int, len(v.index.Operations))
	for i, op := range v.index.Operations {
		v.positions[op.ID] = i
	}
	if cursor.offset == 0 && v.index.Size != 0 {
		return nil // unchanged
	}
	if cursor.offset == 0 {
		head = newHistoryHead()
	}
	prefix, err := readCommittedFile(ctx, v.ID, v.file, info, cursor, nil,
		func(_ session.Session, log io.Reader) error {
			var err error
			v.index.Inherited, err = analysisForkBoundary(ctx, log)
			return err
		}, func(line []byte, offset int64) error {
			if err := v.indexRecord(&head, line, offset); err != nil {
				return fmt.Errorf("Session %q record at byte %d: %w", v.ID, offset, err)
			}
			return nil
		}, nil)
	if err != nil {
		return err
	}
	v.index.Size = prefix.offset
	v.saveIndex(info, head)
	return context.Cause(ctx)
}
