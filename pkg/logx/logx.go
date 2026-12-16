// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// Package logx：一行一条的结构化日志 + 密钥遮蔽。
//
// Runner 进程里经手的敏感值（工位令牌、scoped token、换到的明文、模型 key）每一个进进程就登记进
// Redactor；任何一行日志写出前整体过一遍遮蔽——这是「凭据不落盘、不进日志」的最后一道闸，
// 不依赖每个调用点自觉。
package logx

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Level 是日志级别，数值越大越严重；低于日志器下限的行不写出。
type Level int

const (
	// Debug 是排障时才开的详细输出。
	Debug Level = iota
	// Info 是缺省级别。
	Info
	// Warn 是告警：出了问题，Runner 还在继续运行。
	Warn
	// Error 是错误：这一次操作没有成功。
	Error
)

var levelName = map[Level]string{Debug: "DEBUG", Info: "INFO", Warn: "WARN", Error: "ERROR"}

// ParseLevel 解析日志级别；不认识的名字返回 false。
func ParseLevel(s string) (Level, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return Debug, true
	case "info", "":
		return Info, true
	case "warn", "warning":
		return Warn, true
	case "error":
		return Error, true
	}
	return Info, false
}

const mask = "***"

// Redactor 登记敏感值并把它从文本里遮掉。
//
// 一个值登记进来时，同时登记它在 JSON 里转义之后的写法：日志的一行是「消息 + JSON 字段」，值里的 `&`、`<`、
// 引号、非 ASCII 字符进了 JSON 字段就变成了 `\u0026`、`\"`、`\u4e2d` 这样的写法，和原值对不上；只登记原值的话，
// 这样的行就遮不住。遮的时候按写法的长度从长到短替换，互相包含的值总是遮得最多。
type Redactor struct {
	mu sync.Mutex
	// secrets 是已登记的值与它被登记的次数。同一个值可能同时被几个持有者登记（并发的两个任务拿到同一个租户的
	// 模型 key）：注销一次只是放下一份，最后一个放下时才真正移除——否则一个任务结束，另一个任务的日志就遮不住了
	secrets map[string]int
	// forms 是所有已登记的值的各种写法，按长度从长到短排好；dirty 表示登记变了、还没重排
	forms []string
	dirty bool
}

// NewRedactor 建一个还没有登记任何敏感值的遮蔽器。
func NewRedactor() *Redactor { return &Redactor{secrets: map[string]int{}} }

// jsonForms 列出一个值在 JSON 文本里可能出现的写法（不含原值）：
//   - encoding/json 的写法：引号、反斜杠、控制字符前加反斜杠，`&`、`<`、`>` 写成 \u0026 这种形式；
//   - 所有非 ASCII 字符都写成 \uXXXX 的写法（十六进制字母小写与大写各一种）。
func jsonForms(v string) []string {
	var out []string
	if b, err := json.Marshal(v); err == nil && len(b) >= 2 {
		out = append(out, string(b[1:len(b)-1]))
	}
	var sb strings.Builder
	for _, r := range v {
		switch {
		case r == '"':
			sb.WriteString(`\"`)
		case r == '\\':
			sb.WriteString(`\\`)
		case r == '\n':
			sb.WriteString(`\n`)
		case r == '\r':
			sb.WriteString(`\r`)
		case r == '\t':
			sb.WriteString(`\t`)
		case r < 0x80:
			sb.WriteRune(r)
		case r > 0xFFFF:
			sb.WriteString(fmt.Sprintf(`\u%04x\u%04x`, 0xD800+(r-0x10000)>>10, 0xDC00+(r-0x10000)&0x3FF))
		default:
			sb.WriteString(fmt.Sprintf(`\u%04x`, r))
		}
	}
	if full := sb.String(); full != v {
		out = append(out, full, upperHex(full))
	}
	seen := map[string]struct{}{v: {}}
	uniq := out[:0]
	for _, s := range out {
		if _, dup := seen[s]; dup || s == "" {
			continue
		}
		seen[s] = struct{}{}
		uniq = append(uniq, s)
	}
	return uniq
}

// upperHex 把 \uXXXX 里的十六进制字母换成大写（\u4e2d → \u4E2D）。
func upperHex(s string) string {
	b := []byte(s)
	for i := 0; i+5 < len(b); i++ {
		if b[i] == '\\' && b[i+1] == 'u' {
			for j := i + 2; j <= i+5; j++ {
				if b[j] >= 'a' && b[j] <= 'f' {
					b[j] -= 'a' - 'A'
				}
			}
		}
	}
	return string(b)
}

