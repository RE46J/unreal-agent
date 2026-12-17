package analysis

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

type SessionMetric struct {
	ModelKey
	ID, ParentID                            session.ID
	Handle                                  operation.ID
	Layer, LayerSource, SelectionSource     string
	Observed                                bool
	Finish                                  string
	StartedAt, EndedAt                      time.Time
	WallTime, FirstResponse, UsageLimitWait Metric
	UsageRetryAt                            time.Time `json:",omitzero"`
	Requests                                []RequestMetric
	Review                                  string
	RejectionEvents                         int
	Continuations                           int    `json:",omitzero"`
	Redelegated                             bool   // derived from a later start with the same parent/title
	Task                                    string // derived opaque task identity; never exports instructions
	title                                   string
}

type LayerModel struct {
	ModelKey
	Layer                                                                                  string
	Fast                                                                                   string `json:",omitzero"`
	Sessions, Unobserved, RecordedLayers, DerivedLayers                                    int
	Requests                                                                               int
	Usage                                                                                  viewer.Usage
	OutputTPS, RequestDuration, ChildWallTime, FirstResponse, UsageLimitWait, ListPriceUSD Metric
	timedOutput                                                                            int64
	generationSeconds                                                                      float64
}

type Rework struct {
	Normal, Reviewed, Accepted, Rejected, Unreviewed int
	Reworked, Redelegated, RejectionEvents           int
	Continuations                                    int `json:",omitzero"`
	Failed, Canceled, UnknownEnd                     int
	// Both denominators are Reviewed: normally ended workers with an explicit
	// assessment. ReworkRate also includes the separately labelled inference.
	RejectRate, ReworkRate Metric
}

type TaskMetric struct {
	ModelKey                       // initial worker model; all later attempts stay with this task
	ID                             string
	ParentID                       session.ID
	Attempts                       int
	MixedModels                    bool
	Children                       []session.ID
	WallTime, Elapsed, TotalTokens Metric
	Usage                          viewer.Usage
}

type WorkerSummary struct {
	ModelKey
	Rework                                            Rework
	Tasks, Attempts, MixedModelTasks                  int
	WallTime, TimePerTask, TotalTokens, TokensPerTask Metric
	Elapsed, ElapsedPerTask                           Metric
	Usage                                             viewer.Usage
}

type TreeReport struct {
	Work                *WorkLinks           `json:"-"`
	Orchestration       *OrchestrationReport `json:"-"`
	Version             int
	ObservedAt          time.Time
	Partial             bool
	PriceTable          string
	Layers              []LayerModel
	Workers             []WorkerSummary
	Sessions            []SessionMetric
	Tasks               []TaskMetric
	Routing             []RoutingCount       `json:",omitzero"`
	ContextMeasurements *ContextMeasurements `json:",omitzero"`
}

// TreeNode holds the analysis for one Session, without a transcript.
type TreeNode struct {
	acc              *Accumulator
	after            sessionstore.Sequence
	parent           session.ID
	handle           operation.ID
	template, title  string
	layer            string
	selection        *sessionstore.RuntimeSelection
	status           operation.Status
	observed         bool
	facts            *sessionstore.ContextFacts
	exportUsage      []exportUsageRef
	archivedEnd      time.Time
	liveUsageRetryAt time.Time
	memo             nodeMemo
	// frozen replaces acc for a finished child projected from its archived
	// summary. Reports read a node through its methods, never acc directly.
	frozen *frozenNode
}

type Tree struct {
	nodes      []*TreeNode
	observedAt time.Time
	partial    bool
}

func (t *Tree) SubscriptionObservations() llm.SubscriptionObservations {
	var latest llm.SubscriptionObservations
	for _, n := range t.nodes {
		latest.Merge(n.subscriptionUsage())
	}
	return latest.Clone()
}

// Report projects the same root prefix as the tree. Canonical child usage and
// results, including archived children, need no separate transcript reads.
func (t *Tree) Report(now time.Time, rows []viewer.Row) Report {
	return t.report(now, rows, false)
}

