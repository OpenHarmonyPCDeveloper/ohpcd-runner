// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package miniyaml

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

/* ───────── 嵌套层数与键的个数 ───────── */

// nestedFlow 是 depth 层流式序列，最里面是 1。
func nestedFlow(depth int) string {
	return strings.Repeat("[", depth) + "1" + strings.Repeat("]", depth)
}

// child 取映射里键下的值；没有这个键就让测试失败。
func child(t *testing.T, n *Node, key string) *Node {
	t.Helper()
	v, ok := n.Get(key)
	if !ok {
		t.Fatalf("没有键 %q", key)
	}
	return v
}

// depthOf 数一个节点往下走的嵌套层数（根上的集合算第 0 层）。
func depthOf(n *Node) int {
	d := 0
	for n.Kind() != Scalar {
		d++
		n = n.At(0)
	}
	return d
}

// 流式集合（[] {}）的嵌套层数与块式写法一样受 maxDepth 的限制：审计用例的规模是 192、100000、400000 层
// （修复前都能解析，递归的深度只受文件大小限制）。这里只给宽松的时间上限，慢机器上也不该误报。
func TestParseFlowNestingIsBounded(t *testing.T) {
	// 没到上限的照常解析，层数与块式写法算法相同：根上的集合是第 0 层，键下面的值多一层
	if got := depthOf(child(t, mustParse(t, "a: "+nestedFlow(maxDepth)+"\n"), "a")); got != maxDepth {
		t.Errorf("键下面 %d 层流式序列：数出来 %d 层", maxDepth, got)
	}
	if got := depthOf(mustParse(t, nestedFlow(maxDepth+1)+"\n")); got != maxDepth+1 {
		t.Errorf("根上 %d 层流式序列：数出来 %d 层", maxDepth+1, got)
	}
	if got := depthOf(child(t, mustParse(t, "a: {b: ["+nestedFlow(maxDepth-2)+"]}\n"), "a")); got != maxDepth {
		t.Errorf("流式映射、流式序列混着写：数出来 %d 层", got)
	}
	// 超过上限：报错与块式写法是同一句
	mustFail(t, "a: "+nestedFlow(maxDepth+1)+"\n", "嵌套超过 64 层")
	mustFail(t, nestedFlow(maxDepth+2)+"\n", "嵌套超过 64 层")
	mustFail(t, "a: {b: {c: "+nestedFlow(maxDepth-1)+"}}\n", "嵌套超过 64 层")

	// 嵌在块式序列里的流式集合接着外面的层数往下数：levels 行「-」是 levels 层块式序列，
	// 最后一项的内容写在更深一行上，是它的值（再深一层）
	blockItems := func(levels int, last string) string {
		var b strings.Builder
		b.WriteString("a:\n")
		for i := 0; i < levels; i++ {
			b.WriteString(strings.Repeat(" ", 2*i+2) + "-\n")
		}
		b.WriteString(strings.Repeat(" ", 2*levels+2) + last + "\n")
		return b.String()
	}
	mustParse(t, blockItems(maxDepth-1, nestedFlow(1))) // 块式 maxDepth-1 层，再套流式 1 层：正好是上限
	mustFail(t, blockItems(maxDepth-1, nestedFlow(2)), "嵌套超过 64 层")

	// 审计用例的规模
	for _, depth := range []int{3 * maxDepth, 100000, 400000} {
		start := time.Now()
		mustFail(t, "a: "+nestedFlow(depth)+"\n", "嵌套超过 64 层")
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%d 层的流式写法应该一到上限就停，用了 %s", depth, d)
		}
	}
	// 块式写法同样的层数同样被挡住（与修复前一致）：根上的映射是第 0 层，键下面 64 层
	var block strings.Builder
	block.WriteString("a:\n")
	for i := 1; i <= maxDepth; i++ {
		block.WriteString(strings.Repeat(" ", 2*i) + "a:\n")
	}
	if got := depthOf(child(t, mustParse(t, block.String()), "a")); got != maxDepth {
		t.Errorf("块式 %d 层：数出来 %d 层", maxDepth, got)
	}
	block.WriteString(strings.Repeat(" ", 2*(maxDepth+1)) + "a:\n")
	mustFail(t, block.String(), "嵌套超过 64 层")
}

// 键很多的大映射：重复键的检查、Get 不再逐个比对（审计用例的规模是 10000 / 20000 / 40000 个键，
// 修复前 40000 个键要 5 秒多）。键少的映射不建索引，结果相同。这里只给宽松的时间上限。
func TestParseManyKeys(t *testing.T) {
	for _, n := range []int{keyIndexFrom - 1, keyIndexFrom, 40000} {
		var flow, block strings.Builder
		flow.WriteString("a: {")
		for i := 0; i < n; i++ {
			if i > 0 {
				flow.WriteString(", ")
			}
			fmt.Fprintf(&flow, "k%06d: %d", i, i)
			fmt.Fprintf(&block, "k%06d: %d\n", i, i)
		}
		flow.WriteString("}\n")
		start := time.Now()
		flowMap := child(t, mustParse(t, flow.String()), "a")
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("流式映射 %d 个键用了 %s（上限 2s）", n, d)
		}
		start = time.Now()
		blockMap := mustParse(t, block.String())
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("块映射 %d 个键用了 %s（上限 2s）", n, d)
		}
		if flowMap.Len() != n || blockMap.Len() != n {
			t.Errorf("%d 个键：流式映射 %d 个，块映射 %d 个", n, flowMap.Len(), blockMap.Len())
		}
		// 每个键取到的都是自己的值（建了索引之后也是）；没有的键取不到
		picks := []int{0, 1, n / 2, n - 1}
		for _, i := range []int{keyIndexFrom - 1, keyIndexFrom} { // 建索引前后的两个位置
			if i < n {
				picks = append(picks, i)
			}
		}
		for _, i := range picks {
			key := fmt.Sprintf("k%06d", i)
			for _, m := range []*Node{flowMap, blockMap} {
				got, ok := m.Get(key)
				if !ok || got.Text() != fmt.Sprint(i) {
					t.Errorf("%d 个键的映射：%s 取到 %+v（%v），应该是 %d", n, key, got, ok, i)
				}
			}
		}
		for _, m := range []*Node{flowMap, blockMap} {
			if v, ok := m.Get("nope"); ok || v != nil {
				t.Errorf("没有的键不该取到：%+v %v", v, ok)
			}
		}
		// 重复的键照样查得出来：第一个键在最后又出现一次
		mustFail(t, strings.TrimSuffix(flow.String(), "}\n")+", k000000: 1}\n", "键重复了：k000000")
		mustFail(t, block.String()+"k000000: 1\n", "键重复了：k000000")
	}
	// 键的顺序、取值与从前一样
	small := mustParse(t, "a: {x: 1, y: [2, 3], 'z w': {q: 4}}\n")
	wantValue(t, small, map[string]any{"a": map[string]any{"x": json.Number("1"), "y": []any{json.Number("2"), json.Number("3")},
		"z w": map[string]any{"q": json.Number("4")}}}, "小映射")
}
