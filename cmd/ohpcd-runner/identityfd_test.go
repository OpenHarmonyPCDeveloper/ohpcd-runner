// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/identchan"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/runner"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// withoutRunnerEnv 清掉所有 OHPCD_RUNNER_* 环境变量（用例结束后原样恢复），让用例只受命令行参数影响。
func withoutRunnerEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(k, config.EnvPrefix) {
			continue
		}
		v := os.Getenv(k)
		os.Unsetenv(k)
		t.Cleanup(func() { _ = os.Setenv(k, v) })
	}
}

// statusArgs 是 run / status 类用例的基础参数：状态目录与任务目录都在临时目录里，主机名写死。
func statusArgs(t *testing.T, extra ...string) []string {
	t.Helper()
	dir := t.TempDir()
	return append([]string{"--state-dir", dir, "--work-root", filepath.Join(dir, "work"), "--hostname", "test-host"}, extra...)
}

/* ───────── --identity-fd ───────── */

// TestExpandIdentityFD：不带取值的 --identity-fd 补成缺省编号 3；带了取值的原样保留。
func TestExpandIdentityFD(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"只有参数本身", []string{"--identity-fd"}, []string{"--identity-fd=3"}},
		{"后面是别的参数", []string{"--identity-fd", "--json"}, []string{"--identity-fd=3", "--json"}},
		{"后面是别的参数的取值", []string{"--identity-fd", "--state-dir", "x"}, []string{"--identity-fd=3", "--state-dir", "x"}},
		{"取值与参数分开写", []string{"--identity-fd", "5"}, []string{"--identity-fd", "5"}},
		{"取值与参数连着写", []string{"--identity-fd=7"}, []string{"--identity-fd=7"}},
		{"没有这个参数", []string{"--json", "--state-dir", "x"}, []string{"--json", "--state-dir", "x"}},
		{"出现在别的参数之后", []string{"--json", "--identity-fd"}, []string{"--json", "--identity-fd=3"}},
	}
	for _, c := range cases {
		if got := expandIdentityFD(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s：%v 应变成 %v，实际 %v", c.name, c.in, c.want, got)
		}
	}
}

// TestIdentityFDFlag：编号缺省 3；小于 3 或不是整数是配置错误；环境变量 OHPCD_RUNNER_IDENTITY_FD 等价，命令行优先；
// 不带这个参数就是文件模式。
func TestIdentityFDFlag(t *testing.T) {
	withoutRunnerEnv(t)
	parse := func(name string, extra ...string) (*cli, error) {
		c, err := newCLI(name, statusArgs(t, extra...))
		if err != nil {
			return nil, err
		}
		return c, c.cfg.Validate(false)
	}
	// 不带这个参数 = 文件模式
	c, err := parse("run")
	if err != nil {
		t.Fatalf("缺省配置不该报错：%v", err)
	}
	if c.cfg.IdentityFD != "" {
		t.Errorf("不带 --identity-fd 时应为文件模式，实际 %q", c.cfg.IdentityFD)
	}
	// 不带取值 = 3
	if c, err = parse("run", "--identity-fd"); err != nil || c.cfg.IdentityFD != "3" {
		t.Errorf("不带取值的 --identity-fd 应是 3，实际 %q（%v）", c.cfg.IdentityFD, err)
	}
	// 带取值
	for _, args := range [][]string{{"--identity-fd", "4"}, {"--identity-fd=9"}} {
		if c, err = parse("run", args...); err != nil {
			t.Errorf("%v 不该报错：%v", args, err)
		} else if want := strings.TrimPrefix(args[len(args)-1], "--identity-fd="); c.cfg.IdentityFD != want {
			t.Errorf("%v 应是编号 %s，实际 %q", args, want, c.cfg.IdentityFD)
		}
	}
	// 小于 3（0、1、2 是标准输入输出）或不是整数：配置错误，报错里说这一项怎么写、不回显别的
	for _, v := range []string{"0", "1", "2", "-1"} {
		if _, err = parse("run", "--identity-fd", v); err == nil || !strings.Contains(err.Error(), "identity-fd") || !strings.Contains(err.Error(), "3") {
			t.Errorf("编号 %s 应是配置错误并说明要求，实际 %v", v, err)
		}
	}
	if _, err = parse("run", "--identity-fd", "abc"); err == nil {
		t.Error("不是整数的编号应是配置错误")
	}
	// 环境变量等价；命令行优先
	t.Setenv(config.EnvPrefix+"IDENTITY_FD", "6")
	if c, err = parse("run"); err != nil || c.cfg.IdentityFD != "6" {
		t.Errorf("环境变量给的编号应是 6，实际 %q（%v）", c.cfg.IdentityFD, err)
	}
	if c, err = parse("run", "--identity-fd", "5"); err != nil || c.cfg.IdentityFD != "5" {
		t.Errorf("命令行应覆盖环境变量，实际 %q（%v）", c.cfg.IdentityFD, err)
	}
	t.Setenv(config.EnvPrefix+"IDENTITY_FD", "2")
	if _, err = parse("run"); err == nil {
		t.Error("环境变量给了小于 3 的编号也应是配置错误")
	}
	t.Setenv(config.EnvPrefix+"IDENTITY_FD", "not-a-number")
	if _, err = parse("run"); err == nil {
		t.Error("环境变量给了不是整数的编号也应是配置错误")
	}
	// run / status / register 都认这个参数；别的子命令不认
	withoutRunnerEnv(t)
	for _, name := range []string{"status", "register"} {
		if c, err = newCLI(name, statusArgs(t, "--identity-fd")); err != nil || c.cfg.IdentityFD != "3" {
			t.Errorf("%s 应认 --identity-fd（缺省 3），实际 %q（%v）", name, c.cfg.IdentityFD, err)
		}
	}
	if _, err = newCLI("version", []string{"--identity-fd"}); err == nil {
		t.Error("version 不该认 --identity-fd")
	}
}