func (t *Tree) report(now time.Time, rows []viewer.Row, screen bool) Report {
	root := t.nodes[0]
	tree := t.snapshot(nil, screen)
	live := make(map[session.ID]viewer.Row, len(rows))
	for _, row := range rows {
		live[row.ID] = row
	}
	direct := make([]viewer.Row, 0, len(tree.Sessions))
	operationCounts := make(map[session.ID]int)
	for i, s := range tree.Sessions {
		n := t.nodes[i]
		if n.parent != root.acc.id && n != root {
			continue
		}
		row := viewer.Row{ID: s.ID, ParentID: n.parent, ParentOperationStatus: n.status, Cursor: n.after,
			More: !n.observed, Runtime: live[s.ID].Runtime, Usage: n.usage(), Selection: n.activeSelection()}
		if row.Runtime == "" {
			row.Runtime = viewer.RuntimeUnknown
		}
		if s.Finish != "" {
			row.Finish = &viewer.Finish{Status: s.Finish, RecordedAt: s.EndedAt}
			row.Runtime = viewer.RuntimeStopped
		}
		end := s.EndedAt
		if end.IsZero() && row.Runtime == viewer.RuntimeRunning {
			end = now
		}
		if !s.StartedAt.IsZero() && !end.IsZero() && !end.Before(s.StartedAt) {
			row.Elapsed = viewer.Duration{Known: true, Value: end.Sub(s.StartedAt)}
		}
		row.ObservedModel = n.observedModel()
		if n != root {
			operationCounts[s.ID] = n.operationCount()
		}
		direct = append(direct, row)
	}
	r := root.acc.snapshot(now, false, direct, operationCounts)
	r.UsageRetryAt = tree.Sessions[0].UsageRetryAt
	r.Tree = tree
	r.Dashboard = root.acc.dashboard(&r, t, rows)
	return r
}

func interval(start, end time.Time, source string) Metric {
	m := Metric{}
	if start.IsZero() || end.IsZero() || end.Before(start) {
		m.Unknown++
		return m
	}
	m.add(end.Sub(start).Seconds(), source)
	return m
}

func (t *Tree) Snapshot(root *Accumulator) *TreeReport {
	return t.snapshot(root, false)
}

func (t *Tree) snapshot(root *Accumulator, screen bool) *TreeReport {
	r := &TreeReport{Version: 1, ObservedAt: t.observedAt, Partial: t.partial, PriceTable: PriceTableSource}
	metrics := map[session.ID]*sessionMetrics{}
	routing := routingCounts{}
	for _, n := range t.nodes {
		metrics[n.sessionID()] = n.metrics()
		if screen {
			continue
		}
		if root != nil && root.id == n.sessionID() {
			routing.merge(root.routing())
		} else {
			routing.merge(n.routing())
		}
	}
	if root != nil {
		metrics[root.id] = root.metrics
	}
	for _, n := range t.nodes {
		r.Sessions = append(r.Sessions, n.sessionMetric(metrics[n.sessionID()], metrics[n.parent]))
	}
	// Per-task, routing and pricing tables are export-only. In particular,
	// matching repeated worker titles can be quadratic in a long session.
	if !screen {
		r.buildTasks()
		r.aggregate()
		r.Routing = routing.sorted()
	}
	r.ContextMeasurements = t.contextReport(root, r.Sessions)
	r.Work = projectWork(t, r)
	r.Orchestration = t.accounting(r, root)
	return r
}

