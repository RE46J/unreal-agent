package analysis

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// TreeReader owns one append-only analysis projection per selected root. All
// terminals attached to the same serving Host reuse that root's cursors.
type TreeReader struct {
	directory string
	mu        sync.Mutex
	roots     map[session.ID]*rootProjection
	metrics   *host.AnalysisMemoryMetrics
	sheet     *screenSnapshot // last observation only, protected by mu
}

type rootProjection struct {
	mu    sync.Mutex
	nodes map[session.ID]*storedTreeNode
}

type storedTreeNode struct {
	projection *TreeNode
	cursor     localfile.AnalysisCursor
	starts     subagent.ChildStarts
	parent     session.ID
	start      operation.ID
	proved     bool
	bytes      int64
	// The archive location is stable. Its end changes after a continuation.
	archive *localfile.ArchiveEntry
	// edges replaces starts while the projection is frozen.
	edges *summaryEdges
	// summarized is set once the summary beside the archived record matched
	// it or was written. Reading any new bytes of the record clears it.
	summarized bool
}

// summaryEdges are a frozen node's own child starts, as the tree reads them.
type summaryEdges struct {
	starts                []subagent.ChildStart
	partial, validLineage bool
}

func (n *storedTreeNode) childStarts() []subagent.ChildStart {
	if e := n.edges; e != nil {
		return e.starts
	}
	return n.starts.Ordered()
}

func (n *storedTreeNode) startsPartial() bool {
	if e := n.edges; e != nil {
		return e.partial
	}
	return n.starts.Partial()
}

func (n *storedTreeNode) validLineage() bool {
	if e := n.edges; e != nil {
		return e.validLineage
	}
	return n.starts.ValidLineage()
}

func NewTreeReader(directory string) *TreeReader {
	return &TreeReader{directory: directory, roots: make(map[session.ID]*rootProjection)}
}

// NewHostTreeReader reports this serving reader's retained projections to its
// Host. Standalone analysis readers do not contribute to Host accounting.
func NewHostTreeReader(directory string, owner *host.Host) *TreeReader {
	r := NewTreeReader(directory)
	if owner != nil {
		r.metrics = owner.AnalysisMemoryMetrics()
	}
	return r
}

func (r *TreeReader) root(id session.ID) *rootProjection {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := r.roots[id]
	if result == nil {
		result = &rootProjection{nodes: make(map[session.ID]*storedTreeNode)}
		r.roots[id] = result
		if r.metrics != nil {
			r.metrics.AddRoot(rootMemoryBytes)
		}
	}
	return result
}

func (n *storedTreeNode) apply(id session.ID, item sessionstore.Item, offset int64) {
	n.projection.ApplyAt(item, offset)
	switch value := item.Data.(type) {
	case sessionstore.Fork:
		n.parent, n.start = "", ""
	case sessionstore.HostRecord:
		if value.Kind == "configuration" {
			var config subagent.ChildConfig
			if json.Unmarshal(value.Configuration, &config) == nil && config.Validate() == nil && config.ChildID == id {
				n.parent, n.start = config.ParentID, config.OperationID
			}
		}
	}
}

type treeEntry struct {
	id           session.ID
	observation  NodeObservation
	path         []session.ID
	validParent  bool
	previousOnly bool
	node         *storedTreeNode
	read         bool // the log is read in this pass
	readErr      error
	// thawParent is the parent's metrics when a child never read before may
	// be projected from its archived summary instead.
	thawParent *sessionMetrics
	thawed     bool
}

// load advances one entry's log, or projects an archived child from the
// summary beside its record without opening the record.
func (e *treeEntry) load(ctx context.Context, store *localfile.Store) {
	if !e.read {
		return
	}
	if e.thawParent != nil && e.node.thaw(store, e.id, e.observation, e.thawParent) {
		e.thawed = true
		return
	}
	e.readErr = e.node.read(ctx, store, e.id)
}

// readWave advances the logs of the entries to read, in queue order and at
// most GOMAXPROCS at a time. Each read changes only its own node.
func readWave(ctx context.Context, store *localfile.Store, wave []treeEntry) {
	if len(wave) == 1 {
		wave[0].load(ctx, store)
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), len(wave)) {
		wg.Go(func() {
			for {
				j := next.Add(1) - 1
				if j >= int64(len(wave)) {
					return
				}
				wave[j].load(ctx, store)
			}
		})
	}
	wg.Wait()
}

func (n *storedTreeNode) read(ctx context.Context, store *localfile.Store, id session.ID) error {
	return store.ReadAnalysis(ctx, id, &n.cursor, func(header session.Session) {
		n.projection.Reset(header)
		n.starts = subagent.ChildStarts{}
		n.parent, n.start, n.proved = "", "", false
		n.edges, n.summarized = nil, false
	}, func(item sessionstore.Item, offset int64) { n.apply(id, item, offset) }, func(op operation.Operation) {
		n.projection.Operation(op)
		n.starts.Apply(id, op)
	})
}

