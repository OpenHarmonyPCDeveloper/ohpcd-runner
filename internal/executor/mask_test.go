// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"bytes"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

/* ───────── 打码：登记的上限与代价 ───────── */

// 作业经输出登记的值有条数与合计字节数的上限：到了上限的一组一条都不登记；空值、登记过的值不占名额；
// 仓库密钥（Add）不受这两个上限的约束。
func TestMaskerAddJobLimit(t *testing.T) {
	var m masker
	for i := 0; i < maxMaskValues-1; i++ {
		if !m.addJob(fmt.Sprintf("value-%03d", i)) {
			t.Fatalf("第 %d 条应该登记得上", i+1)
		}
	}
	// 一组三个值（一条带换行的 ::add-mask:: 拆出来的）放不下两条：一条都不登记
	if m.addJob("multi\nline", "multi", "line") {
		t.Error("放不下的一组不该登记")
	}
	if got := string(m.mask([]byte("multi line"))); got != "multi line" {
		t.Errorf("放不下的一组一条都不该登记：%q", got)
	}
	// 重复的值、空值不占名额
	if !m.addJob("value-000", "", "") || len(m.values) != maxMaskValues-1 {
		t.Errorf("登记过的值与空值不占名额：%d", len(m.values))
	}
	if !m.addJob("last-one") || m.job != maxMaskValues {
		t.Errorf("第 %d 条应该登记得上", maxMaskValues)
	}
	if m.addJob("one-too-many") {
		t.Error("超过条数上限的不该登记")
	}
	if got := string(m.mask([]byte("x one-too-many y"))); got != "x one-too-many y" {
		t.Errorf("没登记的值不换：%q", got)
	}
	// 仓库密钥不受这个上限的约束
	m.Add("repository-secret")
	if got := string(m.mask([]byte("x repository-secret y"))); got != "x *** y" {
		t.Errorf("到了上限之后仓库密钥照样登记：%q", got)
	}
	// 合计字节数：64 KiB 放得下一个 60 KiB 的值，再来一个 5 KiB 的就放不下
	var big masker
	if !big.addJob(strings.Repeat("a", 60<<10)) || big.addJob(strings.Repeat("b", 5<<10)) {
		t.Error("合计字节数到了上限之后不该再登记")
	}
	if big.jobBytes != 60<<10 || len(big.values) != 1 {
		t.Errorf("合计字节数：%d，登记了 %d 条", big.jobBytes, len(big.values))
	}
	var none *masker
	if none.addJob("x") {
		t.Error("nil 指针不登记任何东西")
	}
}

/* ───────── 打码：正则形式的掩码提示 ───────── */

// runMasked 把 text 按 cuts 切成几段依次交给 filter（模拟输出分几段到达），返回放出去的全部内容。
func runMasked(m *masker, text string, cuts ...int) string {
	var out strings.Builder
	var held []byte
	at := 0
	feed := func(chunk string) {
		var released []byte
		released, held = m.filter(held, []byte(chunk))
		out.Write(released)
	}
	for _, c := range cuts {
		feed(text[at:c])
		at = c
	}
	feed(text[at:])
	out.Write(m.release(held))
	return out.String()
}

// 正则提示按行匹配：匹配到的部分换成 ***，^ 与 $ 是一行的开头与结尾；没结束的那一行压着，到换行（或者这一路结束）才放出去，
// 输出怎样分段都一样。
func TestMaskerRegexMasksLines(t *testing.T) {
	m := &masker{}
	if !m.AddRegex(`tok-[a-z]+-\d+`) || !m.AddRegex(`^key: \S+$`) {
		t.Fatal("合法的正则应该登记得上")
	}
	text := "before tok-abc-12 middle\nkey: hunter2\nplain line\ntail tok-zz-9"
	want := "before *** middle\n***\nplain line\ntail ***"
	for c := 1; c < len(text); c++ {
		if got := runMasked(m, text, c); got != want {
			t.Fatalf("切成 %d 处时：%q", c, got)
		}
	}
	for _, cuts := range [][]int{{5, 23, 24, 30, 40, 41}, {10, 11, 12}, {22, 22}} {
		if got := runMasked(m, text, cuts...); got != want {
			t.Fatalf("按 %v 分段：%q", cuts, got)
		}
	}
}