// sessionMetric derives a node's row from its own metrics m and its parent's
// metrics, if the parent is in the tree. Tasks and aggregates come later.
func (n *TreeNode) sessionMetric(m, parent *sessionMetrics) SessionMetric {
	s := SessionMetric{ID: n.sessionID(), ParentID: n.parent, Handle: n.handle, ModelKey: modelKey(n.selection), Layer: subagent.RoleGroup(n.template), LayerSource: "derived", SelectionSource: "derived", Observed: n.observed, Finish: m.finish, EndedAt: m.ended, Requests: append([]RequestMetric(nil), m.requests...), title: n.title}
	if s.ParentID == "" {
		s.ParentID = m.parent
		s.Layer = subagent.RoleGroup(m.template)
		if m.parent == "" {
			s.Layer, s.LayerSource = "main", "measured"
		}
		s.ModelKey = modelKey(m.selection)
	}
	if n.layer != "" {
		s.Layer, s.LayerSource = viewer.SafeText(n.layer), "measured"
	} else if m.layer != "" {
		s.Layer, s.LayerSource = viewer.SafeText(m.layer), "measured"
	}
	s.StartedAt = m.created
	source := "derived"
	if parent != nil {
		review := parent.reviews[string(n.handle)]
		s.Review, s.RejectionEvents, s.Continuations = review.decision, review.rejections, review.continuations
		if start, ok := parent.starts[string(n.handle)]; ok {
			s.StartedAt = start.startedAt
			if s.StartedAt.IsZero() {
				s.StartedAt = start.recordedAt
			} else {
				source = "measured"
			}
			if start.layer != "" {
				s.Layer, s.LayerSource = viewer.SafeText(start.layer), "measured"
			}
			if start.provider != "" && start.model != "" {
				s.ModelKey, s.SelectionSource = ModelKey{viewer.SafeText(start.provider), viewer.SafeText(start.model), viewer.SafeText(start.effort)}, "measured"
			}
		} else if at := parent.times[n.handle].start; !at.IsZero() {
			s.StartedAt = at
		}
		// The stable handle times the original start, not its continuations.
		if s.EndedAt.IsZero() && s.Continuations == 0 {
			s.EndedAt = parent.times[n.handle].end
			if !s.EndedAt.IsZero() {
				source = "derived"
			}
		}
	}
	if s.EndedAt.IsZero() && !n.archivedEnd.IsZero() {
		s.EndedAt, source = n.archivedEnd, "derived"
	}
	if n.status == operation.StatusCanceled {
		s.Finish = "canceled"
	} else if n.status == operation.StatusFailed {
		s.Finish = "failed"
	} else if s.Finish == "" && n.status == operation.StatusCompleted {
		s.Finish = "completed"
	}
	if s.SelectionSource != "measured" {
		for _, req := range s.Requests {
			if req.Kind == "response" && req.SelectionSource == "derived-from-responses" {
				s.ModelKey, s.SelectionSource = req.ModelKey, req.SelectionSource
				break
			}
		}
		if s.ModelKey == (ModelKey{}) {
			s.SelectionSource = "unknown"
		}
	}
	if s.Finish == "success" {
		s.Finish = "completed"
	}
	if s.Finish == "failure" {
		s.Finish = "failed"
	}
	wallSource := source
	if m.endSource == "derived" {
		wallSource = "derived"
	}
	s.WallTime = interval(s.StartedAt, s.EndedAt, wallSource)
	s.FirstResponse.Unknown++
	for _, req := range s.Requests {
		if req.Kind == "response" {
			s.FirstResponse = interval(s.StartedAt, req.At, source)
			break
		}
	}
	s.UsageLimitWait = m.waitMetric(n.observed)
	s.UsageRetryAt = m.waitRetryAt
	if n.observed && !n.liveUsageRetryAt.IsZero() {
		s.UsageRetryAt = n.liveUsageRetryAt
	}
	return s
}

