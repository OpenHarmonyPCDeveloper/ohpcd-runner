// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package logx

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// 敏感值里的 `&`、引号、中文进了 JSON 字段之后是转义过的写法，和原值对不上：登记时把这些写法一并登记，
// 整行日志里不管出现哪种写法都要遮掉。
func TestRedactorCoversJSONEscapes(t *testing.T) {
	cases := []string{
		"pa&&word-with-ampersand",
		`token-with-"quoted"-part`,
		`token-with-\-backslash`,
		"令牌-中文-秘密值",
		"mixed-\u2028-separator-value",
	}
	for _, v := range cases {
		red := NewRedactor()
		red.Add(v)
		var buf bytes.Buffer
		l := New(&buf, Info, red)
		l.Info("消息", "value", v, "嵌套", map[string]string{"k": v})
		out := buf.String()
		if strings.Contains(out, v) {
			t.Errorf("原值出现在日志行里：%q", out)
		}
		// 日志行是「消息 + JSON 字段」：字段里的值是 encoding/json 转义过的写法
		b, _ := json.Marshal(v)
		if escaped := string(b[1 : len(b)-1]); escaped != v {
			if strings.Contains(out, escaped) {
				t.Errorf("%q 的 JSON 转义写法 %q 没有被遮掉：%q", v, escaped, out)
			}
		}
		if !strings.Contains(out, "***") {
			t.Errorf("应有遮蔽记号：%q", out)
		}
	}
}

// 非 ASCII 字符全部写成 \uXXXX 的写法（别的语言、别的 JSON 库会这样写）也要遮掉，十六进制字母大小写都算。
func TestRedactorCoversUnicodeEscapes(t *testing.T) {
	const v = "密钥-value-秘密"
	red := NewRedactor()
	red.Add(v)
	forms := []string{`\u5BC6\u94A5-value-\u79D8\u5BC6`, `\u5bc6\u94a5-value-\u79d8\u5bc6`}
	for _, form := range forms {
		got := red.Scrub("x=" + form + ";y")
		if strings.Contains(got, form) || !strings.Contains(got, "***") {
			t.Errorf("写法 %q 没有被遮掉：%q", form, got)
		}
	}
	// 原值与 encoding/json 的写法照旧
	if got := red.Scrub("a " + v + " b"); strings.Contains(got, v) {
		t.Errorf("原值没有被遮掉：%q", got)
	}
}

// 互相包含的两个值：先替换长的，遮得最多（短的不会先被换成 ***，让长的只遮掉一半）。
func TestRedactorLongestFirst(t *testing.T) {
	red := NewRedactor()
	red.Add("short-secret-value", "short-secret-value-with-longer-tail")
	if got := red.Scrub("x=short-secret-value-with-longer-tail"); got != "x=***" {
		t.Errorf("应整段遮掉：%q", got)
	}
	if got := red.Scrub("a=short-secret-value; b=short-secret-value-with-longer-tail"); got != "a=***; b=***" {
		t.Errorf("两个值都应遮掉：%q", got)
	}
	// 注销长的之后，短的仍然遮得到；短的的各种写法也跟着注销
	red.Forget("short-secret-value-with-longer-tail")
	if got := red.Scrub("x=short-secret-value-with-longer-tail"); got != "x=***-with-longer-tail" {
		t.Errorf("注销后长的只剩短的那一段被遮：%q", got)
	}
	red.Forget("short-secret-value")
	if got := red.Scrub("x=short-secret-value"); got != "x=short-secret-value" {
		t.Errorf("全部注销后不该再遮：%q", got)
	}
}

// 登记过的值与它的写法互相之间有重复时不重复登记；注销以后再登记还能遮。
// 同一个值登记了几次就要注销几次：并发的两个任务拿着同一个值（同一个租户的模型 key）时，一个任务结束不会让
// 另一个任务的日志遮不住。
func TestRedactorForgetAllForms(t *testing.T) {
	const v = "abc&def-secret"
	red := NewRedactor()
	red.Add(v, v, v)
	if got := red.Scrub(`{"t":"abc\u0026def-secret"}`); strings.Contains(got, "abc") {
		t.Errorf("转义写法没有遮掉：%q", got)
	}
	red.Forget(v) // 三个持有者只放下一个：还要遮
	if got := red.Scrub(`{"t":"abc\u0026def-secret"}`); got != `{"t":"***"}` {
		t.Errorf("还有持有者时不该放开：%q", got)
	}
	red.Forget(v, v)
	if got := red.Scrub(`{"t":"abc\u0026def-secret"}`); got != `{"t":"abc\u0026def-secret"}` {
		t.Errorf("注销后不该再遮：%q", got)
	}
	red.Forget(v) // 没有登记过的值：忽略了事
	if red.Registered(v) {
		t.Error("多余的注销不该把值重新登记进去")
	}
	red.Add(v)
	if got := red.Scrub(`{"t":"abc\u0026def-secret"}`); got != `{"t":"***"}` {
		t.Errorf("重新登记后应遮：%q", got)
	}
	// 没有登记过的值注销了也不出错；短于 6 个字符的值不登记
	red.Forget("never-registered-value")
	red.Add("abc")
	if red.Registered("abc") {
		t.Error("短于 6 个字符的值不该登记")
	}
}

