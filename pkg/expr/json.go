// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package expr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Decode 把 JSON 解析成表达式的值：对象是保持键顺序的 *Object，数组是 []any，数字是 float64。
// 上下文（语料的 context）要用它解出来，toJSON 的输出顺序、a.* 的取值顺序才和另外两份实现一致。
// 同名的键后写入的生效、位置按先写入的算（同 JSON 解析的惯例）。
func Decode(data []byte) (any, error) { return decodeJSON(string(data)) }

// decodeJSON 解析一段 JSON 文本（fromJSON 也走这里）。超出双精度范围的数字是 ±Infinity 或 0。
func decodeJSON(text string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	v, err := decodeValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return nil, errors.New("JSON 之后还有多余的内容")
		}
		return nil, err
	}
	return v, nil
}

func decodeValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Number:
		f, err := strconv.ParseFloat(t.String(), 64)
		if err != nil && !isRangeErr(err) {
			return nil, err
		}
		return f, nil
	case json.Delim:
		switch t {
		case '{':
			obj := NewObject()
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, _ := keyTok.(string) // 对象的键一律是字符串
				val, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				obj.Set(key, val)
			}
			_, err := dec.Token() // 收掉 '}'
			return obj, err
		case '[':
			list := make([]any, 0, 4)
			for dec.More() {
				val, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				list = append(list, val)
			}
			_, err := dec.Token() // 收掉 ']'
			return list, err
		}
		return nil, fmt.Errorf("意外的分隔符 %v", t)
	}
	return tok, nil // 字符串 / 布尔 / null
}

// dedupeKeys：fromJSON 的结果里只差大小写的键算同一个（后写入的生效，保留先写入的写法）。
//
// 查表判断：names 是「小写键 → 结果里已经采用的键名」，每个键只转一次小写、查一次表。不把结果里已有的键
// 逐个扫一遍、逐个转小写再比——那样键多的时候是平方级。
func dedupeKeys(v any) any {
	switch x := v.(type) {
	case []any:
		out := make([]any, 0, len(x)+1)
		for _, item := range x {
			out = append(out, dedupeKeys(item))
		}
		return out
	case *Object:
		out := NewObject()
		names := make(map[string]string, x.Len())
		for i := 0; i < x.Len(); i++ {
			key, item := x.At(i)
			low := strings.ToLower(key)
			name, seen := names[low]
			if !seen {
				name, names[low] = key, key // 这个写法是第一次出现：结果里采用它
			}
			out.Set(name, dedupeKeys(item)) // Set：键已存在时保持原来的位置、盖掉原来的值
		}
		return out
	}
	return v
}

// toJSON 是 toJSON 的写法：带 2 空格缩进和换行的 JSON 文本（末尾不带换行）；空对象 {}、空数组 []；
// 标量原样（数字按 formatNumber）；字符串做 JSON 转义，不转义 < > &。对象按键的遍历顺序输出
// （*Object 按写入顺序，普通的 map 按键的字节序）。
//
// 结果的文本至多 MaxOutput 字节，做法是「边拼边判断」：整棵树写进同一个 outputBuilder，写入前先看长度，
// 写不下立刻停并报 argument 错误。嵌套的 toJSON(toJSON(…)) 每一层把引号与反斜杠各转义成两个字符，字符串里
// 引号多时每层大约翻倍——每一层各自受这个上限约束。各层不先拼成文本再交给外层复制，所以写的过程中占的
// 内存与嵌套的层数无关。
func toJSON(v any, level int) (string, error) {
	b := newOutput("toJSON 的结果")
	writeJSON(b, v, level)
	if b.err != nil {
		return "", b.err
	}
	return b.text(), nil
}

// writeJSON 把 v 按 toJSON 的写法写进 b；level 是这一层所在的层数（缩进是每层 2 个空格）。
// 写不下的错误记在 b.err 里，之后不再往下写。
func writeJSON(b *outputBuilder, v any, level int) {
	switch x := v.(type) {
	case nil:
		b.write("null")
		return
	case bool:
		if x {
			b.write("true")
		} else {
			b.write("false")
		}
		return
	case string:
		writeQuotedJSON(b, x)
		return
	}
	if f, ok := toFloat(v); ok {
		b.write(formatNumber(f))
		return
	}
	indent := strings.Repeat("  ", level)
	pad := indent + "  "
	if list, ok := asList(v); ok {
		if len(list) == 0 {
			b.write("[]")
			return
		}
		b.write("[\n")
		for i, item := range list {
			if b.err != nil {
				return
			}
			if i > 0 {
				b.write(",\n")
			}
			b.write(pad)
			writeJSON(b, item, level+1)
		}
		b.write("\n" + indent + "]")
		return
	}
	if isObject(v) {
		if memberCount(v) == 0 {
			b.write("{}")
			return
		}
		b.write("{\n")
		first := true
		eachMember(v, func(key string, val any) bool {
			if !first {
				b.write(",\n")
			}
			first = false
			b.write(pad)
			writeQuotedJSON(b, key)
			b.write(": ")
			writeJSON(b, val, level+1)
			return b.err == nil
		})
		b.write("\n" + indent + "}")
		return
	}
	b.fail(newErr(CodeArgument, "toJSON 不支持的值：%s", typeName(v)))
}

// jsonControls 是各个控制字符（0x00–0x1f）在 JSON 里的写法：\b \f \n \r \t 用短写法，其余是 \u00xx（小写十六进制）。
var jsonControls = func() (table [32]string) {
	for i := range table {
		table[i] = fmt.Sprintf(`\u%04x`, i)
	}
	table['\b'], table['\f'], table['\n'], table['\r'], table['\t'] = `\b`, `\f`, `\n`, `\r`, `\t`
	return
}()

// writeQuotedJSON 写出字符串的 JSON 字面量：两端加引号，转义 " \ 和控制字符（\b \f \n \r \t 之外的控制字符写成
// \u00xx，小写十六进制，见 jsonControls）；非 ASCII 字符原样输出，不转义 < > &。写不下的错误记在 b.err 里。
func writeQuotedJSON(b *outputBuilder, s string) {
	// 先按「整段不用转义时的长度」预留（至多预留到上限）：普通字符串只分配一次，不是写一点扩一点
	b.b.Grow(min(len(s)+2, MaxOutput+2-b.b.Len()))
	b.write(`"`)
	for _, r := range s {
		switch r {
		case '"':
			b.write(`\"`)
		case '\\':
			b.write(`\\`)
		default:
			if r < 0x20 {
				b.write(jsonControls[r])
			} else {
				b.writeRune(r)
			}
		}
	}
	b.write(`"`)
}