func (r *TreeReport) buildTasks() {
	var workers []int
	for i, s := range r.Sessions {
		if s.Layer == "worker" {
			workers = append(workers, i)
		}
	}
	sort.SliceStable(workers, func(i, j int) bool {
		a, b := r.Sessions[workers[i]], r.Sessions[workers[j]]
		if a.StartedAt.Equal(b.StartedAt) {
			return a.ID < b.ID
		}
		return a.StartedAt.Before(b.StartedAt)
	})
	taskIndex := map[string]int{}
	firstStarts := map[string]time.Time{}
	previous := map[string][]int{}
	for _, i := range workers {
		s := &r.Sessions[i]
		key := string(s.ParentID) + "\x00" + s.title
		var prior *SessionMetric
		if s.title != "" && !s.StartedAt.IsZero() {
			for _, j := range previous[key] {
				p := &r.Sessions[j]
				if !p.EndedAt.IsZero() && !p.EndedAt.After(s.StartedAt) && (prior == nil || p.EndedAt.After(prior.EndedAt)) {
					prior = p
				}
			}
		}
		if prior != nil {
			prior.Redelegated = true
			s.Task = prior.Task
		} else {
			digest := sha256.Sum256([]byte(key + "\x00" + string(s.ID)))
			s.Task = fmt.Sprintf("task-%x", digest[:8])
			taskIndex[s.Task] = len(r.Tasks)
			r.Tasks = append(r.Tasks, TaskMetric{ModelKey: s.ModelKey, ID: s.Task, ParentID: s.ParentID})
			firstStarts[s.Task] = s.StartedAt
		}
		previous[key] = append(previous[key], i)
		task := &r.Tasks[taskIndex[s.Task]]
		task.Attempts += 1 + s.Continuations
		task.MixedModels = task.MixedModels || task.ModelKey != s.ModelKey
		task.Children = append(task.Children, s.ID)
		task.WallTime.merge(s.WallTime)
		for _, req := range s.Requests {
			mergeUsage(&task.Usage, req.Usage)
			task.TotalTokens.merge(totalTokens(req.Usage))
			task.MixedModels = task.MixedModels || req.ModelKey != s.ModelKey
		}
		if !s.Observed || len(s.Requests) == 0 {
			task.TotalTokens.Unknown++
			task.Usage.Partial = true
		}
		task.Elapsed = interval(firstStarts[s.Task], s.EndedAt, "derived")
	}
}

func totalTokens(u viewer.Usage) Metric {
	m := Metric{}
	if !u.Known || slices.Contains(u.Unknown, llm.UsageInput) || slices.Contains(u.Unknown, llm.UsageOutput) {
		m.Unknown++
	} else {
		m.add(float64(u.Input+u.Output), "measured")
	}
	return m
}

// mergeUsage preserves partial/unknown counters when combining request totals.
func mergeUsage(dst *viewer.Usage, src viewer.Usage) {
	dst.Known = dst.Known || src.Known
	dst.Partial = dst.Partial || src.Partial || !src.Known
	dst.Input += src.Input
	dst.Output += src.Output
	dst.CachedInput += src.CachedInput
	dst.CacheWriteInput += src.CacheWriteInput
	dst.Reasoning += src.Reasoning
	dst.Responses += src.Responses
	for _, f := range src.Unknown {
		if !slices.Contains(dst.Unknown, f) {
			dst.Unknown = append(dst.Unknown, f)
		}
	}
}

