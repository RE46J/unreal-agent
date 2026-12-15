package viewer

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

type childScope struct {
	parent session.ID
	wanted map[session.ID]bool
}

// serveChildScope ties a viewer's retained reads to this authenticated
// request's lifetime, including a disconnected terminal. The request is
// opened only while a panel observes children; it performs no filesystem IO.
func (h ExtensionHandler) serveChildScope(w http.ResponseWriter, r *http.Request, q extensionRequest) {
	if _, err := (HostControls{Host: h.Host}).owner(r.Context(), ControlRequest{ParentID: q.ParentID}); err != nil {
		_, _ = w.Write([]byte(fmt.Sprintf(`{"Error":%q}`, extensionError(err))))
		return
	}
	c := h.cache
	if c == nil || q.Scope == "" || !c.addScope(q.Scope, q.ParentID) {
		_, _ = w.Write([]byte(`{"Error":"unavailable"}`))
		return
	}
	defer c.removeScope(q.Scope)
	w.Header().Set("Content-Type", "application/x-ndjson")
	const ready = "{\"ScopeReady\":true}\n"
	if _, err := w.Write([]byte(ready)); err != nil {
		return
	}
	gateway.ObserveExtensionFrame(int64(len(ready)))
	if err := http.NewResponseController(w).Flush(); err != nil {
		return
	}
	<-r.Context().Done()
}

func (c *parentReadCache) addScope(key string, parent session.ID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.scopes[key] != nil {
		return false
	}
	c.scopes[key] = &childScope{parent: parent}
	return true
}

func (c *parentReadCache) updateScope(key string, parent session.ID, ids []session.ID) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.scopes[key]
	if s == nil || s.parent != parent {
		return ErrUnavailable
	}
	wanted := make(map[session.ID]bool, len(ids))
	for _, id := range ids {
		if n := c.visible[id]; n != nil && !s.wanted[id] && !wanted[id] {
			n.refs++
		}
		wanted[id] = true
	}
	for id := range s.wanted {
		if !wanted[id] {
			c.releaseVisible(id)
		}
	}
	s.wanted = wanted
	return nil
}

func (c *parentReadCache) removeScope(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.scopes[key]
	for id := range s.wanted {
		c.releaseVisible(id)
	}
	delete(c.scopes, key)
	for _, active := range c.scopes {
		if active.parent == s.parent {
			return
		}
	}
	delete(c.parents, s.parent)
}

func (c *parentReadCache) releaseVisible(id session.ID) {
	if n := c.visible[id]; n != nil {
		n.refs--
		if n.refs == 0 {
			c.dropVisible(id)
		}
	}
}

func (c *parentReadCache) dropVisible(id session.ID) {
	if n := c.visible[id]; n != nil {
		delete(c.visible, id)
		c.retainProofs(n, nil)
		if c.metrics != nil {
			c.metrics.History().ObserveEntries(-1, -n.bytes)
		}
	}
}

// indexed reads only the requested child's display and history index. A
// nonvisible ancestor proves its edge without building a display or index.
// The caller holds c.mu for one canonical observation or explicit page.
func (c *parentReadCache) indexed(ctx context.Context, owner *host.Session, store *localfile.Store, id session.ID, scope *childScope, topology bool) (*indexedChild, []session.ID, error) {
	if id == owner.ID {
		return nil, nil, ErrUnavailable
	}
	if !topology {
		if _, err := c.childOperation(owner, id); err != nil {
			return nil, nil, err
		}
	}
	n, err := c.readIndexed(ctx, store, id)
	if err != nil {
		return nil, nil, err
	}
	var used map[session.ID]*childLineageProof
	if scope != nil {
		used = make(map[session.ID]*childLineageProof)
	}
	path, err := c.verifyLineage(ctx, owner, store, id, n.parent, n.handle, map[session.ID]bool{id: true}, used)
	if err != nil {
		c.dropVisible(id)
		return nil, nil, err
	}
	if scope != nil {
		c.retainVisible(id, n)
		c.retainProofs(n, used)
	}
	return n, path, nil
}

func (c *parentReadCache) readIndexed(ctx context.Context, store *localfile.Store, id session.ID) (*indexedChild, error) {
	n := c.visible[id]
	if n == nil {
		n = &indexedChild{}
	}
	if err := n.read(ctx, store, id, c.reinterpreted); err != nil {
		c.readVisibleMetric(n, false)
		c.dropVisible(id)
		return nil, err
	}
	c.readVisibleMetric(n, n.cursor.LastReadBytes() == 0)
	if c.visible[id] != nil {
		c.retainVisible(id, n)
	}
	return n, nil
}

