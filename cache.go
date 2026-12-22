package main

import (
	"container/list"
	"sync"
)

type cacheEntry struct {
	path string
	body []byte
}

// byteCache counts body bytes. Once added, a body is immutable and readers may
// keep using it after eviction.
type byteCache struct {
	mu       sync.Mutex
	capacity int
	used     int
	recent   list.List
	entries  map[string]*list.Element
}

func newByteCache(capacity int) *byteCache {
	return &byteCache{capacity: capacity, entries: make(map[string]*list.Element)}
}

func (c *byteCache) get(path string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.entries[path]
	if !ok {
		return nil, false
	}
	c.recent.MoveToFront(entry)
	return entry.Value.(cacheEntry).body, true
}

func (c *byteCache) add(path string, body []byte) bool {
	if len(body) == 0 || len(body) > c.capacity {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if current, ok := c.entries[path]; ok {
		c.remove(current)
	}
	for len(body) > c.capacity-c.used {
		c.remove(c.recent.Back())
	}
	c.entries[path] = c.recent.PushFront(cacheEntry{path: path, body: body})
	c.used += len(body)
	return true
}

// evict drops path from the cache if it is there.
func (c *byteCache) evict(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.entries[path]; ok {
		c.remove(element)
	}
}

func (c *byteCache) remove(element *list.Element) {
	entry := c.recent.Remove(element).(cacheEntry)
	delete(c.entries, entry.path)
	c.used -= len(entry.body)
}
