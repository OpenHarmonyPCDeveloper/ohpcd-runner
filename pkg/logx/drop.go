// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package logx

import (
	"errors"
	"io"
	"sync"
	"sync/atomic"
)

// ErrClosed：写入器已经关闭。关闭之后再写不会 panic，这些内容也不会再写出去。
var ErrClosed = errors.New("日志写入器已关闭")

// DropWriter：不阻塞的行输出。
//
// 宿主应用把 Runner 当子进程拉起时，日志走的是一条管道——宿主忘了读，管道缓冲（Linux 64KiB）一满，
// 普通的 Write 就会把整个 Runner 卡死。这里把写盘挪到一条协程上，队列满了直接丢行（计数），
// 任何情况下不让日志堵住主循环。
type DropWriter struct {
	w       io.Writer
	ch      chan string
	done    chan struct{} // 写盘协程退出时关闭
	mu      sync.Mutex
	buf     []byte // 半行缓冲：Write 不保证按行来
	closed  bool   // Close 已经调用过：之后的 Write 丢弃并报 ErrClosed，再次 Close 直接返回
	Dropped atomic.Int64
}

// NewDropWriter 返回不阻塞的写入器；depth 是排队上限（行）。Close 等队列写完。
func NewDropWriter(w io.Writer, depth int) *DropWriter {
	if depth <= 0 {
		depth = 1024
	}
	d := &DropWriter{w: w, ch: make(chan string, depth), done: make(chan struct{})}
	go func() {
		defer close(d.done)
		for line := range d.ch {
			_, _ = io.WriteString(w, line)
		}
	}()
	return d
}

func (d *DropWriter) Write(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		d.Dropped.Add(1)
		return 0, ErrClosed
	}
	d.buf = append(d.buf, p...)
	// 只放完整的行；最后一截没换行的留在 buf 里等下一次
	for {
		i := -1
		for j, c := range d.buf {
			if c == '\n' {
				i = j
				break
			}
		}
		if i < 0 {
			break
		}
		line := string(d.buf[:i+1])
		d.buf = d.buf[i+1:]
		select {
		case d.ch <- line:
		default:
			d.Dropped.Add(1)
		}
	}
	if len(d.buf) > 1<<20 { // 一行就超 1MiB：不让它无限长
		d.buf = nil
	}
	return len(p), nil
}

// Flush 把缓冲里的半行也送出去。
func (d *DropWriter) Flush() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	if len(d.buf) > 0 {
		line := string(d.buf)
		d.buf = nil
		select {
		case d.ch <- line:
		default:
		}
	}
}

// Close 关闭队列并等写盘协程把剩下的行写完。可以重复调用：第二次起直接返回。
// 关闭之后再有 Write 不会 panic（内容丢弃，返回 ErrClosed）。
func (d *DropWriter) Close() {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	var last string
	if len(d.buf) > 0 {
		last = string(d.buf)
		d.buf = nil
	}
	d.mu.Unlock()
	if last != "" {
		select {
		case d.ch <- last:
		default:
			d.Dropped.Add(1)
		}
	}
	close(d.ch)
	<-d.done
}
