// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package logx

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// 按大小轮转的日志写入器。
//
// Runner 的日志要长期写进同一个文件，不轮转的话会一直长下去。这个写入器在文件写到上限时换一个新文件：
// 旧的 runner.log 改名成 runner.log.1，原来的 runner.log.1 改成 runner.log.2，以此类推，超过保留个数的最旧一份删掉。
// 只保留最近 Keep 份旧文件。
//
// 写入由一把锁串行化：轮转过程中（关文件、改名、开新文件）不会有第二个写入方插进来，所以不丢行。
// 调用方要保证同一个日志文件只有这一个写入器在用（多个进程写同一个文件时，改名之后别的进程还会写到
// 改了名的那个文件里去）。
type RotatingWriter struct {
	mu   sync.Mutex
	path string
	max  int64
	keep int
	f    *os.File
	size int64 // 当前文件已经写了多少字节
}

// NewRotatingWriter 打开（或续写）path。maxBytes 是单个文件的上限（小于 64 KiB 按 64 KiB 算），
// keep 是保留的旧文件个数（小于 1 按 1 算）。
func NewRotatingWriter(path string, maxBytes int64, keep int) (*RotatingWriter, error) {
	if maxBytes < 64<<10 {
		maxBytes = 64 << 10
	}
	if keep < 1 {
		keep = 1
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &RotatingWriter{path: path, max: maxBytes, keep: keep, f: f, size: st.Size()}, nil
}

// Write 写入一段内容；写完后文件到了上限就轮转。轮转本身出错时内容已经写出去了，不因此报错。
func (w *RotatingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		// 上一次轮转没能打开新文件：再试一次
		if err := w.reopen(); err != nil {
			return 0, err
		}
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	if err == nil && w.size >= w.max {
		w.rotate()
	}
	return n, err
}

// reopen 重新打开当前日志文件（续写）。
func (w *RotatingWriter) reopen() error {
	f, err := os.OpenFile(w.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	w.f, w.size = f, st.Size()
	return nil
}

// rotate 换新文件：关掉当前文件，旧文件依次往后挪一位，再打开新的。调用方持有锁。
//
// 任何一步失败都退回到「继续写原来的文件」：内容不丢，只是文件会超过上限，等再写了半个上限之后才再试一次。
func (w *RotatingWriter) rotate() {
	old := w.f
	_ = old.Close()
	w.f = nil
	if w.shift() == nil {
		f, err := os.OpenFile(w.path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err == nil {
			w.f, w.size = f, 0
			return
		}
	}
	if err := w.reopen(); err == nil {
		// 还是写原来的文件（可能是改名没成，原来的文件还在）；过一阵再试
		w.size = w.max / 2
	}
}

// shift 把 runner.log 改成 runner.log.1，原来的 .1 改成 .2……最旧的一份删掉。
func (w *RotatingWriter) shift() error {
	_ = os.Remove(w.older(w.keep))
	for i := w.keep - 1; i >= 1; i-- {
		if err := os.Rename(w.older(i), w.older(i+1)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return os.Rename(w.path, w.older(1))
}

// older 返回第 n 份旧文件的名字（n 从 1 开始，1 是最近的一份）。
func (w *RotatingWriter) older(n int) string { return fmt.Sprintf("%s.%d", w.path, n) }

// Close 关闭文件。之后不能再写。
func (w *RotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}