// 正则匹配的部分与密钥值重叠或者挨着时并成一段，只换成一个 ***（同官方客户端）；空的匹配不算。
func TestMaskerRegexOverlapsValues(t *testing.T) {
	m := &masker{}
	m.Add("hunter2")
	if !m.AddRegex(`token \S+`) {
		t.Fatal("合法的正则应该登记得上")
	}
	if got := string(m.mask([]byte("x token hunter2 y"))); got != "x *** y" {
		t.Errorf("重叠的匹配：%q", got)
	}
	if got := string(m.mask([]byte("a hunter2 b token zzz c"))); got != "a *** b *** c" {
		t.Errorf("不重叠的匹配：%q", got)
	}
	empty := &masker{}
	if !empty.AddRegex(`\b`) || !empty.AddRegex(`\ban\b`) {
		t.Fatal("合法的正则应该登记得上")
	}
	if got := string(empty.mask([]byte("an banana"))); got != "*** banana" {
		t.Errorf("空的匹配不算（banana 里的 an 两边都不是词的边界），非空的照换：%q", got)
	}
}

// 正则提示有条数与长度的上限；编不过的（反向引用、环视这些写法）不登记。
func TestMaskerRegexLimits(t *testing.T) {
	var m masker
	for _, bad := range []string{"", "(", `(back\1)`, `(?<=x)y`, strings.Repeat("a", maxRegexPatternBytes+1)} {
		if m.AddRegex(bad) {
			t.Errorf("%q 不该登记得上", bad)
		}
	}
	for i := 0; i < maxRegexMasks; i++ {
		if !m.AddRegex(fmt.Sprintf("p%d", i)) {
			t.Fatalf("第 %d 条应该登记得上", i+1)
		}
	}
	if m.AddRegex("one-too-many") {
		t.Error("超过条数上限的不该登记")
	}
	var none *masker
	if none.AddRegex("x") {
		t.Error("nil 指针不登记任何东西")
	}
}

// 很长的一行：压着的到了 maxRegexLineBytes 就先把已有的这一截放出去，不会为了等换行把输出一直压着。
func TestMaskerRegexLongLine(t *testing.T) {
	m := &masker{}
	if !m.AddRegex(`secret-\d+`) {
		t.Fatal("合法的正则应该登记得上")
	}
	text := strings.Repeat("x", maxRegexLineBytes+10) + " secret-7\n"
	want := strings.Repeat("x", maxRegexLineBytes+10) + " ***\n"
	var cuts []int
	for c := 4096; c < len(text); c += 4096 {
		cuts = append(cuts, c)
	}
	if got := runMasked(m, text, cuts...); got != want {
		t.Fatalf("分 %d 段到达时结果不对（长度 %d）", len(cuts)+1, len(got))
	}
}

// 登记的值里有带换行的（多行密钥）：正则照样生效，密钥跨着换行时也整个换掉。
func TestMaskerRegexWithMultiLineValue(t *testing.T) {
	m := &masker{}
	m.Add("line one\nline two")
	if !m.AddRegex(`tok-\d+`) {
		t.Fatal("合法的正则应该登记得上")
	}
	text := "a line one\nline two b tok-5 c\nend"
	want := "a *** b *** c\nend"
	for c := 1; c < len(text); c++ {
		if got := runMasked(m, text, c); got != want {
			t.Fatalf("切成 %d 处时：%q", c, got)
		}
	}
}

// referenceFilter 是改过滤算法之前的写法（每个位置对全部已登记的值逐个比较），留在这里当对照。
func referenceFilter(m *masker, held, p []byte) (out, keep []byte) {
	buf := append(append(make([]byte, 0, len(held)+len(p)), held...), p...)
	if m.longest <= 1 {
		return m.maskLocked(buf), nil
	}
	cut := len(buf) - (m.longest - 1)
	for cut > 0 && !utf8.RuneStart(buf[cut]) {
		cut--
	}
	if cut <= 0 {
		return nil, buf
	}
	out = make([]byte, 0, cut)
	pos := 0
	for pos < cut {
		n := 0
		for _, v := range m.values {
			if bytes.HasPrefix(buf[pos:], []byte(v)) {
				n = len(v)
				break
			}
		}
		if n > 0 {
			out = append(out, maskText...)
			pos += n
			continue
		}
		out = append(out, buf[pos])
		pos++
	}
	return out, buf[pos:]
}

