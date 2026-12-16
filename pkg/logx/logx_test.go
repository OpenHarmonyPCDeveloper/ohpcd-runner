// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package logx

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRedactor(t *testing.T) {
	r := NewRedactor()
	r.Add("short", "npm_secret_value_xyz", "")
	if s := r.Scrub("x short npm_secret_value_xyz y"); s != "x short *** y" {
		t.Errorf("只遮蔽登记过的长值：%q", s)
	}
	r.Add("ghp_secret_value_abc")
	if s := r.Scrub("a=ghp_secret_value_abc;b=npm_secret_value_xyz"); s != "a=***;b=***" {
		t.Errorf("多值遮蔽不对：%q", s)
	}
	r.Forget("ghp_secret_value_abc")
	if s := r.Scrub("a=ghp_secret_value_abc;b=npm_secret_value_xyz"); s != "a=ghp_secret_value_abc;b=***" {
		t.Errorf("Forget 后不该再遮：%q", s)
	}
}

func TestLoggerLevelsAndScrub(t *testing.T) {
	red := NewRedactor()
	red.Add("tok_secret_value_123")
	var buf bytes.Buffer
	l := New(&buf, Info, red)
	l.Debug("看不见")
	l.Info("看得见", "a", 1, "b", "x")
	l.Warn("带密钥", "token", "tok_secret_value_123")
	out := buf.String()
	if strings.Contains(out, "看不见") {
		t.Error("低于级别的日志不该输出")
	}
	if !strings.Contains(out, "INFO 看得见 ") || !strings.Contains(out, `"a":1`) || !strings.Contains(out, `"b":"x"`) {
		t.Errorf("格式不对：%q", out)
	}
	if strings.Contains(out, "tok_secret_value_123") || !strings.Contains(out, "***") {
		t.Errorf("整行应过遮蔽器：%q", out)
	}
	if len(strings.Split(strings.TrimSpace(out), "\n")) != 2 {
		t.Errorf("应为两行：%q", out)
	}
	if l.Writer() != &buf || l.Redactor() != red {
		t.Error("Writer / Redactor 访问器不对")
	}
}

func TestLoggerConcurrent(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, Debug, NewRedactor())
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				l.Info("line", "n", n)
			}
		}(i)
	}
	wg.Wait()
	if n := strings.Count(buf.String(), "\n"); n != 1600 {
		t.Errorf("并发写下应每条一行，实际 %d 行", n)
	}
}

func TestParseLevel(t *testing.T) {
	for s, want := range map[string]bool{"debug": true, "info": true, "warn": true, "warning": true, "error": true, "": true, "INFO": true, " verbose ": false} {
		if _, ok := ParseLevel(s); ok != want {
			t.Errorf("ParseLevel(%q) = %v", s, ok)
		}
	}
	if !(Debug < Info && Info < Warn && Warn < Error) {
		t.Error("级别顺序不对")
	}
}

func TestClip(t *testing.T) {
	if Clip("abc", 5) != "abc" {
		t.Error("短串不该变")
	}
	if got := Clip(strings.Repeat("a", 100), 10); len(got) != 10 || !strings.HasSuffix(got, "…") {
		t.Errorf("应截到 n 字节并以 … 结尾：%q", got)
	}
	if got := Clip("中文字符串中文字符串", 9); len([]rune(got)) != 3 || !strings.HasSuffix(got, "…") {
		t.Errorf("应按 rune 边界截：%q", got)
	}
}

func TestTail(t *testing.T) {
	if Tail("abc", 5) != "abc" {
		t.Error("短串不该变")
	}
	if got := Tail(strings.Repeat("a", 90)+"end", 10); len(got) != 10 || !strings.HasPrefix(got, "…") || !strings.HasSuffix(got, "end") {
		t.Errorf("应留末尾 n 字节并以 … 开头：%q", got)
	}
	if got := Tail("中文字符串中文字符串", 9); len([]rune(got)) != 3 || !strings.HasPrefix(got, "…") {
		t.Errorf("应按 rune 边界留尾：%q", got)
	}
}

func TestDropWriterNeverBlocks(t *testing.T) {
	release := make(chan struct{})
	slow := &gateWriter{gate: release}
	dw := NewDropWriter(slow, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 5000; i++ {
			_, _ = dw.Write([]byte("line\n"))
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("下游不读时 Write 不该阻塞")
	}
	if dw.Dropped.Load() == 0 {
		t.Error("队列满了应当丢行并计数")
	}
	close(release)
	dw.Flush()
	dw.Close()
	slow.mu.Lock()
	defer slow.mu.Unlock()
	if !strings.HasSuffix(slow.out.String(), "line\n") {
		t.Error("Close 前应把队列里的行写完")
	}
}

func TestDropWriterPartialLines(t *testing.T) {
	var buf bytes.Buffer
	dw := NewDropWriter(&buf, 64)
	_, _ = dw.Write([]byte("ab"))
	_, _ = dw.Write([]byte("cd\nef"))
	dw.Close()
	if buf.String() != "abcd\nef" {
		t.Errorf("半行应拼起来再放行：%q", buf.String())
	}
}

type gateWriter struct {
	gate chan struct{}
	mu   sync.Mutex
	out  bytes.Buffer
}

func (g *gateWriter) Write(p []byte) (int, error) {
	<-g.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.out.Write(p)
}
