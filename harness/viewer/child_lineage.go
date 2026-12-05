package viewer

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"unsafe"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

func childIdentity(id session.ID, record sessionstore.HostRecord) (session.ID, operation.ID) {
	var config subagent.ChildConfig
	if json.Unmarshal(record.Configuration, &config) == nil && config.Validate() == nil && config.ChildID == id {
		return config.ParentID, config.OperationID
	}
	return "", ""
}

// childLineageProof retains only the record cursor and identity of an
// undisplayed ancestor's start edges. It never stores a history/page index.
// An entry with no child ID marks an invalid RemoteJob, not a missing edge.
type childLineageProof struct {
	cursor localfile.SubscriptionCursor
	parent session.ID
	handle operation.ID
	edges  map[operation.ID]session.ID
	refs   int
	bytes  int64
}

func (c *parentReadCache) readProof(ctx context.Context, store *localfile.Store, id session.ID) (*childLineageProof, error) {
	p := c.proofs[id]
	if p == nil {
		p = &childLineageProof{}
	}
	var interpreted uint64
	readBytes, changed, err := store.ReadSubscription(ctx, id, &p.cursor, func() {
		p.parent, p.handle, p.edges = "", "", nil
	}, func(item sessionstore.Item) {
		if item.Kind == sessionstore.ItemFork {
			p.parent, p.handle = "", ""
		}
		if r, ok := item.Data.(sessionstore.HostRecord); ok && r.Kind == "configuration" {
			if parent, handle := childIdentity(id, r); parent != "" {
				p.parent, p.handle = parent, handle
			}
		}
	}, func(op operation.Operation) {
		interpreted++
		child, ok, err := DecodeSubagent(id, op)
		if ok || err != nil {
			if p.edges == nil {
				p.edges = make(map[operation.ID]session.ID)
			}
			p.edges[op.ID] = child.ID
		} else {
			delete(p.edges, op.ID)
		}
	})
	c.reinterpreted(interpreted)
	if c.metrics != nil {
		m := c.metrics.History()
		if changed {
			m.Miss()
		} else {
			m.Hit()
		}
		m.Read(readBytes)
	}
	before := p.bytes
	p.bytes = int64(unsafe.Sizeof(*p)) + p.cursor.EstimatedRetainedBytes() + int64(len(p.edges))*int64(unsafe.Sizeof(operation.ID(""))+unsafe.Sizeof(session.ID("")))
	if p.refs > 0 && c.metrics != nil {
		c.metrics.History().ObserveEntries(0, p.bytes-before)
	}
	return p, err
}

func (c *parentReadCache) verifyLineage(ctx context.Context, owner *host.Session, store *localfile.Store, id, parent session.ID, handle operation.ID, seen map[session.ID]bool, used map[session.ID]*childLineageProof) ([]session.ID, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	rootEdge, err := c.childOperation(owner, id)
	if err != nil && !errors.Is(err, ErrUnavailable) {
		return nil, err
	}
	if rootEdge != "" {
		if parent != owner.ID || handle != rootEdge {
			return nil, fmt.Errorf("child canonical configuration does not match parent")
		}
		return []session.ID{id}, nil
	}
	if parent == "" || parent == owner.ID {
		return nil, ErrUnavailable
	}
	if seen[parent] {
		return nil, fmt.Errorf("cyclic child lineage")
	}
	seen[parent] = true
	var grandparent session.ID
	var parentHandle operation.ID
	if c.visible[parent] != nil {
		p, err := c.readIndexed(ctx, store, parent)
		if err != nil {
			return nil, err
		}
		for _, e := range p.p.children {
			if e.err != nil {
				return nil, e.err
			}
		}
		e := p.p.children[handle]
		if !e.ok || e.child.ID != id {
			return nil, ErrUnavailable
		}
		grandparent, parentHandle = p.parent, p.handle
	} else {
		p, err := c.readProof(ctx, store, parent)
		if err != nil {
			return nil, err
		}
		for _, child := range p.edges {
			if child == "" {
				return nil, fmt.Errorf("invalid remote Operation in child lineage")
			}
		}
		if p.edges[handle] != id {
			return nil, ErrUnavailable
		}
		if used != nil {
			used[parent] = p
		}
		grandparent, parentHandle = p.parent, p.handle
	}
	path, err := c.verifyLineage(ctx, owner, store, parent, grandparent, parentHandle, seen, used)
	if err != nil {
		return nil, err
	}
	return append(path, id), nil
}

func (c *parentReadCache) retainProofs(n *indexedChild, used map[session.ID]*childLineageProof) {
	for id, p := range used {
		if n.proofs[id] == nil {
			if p.refs == 0 {
				c.proofs[id] = p
				if c.metrics != nil {
					c.metrics.History().ObserveEntries(0, p.bytes)
				}
			}
			p.refs++
		}
	}
	for id, p := range n.proofs {
		if used[id] == nil {
			p.refs--
			if p.refs == 0 {
				delete(c.proofs, id)
				if c.metrics != nil {
					c.metrics.History().ObserveEntries(0, -p.bytes)
				}
			}
		}
	}
	n.proofs = used
}
