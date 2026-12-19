// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package expr

import (
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"
)

/* ───────── fromJSON 的重复键检查 ─────────
 *
 * dedupeKeys 用查表：每写入一个键，查结果里有没有只差大小写的键。逐个扫一遍已有的键、逐个转小写再比
 * （dedupeKeysReference 的做法），键多的时候是平方级（几千个键要零点几秒）。规则：只差大小写的键算同一个，
 * 后写入的值生效，保留先写入的键名（位置也是先写入的那个）。
 */

// dedupeKeysReference 是逐个比较的参考实现（每写入一个键都把已有的键扫一遍）：查表的结果必须与它逐个键相同。
func dedupeKeysReference(v any) any {
	switch x := v.(type) {
	case []any:
		out := make([]any, 0, len(x)+1)
		for _, item := range x {
			out = append(out, dedupeKeysReference(item))
		}
		return out
	case *Object:
		out := NewObject()
		for i := 0; i < x.Len(); i++ {
			key, item := x.At(i)
			low := strings.ToLower(key)
			name := key
			for j := 0; j < out.Len(); j++ {
				if existing, _ := out.At(j); strings.ToLower(existing) == low {
					name = existing
					break
				}
			}
			out.Set(name, dedupeKeysReference(item))
		}
		return out
	}
	return v
}

// sameShape 报告 a、b 是不是同一个值：数组按顺序逐项比，对象按键的顺序逐对比较（键名与值都要相同），标量按值比。
func sameShape(a, b any) bool {
	switch x := a.(type) {
	case *Object:
		y, ok := b.(*Object)
		if !ok || x.Len() != y.Len() {
			return false
		}
		for i := 0; i < x.Len(); i++ {
			ka, va := x.At(i)
			kb, vb := y.At(i)
			if ka != kb || !sameShape(va, vb) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !sameShape(x[i], y[i]) {
				return false
			}
		}
		return true
	}
	return a == b
}

// keyBases 是随机键的底稿。除了普通的名字，还有几个转小写之后彼此相同的写法（K 与开尔文记号、İ 与 i̇、
// ẞ 与 ß），以及空键。
var keyBases = []string{"a", "b", "ab", "key", "name", "x1", "K", "\u212a", "\u0130", "i\u0307", "\u1e9e", "\u00df", "", " Stra\u00dfe 1"}

// randomKey 随机取一个底稿，再把其中的字母随机改成大写或小写。
func randomKey(rng *rand.Rand) string {
	var b strings.Builder
	for _, r := range keyBases[rng.Intn(len(keyBases))] {
		if rng.Intn(2) == 0 {
			r = unicode.ToLower(r)
		} else {
			r = unicode.ToUpper(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// randomValue 造一个随机的值：标量，或者不深于 depth 层的数组、对象（对象的键带大小写变体）。
func randomValue(rng *rand.Rand, depth int) any {
	if depth <= 0 || rng.Intn(3) == 0 {
		switch rng.Intn(4) {
		case 0:
			return nil
		case 1:
			return rng.Intn(2) == 0
		case 2:
			return float64(rng.Intn(1000))
		}
		return "v" + strconv.Itoa(rng.Intn(100))
	}
	if rng.Intn(2) == 0 {
		n := rng.Intn(6)
		list := make([]any, 0, n+1)
		for i := 0; i < n; i++ {
			list = append(list, randomValue(rng, depth-1))
		}
		return list
	}
	obj := NewObject()
	for i, n := 0, rng.Intn(9); i < n; i++ {
		obj.Set(randomKey(rng), randomValue(rng, depth-1))
	}
	return obj
}

// 规则本身：只差大小写的键算同一个，后写入的值生效，保留先写入的键名与位置；数组、对象里的嵌套对象一样处理。
func TestUnitDedupeKeysRule(t *testing.T) {
	src := `toJSON(fromJSON('{"a":1,"A":2,"B":3,"b":4,"c":{"X":1,"x":2},"d":[{"K":1,"k":2}]}'))`
	want := "{\n  \"a\": 2,\n  \"B\": 4,\n  \"c\": {\n    \"X\": 2\n  },\n  \"d\": [\n    {\n      \"K\": 2\n    }\n  ]\n}"
	if got := text(t, src); got != want {
		t.Errorf("得到 %q，期望 %q", got, want)
	}
	if got := text(t, `fromJSON('{"a":1,"A":2}').A`); ToText(got) != "2" {
		t.Errorf("按任意一种写法取到的都是后写入的值：得到 %q", got)
	}
}

// 随机 400 个对象（键带大小写变体、有嵌套、有完全重复的键、有空键、有转小写之后相同的不同写法）：
// 查表的写法与参考实现的结果逐个键相同。
func TestUnitDedupeKeysMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(20261212))
	for round := 0; round < 400; round++ {
		obj := NewObject()
		for i, n := 0, rng.Intn(25); i < n; i++ {
			obj.Set(randomKey(rng), randomValue(rng, 3))
		}
		got, want := dedupeKeys(obj), dedupeKeysReference(obj)
		if !sameShape(got, want) {
			t.Fatalf("第 %d 轮：查表的结果 %s，改之前的结果 %s", round, clip(toJSONForTest(got), 300), clip(toJSONForTest(want), 300))
		}
		if o, ok := got.(*Object); !ok || o == obj {
			t.Fatalf("第 %d 轮：结果应该是一个新的对象，不是原来的那一个", round)
		}
	}
}

// 键很多的时候不能是平方级：十万个键（一个 1 MiB 左右的 JSON 对象就有这么多）只给宽松的时间上限。
func TestUnitDedupeKeysManyKeys(t *testing.T) {
	const keys = 100000
	obj := NewObject()
	for i := 0; i < keys; i++ {
		obj.Set(fmt.Sprintf("k%06d", i), float64(i))
	}
	start := time.Now()
	out, ok := dedupeKeys(obj).(*Object)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("%d 个键用了 %s", keys, d)
	}
	if !ok || out.Len() != keys {
		t.Fatalf("得到 %s（%d 个键）", typeName(out), out.Len())
	}
	if key, val := out.At(keys - 1); key != fmt.Sprintf("k%06d", keys-1) || val != float64(keys-1) {
		t.Errorf("最后一个键值对：%q %v", key, val)
	}
}

// toJSONForTest 把值写成 JSON 文本，只用在测试的失败信息里。
func toJSONForTest(v any) string {
	s, err := toJSON(v, 0)
	if err != nil {
		return err.Error()
	}
	return s
}
