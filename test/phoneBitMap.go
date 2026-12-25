package test

import (
	"fmt"
	"math/bits"
	"sync/atomic"
)

// ============================================================================
// Bitmap 核心实现
//
// 逻辑视图：bitmap 是一排递增的格子，位号 0,1,2,... 从左往右递增
//
//   逻辑位号: [0] [1] [2] ... [63] [64] ... [127] [128] ... [138] ...
//
// 物理视图：这些位装在一个个 uint64 里，每个 uint64 是一个"数"，
// 数在打印/存储时高位在左、低位在右（位权 2^63 ... 2^1 2^0 从大到小）。
// 所以单个 uint64 内部的位号排列是【左边大、右边小】：
//
//   words[0]                   words[1]                   words[2]
//   ┌────────────────────────┐ ┌────────────────────────┐ ┌────────────────────────┐
//   │位63 位62 ...  位1  位0 │ │位127 位126 ... 位65 位64│ │位191 ... 位138 ... 位128│
//   │2^63 2^62 ...  2^1  2^0 │ │2^63       ...  2^1  2^0 │ │2^63  ... 2^10  ... 2^0 │
//   └────────────────────────┘ └────────────────────────┘ └────────────────────────┘
//            ↑ 注意：每个 uint64 内部，位 0（个位 2^0）在最右边
//
// 全局位号与物理位置的换算：
//   全局位号 idx = uint64下标 × 64 + 字内位权指数
//   uint64下标   →  idx >> 6      （等价于 idx / 64，取商）
//   字内位权指数 →  idx & 63      （等价于 idx % 64，取余数）
//   目标位掩码   →  1 << (idx&63) （构造数值 2^(idx&63)，其二进制的 1
//                                  在【从右数第 idx&63 格】）
//
// 例：idx = 138
//   138 >> 6 = 2   → words[2]
//   138 & 63 = 10  → words[2] 中权重 2^10 的位（打印时靠右，从右数第 10 格）
//   验证：2×64 + 10 = 138 ✓
// ============================================================================

type Bitmap struct {
	words []uint64
	size  uint64
}

// NewBitmap 创建能容纳 size 个位的位图，(size+63)>>6 向上取整
func NewBitmap(size uint64) *Bitmap {
	return &Bitmap{
		words: make([]uint64, (size+63)>>6),
		size:  size,
	}
}

// Set 将第 idx 位置 1
func (b *Bitmap) Set(idx uint64) {
	// idx>>6      ：第几个 uint64
	// 1<<(idx&63) ：掩码 = 数值 2^(idx%64)，其 1 在该 uint64 从右数第 (idx%64) 格
	// |=          ：或运算，遇1变1，其他位不动；重复 Set 幂等
	b.words[idx>>6] |= 1 << (idx & 63)
}

// Get 判断第 idx 位是否为 1
func (b *Bitmap) Get(idx uint64) bool {
	// >>(idx&63)：把目标位（从右数第 idx%64 格）移到最右边（第 0 格）
	// &1        ：只保留最右边这一位
	return (b.words[idx>>6]>>(idx&63))&1 == 1
}

// Clear 将第 idx 位清 0（&^ 即 AND NOT，等价于 &= ^mask）
func (b *Bitmap) Clear(idx uint64) {
	b.words[idx>>6] &^= 1 << (idx & 63)
}

// Count 统计所有为 1 的位（POPCNT 硬件指令）
func (b *Bitmap) Count() uint64 {
	var n uint64
	for _, w := range b.words {
		n += uint64(bits.OnesCount64(w))
	}
	return n
}

// SetAtomic 并发安全版：CAS 无锁置位
func (b *Bitmap) SetAtomic(idx uint64) {
	addr := &b.words[idx>>6]
	mask := uint64(1) << (idx & 63)
	for {
		old := atomic.LoadUint64(addr)
		if old&mask != 0 { // 目标位已是 1，直接返回
			return
		}
		if atomic.CompareAndSwapUint64(addr, old, old|mask) {
			return
		}
	}
}

func (b *Bitmap) GetAtomic(idx uint64) bool {
	return (atomic.LoadUint64(&b.words[idx>>6])>>(idx&63))&1 == 1
}

// ============================================================================
// 手机号业务封装
// ============================================================================

const phoneBase = uint64(10000000000)
const phoneSpace = uint64(10000000000) // 100 亿 bit ≈ 1.16 GiB

type PhoneBook struct{ bm *Bitmap }

func NewPhoneBook() *PhoneBook             { return &PhoneBook{bm: NewBitmap(phoneSpace)} }
func (p *PhoneBook) MarkUsed(phone uint64) { p.bm.SetAtomic(phone - phoneBase) }
func (p *PhoneBook) CancelUsed(phone uint64) {
	p.bm.Clear(phone - phoneBase)
}
func (p *PhoneBook) IsUsed(phone uint64) bool { return p.bm.GetAtomic(phone - phoneBase) }
func (p *PhoneBook) Total() uint64            { return p.bm.Count() }

// ============================================================================
// 演示：用 idx=138 验证"位置在右"这个事实
// ============================================================================

func phoneBitMapTest() {
	var idx uint64 = 138
	fmt.Printf("========== 位运算三步拆解（idx=%d）==========\n", idx)
	fmt.Printf("idx 二进制(低8位): %08b\n", idx)
	fmt.Printf("① idx >> 6 = %d  → 落在 words[%d]（138/64 的商）\n", idx>>6, idx>>6)
	fmt.Printf("② idx & 63 = %d → 权重 2^%d 的位（138%%64 的余数）\n", idx&63, idx&63)
	fmt.Printf("③ 掩码 1<<%d = %064b\n", idx&63, uint64(1)<<(idx&63))
	fmt.Printf("   注意看：掩码的 1 在【从右数第 %d 格】，即打印结果的右侧区域\n\n", idx&63)

	bm := NewBitmap(200)
	bm.Set(idx)
	fmt.Printf("Set(138) 后 words[2] = %064b\n", bm.words[2])
	fmt.Printf("           从右数第10格 ↑ 被点亮（位138 = words[2] 的 2^10 位）\n")
	fmt.Printf("Get(138) = %v, Get(137) = %v, Get(139) = %v\n\n",
		bm.Get(138), bm.Get(137), bm.Get(139))

	bm.Clear(idx)
	fmt.Printf("Clear(138) 后 words[2] = %064b（已擦除）\n\n", bm.words[2])

	// ---------- 手机号业务演示 ----------
	pb := NewPhoneBook()
	pb.MarkUsed(13800138000)
	pb.MarkUsed(13912345678)
	pb.MarkUsed(13800138000) // 重复标记，验证幂等去重

	fmt.Println("========== 手机号标记演示 ==========")
	for _, phone := range []uint64{13800138000, 13912345678, 13700000000} {
		fmt.Printf("手机号 %d 已使用? %v\n", phone, pb.IsUsed(phone))
	}
	fmt.Printf("标记总数: %d（重复被去重，应为 2）\n", pb.Total())

	pb.CancelUsed(13800138000)
	fmt.Printf("注销 13800138000 后: IsUsed=%v, Total=%d\n",
		pb.IsUsed(13800138000), pb.Total())
}