func (c *parentReadCache) retainVisible(id session.ID, n *indexedChild) {
	before := n.bytes
	n.bytes = n.estimate()
	var delta int64
	if c.visible[id] == nil {
		for _, active := range c.scopes {
			if active.wanted[id] {
				n.refs++
			}
		}
		c.visible[id] = n
		delta = 1
	}
	if c.metrics != nil {
		c.metrics.History().ObserveEntries(delta, n.bytes-before)
	}
}

func (c *parentReadCache) readVisibleMetric(n *indexedChild, hit bool) {
	if c.metrics == nil {
		return
	}
	m := c.metrics.History()
	if hit {
		m.Hit()
	} else {
		m.Miss()
	}
	m.Read(n.cursor.LastReadBytes())
}

func (r ParentReader) childRead(ctx context.Context, id session.ID, scopeKey string, topology bool, consume func(*indexedChild, *localfile.Store, *host.Session, []session.ID) error) error {
	owner, err := r.owner(ctx)
	if err != nil {
		return err
	}
	store, err := localfile.OpenExisting(r.Directory)
	if err != nil {
		return err
	}
	c := r.cache
	if c == nil {
		c = newParentReadCache()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var scope *childScope
	if scopeKey != "" {
		scope = c.scopes[scopeKey]
		if scope == nil || scope.parent != r.ParentID || !scope.wanted[id] {
			return ErrUnavailable
		}
	}
	defer func() {
		for _, s := range c.scopes {
			if s.parent == r.ParentID {
				return
			}
		}
		delete(c.parents, r.ParentID)
	}()
	for {
		n, path, err := c.indexed(ctx, owner, store, id, scope, topology)
		if err != nil {
			return err
		}
		// A conversion can publish a new inode between indexing the child
		// and opening its page or Operation. Revalidate lineage as well.
		if err = consume(n, store, owner, path); !errors.Is(err, localfile.ErrChildViewConverted) {
			return err
		}
	}
}

func (r ParentReader) visibleChild(ctx context.Context, id session.ID, scope string) (out childDisplay, err error) {
	if scope == "" {
		return out, ErrUnavailable
	}
	err = r.childRead(ctx, id, scope, true, func(n *indexedChild, _ *localfile.Store, owner *host.Session, path []session.ID) error {
		out, err = n.visible(id, owner, path)
		if err == nil {
			out, err = copyValue(out)
		}
		return err
	})
	return out, err
}

func (r ParentReader) childPage(ctx context.Context, id session.ID, after sessionstore.Sequence, limit int, topology, operations bool) (out host.View, err error) {
	if limit < 1 || limit > 4096 {
		return out, ErrInvalidPage
	}
	err = r.childRead(ctx, id, "", topology, func(n *indexedChild, store *localfile.Store, owner *host.Session, path []session.ID) error {
		page, ops, err := store.ChildViewPage(ctx, id, &n.cursor, after, min(limit, 256), operations)
		if r.cache != nil && r.cache.metrics != nil {
			r.cache.metrics.History().Read(n.cursor.LastReadBytes())
		}
		if err != nil {
			return err
		}
		out = n.legacy
		out.Revision = n.cursor.Revision()
		out.History = host.ProjectHistoryPage(page)
		out.Operations = ops
		observeModelProgress(&out, owner, path)
		return nil
	})
	return out, err
}

func (r ParentReader) childOperation(ctx context.Context, id session.ID, scope string, oid operation.ID) (out operation.Operation, err error) {
	err = r.childRead(ctx, id, scope, true, func(n *indexedChild, store *localfile.Store, _ *host.Session, _ []session.ID) error {
		out, err = store.ChildViewOperation(ctx, id, &n.cursor, oid)
		if r.cache != nil && r.cache.metrics != nil {
			r.cache.metrics.History().Read(n.cursor.LastReadBytes())
		}
		return err
	})
	return out, err
}

type visibleChildReader interface {
	watchChildScope(context.Context, string, func()) error
	setVisibleChildren(context.Context, string, []session.ID) error
	readVisibleChild(context.Context, string, session.ID) (*childDisplay, error)
}

func (r Remote) watchChildScope(ctx context.Context, key string, ready func()) error {
	if r.CallPages == nil {
		return &ExtensionError{Code: "unsupported_action"}
	}
	q, err := json.Marshal(extensionRequest{Action: "child_scope", ParentID: r.ParentID, Scope: key})
	if err != nil {
		return err
	}
	opened := false
	return r.CallPages(ctx, q, func(raw jsontext.Value) error {
		var reply extensionReply
		if opened || json.Unmarshal(raw, &reply, json.RejectUnknownMembers(true)) != nil {
			return &ExtensionError{Code: "invalid_reply"}
		}
		if reply.Error != "" {
			return &ExtensionError{Code: reply.Error}
		}
		if !reply.ScopeReady {
			return &ExtensionError{Code: "invalid_reply"}
		}
		opened = true
		ready()
		return nil
	})
}

func (r Remote) setVisibleChildren(ctx context.Context, key string, ids []session.ID) error {
	_, err := r.exchange(ctx, extensionRequest{Action: "child_scope.set", ParentID: r.ParentID, Scope: key, Visible: ids})
	return err
}

func (r Remote) readVisibleChild(ctx context.Context, scope string, id session.ID) (*childDisplay, error) {
	reply, err := r.exchange(ctx, extensionRequest{Action: "child_view", ParentID: r.ParentID, ID: id, Scope: scope})
	if err != nil {
		return nil, err
	}
	if reply.Child == nil || reply.Child.Row.ID != id {
		return nil, &ExtensionError{Code: "invalid_reply"}
	}
	return reply.Child, nil
}

func (r Remote) childHistory(ctx context.Context, id session.ID, after sessionstore.Sequence, limit int) (host.HistoryPage, error) {
	var extension *ExtensionError
	if id != r.ParentID {
		reply, err := r.exchange(ctx, extensionRequest{Action: "child_history", ParentID: r.ParentID, ID: id, After: after, Limit: limit})
		if err == nil && reply.History != nil {
			return *reply.History, nil
		}
		if err == nil {
			return host.HistoryPage{}, &ExtensionError{Code: "invalid_reply"}
		}
		if !errors.As(err, &extension) || extension.Code != "unsupported_action" {
			return host.HistoryPage{}, err
		}
	}
	v, err := r.Inspect(ctx, id, after, limit)
	if err == nil && v.Session.Session.ID != id {
		err = ErrInvalidPage
	}
	return v.History, err
}

// The Panel owns one scope stream while it has visible observations. Closing
// it cancels the HTTP request so the Host releases the indexes even on exit.
type panelChildScope struct {
	key    string
	cancel context.CancelFunc
	done   chan error
}

func (p *Panel) openChildScope(ctx context.Context, r visibleChildReader) error {
	if scope := p.childScope; scope != nil {
		select {
		case err := <-scope.done:
			scope.cancel()
			p.childScope = nil
			if err != nil {
				return err
			}
			return ErrUnavailable
		default:
			return nil
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &panelChildScope{key: uuid.New().String(), cancel: cancel, done: make(chan error, 1)}
	ready := make(chan struct{})
	go func() { s.done <- r.watchChildScope(ctx, s.key, func() { close(ready) }) }()
	select {
	case <-ctx.Done():
		cancel()
		<-s.done
		return ctx.Err()
	case err := <-s.done:
		cancel()
		if err != nil {
			return err
		}
		return ErrUnavailable
	case <-ready:
		p.childScope = s
		return nil
	}
}

func (p *Panel) closeChildScope() {
	if scope := p.childScope; scope != nil {
		scope.cancel()
		<-scope.done
		p.childScope = nil
	}
}

func (p *Panel) refreshVisibleChildren(targets, wanted []session.ID, r visibleChildReader) bool {
	for id := range p.observedChildren {
		if !slices.Contains(wanted, id) {
			delete(p.observedChildren, id)
			if p.client.Model.retireChildDisplay(id) {
				p.notify()
			}
		}
	}
	if len(wanted) == 0 {
		p.closeChildScope()
		return false
	}
	if err := p.openChildScope(p.ctx, r); err != nil {
		var extension *ExtensionError
		if errors.As(err, &extension) && extension.Code == "unsupported_action" {
			p.legacyChildren = true
			return p.refreshLegacyChildren(targets)
		}
		p.setProblem(err)
		p.notify()
		return true
	}
	if err := r.setVisibleChildren(p.ctx, p.childScope.key, wanted); err != nil {
		p.closeChildScope()
		p.setProblem(err)
		p.notify()
		return true
	}
	for _, id := range targets {
		d, err := r.readVisibleChild(p.ctx, p.childScope.key, id)
		if err == nil {
			if p.observedChildren == nil {
				p.observedChildren = make(map[session.ID]bool)
			}
			p.observedChildren[id] = true
			if p.client.Model.setChildDisplay(id, d) {
				p.notify()
			}
		}
		if id == p.client.Model.Selected() {
			p.setProblem(err)
			if err != nil {
				p.notify()
			}
		}
	}
	return len(targets) > 0
}
