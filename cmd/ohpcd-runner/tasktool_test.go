// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package main

// tasktool 的任务树子命令（协议 1.1 的 delegate / ask / request-approval / return）：请求体原样发出，应答的 data 以 JSON
// 打到标准输出；退出码区分「成功」「控制面拒绝」「传输或鉴权失败」「用法错误」。

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTaskToolTreeExitCodes(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		relayed   bool
		body      string
		code      int
		stdoutHas string // 标准输出应包含（"" = 不该有输出）
	}{
		{"成功：data 以 JSON 打到标准输出", 200, false, `{"ok":true,"data":{"delegation_id":"del-1","state":"open"}}`, exitOK, `"delegation_id":"del-1"`},
		{"控制面拒绝：error 对象原样打到标准输出", 422, true,
			`{"ok":false,"data":null,"error":{"code":"delegation_rejected","message":"已达到最大深度 4","delegation_id":"d1","rule_check":[{"rule":"max_depth","ok":false}]}}`,
			exitInfra, `"delegation_id":"d1","rule_check":[{"rule":"max_depth","ok":false}]`},
		{"交还时没有未结束的委派：也是控制面的拒绝", 409, true,
			`{"ok":false,"data":null,"error":{"code":"no_open_delegation","message":"no open delegation"}}`, exitInfra, `"code":"no_open_delegation"`},
		{"已交还工位：租约不在手里，不是控制面的拒绝", 409, false, `{"ok":false,"data":null,"error":{"code":"handed_back","message":"这个任务的租约已经交还控制面"}}`, exitConfig, ""},
		{"令牌无效", 401, false, `{"ok":false,"data":null,"error":{"code":"unauthorized","message":"令牌无效"}}`, exitConfig, ""},
		{"没有这个任务树请求的种类", 403, false, `{"ok":false,"data":null,"error":{"code":"forbidden","message":"这枚令牌不能调 approval"}}`, exitConfig, ""},
		{"请求体太大", 413, false, `{"ok":false,"data":null,"error":{"code":"body_too_large","message":"请求体超过上限"}}`, exitUsage, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var gotPath, gotAuth, gotBody string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
				gotBodyBytes, _ := io.ReadAll(r.Body)
				gotBody = string(gotBodyBytes)
				if c.relayed {
					w.Header().Set("X-Ohpcd-Relayed", "control-plane")
				}
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			file := filepath.Join(t.TempDir(), "body.json")
			body := "{\n  \"requirement\": {\"title\": \"t\", \"body\": \"b\", \"payload\": {\"steps\": []}}\n}"
			if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			var out, errOut bytes.Buffer
			code := taskToolTree("delegate", []string{file}, srv.URL, "tok-1", &out, &errOut)
			if code != c.code {
				t.Errorf("退出码 = %d，want %d；stderr：%s", code, c.code, errOut.String())
			}
			if c.stdoutHas == "" {
				if out.Len() != 0 {
					t.Errorf("这种情况标准输出不该有内容：%q", out.String())
				}
			} else if !strings.Contains(out.String(), c.stdoutHas) {
				t.Errorf("标准输出应包含 %s，实际 %q", c.stdoutHas, out.String())
			}
			// 控制面的拒绝把 error 对象打到标准输出（标准错误留空，免得混进管道）；别的情况出错都在标准错误里说明原因
			if c.code != exitOK && !c.relayed && errOut.Len() == 0 {
				t.Errorf("出错时应在标准错误里说明原因")
			}
			if c.relayed && errOut.Len() != 0 {
				t.Errorf("控制面的拒绝已在标准输出里给出，标准错误不该再有内容：%q", errOut.String())
			}
			// 请求形状：路径、令牌、请求体一个字节都不改
			if gotPath != "/delegate" || gotAuth != "Bearer tok-1" || gotBody != body {
				t.Errorf("请求不对：path=%s auth=%q body=%q", gotPath, gotAuth, gotBody)
			}
			// 成功与被拒绝的输出都是合法的 JSON（脚本可以直接管道给 jq 一类的工具）
			if out.Len() > 0 && !json.Valid(out.Bytes()) {
				t.Errorf("标准输出不是合法的 JSON：%q", out.String())
			}
		})
	}
}

func TestTaskToolTreeTransportFailure(t *testing.T) {
	// 回环接口连不上：与「控制面拒绝」区分开（4 而不是 3）
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()
	file := filepath.Join(t.TempDir(), "body.json")
	_ = os.WriteFile(file, []byte(`{}`), 0o600)
	var out, errOut bytes.Buffer
	if code := taskToolTree("ask", []string{file}, url, "tok", &out, &errOut); code != exitConfig || out.Len() != 0 {
		t.Errorf("连不上回环接口：退出码 = %d（want %d），标准输出 %q", code, exitConfig, out.String())
	}
	// 应答不是信封
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>oops</html>")) }))
	defer srv2.Close()
	if code := taskToolTree("ask", []string{file}, srv2.URL, "tok", &out, &errOut); code != exitConfig {
		t.Errorf("应答不是信封：退出码 = %d，want %d", code, exitConfig)
	}
}

func TestTaskToolTreeUsageErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"data":{}}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	big := filepath.Join(dir, "big.json")
	// 1 MiB 加一个字节：超过读进来的上限
	if err := os.WriteFile(big, bytes.Repeat([]byte(" "), (1<<20)+1), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "not-json.txt"), []byte("{not json"), 0o600)
	for _, c := range []struct {
		name string
		kind string
		rest []string
	}{
		{"没有给请求体", "delegate", nil},
		{"给了两个参数", "delegate", []string{"a", "b"}},
		{"文件不存在", "delegate", []string{filepath.Join(dir, "missing.json")}},
		{"请求体不是 JSON", "ask", []string{filepath.Join(dir, "not-json.txt")}},
		{"请求体超过 1 MiB", "return", []string{big}},
		{"空参数", "return", []string{""}},
	} {
		var out, errOut bytes.Buffer
		if code := taskToolTree(c.kind, c.rest, srv.URL, "tok", &out, &errOut); code != exitUsage || out.Len() != 0 || errOut.Len() == 0 {
			t.Errorf("%s：退出码 = %d（want %d），stdout %q stderr %q", c.name, code, exitUsage, out.String(), errOut.String())
		}
	}
}

func TestTaskToolTreeReadsStdin(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = w.Write([]byte(`{"ok":true,"data":{"task_status":"waiting_children","open_children":2}}`))
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "stdin.json")
	_ = os.WriteFile(file, []byte(`{"intent":"wait_children","summary":{"note":"已委派两件事"}}`), 0o600)
	old := os.Stdin
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	os.Stdin = f
	defer func() { os.Stdin = old; f.Close() }()
	var out, errOut bytes.Buffer
	if code := taskToolTree("return", []string{"-"}, srv.URL, "tok", &out, &errOut); code != exitOK {
		t.Fatalf("退出码 = %d；stderr：%s", code, errOut.String())
	}
	if gotBody != `{"intent":"wait_children","summary":{"note":"已委派两件事"}}` {
		t.Errorf("应从标准输入读请求体：%q", gotBody)
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil || m["task_status"] != "waiting_children" || m["open_children"] != float64(2) {
		t.Errorf("标准输出应是应答的 data：%s", out.String())
	}
}

