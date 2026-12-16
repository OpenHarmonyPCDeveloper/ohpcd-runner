// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package isolation

import (
	"context"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

// 结束一个步骤时要连同后代一起结束：cmd.exe 启动 ping，ping 攥着输出管道。
// 只结束 cmd.exe 时，Wait 要等到 WaitDelay 才返回，管道也一直有写入端；整棵树结束时两者都立刻了结。
func TestKillGroupEndsDescendants(t *testing.T) {
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skip("PATH 上没有 ping")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "cmd", "/c", "ping", "-n", "60", "127.0.0.1")
	cmd.Stdout = w
	setProcessGroup(cmd)
	cmd.Cancel = func() error { return killGroup(cmd.Process) }
	cmd.WaitDelay = 3 * time.Second
	if err := startCmd(cmd); err != nil {
		t.Fatal(err)
	}

	// 等 ping 自己写出第一段输出，再取消：这时它已经起来并攥住了管道
	first := make(chan error, 1)
	go func() {
		buf := make([]byte, 256)
		_, err := r.Read(buf)
		first <- err
	}()
	select {
	case err := <-first:
		if err != nil {
			t.Fatalf("读 ping 的输出：%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ping 没有输出")
	}

	killed := time.Now()
	cancel()
	waitErr := cmd.Wait()
	afterWait(cmd)
	elapsed := time.Since(killed)
	if elapsed > 2*time.Second {
		t.Errorf("后代还攥着管道：Wait 等了 %v 才返回（%v）", elapsed, waitErr)
	}

	// Runner 自己这份写入端关掉之后，管道上不该再有写入端：有，说明后代还在
	_ = w.Close()
	closed := make(chan error, 1)
	go func() {
		buf := make([]byte, 256)
		for {
			_, err := r.Read(buf)
			if err != nil {
				closed <- err
				return
			}
		}
	}()
	select {
	case err := <-closed:
		if err != io.EOF {
			t.Errorf("读管道的结尾：%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("步骤结束后管道上还有写入端：后代进程还在")
	}
	if len(jobs) != 0 {
		t.Errorf("作业对象的句柄没有放掉：%d 个", len(jobs))
	}
}