// TestUsageMentionsIdentityChannel：用法里写着身份通道模式、它的退出码、系统调用过滤的开关与网络自检。
func TestUsageMentionsIdentityChannel(t *testing.T) {
	var w strings.Builder
	usage(&w)
	for _, word := range []string{"--identity-fd", config.EnvPrefix + "IDENTITY_FD", "身份通道模式", "· 6 身份通道断开", "OHPCD_RUNNER_NO_SEAL=1", "seal", "netcheck", "退出码：0 成功"} {
		if !strings.Contains(w.String(), word) {
			t.Errorf("用法里没有 %q", word)
		}
	}
}

// TestExitForIdentityChannel：身份通道断开（包括包在别的错误里的）退出码是 6；别的错误的退出码不受影响。
func TestExitForIdentityChannel(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{runner.ErrIdentityChannel, exitIdentityChannel},
		{identchan.ErrClosed, exitIdentityChannel},
		{fmt.Errorf("认领：%w", runner.ErrIdentityChannel), exitIdentityChannel},
		{nil, exitOK},
		{runner.ErrTaskFailed, exitTaskFail},
		{config.ErrConfig, exitConfig},
		{runner.ErrNeedTicket, exitNeedTicket},
		{errors.New("模拟：连不上控制面"), exitInfra},
	}
	if exitIdentityChannel != 6 {
		t.Errorf("身份通道断开的退出码应为 6，实际 %d", exitIdentityChannel)
	}
	for _, c := range cases {
		if got := exitFor(c.err); got != c.want {
			t.Errorf("%v 的退出码应为 %d，实际 %d", c.err, c.want, got)
		}
	}
}

/* ───────── 票据文件未能删除 ───────── */

