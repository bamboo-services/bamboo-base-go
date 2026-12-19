package scheduler

import "time"

// Ticker 定义可停止的周期节拍器接口，便于测试注入可控假时钟。
type Ticker interface {
	// C 返回周期节拍通知通道。
	C() <-chan time.Time
	// Stop 停止节拍器并释放关联资源。
	Stop()
}

// Clock 定义调度器读取墙钟时刻与创建周期节拍器的抽象接口。
type Clock interface {
	// Now 返回当前墙钟时刻。
	Now() time.Time
	// NewTicker 按指定周期 d 创建周期节拍器。
	NewTicker(d time.Duration) Ticker
}

// SystemClock 是基于 Go 标准库 time 包的默认系统时钟实现。
type SystemClock struct{}

// Now 返回当前 UTC 墙钟时刻。
func (SystemClock) Now() time.Time {
	return time.Now().UTC()
}

// NewTicker 创建基于 [time.NewTicker] 的标准节拍器。
func (SystemClock) NewTicker(d time.Duration) Ticker {
	return &systemTicker{ticker: time.NewTicker(d)}
}

type systemTicker struct {
	ticker *time.Ticker
}

func (t *systemTicker) C() <-chan time.Time {
	return t.ticker.C
}

func (t *systemTicker) Stop() {
	t.ticker.Stop()
}