// Add 登记一个敏感值（短于 6 个字符的不登记：会把普通文本也遮掉）。同一个值登记几次，就要注销几次才移除。
func (r *Redactor) Add(values ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range values {
		if len(v) >= 6 {
			if r.secrets[v] == 0 {
				r.dirty = true
			}
			r.secrets[v]++
		}
	}
}

// Forget 注销一个敏感值（任务结束、令牌作废）。注销的是登记时的原值，它的各种转义写法一并注销。
// 值被登记过多次时只放下一次，最后一个持有者放下之后才移除；没有登记过的值忽略了事。
func (r *Redactor) Forget(values ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range values {
		if n, ok := r.secrets[v]; ok {
			if n <= 1 {
				delete(r.secrets, v)
			} else {
				r.secrets[v] = n - 1
			}
			r.dirty = true
		}
	}
}

// Registered 返回一个值现在是否登记在表里（测试与自检用）。
func (r *Redactor) Registered(v string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.secrets[v] > 0
}

// ordered 返回所有已登记的值的各种写法，按长度从长到短排好。
func (r *Redactor) ordered() []string {
	if !r.dirty {
		return r.forms
	}
	seen := make(map[string]struct{}, len(r.secrets)*4)
	r.forms = r.forms[:0]
	for v := range r.secrets {
		seen[v] = struct{}{}
		r.forms = append(r.forms, v)
		for _, f := range jsonForms(v) {
			if _, dup := seen[f]; dup {
				continue
			}
			seen[f] = struct{}{}
			r.forms = append(r.forms, f)
		}
	}
	sort.SliceStable(r.forms, func(i, j int) bool { return len(r.forms[i]) > len(r.forms[j]) })
	r.dirty = false
	return r.forms
}

// Scrub 把所有已登记的敏感值（连同它们的转义写法）换成 ***。
func (r *Redactor) Scrub(text string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.ordered() {
		if strings.Contains(text, s) {
			text = strings.ReplaceAll(text, s, mask)
		}
	}
	return text
}

// Logger 写 `时间 级别 消息 {字段}`；整行过 Redactor。
type Logger struct {
	mu  sync.Mutex
	w   io.Writer
	min Level
	red *Redactor
	now func() time.Time
}

// New 建一个日志器：写到 w，只写出级别不低于 min 的行，每一行写出前先过一遍遮蔽器。red 为 nil 时自建一个遮蔽器。
func New(w io.Writer, min Level, red *Redactor) *Logger {
	if red == nil {
		red = NewRedactor()
	}
	return &Logger{w: w, min: min, red: red, now: time.Now}
}

// Writer 返回底层输出（tasktool 之类要直写 stdout 的地方用）。
func (l *Logger) Writer() io.Writer { return l.w }

// Redactor 返回日志器用的遮蔽器（调用方要把新敏感值登记进来）。
func (l *Logger) Redactor() *Redactor { return l.red }

func (l *Logger) log(level Level, msg string, kv ...any) {
	if level < l.min {
		return
	}
	line := l.now().UTC().Format("2006-01-02T15:04:05.000Z") + " " + levelName[level] + " " + msg
	if len(kv) > 0 {
		fields := make(map[string]any, len(kv)/2)
		for i := 0; i+1 < len(kv); i += 2 {
			k, ok := kv[i].(string)
			if !ok {
				k = fmt.Sprint(kv[i])
			}
			fields[k] = kv[i+1]
		}
		if b, err := json.Marshal(fields); err == nil {
			line += " " + string(b)
		} else {
			line += " " + fmt.Sprint(fields)
		}
	}
	line = l.red.Scrub(line)
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = io.WriteString(l.w, line+"\n")
}

func (l *Logger) Debug(msg string, kv ...any) { l.log(Debug, msg, kv...) }
func (l *Logger) Info(msg string, kv ...any)  { l.log(Info, msg, kv...) }
func (l *Logger) Warn(msg string, kv ...any)  { l.log(Warn, msg, kv...) }
func (l *Logger) Error(msg string, kv ...any) { l.log(Error, msg, kv...) }

// Clip 把文本截到 n 个字节（按 rune 边界），用于错误信息进审计。
func Clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	b := []rune(s)
	out := string(b[:0])
	for _, r := range b {
		if len(out)+len(string(r)) > n-3 {
			break
		}
		out += string(r)
	}
	return out + "…"
}

// Tail 把文本截到末尾 n 个字节（按 rune 边界），前面加省略号。报错信息通常在输出的最后几行，
// `stdout_tail` / `stderr_tail` 这类字段要的是尾部——Clip 留头，Tail 留尾。
func Tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	b := []rune(s)
	start, size := len(b), 0
	for start > 0 && size+utf8.RuneLen(b[start-1]) <= n-3 {
		size += utf8.RuneLen(b[start-1])
		start--
	}
	return "…" + string(b[start:])
}
