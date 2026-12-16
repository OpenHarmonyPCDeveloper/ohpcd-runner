// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// messageShape 的上限：数组的每一层只展开前两项，最多写到第六层，总长不超过 4000 个字符。
const (
	shapeMaxItems = 2
	shapeMaxDepth = 6
	shapeMaxBytes = 4000
)

// messageShape 把一条 JSON 消息的形状写成一行文字，用来说明「读不出来」的作业消息长什么样。
//
// 只写键名、类型与数组的长度，不写值——作业消息里带着凭据。三处例外：键名是 type 的数字（模板记号的类型标记）、布尔值
// （是不是密钥、有没有停用一类的标记）、键值对里键的名字（输入、环境变量、输出叫什么）。以 ${{ 开头的字符串记成 expr。
// 读不出来、或者写到上限，就写到那里为止。
func messageShape(data []byte) string {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return "（不是 JSON）"
	}
	w := &shapeWriter{}
	w.value(v, "", 0)
	shape := w.String()
	if len(shape) > shapeMaxBytes {
		// 不在一个多字节字符的中间截断。
		cut := shapeMaxBytes
		for cut > 0 && !utf8.RuneStart(shape[cut]) {
			cut--
		}
		shape = shape[:cut] + "…"
	}
	return shape
}

type shapeWriter struct{ strings.Builder }

func (w *shapeWriter) put(text string) {
	if w.Len() > shapeMaxBytes {
		return
	}
	w.WriteString(text)
}

// value 写一个值的形状。key 是它所在的键名，只在写数字与表达式记号时用到。
func (w *shapeWriter) value(v any, key string, depth int) {
	if w.Len() > shapeMaxBytes {
		return
	}
	switch x := v.(type) {
	case nil:
		w.put("null")
	case bool:
		w.put(strconv.FormatBool(x))
	case float64:
		if strings.EqualFold(key, "type") {
			w.put(strconv.FormatFloat(x, 'f', -1, 64))
		} else {
			w.put("n")
		}
	case string:
		if strings.HasPrefix(x, "${{") {
			w.put("expr")
		} else if strings.EqualFold(key, "expr") {
			w.put("expr?") // 表达式记号里不带 ${{ }} 的文字：读的时候要留意
		} else {
			w.put("s")
		}
	case []any:
		w.put("[" + strconv.Itoa(len(x)) + "]")
		if depth < shapeMaxDepth {
			w.items(x, key, depth+1)
		}
	case map[string]any:
		if name, item, ok := shapePair(x); ok {
			// 模板记号的键值对 {"Key":…,"Value":…}：键的名字写出来，值按记号写
			w.put("{" + name + ":")
			w.value(item, "Value", depth+1)
			w.put("}")
			return
		}
		w.put("{")
		names := make([]string, 0, len(x))
		for name := range x {
			names = append(names, name)
		}
		sort.Strings(names)
		for i, name := range names {
			if i > 0 {
				w.put(",")
			}
			w.put(name + ":")
			w.value(x[name], name, depth+1)
		}
		w.put("}")
	default:
		w.put("?")
	}
}

// items 写数组的前几项，再有的话写一个省略号。
func (w *shapeWriter) items(list []any, key string, depth int) {
	w.put("{")
	for i := range list {
		if i >= shapeMaxItems {
			w.put(",…")
			break
		}
		if i > 0 {
			w.put(",")
		}
		w.value(list[i], key, depth)
	}
	w.put("}")
}

// shapePair：这个对象是不是模板记号的键值对 {"Key":<文字>,"Value":<记号>}。是的话带回键的名字与值。
func shapePair(obj map[string]any) (string, any, bool) {
	var name string
	var item any
	haveKey, haveValue := false, false
	for k, v := range obj {
		switch {
		case strings.EqualFold(k, "key"):
			text, ok := v.(string)
			if !ok {
				return "", nil, false
			}
			name, haveKey = text, true
		case strings.EqualFold(k, "value"):
			item, haveValue = v, true
		default:
			return "", nil, false
		}
	}
	return name, item, haveKey && haveValue
}