func (r *TreeReader) Read(ctx context.Context, root session.ID, now time.Time, rows []viewer.Row, progress func([]session.ID) host.ModelProgress) (TreeData, error) {
	return r.read(ctx, root, now, rows, progress, fullRead)
}

// ReadExport includes export-only payloads from the same committed prefix.
func (r *TreeReader) ReadExport(ctx context.Context, root session.ID, now time.Time, rows []viewer.Row, progress func([]session.ID) host.ModelProgress) (TreeData, error) {
	return r.read(ctx, root, now, rows, progress, exportRead)
}

type treeReadMode uint8

const (
	fullRead treeReadMode = iota
	exportRead
	screenRead
)

func (r *TreeReader) read(ctx context.Context, root session.ID, now time.Time, rows []viewer.Row, progress func([]session.ID) host.ModelProgress, mode treeReadMode) (TreeData, error) {
	store, err := localfile.OpenExisting(r.directory)
	if err != nil {
		return TreeData{}, err
	}
	cache := r.root(root)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return TreeData{}, err
	}
	queue := []treeEntry{{id: root, validParent: true}}
	seen := map[session.ID]bool{root: true}
	var nodes []*TreeNode
	var readBytes, nodeDelta, byteDelta, recordReads, summaryReads, summaryWrites int64
	if r.metrics != nil {
		defer func() {
			r.metrics.ObserveNodes(nodeDelta, byteDelta)
			r.metrics.Read(readBytes)
			r.metrics.Summaries(recordReads, summaryReads, summaryWrites)
		}()
	}
	var summarize []summaryWrite
	partial := false
	read := 0 // queue[:read] have been read
	for i := 0; i < len(queue); i++ {
		if i == read {
			// The entries queued so far are siblings and cousins; their logs
			// are independent. Read them together, then project in order.
			wave := queue[read:]
			for j := range wave {
				e := &wave[j]
				e.node = cache.nodes[e.id]
				if e.node == nil {
					e.node = &storedTreeNode{projection: NewTreeNode(e.id, read+j == 0)}
					cache.nodes[e.id] = e.node
					nodeDelta++
				}
				e.read = e.validParent && !e.previousOnly
				// A child's parent is projected in an earlier wave, so the
				// tree's derivation for the child can be checked first. Only
				// a child never read before may thaw; a frozen child whose
				// derivation changed reads its record again.
				if parent := cache.nodes[e.observation.Parent]; e.read && read+j > 0 && parent != nil {
					if e.node.cursor.ContextFacts() == nil {
						e.thawParent = parent.projection.metrics()
					} else if e.node.projection.frozen != nil && !e.node.projection.derives(e.observation, parent.projection.metrics()) {
						*e.node = storedTreeNode{projection: NewTreeNode(e.id, false), bytes: e.node.bytes}
					}
				}
			}
			readWave(ctx, store, wave)
			for j := range wave {
				e := &wave[j]
				if !e.read {
					continue
				}
				if n := e.node.cursor.LastReadBytes(); n > 0 {
					// A record that grew after it was summarized needs a new
					// summary, if it is archived.
					e.node.summarized = false
					readBytes += n
					recordReads++
				}
				if e.thawed {
					summaryReads++
				}
			}
			if ctx.Err() != nil {
				if r.metrics != nil {
					for j := range wave {
						byteDelta += wave[j].node.updateMemoryEstimate()
					}
				}
				return TreeData{}, ctx.Err()
			}
			read = len(queue)
		}
		e := queue[i]
		node := e.node
		o := e.observation
		readErr := e.readErr
		if e.read {
			if i == 0 && readErr != nil {
				if r.metrics != nil {
					byteDelta += node.updateMemoryEstimate()
				}
				return TreeData{}, readErr
			}
			o.Observed = readErr == nil && (i == 0 || node.parent == o.Parent && node.start == o.Handle)
			if !errors.Is(readErr, fs.ErrNotExist) {
				node.proved = o.Observed
			}
		}
		if !o.Observed {
			partial = true
			// A missing log makes the previously proved prefix stale, not
			// empty. Keep its known measurements/edges, marking them unobserved.
			// Never borrow data from a replacement or differently proved log.
			if !node.proved || node.parent != o.Parent || node.start != o.Handle ||
				!e.previousOnly && !errors.Is(readErr, fs.ErrNotExist) {
				n := NewTreeNode(e.id, false)
				n.Observe(o)
				nodes = append(nodes, n)
				if r.metrics != nil {
					byteDelta += node.updateMemoryEstimate()
				}
				continue
			}
			o.ArchivedEnd = node.projection.archivedEnd
		} else {
			var rework uint64
			if i > 0 {
				parent := cache.nodes[o.Parent].projection.metrics()
				rework = uint64(parent.reviews[string(o.Handle)].continuations)
				// Reuse the index until a new attempt ends. The parent may
				// have its receipt before the archive writer publishes it.
				ended := o.Status == operation.StatusCompleted || o.Status == operation.StatusCanceled || o.Status == operation.StatusFailed
				if node.archive == nil || node.archive.Pending || ended && node.archive.Rework < rework {
					if archived, err := store.ArchiveIndex(e.id); err == nil {
						node.archive = &archived
					}
				}
			}
			if a := node.archive; a != nil && a.Rework == rework && a.ParentID == o.Parent && a.OperationID == o.Handle {
				o.ArchivedEnd = a.EndedAt
				if !a.Pending && !node.summarized && node.projection.frozen == nil {
					summarize = append(summarize, summaryWrite{e.id, node})
				}
			}
			if progress != nil {
				o.LiveUsageRetryAt = progress(e.path).UsageRetryAt
			}
		}
		o.Facts = node.cursor.ContextFacts()
		node.projection.Observe(o)
		if r.metrics != nil {
			byteDelta += node.updateMemoryEstimate()
		}
		nodes = append(nodes, node.projection)
		partial = partial || node.startsPartial()
		for _, child := range node.childStarts() {
			if seen[child.ID] {
				partial = true
				continue
			}
			seen[child.ID] = true
			path := append(append([]session.ID(nil), e.path...), child.ID)
			queue = append(queue, treeEntry{id: child.ID, path: path, validParent: node.validLineage(), previousOnly: !o.Observed,
				observation: NodeObservation{Parent: e.id, Handle: child.Handle, Template: child.Template, Layer: child.Layer,
					Title: child.Title, Selection: child.Selection, Status: child.Status}})
		}
	}
	for id, node := range cache.nodes {
		if !seen[id] {
			nodeDelta--
			byteDelta -= node.bytes
			delete(cache.nodes, id)
		}
	}
	tree := ProjectedTree(nodes, now.UTC(), partial)
	report := tree.report(now, rows, mode == screenRead)
	// The report has projected each child's context for this tree. Keep it
	// for the archived children read through their ends in this pass.
	summaryWrites = writeSummaries(store, summarize)
	if mode == exportRead {
		n := cache.nodes[root]
		if err := n.projection.RestoreExport(&report, func(offset int64) (sessionstore.Item, error) {
			item, err := store.ReadAnalysisItem(ctx, root, &n.cursor, offset)
			if r.metrics != nil {
				readBytes += n.cursor.LastReadBytes()
			}
			return item, err
		}); err != nil {
			return TreeData{}, err
		}
	}
	return TreeData{Report: report, Subscription: tree.SubscriptionObservations()}, nil
}