// statusJSON 跑一次 `status --json`，返回输出。
func statusJSON(t *testing.T, stateDir string) map[string]any {
	t.Helper()
	var out, errOut bytes.Buffer
	dir := t.TempDir()
	code := cmdStatus([]string{"--json", "--state-dir", stateDir, "--work-root", filepath.Join(dir, "work"), "--hostname", "test-host"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("status 的退出码应为 %d，实际 %d；stderr：%s", exitOK, code, errOut.String())
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatalf("status --json 的输出不是 JSON：%v（%s）", err, out.String())
	}
	return m
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestStatusReportsTicketFileNotRemoved：`status --json` 里有 ticket_file_not_removed——
// 没有记号是 false；记号在、票据文件还在是 true 并带它的路径；票据文件已经清掉是 false，记号顺手去掉。
func TestStatusReportsTicketFileNotRemoved(t *testing.T) {
	withoutRunnerEnv(t)
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	ticket := filepath.Join(dir, "ticket.txt")

	m := statusJSON(t, state)
	if v, ok := m["ticket_file_not_removed"]; !ok || v != false {
		t.Errorf("没有记号时 ticket_file_not_removed 应为 false，实际 %#v", v)
	}
	if _, ok := m["ticket_file"]; ok {
		t.Errorf("没有未能删除的票据时不该有 ticket_file 字段，实际 %v", m["ticket_file"])
	}

	// 登记成功但票据文件没能删掉：留了记号，票据文件还在
	writeFile(t, ticket, "placeholder-ticket")
	if err := noteTicketNotRemoved(state, ticket, "模拟：设备或资源忙"); err != nil {
		t.Fatal(err)
	}
	m = statusJSON(t, state)
	if v, ok := m["ticket_file_not_removed"]; !ok || v != true {
		t.Errorf("票据文件没能删除时 ticket_file_not_removed 应为 true，实际 %#v", v)
	}
	if m["ticket_file"] != ticket {
		t.Errorf("ticket_file 应是那个票据文件的路径，实际 %#v", m["ticket_file"])
	}
	if strings.Contains(fmt.Sprint(m), "placeholder-ticket") {
		t.Error("status 的输出里不应出现票据本身")
	}
	// 文本输出里也看得到
	var text bytes.Buffer
	if code := cmdStatus([]string{"--state-dir", state, "--work-root", filepath.Join(t.TempDir(), "work"), "--hostname", "test-host"}, &text, io.Discard); code != exitOK {
		t.Fatalf("status 的退出码应为 %d，实际 %d", exitOK, code)
	}
	if !strings.Contains(text.String(), "票据") || !strings.Contains(text.String(), "未能删除") || !strings.Contains(text.String(), ticket) {
		t.Errorf("文本输出里应有「票据文件未能删除」与它的路径，实际 %s", text.String())
	}

	// 宿主或用户手工把票据文件清掉了：不再算，记号顺手去掉
	os.Remove(ticket)
	m = statusJSON(t, state)
	if v, _ := m["ticket_file_not_removed"]; v != false {
		t.Errorf("票据文件已经清掉时 ticket_file_not_removed 应为 false，实际 %#v", v)
	}
	if _, err := os.Stat(filepath.Join(state, ticketNotRemovedFile)); !os.IsNotExist(err) {
		t.Errorf("票据文件清掉之后记号也应去掉，实际 err=%v", err)
	}
}

// TestRemoveTicketAfterRegister：登记成功之后票据文件从盘上拿掉；删不掉时留记号（status 据此报「未能删除」），
// 之后删掉了就把记号去掉。没有配票据文件时什么都不做。
func TestRemoveTicketAfterRegister(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	var logged bytes.Buffer
	log := logx.New(&logged, logx.Info, nil) // 直接写进缓冲区（不经过排队的写入器）
	k := &config.Config{StateDir: state}

	// 没有配票据文件：什么都不做（也不建状态目录）
	removeTicketAfterRegister(k, log)()
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("没有配票据文件时不应动状态目录，实际 err=%v", err)
	}

	// 票据文件删不掉（这里让它是一个非空的目录）：留记号
	k.TicketFile = filepath.Join(dir, "ticket")
	if err := os.MkdirAll(filepath.Join(k.TicketFile, "inner"), 0o700); err != nil {
		t.Fatal(err)
	}
	removeTicketAfterRegister(k, log)()
	if path, ok := ticketNotRemoved(state); !ok || path != k.TicketFile {
		t.Errorf("票据删不掉时应留记号，实际 %q（%v）", path, ok)
	}
	if !strings.Contains(logged.String(), "票据文件删除失败") {
		t.Errorf("应记一条「票据文件删除失败」，实际 %s", logged.String())
	}
	var note ticketNote
	if b, err := os.ReadFile(filepath.Join(state, ticketNotRemovedFile)); err != nil || json.Unmarshal(b, &note) != nil {
		t.Fatalf("读不出记号：%v", err)
	}
	// 记号里只有票据文件的路径、出错的原因与时间，没有票据本身
	if note.Path != k.TicketFile || note.Error == "" || note.At == "" {
		t.Errorf("记号里应有票据文件的路径、原因与时间，实际 %+v", note)
	}

	// 票据文件已经不在了：记号去掉
	os.RemoveAll(k.TicketFile)
	removeTicketAfterRegister(k, log)()
	if _, err := os.Stat(filepath.Join(state, ticketNotRemovedFile)); !os.IsNotExist(err) {
		t.Errorf("票据文件不在了时应去掉记号，实际 err=%v", err)
	}

	// 正常情况：票据文件被删掉，没有留记号
	k.TicketFile = filepath.Join(dir, "ticket.txt")
	writeFile(t, k.TicketFile, "placeholder-ticket")
	removeTicketAfterRegister(k, log)()
	if _, err := os.Stat(k.TicketFile); !os.IsNotExist(err) {
		t.Errorf("登记成功之后票据文件应被删掉，实际 err=%v", err)
	}
	if _, ok := ticketNotRemoved(state); ok {
		t.Error("票据文件删掉了就不该有记号")
	}
}

// 身份通道模式下票据经通道向工位应用要：即使同时配了 --ticket-file，登记之后也不去动盘上的票据文件，更不会留「未能删除」的记号。
func TestChannelModeDoesNotTouchTicketFile(t *testing.T) {
	dir := t.TempDir()
	var logged bytes.Buffer
	log := logx.New(&logged, logx.Info, nil)
	ticket := filepath.Join(dir, "ticket.txt")
	writeFile(t, ticket, "placeholder-ticket")
	k := &config.Config{StateDir: filepath.Join(dir, "state"), TicketFile: ticket, IdentityFD: "3"}

	removeTicketAfterRegister(k, log)()

	if b, err := os.ReadFile(ticket); err != nil || string(b) != "placeholder-ticket" {
		t.Errorf("身份通道模式下票据文件应原样留着，实际 %q（%v）", b, err)
	}
	if _, err := os.Stat(k.StateDir); !os.IsNotExist(err) {
		t.Errorf("身份通道模式下不应在状态目录里留记号，实际 err=%v", err)
	}
	if logged.Len() != 0 {
		t.Errorf("不应有日志，实际 %s", logged.String())
	}
}
