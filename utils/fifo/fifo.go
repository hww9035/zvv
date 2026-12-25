// Package fifo implements a first in, first out cache.
package fifo

import (
	"container/list"
	"sync"
)

type entry[K comparable, V any] struct {
	key   K
	value V
}

// Cache is a concurrency-safe FIFO cache. Do not copy it after first use.
// Its zero value is an empty cache that does not retain entries.
type Cache[K comparable, V any] struct {
	mu       sync.Mutex
	capacity int
	items    map[K]*list.Element
	order    list.List // Oldest insertion at the front.
}

// New creates a cache. A non-positive capacity disables storage.
func New[K comparable, V any](capacity int) *Cache[K, V] {
	return &Cache[K, V]{capacity: capacity, items: make(map[K]*list.Element)}
}

// Get returns a value without changing insertion order. It runs in O(1) time.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[key]; ok {
		return e.Value.(*entry[K, V]).value, true
	}
	var zero V
	return zero, false
}

// Put inserts or updates a value. Updates preserve the original insertion order.
// When full, it evicts the oldest insertion. It runs in O(1) time.
func (c *Cache[K, V]) Put(key K, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.capacity <= 0 {
		return
	}
	if e, ok := c.items[key]; ok {
		e.Value.(*entry[K, V]).value = value
		return
	}
	if len(c.items) == c.capacity {
		e := c.order.Front()
		delete(c.items, e.Value.(*entry[K, V]).key)
		c.order.Remove(e)
	}
	c.items[key] = c.order.PushBack(&entry[K, V]{key: key, value: value})
}

// Len returns the number of stored entries.
func (c *Cache[K, V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}