func (r *TreeReport) aggregate() {
	type layerKey struct {
		ModelKey
		layer, fast string
	}
	groups := map[layerKey]int{}
	group := func(layer string, model ModelKey, fast string) *LayerModel {
		key := layerKey{model, layer, fast}
		if i, ok := groups[key]; ok {
			return &r.Layers[i]
		}
		groups[key] = len(r.Layers)
		r.Layers = append(r.Layers, LayerModel{Layer: layer, ModelKey: model, Fast: fast})
		return &r.Layers[len(r.Layers)-1]
	}
	workers := map[ModelKey]int{}
	worker := func(model ModelKey) *WorkerSummary {
		if i, ok := workers[model]; ok {
			return &r.Workers[i]
		}
		workers[model] = len(r.Workers)
		r.Workers = append(r.Workers, WorkerSummary{ModelKey: model})
		return &r.Workers[len(r.Workers)-1]
	}
	for _, s := range r.Sessions {
		// Session timing belongs to the first response on its attributed model.
		// Each request below uses its own recorded mode, even after a switch.
		fast := ""
		for _, req := range s.Requests {
			if req.Kind == "response" && req.ModelKey == s.ModelKey {
				fast = req.Fast
				break
			}
		}
		g := group(s.Layer, s.ModelKey, fast)
		g.Sessions++
		if s.LayerSource == "measured" {
			g.RecordedLayers++
		} else {
			g.DerivedLayers++
		}
		if !s.Observed {
			g.Unobserved++
			g.Usage.Partial = true
			g.OutputTPS.Unknown++
			g.RequestDuration.Unknown++
			g.ListPriceUSD.Unknown++
		}
		if s.Observed && len(s.Requests) == 0 {
			g.Usage.Partial = true
			g.ListPriceUSD.Unknown++
		}
		if s.ParentID != "" {
			g.ChildWallTime.merge(s.WallTime)
			g.FirstResponse.merge(s.FirstResponse)
		}
		g.UsageLimitWait.merge(s.UsageLimitWait)
		for _, req := range s.Requests {
			g = group(s.Layer, req.ModelKey, req.Fast)
			g.Requests++
			mergeUsage(&g.Usage, req.Usage)
			g.ListPriceUSD.merge(req.ListPriceUSD)
			g.RequestDuration.merge(req.Duration)
			if req.OutputTPS.Known {
				g.timedOutput += req.TimedOutput
				g.generationSeconds += req.Duration.Value
				g.OutputTPS.Measured += req.OutputTPS.Measured
				g.OutputTPS.Derived += req.OutputTPS.Derived
			} else {
				g.OutputTPS.Unknown++
			}
		}
		if s.Layer == "worker" {
			w := worker(s.ModelKey)
			w.Attempts += 1 + s.Continuations
			w.Rework.Continuations += s.Continuations
			if s.Redelegated {
				w.Rework.Redelegated++
			}
			w.Rework.RejectionEvents += s.RejectionEvents
			switch s.Finish {
			case "completed":
				w.Rework.Normal++
				if s.Review == "accept" || s.Review == "reject" {
					w.Rework.Reviewed++
					if s.Review == "accept" {
						w.Rework.Accepted++
					} else {
						w.Rework.Rejected++
					}
					if s.RejectionEvents > 0 || s.Redelegated || s.Continuations > 0 {
						w.Rework.Reworked++
					}
				} else {
					w.Rework.Unreviewed++
				}
			case "failed":
				w.Rework.Failed++
			case "canceled":
				w.Rework.Canceled++
			default:
				w.Rework.UnknownEnd++
			}
		}
	}
	for i := range r.Layers {
		g := &r.Layers[i]
		if g.generationSeconds > 0 {
			g.OutputTPS.Known = true
			g.OutputTPS.Value = float64(g.timedOutput) / g.generationSeconds
		}
		g.RequestDuration = g.RequestDuration.average()
	}
	for _, task := range r.Tasks {
		w := worker(task.ModelKey)
		w.Tasks++
		if task.MixedModels {
			w.MixedModelTasks++
		}
		w.WallTime.merge(task.WallTime)
		w.Elapsed.merge(task.Elapsed)
		w.TotalTokens.merge(task.TotalTokens)
		mergeUsage(&w.Usage, task.Usage)
	}
	for i := range r.Workers {
		w := &r.Workers[i]
		if w.Rework.Reviewed > 0 {
			w.Rework.RejectRate.add(float64(w.Rework.Rejected)/float64(w.Rework.Reviewed), "measured")
			w.Rework.ReworkRate.add(float64(w.Rework.Reworked)/float64(w.Rework.Reviewed), "derived")
		} else {
			w.Rework.RejectRate.Unknown++
			w.Rework.ReworkRate.Unknown++
		}
		w.TimePerTask, w.TokensPerTask = w.WallTime, w.TotalTokens
		w.ElapsedPerTask = w.Elapsed
		if w.Tasks > 0 {
			w.TimePerTask.Value /= float64(w.Tasks)
			w.TokensPerTask.Value /= float64(w.Tasks)
			w.ElapsedPerTask.Value /= float64(w.Tasks)
			if w.TimePerTask.Known {
				w.TimePerTask.Measured, w.TimePerTask.Derived = 0, 1
			}
			if w.TokensPerTask.Known {
				w.TokensPerTask.Measured, w.TokensPerTask.Derived = 0, 1
			}
		}
	}
	sort.Slice(r.Layers, func(i, j int) bool {
		a, b := r.Layers[i], r.Layers[j]
		return layerOrder(a.Layer)+requestModelLabel(a.ModelKey, a.Fast) < layerOrder(b.Layer)+requestModelLabel(b.ModelKey, b.Fast)
	})
	sort.Slice(r.Workers, func(i, j int) bool { return modelLabel(r.Workers[i].ModelKey) < modelLabel(r.Workers[j].ModelKey) })
}
