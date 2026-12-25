// Timer 可以多次获取分段用时和总用时
// 适合场景：比如某个函数有3个主要功能块，想分别统计3个块的运行时间和总运行时间
// Cost() 返回从上一次调用Cost()到当前的用时，即分段用时
// TotoalCost() 返回从NewTimer()到当前的用时，即总用时

package utils

import (
	"strconv"
	"time"
)

// Timer 计时器类
type Timer struct {
	beginTime time.Time
	lastTime  time.Time
}

// NewTimer 创建一个实例
func NewTimer() *Timer {
	cur := time.Now()
	return &Timer{beginTime: cur, lastTime: cur}
}

// Cost 获取最近一次耗时
func (t *Timer) Cost() float64 {
	cur := time.Now()
	strCost := strconv.FormatFloat(cur.Sub(t.lastTime).Seconds(), 'f', 6, 64)
	cost, _ := strconv.ParseFloat(strCost, 64)

	t.lastTime = time.Now()

	return cost
}

// TotoalCost 获取总耗时
func (t *Timer) TotoalCost() float64 {
	cur := time.Now()
	strCost := strconv.FormatFloat(cur.Sub(t.beginTime).Seconds(), 'f', 6, 64)
	cost, _ := strconv.ParseFloat(strCost, 64)
	return cost
}
