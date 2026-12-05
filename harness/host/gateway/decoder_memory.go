package gateway

import (
	"encoding/json/jsontext"
	"io"
	"sync"
	"time"
)

// DecoderMemorySnapshot summarizes the client-side JSON stream decoders.
// Capacities are observed lower bounds, not cumulative allocations. Other
// includes one-shot replies, observation/extension pages and permission watch.
// Extension's one-shot io.ReadAll is not a stream decoder.
type DecoderMemorySnapshot struct {
	SubscribeActive        int   `json:"subscribe_active_count"`
	OtherActive            int   `json:"other_active_count"`
	SubscribeCapacityBytes int64 `json:"subscribe_capacity_lower_bound_bytes"`
	OtherCapacityBytes     int64 `json:"other_capacity_lower_bound_bytes"`
	LockNS                 int64 `json:"-"` // Included in the TUI's longest_lock_ns.
}

type decoderMemory struct {
	mu       sync.Mutex
	snapshot DecoderMemorySnapshot
}

// EnableDecoderMemory measures decoders started from now on. It is safe to
// call again on a client shared by the chat and viewer.
func (c *Client) EnableDecoderMemory() {
	if c.decoderMemory.Load() == nil {
		c.decoderMemory.CompareAndSwap(nil, &decoderMemory{})
	}
}

func (c *Client) DecoderMemorySnapshot() DecoderMemorySnapshot {
	if d := c.decoderMemory.Load(); d != nil {
		d.mu.Lock()
		start := time.Now()
		s := d.snapshot
		s.LockNS = time.Since(start).Nanoseconds()
		d.mu.Unlock()
		return s
	}
	return DecoderMemorySnapshot{}
}

type trackedDecoder struct {
	decoder   *jsontext.Decoder
	memory    *decoderMemory
	subscribe bool
	capacity  int
}

func (c *Client) newDecoder(r io.Reader, subscribe bool) *trackedDecoder {
	d := &trackedDecoder{decoder: jsontext.NewDecoder(r), memory: c.decoderMemory.Load(), subscribe: subscribe}
	d.account(1, 0)
	return d
}

// Only the goroutine consuming the decoder updates or releases its account.
func (d *trackedDecoder) ReadValue() (jsontext.Value, error) {
	value, err := d.decoder.ReadValue()
	if err == nil && d.memory != nil {
		// ReadValue caps its returned slice at len(value). UnreadBuffer is
		// the suffix that immediately follows a successful value in Go 1.27.
		// This excludes earlier consumed bytes in the same backing array;
		// keep the best observation since the decoder buffer does not shrink.
		capacity := len(value) + cap(d.decoder.UnreadBuffer())
		if capacity > d.capacity {
			d.account(0, int64(capacity-d.capacity))
			d.capacity = capacity
		}
	}
	return value, err
}

func (d *trackedDecoder) release() { d.account(-1, -int64(d.capacity)) }

func (d *trackedDecoder) account(active int, bytes int64) {
	if m := d.memory; m != nil {
		m.mu.Lock()
		if d.subscribe {
			m.snapshot.SubscribeActive += active
			m.snapshot.SubscribeCapacityBytes += bytes
		} else {
			m.snapshot.OtherActive += active
			m.snapshot.OtherCapacityBytes += bytes
		}
		m.mu.Unlock()
	}
}
