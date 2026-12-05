package viewer

import (
	"fmt"
	"sync"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

type parentIdentity struct {
	generation string
	revision   uint64
	children   map[session.ID]operation.ID
	ambiguous  map[session.ID]bool
	err        error
}

// This cache belongs to the serving Host, never to a Session or its writer.
// Every request still checks the owning parent and the child's configuration.
type parentReadCache struct {
	mu      sync.Mutex
	parents map[session.ID]parentIdentity
	visible map[session.ID]*indexedChild
	proofs  map[session.ID]*childLineageProof
	scopes  map[string]*childScope
	metrics *host.ChildReadCacheMetrics
}

func newParentReadCache() *parentReadCache {
	return &parentReadCache{parents: make(map[session.ID]parentIdentity),
		visible: make(map[session.ID]*indexedChild), proofs: make(map[session.ID]*childLineageProof), scopes: make(map[string]*childScope)}
}

// Caller holds c.mu. Root edges use the owner's committed operations.
func (c *parentReadCache) childOperation(owner *host.Session, id session.ID) (operation.ID, error) {
	parent := owner.ID
	revision := owner.OperationRevision()
	p, ok := c.parents[parent]
	if !ok || p.generation != owner.Generation || p.revision != revision {
		p = parentIdentity{generation: owner.Generation, children: make(map[session.ID]operation.ID), ambiguous: make(map[session.ID]bool)}
		var reinterpreted uint64
		var firstError operation.ID
		p.revision = owner.VisitRemoteOperations(func(op operation.Operation) {
			reinterpreted++
			child, ok, err := DecodeSubagent(parent, op)
			if err != nil {
				if firstError == "" || op.ID < firstError {
					firstError, p.err = op.ID, err
				}
				return
			}
			if ok {
				if p.children[child.ID] != "" {
					p.ambiguous[child.ID] = true
				}
				p.children[child.ID] = op.ID
			}
		})
		c.reinterpreted(reinterpreted)
		c.parents[parent] = p
	}
	if p.err != nil {
		return "", p.err
	}
	if p.ambiguous[id] {
		return "", fmt.Errorf("ambiguous child identity")
	}
	identity := p.children[id]
	if identity == "" {
		return "", ErrUnavailable
	}
	return identity, nil
}

func (c *parentReadCache) reinterpreted(n uint64) {
	if c.metrics != nil && n != 0 {
		c.metrics.Reinterpreted(n)
	}
}
