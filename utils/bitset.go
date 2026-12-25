package utils

import "sync"

type bitSet struct {
	sync.RWMutex
	data []uint64
}

func newBitSet(size int) *bitSet {
	length := (size + 63) >> 6
	return &bitSet{data: make([]uint64, length)}
}

func (b *bitSet) Set(index int) {
	b.RLock()
	defer b.RUnlock()
	b.data[index>>6] |= 1 << uint(index&63)
}

func (b *bitSet) Test(index int) bool {
	b.RLock()
	defer b.RUnlock()
	return b.data[index>>6]&(1<<uint(index&63)) != 0
}