// 日志写入器关闭之后再写、关闭两次都不 panic；关闭前的半行会写出去，关闭后的内容不再写出。
func TestDropWriterClosedIsSafe(t *testing.T) {
	var buf bytes.Buffer
	d := NewDropWriter(&buf, 8)
	_, _ = d.Write([]byte("line\n"))
	_, _ = d.Write([]byte("half"))
	d.Close()
	d.Close() // 第二次直接返回
	n, err := d.Write([]byte("after\n"))
	if err != ErrClosed || n != 0 {
		t.Errorf("关闭后写入应返回 (0, ErrClosed)，实际 (%d, %v)", n, err)
	}
	d.Flush()
	if buf.String() != "line\nhalf" {
		t.Errorf("写出的内容不对：%q", buf.String())
	}
}

// 日志轮转：超过大小后换新文件；旧文件按次序改名（.1 最近）；只保留规定的个数；各文件接起来内容一行不少。
func TestRotatingWriter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logs", "runner.log")
	w, err := NewRotatingWriter(path, 64<<10, 3)
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	var got bytes.Buffer
	const maxLine = len("这是第 00000 行日志，用来把文件写满\n")
	for i := 0; i < 12000; i++ {
		line := fmt.Sprintf("这是第 %d 行日志，用来把文件写满\n", i)
		want.WriteString(line)
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
		if i%500 == 0 {
			// 中途看一眼：任何时刻旧文件都按规定个数、按次序排着
			checkRotated(t, path, 3)
		}
	}
	// 每个文件写满上限后才换文件，所以最多超出上限一行
	for _, name := range []string{path, path + ".1", path + ".2", path + ".3"} {
		st, err := os.Stat(name)
		if err != nil {
			t.Fatalf("%s 应当存在：%v", name, err)
		}
		if st.Size() > 64<<10+int64(maxLine) {
			t.Errorf("%s 超过上限太多：%d", name, st.Size())
		}
	}
	checkRotated(t, path, 3)
	if _, err := os.Stat(path + ".4"); !os.IsNotExist(err) {
		t.Errorf("只保留 3 个旧文件，不应有 .4")
	}
	// 内容：从最旧的保留文件到当前文件接起来，是输入的最后一段，一行不少、次序不变
	for i := 3; i >= 1; i-- {
		b, err := os.ReadFile(fmt.Sprintf("%s.%d", path, i))
		if err != nil {
			t.Fatal(err)
		}
		got.Write(b)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got.Write(b)
	// 保留的文件装不下的开头部分已经被删掉，所以留下的应当是输入的最后一段（从某一行的行首开始）
	written := want.String()
	start := len(written) - got.Len()
	for start > 0 && written[start-1] != '\n' {
		start--
	}
	if got.String() != written[start:] {
		t.Errorf("轮转过程中丢了行或次序乱了：得到 %d 字节，应为 %d 字节", got.Len(), len(written)-start)
	}
	// 续写：重新打开同一个文件，已有的大小接着算
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	w, err = NewRotatingWriter(path, 64<<10, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	st, _ := os.Stat(path)
	_, _ = w.Write([]byte("续写的一行\n"))
	st2, _ := os.Stat(path)
	if st2.Size() != st.Size()+int64(len("续写的一行\n")) {
		t.Errorf("重新打开后应在原文件末尾续写：%d → %d", st.Size(), st2.Size())
	}
}

// checkRotated：旧文件存在 .1 … .n（至少有 .1 时按次序都在），最旧的一份不超过保留个数。
func checkRotated(t *testing.T, path string, keep int) {
	t.Helper()
	for i := 1; i < keep; i++ {
		if _, err := os.Stat(fmt.Sprintf("%s.%d", path, i+1)); err == nil {
			if _, err := os.Stat(fmt.Sprintf("%s.%d", path, i)); err != nil {
				t.Errorf("有 .%d 却没有 .%d，次序不对", i+1, i)
			}
		}
	}
	for i := keep + 1; i <= keep+4; i++ {
		if _, err := os.Stat(fmt.Sprintf("%s.%d", path, i)); err == nil {
			t.Errorf("只保留 %d 个旧文件，却有了 .%d", keep, i)
		}
	}
}

// 保留个数与上限的边界值：0 与负数按最小值算。
func TestRotatingWriterLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runner.log")
	w, err := NewRotatingWriter(path, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if w.max != 64<<10 || w.keep != 1 {
		t.Errorf("上限与保留个数应取最小值：%d %d", w.max, w.keep)
	}
	_, _ = w.Write([]byte(strings.Repeat("x", 70<<10) + "\n"))
	_ = w.Close()
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Errorf("保留 1 个旧文件时应有一个 .1：%v", err)
	}
	if _, err := os.Stat(path + ".2"); !os.IsNotExist(err) {
		t.Error("不应有 .2")
	}
}

// 并发写同一个轮转写入器：不丢数据（写入由锁串行化）。
func TestRotatingWriterConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runner.log")
	w, err := NewRotatingWriter(path, 64<<10, 2)
	if err != nil {
		t.Fatal(err)
	}
	const writers, lines = 6, 1500
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < lines; j++ {
				_, _ = w.Write([]byte(fmt.Sprintf("writer=%d line=%d\n", n, j)))
			}
		}(i)
	}
	wg.Wait()
	_ = w.Close()
	total := 0
	for _, name := range []string{path + ".2", path + ".1", path} {
		b, err := os.ReadFile(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		total += strings.Count(string(b), "line=")
	}
	if total != writers*lines {
		t.Errorf("并发写丢了行：%d（应 %d）", total, writers*lines)
	}
}
