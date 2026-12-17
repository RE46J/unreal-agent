package host

import (
	"bytes"
	"compress/flate"
	"encoding/json/v2"
	"io"
	"slices"

	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// A live Session may serve multiple newly attached viewers. Only cache complete
// pages of its already abbreviated public observation, never recent bodies or
// a View (which also contains mutable Operation checkpoints and permissions).
// The writer lease makes item sequences immutable within this generation.
// The budget affects reuse only. All misses take the normal prefix read path.
const observationCacheBytes = 1 << 20

type observationCache struct {
	generation string
	pages      [][]byte
	bytes      int
}

// Capture under the Session lock. Builders own their page list. The compressed
// bytes are immutable and each consumer receives its own decoded values.
func (s *Session) observationSnapshot() observationCache {
	if !s.running || s.Generation == "" {
		return observationCache{}
	}
	c := s.observationCache
	if c.generation != s.Generation {
		return observationCache{generation: s.Generation}
	}
	c.pages = slices.Clone(c.pages)
	return c
}

func (s *Session) publishObservation(c observationCache) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running || c.generation != s.Generation {
		return
	}
	if previous := s.observationCache; previous.generation == c.generation && len(previous.pages) >= len(c.pages) {
		return
	}
	s.observationCache = c
	s.publishMemory()
}

func (c *observationCache) read(after sessionstore.Sequence) []HistoryItem {
	i := int(after / observationPageSize)
	if i >= len(c.pages) {
		return nil
	}
	r := flate.NewReader(bytes.NewReader(c.pages[i]))
	defer r.Close()
	var items []HistoryItem
	if err := json.UnmarshalRead(r, &items); err != nil || len(items) != observationPageSize {
		return nil
	}
	return items
}

// Reuse one compressor throughout the observation. Its scratch space never
// reaches the Session and an oversized page does not grow the buffer.
type observationEncoder struct {
	writer *flate.Writer
	out    bytes.Buffer
}

func (e *observationEncoder) Write(p []byte) (int, error) {
	if len(p) > observationCacheBytes-e.out.Len() {
		return 0, io.ErrShortWrite
	}
	return e.out.Write(p)
}

func (c *observationCache) add(after sessionstore.Sequence, page []HistoryItem, encoder *observationEncoder) {
	if c.generation == "" || after != sessionstore.Sequence(len(c.pages))*observationPageSize || len(page) != observationPageSize || c.bytes >= observationCacheBytes {
		return
	}
	encoder.out.Reset()
	if encoder.writer == nil {
		encoder.writer, _ = flate.NewWriter(encoder, flate.BestSpeed)
	} else {
		encoder.writer.Reset(encoder)
	}
	if json.MarshalWrite(encoder.writer, page) != nil || encoder.writer.Close() != nil || c.bytes+encoder.out.Len() > observationCacheBytes {
		return
	}
	b := bytes.Clone(encoder.out.Bytes())
	c.pages = append(c.pages, b)
	c.bytes += len(b)
}
