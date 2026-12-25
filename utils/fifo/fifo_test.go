package fifo_test

import (
	"sync"
	"testing"
	"zvv/utils/fifo"
)

func TestCapacityAndUpdate(t *testing.T) {
	for _, capacity := range []int{-1, 0, 1, 3} {
		c := fifo.New[string, int](capacity)
		if value, ok := c.Get("missing"); ok || value != 0 {
			t.Fatalf("missing key: got (%d, %v)", value, ok)
		}
		c.Put("a", 1)
		c.Put("a", 2)
		if capacity <= 0 {
			if c.Len() != 0 {
				t.Fatal("disabled cache retained an entry")
			}
			if _, ok := c.Get("a"); ok {
				t.Fatal("disabled cache returned a value")
			}
			continue
		}
		if value, ok := c.Get("a"); !ok || value != 2 || c.Len() != 1 {
			t.Fatalf("update: got (%d, %v), len=%d", value, ok, c.Len())
		}
		for i := 0; i < 20; i++ {
			c.Put(string(rune('b'+i)), i)
		}
		if c.Len() != capacity {
			t.Fatalf("len=%d, want %d", c.Len(), capacity)
		}
	}
	var zero fifo.Cache[string, int]
	zero.Put("a", 1)
	if _, ok := zero.Get("a"); ok || zero.Len() != 0 {
		t.Fatal("zero value retained an entry")
	}
}

func TestConcurrentAccess(t *testing.T) {
	c := fifo.New[int, int](8)
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				c.Put(worker, i)
				c.Get(worker)
				c.Len()
			}
		}(worker)
	}
	wg.Wait()
	if c.Len() != 8 {
		t.Fatalf("len=%d, want 8", c.Len())
	}
	for key := 0; key < 8; key++ {
		if value, ok := c.Get(key); !ok || value != 99 {
			t.Fatalf("key %d: got (%d, %v)", key, value, ok)
		}
	}
}

func TestEvictionOrder(t *testing.T) {
	for _, update := range []bool{false, true} {
		c := fifo.New[string, int](2)
		c.Put("a", 1)
		c.Put("b", 2)
		if update {
			c.Put("a", 10)
		} else {
			c.Get("a")
		}
		c.Get("missing")
		c.Put("c", 3)
		if _, ok := c.Get("a"); ok {
			t.Fatal("wrong entry evicted")
		}
		if _, ok := c.Get("b"); !ok {
			t.Fatal("survivor missing")
		}
		if value, ok := c.Get("c"); !ok || value != 3 {
			t.Fatal("new entry missing")
		}
	}
}
