// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"sync"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/transcript"
)

// 宿主通道（Context.Live）的简便入口：ci.job 与外部执行器在每一步的开始与结束调用。没有通道时什么都不做。

func liveStarted(c *Context, index int, name string) {
	if c.Live != nil {
		c.Live.StepStarted(index, name)
	}
}

func liveFinished(c *Context, index int, name, conclusion string) {
	if c.Live != nil {
		c.Live.StepFinished(index, name, conclusion)
	}
}

// newMasker 登记若干个不占上限的值（任务接口的令牌、取到的密钥明文）。
func newMasker(values ...string) *masker {
	m := &masker{}
	for _, v := range values {
		m.Add(v)
	}
	return m
}

// liveTap 把一步的子进程输出交给宿主通道（isolation.RunSpec.Output）：先经一个打码器——调用方把这一步环境里的密钥值
// 登记进去——再按 stdout / stderr 分开交给。没有通道时 newLiveTap 返回 nil（后端按没有入口处理）。
//
// stdout 与 stderr 各有一个协程在抄，WriteOutput 会被并发调用：压着的尾巴按流各记各的，共用一把锁。
type liveTap struct {
	live transcript.Sink
	mask *masker
	step int

	mu   sync.Mutex
	held map[string][]byte // 每一路压着的尾巴（密钥可能正好被切在两段的接缝上，见 masker.filter）
}

// NewLiveTap 给第 step 步准备输出入口；mask 可为空（没有要打码的值）。
func newLiveTap(live transcript.Sink, step int, mask *masker) *liveTap {
	if live == nil {
		return nil
	}
	return &liveTap{live: live, mask: mask, step: step, held: map[string][]byte{}}
}

// WriteOutput 实现 isolation.OutputSink：收不下来的输出丢掉就是了，不让子进程因此出错。
func (t *liveTap) WriteOutput(stream string, p []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out, keep := t.mask.filter(t.held[stream], p)
	if len(keep) == 0 {
		delete(t.held, stream)
	} else {
		t.held[stream] = keep
	}
	if len(out) > 0 {
		t.live.Output(t.step, liveStream(stream), out)
	}
}

// release 是这一步结束时的收尾：两路压着的尾巴没有后文了，打码之后全部放出。
func (t *liveTap) release() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for stream, held := range t.held {
		if out := t.mask.release(held); len(out) > 0 {
			t.live.Output(t.step, liveStream(stream), out)
		}
		delete(t.held, stream)
	}
}

// liveStream 把隔离后端的流名换成宿主通道的。
func liveStream(stream string) string {
	if stream == isolation.StreamErr {
		return transcript.StreamStderr
	}
	return transcript.StreamStdout
}