// TestTaskToolRequestApproval：`ohpcd-runner tasktool request-approval <body.json|->` 走完整的前端（cmdTaskTool：从环境变量
// 取回环接口的地址与令牌）。三种应答（open / not_required / auto_rejected）都是成功：退出 0，应答的 data 以 JSON 写到标准输出，
// 由脚本自己读 state；被控制面拒绝退出 3，请求没有完成退出 4，与另外三个子命令一致。
func TestTaskToolRequestApproval(t *testing.T) {
	const body = "{\n  \"action\": {\"category\": \"publish_external\", \"action\": \"npm publish\", \"target\": \"registry/ohpcd\", \"reason\": \"发布适配包\"}\n}\n"
	file := filepath.Join(t.TempDir(), "approval.json")
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name      string
		status    int
		relayed   bool
		reply     string
		code      int
		stdoutHas string // 标准输出应包含（"" = 不该有输出）
	}{
		{"需要人批准：也是成功，脚本自己读 state", 200, false,
			`{"ok":true,"data":{"question_id":"qa-1","state":"open","task_status":"waiting_answer","deadline_at":"2099-01-01T00:00:00Z"}}`, exitOK, `"state":"open"`},
		{"不需要批准：作业继续", 200, false,
			`{"ok":true,"data":{"question_id":null,"state":"not_required","task_status":"running"}}`, exitOK, `"state":"not_required"`},
		{"被自动拒绝：也是成功，脚本自己读 state", 200, false,
			`{"ok":true,"data":{"question_id":"qa-1","state":"auto_rejected","task_status":"dead_letter"}}`, exitOK, `"state":"auto_rejected"`},
		{"控制面拒绝：error 对象原样打到标准输出", 422, true,
			`{"ok":false,"data":null,"error":{"code":"invalid_argument","message":"action.category 不能为空","future":1}}`, exitInfra, `"code":"invalid_argument"`},
		{"任务不在任务树里：也是控制面的拒绝", 409, true,
			`{"ok":false,"data":null,"error":{"code":"not_in_tree","message":"任务不在任务树里"}}`, exitInfra, `"not_in_tree"`},
		{"task_api 没有列出这个种类：令牌没有这个权限", 403, false,
			`{"ok":false,"data":null,"error":{"code":"forbidden","message":"这枚令牌不能调用 request-approval"}}`, exitConfig, ""},
		{"任务已经交还：租约不在手里", 409, false,
			`{"ok":false,"data":null,"error":{"code":"handed_back","message":"这个任务的租约已经交还控制面"}}`, exitConfig, ""},
		{"令牌无效", 401, false, `{"ok":false,"data":null,"error":{"code":"unauthorized","message":"任务令牌无效"}}`, exitConfig, ""},
		{"控制面不可达：请求没有完成", 503, false,
			`{"ok":false,"data":null,"error":{"code":"infra_error","message":"控制面不可达，请求没有完成"}}`, exitConfig, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var gotPath, gotAuth, gotBody string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
				b, _ := io.ReadAll(r.Body)
				gotBody = string(b)
				if c.relayed {
					w.Header().Set("X-Ohpcd-Relayed", "control-plane")
				}
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.reply))
			}))
			defer srv.Close()
			t.Setenv("OHPCD_TASK_API", srv.URL)
			t.Setenv("OHPCD_TASK_TOKEN", "tok-ra")
			var out, errOut bytes.Buffer
			code := cmdTaskTool([]string{"request-approval", file}, &out, &errOut)
			if code != c.code {
				t.Errorf("退出码 = %d，want %d；stderr：%s", code, c.code, errOut.String())
			}
			if c.stdoutHas == "" {
				if out.Len() != 0 {
					t.Errorf("这种情况标准输出不该有内容：%q", out.String())
				}
			} else if !strings.Contains(out.String(), c.stdoutHas) {
				t.Errorf("标准输出应包含 %s，实际 %q", c.stdoutHas, out.String())
			}
			if c.code != exitOK && !c.relayed && errOut.Len() == 0 {
				t.Errorf("出错时应在标准错误里说明原因")
			}
			if c.relayed && errOut.Len() != 0 {
				t.Errorf("控制面的拒绝已在标准输出里给出，标准错误不该再有内容：%q", errOut.String())
			}
			// 请求形状：路径、令牌（取自环境变量）、请求体一个字节都不改
			if gotPath != "/request-approval" || gotAuth != "Bearer tok-ra" || gotBody != body {
				t.Errorf("请求不对：path=%s auth=%q body=%q", gotPath, gotAuth, gotBody)
			}
			if out.Len() > 0 && !json.Valid(out.Bytes()) {
				t.Errorf("标准输出不是合法的 JSON：%q", out.String())
			}
		})
	}

	// 成功时标准输出就是应答的 data，脚本据此读 state
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"data":{"question_id":null,"state":"not_required","task_status":"running"}}`))
	}))
	defer srv.Close()
	t.Setenv("OHPCD_TASK_API", srv.URL)
	t.Setenv("OHPCD_TASK_TOKEN", "tok-ra")
	var out, errOut bytes.Buffer
	if code := cmdTaskTool([]string{"request-approval", file}, &out, &errOut); code != exitOK {
		t.Fatalf("退出码 = %d；stderr：%s", code, errOut.String())
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil || m["state"] != "not_required" || m["question_id"] != nil {
		t.Errorf("标准输出应是应答的 data（state 为 not_required）：%s", out.String())
	}

	// 请求没有完成：回环接口连不上 → 4；不在任务进程里（没有环境变量）→ 4
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := closed.URL
	closed.Close()
	t.Setenv("OHPCD_TASK_API", url)
	out.Reset()
	if code := cmdTaskTool([]string{"request-approval", file}, &out, &errOut); code != exitConfig || out.Len() != 0 {
		t.Errorf("连不上回环接口：退出码 = %d（want %d），标准输出 %q", code, exitConfig, out.String())
	}
	t.Setenv("OHPCD_TASK_API", "")
	t.Setenv("OHPCD_TASK_TOKEN", "")
	if code := cmdTaskTool([]string{"request-approval", file}, &out, &errOut); code != exitConfig {
		t.Errorf("不在任务进程里：退出码 = %d，want %d", code, exitConfig)
	}

	// 用法错误 → 2
	t.Setenv("OHPCD_TASK_API", srv.URL)
	t.Setenv("OHPCD_TASK_TOKEN", "tok-ra")
	notJSON := filepath.Join(t.TempDir(), "not-json.txt")
	_ = os.WriteFile(notJSON, []byte("{not json"), 0o600)
	for _, c := range []struct {
		name string
		rest []string
	}{
		{"没有给请求体", nil},
		{"给了两个参数", []string{"a", "b"}},
		{"文件不存在", []string{filepath.Join(t.TempDir(), "missing.json")}},
		{"请求体不是 JSON", []string{notJSON}},
	} {
		out.Reset()
		errOut.Reset()
		if code := cmdTaskTool(append([]string{"request-approval"}, c.rest...), &out, &errOut); code != exitUsage || out.Len() != 0 || errOut.Len() == 0 {
			t.Errorf("%s：退出码 = %d（want %d），stdout %q stderr %q", c.name, code, exitUsage, out.String(), errOut.String())
		}
	}

	// 帮助文本里有这个子命令，并说明三种应答都是成功
	var help bytes.Buffer
	usage(&help)
	for _, want := range []string{"delegate|ask|request-approval|return", "request-approval <body.json|->", "data.state"} {
		if !strings.Contains(help.String(), want) {
			t.Errorf("帮助文本应包含 %q", want)
		}
	}
	var shortUsage bytes.Buffer
	if code := cmdTaskTool(nil, &out, &shortUsage); code != exitUsage || !strings.Contains(shortUsage.String(), "request-approval") {
		t.Errorf("tasktool 不带参数：退出码 = %d，用法说明 %q", code, shortUsage.String())
	}
}
