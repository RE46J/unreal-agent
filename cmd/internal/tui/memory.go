package tui

import (
	"sort"
	"sync"
	"time"
	"unsafe"

	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// MemorySnapshot reports only numeric gauges sampled at the normal projection,
// rendering and decoder update points. The domains can be at different
// revisions (e.g. while a more recent root update is waiting to be drawn).
type MemorySnapshot struct {
	Root    RootMemorySnapshot            `json:"root"`
	Viewer  viewer.MemorySnapshot         `json:"viewer"`
	Render  RenderMemorySnapshot          `json:"render"`
	Decoder gateway.DecoderMemorySnapshot `json:"decoder"`
	// Longest individual diagnostic lock acquisition for this snapshot,
	// excluding wait. The root/render lock, viewer lock and decoder lock are
	// acquired independently and never enclose work on the underlying data.
	LongestLockNS int64 `json:"longest_lock_ns"`
}

type RootMemorySnapshot struct {
	ReadEntries int `json:"read_entry_count"`
	Operations  int `json:"operation_count"`
	// Shallow capacity of the root model's Entry and Operation slices, not
	// the frame's copies, entry/receipt referents or Operation raw state.
	SliceCapacityBytes int64 `json:"slice_capacity_bytes"`
}

type RenderMemorySnapshot struct {
	VisibleEntries          int `json:"visible_entry_count"`
	VisibleConversationRows int `json:"visible_conversation_row_count"`
	TranscriptEntries       int `json:"transcript_entry_count"`
	ViewerRows              int `json:"viewer_row_count"`
	ViewerTranscriptItems   int `json:"viewer_transcript_item_count"`
	BodyEntries             int `json:"body_entry_count"`
	ChipEntries             int `json:"chip_entry_count"`
	CardEntries             int `json:"card_entry_count"`
	ConversationRows        int `json:"conversation_row_count"`
	FrameRows               int `json:"frame_row_count"`
	// These structural capacities exclude map allocator overhead, glyph text
	// backing and aliased referents. PaintedFrameBytes counts logical string
	// bytes (not unique backing allocations) in the last painted frame.
	BodyChipCardCapacityBytes int64 `json:"body_chip_card_capacity_bytes"`
	ConversationCapacityBytes int64 `json:"conversation_capacity_bytes"`
	FrameSliceCapacityBytes   int64 `json:"frame_slice_capacity_bytes"`
	PaintedFrameBytes         int64 `json:"painted_frame_bytes"`
}

type memoryState struct {
	mu     sync.Mutex
	root   RootMemorySnapshot
	render RenderMemorySnapshot
}

// Called with Model.mu held; readers of the diagnostic never take Model.mu.
func (m *Model) measureRoot() {
	if memory := m.memory; memory != nil {
		s := &m.state
		root := RootMemorySnapshot{ReadEntries: len(s.Entries), Operations: len(s.Operations),
			SliceCapacityBytes: int64(len(m.historySpace))*int64(unsafe.Sizeof(Entry{})) + sliceBytes(s.Entries) + sliceBytes(s.Operations)}
		memory.mu.Lock()
		memory.root = root
		memory.mu.Unlock()
	}
}

func (m *memoryState) snapshot() MemorySnapshot {
	m.mu.Lock()
	start := time.Now()
	s := MemorySnapshot{Root: m.root, Render: m.render}
	s.LongestLockNS = time.Since(start).Nanoseconds()
	m.mu.Unlock()
	return s
}

func (m *memoryState) measureRender(u UIState, f Frame, r *Renderer) {
	c := u.cache
	s := RenderMemorySnapshot{
		ViewerRows: len(u.Viewer.Rows), FrameRows: len(f.Lines), ConversationRows: len(c.conversation.rows),
		BodyEntries: len(c.entries), ChipEntries: len(c.chips), CardEntries: len(c.cardRows),
		BodyChipCardCapacityBytes: c.bodyChipCardBytes,
		ConversationCapacityBytes: sliceBytes(c.conversation.rows) + sliceBytes(c.conversation.entryRanges) + sliceBytes(c.conversation.patches),
		FrameSliceCapacityBytes:   sliceBytes(f.Lines) + sliceBytes(r.previous),
	}
	if u.Transcript != nil {
		s.TranscriptEntries = len(u.Transcript.Entries)
	}
	if u.Viewer.Transcript != nil {
		s.ViewerTranscriptItems = len(u.Viewer.Transcript.Items)
	}
	for _, line := range f.Lines {
		s.PaintedFrameBytes += int64(len(line)) // Renderer.previous shares the painted strings.
	}
	if u.analysis == nil && f.View != ViewOrchestration && f.ConversationRows > 0 {
		end := f.ConversationRows - min(max(0, u.Scroll), f.ScrollMax)
		start := max(0, end-f.ConversationHeight)
		s.VisibleConversationRows = end - start
		s.VisibleEntries = visibleEntries(c.conversation.entryRanges, start, end)
	}
	m.mu.Lock()
	m.render = s
	m.mu.Unlock()
}

func visibleEntries(ranges []scrollEntryRange, start, end int) int {
	if start >= end {
		return 0
	}
	// The last range is a noncanonical live draft when its ordinal is -1.
	if len(ranges) > 0 && ranges[len(ranges)-1].id.ordinal == -1 {
		ranges = ranges[:len(ranges)-1]
	}
	first := sort.Search(len(ranges), func(i int) bool { return ranges[i].end > start })
	last := sort.Search(len(ranges), func(i int) bool { return ranges[i].start >= end })
	return last - first
}

func sliceBytes[T any](s []T) int64 {
	var v T
	return int64(cap(s)) * int64(unsafe.Sizeof(v))
}

func bodyRowBytes(rows []bodyLine) int64 {
	n := sliceBytes(rows)
	for _, row := range rows {
		n += sliceBytes(row.text)
	}
	return n
}

func cardRowBytes(rows []line) int64 {
	n := sliceBytes(rows)
	for _, row := range rows {
		n += sliceBytes(row)
	}
	return n
}
