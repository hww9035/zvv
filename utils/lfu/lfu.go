// Package lfu implements a least frequently used cache.
package lfu

import (
	"container/list"
	"sync"
)

type entry[K comparable, V any] struct {
	key       K
	value     V
	frequency uint64
	position  *list.Element
}

// Cache is a concurrency-safe LFU cache. Ties use least recently used order.
// Do not copy it after first use. Its zero value does not retain entries.
type Cache[K comparable, V any] struct {
	mu       sync.Mutex
	capacity int
	minimum  uint64
	items    map[K]*entry[K, V]
	buckets  map[uint64]*list.List // Most recently used at each bucket's front.
}

// New creates a cache. A non-positive capacity disables storage.
func New[K comparable, V any](capacity int) *Cache[K, V] {
	return &Cache[K, V]{capacity: capacity, items: make(map[K]*entry[K, V]), buckets: make(map[uint64]*list.List)}
}

// Get returns a value and increments its frequency on a hit. It runs in O(1) time.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[key]; ok {
		c.touch(e)
		return e.value, true
	}
	var zero V
	return zero, false
}

// Put inserts a value with frequency one, or updates it and increments its
// frequency. When full, it evicts the least frequent entry, breaking ties by
// least recent use. It runs in O(1) time.
func (c *Cache[K, V]) Put(key K, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.capacity <= 0 {
		return
	}
	if e, ok := c.items[key]; ok {
		e.value = value
		c.touch(e)
		return
	}
	if len(c.items) == c.capacity {
		bucket := c.buckets[c.minimum]
		oldest := bucket.Back()
		delete(c.items, oldest.Value.(*entry[K, V]).key)
		bucket.Remove(oldest)
		if bucket.Len() == 0 {
			delete(c.buckets, c.minimum)
		}
	}
	e := &entry[K, V]{key: key, value: value, frequency: 1}
	c.add(e)
	c.items[key] = e
	c.minimum = 1
}

// Len returns the number of stored entries.
func (c *Cache[K, V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

// touch and add require the caller to hold mu.
func (c *Cache[K, V]) touch(e *entry[K, V]) {
	bucket := c.buckets[e.frequency]
	// Saturate rather than wrapping a very hot entry's frequency to zero.
	if e.frequency == ^uint64(0) {
		bucket.MoveToFront(e.position)
		return
	}
	bucket.Remove(e.position)
	if bucket.Len() == 0 {
		delete(c.buckets, e.frequency)
		if c.minimum == e.frequency {
			c.minimum++
		}
	}
	e.frequency++
	c.add(e)
}

func (c *Cache[K, V]) add(e *entry[K, V]) {
	bucket := c.buckets[e.frequency]
	if bucket == nil {
		bucket = list.New()
		c.buckets[e.frequency] = bucket
	}
	e.position = bucket.PushFront(e)
}