// 过滤按首字节筛过之后，结果必须与逐个比较完全一样：随机的值（同首字节、互为开头、单字节、多字节字符、很长的值都有）、
// 随机的输出、随机的分段，每放出一截都与对照逐字节相同，登记过的值一个都不漏。
func TestMaskerFilterMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(20261211))
	alphabets := []string{"ab", "abc", "ab中文", "xy密码值"}
	for round := 0; round < 400; round++ {
		var m masker
		alphabet := []rune(alphabets[rng.Intn(len(alphabets))])
		count := 1 + rng.Intn(40)
		for i := 0; i < count; i++ {
			value := make([]rune, 1+rng.Intn(12))
			for j := range value {
				value[j] = alphabet[rng.Intn(len(alphabet))]
			}
			m.Add(string(value))
		}
		if round%7 == 0 {
			m.Add(strings.Repeat(string(alphabet[0]), 3000)) // 很长的值：切点压得很后
		}
		text := make([]rune, 1+rng.Intn(400))
		for j := range text {
			text[j] = alphabet[rng.Intn(len(alphabet))]
		}
		var got, want, heldGot, heldWant []byte
		src := string(text)
		for at := 0; at < len(src); {
			n := 1 + rng.Intn(9)
			if at+n > len(src) {
				n = len(src) - at
			}
			chunk := []byte(src[at : at+n])
			at += n
			out, keep := m.filter(heldGot, chunk)
			heldGot = keep
			got = append(got, out...)
			out, keep = referenceFilter(&m, heldWant, chunk)
			heldWant = keep
			want = append(want, out...)
			if !bytes.Equal(got, want) || !bytes.Equal(heldGot, heldWant) {
				t.Fatalf("第 %d 轮：分段之后放出的与对照不同\n got %q（压着 %q）\nwant %q（压着 %q）%v", round, got, heldGot, want, heldWant, m.values)
			}
		}
		got = append(got, m.release(heldGot)...)
		want = append(want, (&masker{values: m.values}).maskLocked(heldWant)...)
		if !bytes.Equal(got, want) {
			t.Fatalf("第 %d 轮：收尾之后与对照不同\n got %q\nwant %q%v", round, got, want, m.values)
		}
		// 登记过的值一个都不漏：放出来的字节里不出现任何一个（值里没有 * 时替换出来的 *** 不会拼出它）
		for _, v := range m.values {
			if strings.ContainsRune(v, '*') {
				continue
			}
			if bytes.Contains(got, []byte(v)) {
				t.Fatalf("第 %d 轮：登记过的值 %q 出现在放出的内容里：%q%v", round, v, got, m.values)
			}
		}
	}
}

// 登记不再每条排一次序，过滤先按首字节筛：4000 个值（仓库密钥不限条数）时登记与过滤 16 KiB 的代价。
// 修复前在同一规模下的实测：登记 149～261 ms，过滤 16 KiB 505～929 ms（每个字节对全部的值各比一次）。
// 这里只给宽松的上限，慢机器上也不该误报。
func TestMaskerRegistrationAndFilterCost(t *testing.T) {
	m := &masker{}
	start := time.Now()
	for i := 0; i < 4000; i++ {
		m.Add(fmt.Sprintf("mask-value-%08d", i))
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("登记 4000 个值用了 %s（上限 500ms）", d)
	}
	line := bytes.Repeat([]byte("x"), 16<<10)
	start = time.Now()
	held, total := []byte(nil), 0
	for len(line) > 0 {
		out, keep := m.filter(held, line)
		total += len(out)
		held, line = keep, nil
	}
	total += len(m.release(held))
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Errorf("4000 个值时过滤 16 KiB 用了 %s（上限 100ms）", d)
	}
	if total != 16<<10 {
		t.Errorf("放出来的字节数不对：%d", total)
	}
	// 作业经输出登记的值到了上限（100 条，首字节都相同，是对首字节索引最不利的情况）：每个输出字节也只比这 100 个值
	var job masker
	worst := strings.Repeat("m", 40)
	for i := 0; i < maxMaskValues; i++ {
		if !job.addJob(fmt.Sprintf("%s-%08d", worst, i)) {
			t.Fatalf("第 %d 条应该登记得上", i+1)
		}
	}
	line = bytes.Repeat([]byte("m"), 64<<10)
	start = time.Now()
	out, keep := job.filter(nil, line)
	out = append(out, job.release(keep)...)
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("上限条数、首字节相同时过滤 64 KiB 用了 %s（上限 500ms）", d)
	}
	if !bytes.Equal(out, line) {
		t.Errorf("只是开头相同的值不该换：%q", out[:20])
	}
	// 真挡得住：值整个出现时整个换掉
	out, keep = job.filter(nil, []byte("x "+job.values[0]+" y"))
	out = append(out, job.release(keep)...)
	if string(out) != "x *** y" {
		t.Errorf("登记过的值应该挡住：%q", out)
	}
}