// thaw projects an archived child from the summary beside its record, without
// opening the record, if the summary still describes that record and this
// tree derives the same runtime selection and role for the child.
func (n *storedTreeNode) thaw(store *localfile.Store, id session.ID, o NodeObservation, parent *sessionMetrics) bool {
	entry, err := store.ArchiveIndex(id)
	if err != nil || entry.Pending || entry.ParentID != o.Parent || entry.OperationID != o.Handle {
		return false
	}
	data, err := store.ReadArchivedAnalysis(entry)
	if err != nil {
		return false
	}
	s, err := decodeNodeSummary(data, id)
	if err != nil || s.Parent != o.Parent || s.Start != o.Handle {
		return false
	}
	frozen := frozenTreeNode(s)
	if !frozen.derives(o, parent) {
		return false
	}
	if ok, err := store.ResumeArchivedAnalysis(entry, &n.cursor, s.End, s.Facts); err != nil || !ok {
		return false
	}
	*n.projection = *frozen
	n.parent, n.start = s.Parent, s.Start
	n.edges = &summaryEdges{starts: thawStarts(s.Starts), partial: s.StartsPartial, validLineage: s.ValidLineage}
	n.archive, n.summarized = &entry, true
	return true
}

type summaryWrite struct {
	id   session.ID
	node *storedTreeNode
}

// writeSummaries keeps the summaries of archived children that this pass read
// through the ends of their records, at most GOMAXPROCS at a time. Each write
// changes only its own node. After a failed write the next Host reads the
// record, as before.
func writeSummaries(store *localfile.Store, writes []summaryWrite) int64 {
	var next, written atomic.Int64
	var wg sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), len(writes)) {
		wg.Go(func() {
			for {
				j := next.Add(1) - 1
				if j >= int64(len(writes)) {
					return
				}
				if w := writes[j]; w.node.writeSummary(store, w.id) {
					written.Add(1)
				}
			}
		})
	}
	wg.Wait()
	return written.Load()
}

func (n *storedTreeNode) writeSummary(store *localfile.Store, id session.ID) bool {
	// A cursor that last read the live path, before the record was moved,
	// reaches the archived path on the next read; try again then.
	end, ok, err := store.ArchivedAnalysisEnd(*n.archive, &n.cursor)
	if err != nil || !ok {
		return false
	}
	n.summarized = true
	s, ok := n.summarize(id, end)
	if !ok {
		return false
	}
	data, err := encodeNodeSummary(s)
	return err == nil && store.WriteArchivedAnalysis(*n.archive, data) == nil
}
