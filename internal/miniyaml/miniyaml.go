// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// Package miniyaml 解析 action.yml 用到的那一部分 YAML（零依赖）。
//
// 复合动作的 action.yml 来自任务引用的仓库，是不可信输入：这里只认常见写法，认不出的明确报错，不猜。
//
// 认的写法：块映射 / 块序列（含「- key: value」同行起头、序列与键同级的写法）、单双引号标量（可以折行）、
// 块标量（| >，带 - + 与缩进指示）、流式集合（[] {}）、注释、文档开头的 --- 与 %YAML 指令。
// 不认的写法（报错）：锚点 / 别名（& *）、标签（!）、显式键（? ）、多文档、制表符缩进。
//
// 普通标量按 YAML 1.2 核心schema 取类型：null / true / false / 整数 / 小数，其余是字符串。数字保留原文（json.Number），
// 所以 default: 3.10 取出来还是 "3.10"，不会变成 "3.1"——同 actions/runner（YamlDotNet 的 ToString 给的是原文）。
//
// 实现是先按行切开记下缩进，再递归下降。上限：文件 1 MiB、嵌套 64 层——防的是拿畸形文件耗内存、爆栈。
// 嵌套层数块式写法与流式写法（[] {}，写在行内）算法相同：根上的集合算第 0 层，往里每进一层集合加一层，超过 64 层报错。
package miniyaml

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// MaxBytes 是能解析的文件上限（自定）：action.yml 通常只有几 KiB，1 MiB 绰绰有余，同时挡住拿超大文件耗内存的写法。
const MaxBytes = 1 << 20

// maxDepth 是嵌套层数的上限（块式与流式写法一样，见包注释）：复合动作的 action.yml 不会嵌套这么深，再深只可能是畸形文件。
const maxDepth = 64

// keyIndexFrom：映射的键达到这么多之后建一张按键查的索引。重复键的检查、Get 不必每个键都从头比一遍
// （键数翻倍，耗时跟着翻四倍）；键少的时候逐个比更快，不建索引。
const keyIndexFrom = 16

// Kind 是节点的三种形态。
type Kind uint8

// Kind 的三个取值。
const (
	Scalar   Kind = iota // Scalar：标量
	Mapping              // Mapping：映射（键按原文顺序保留）
	Sequence             // Sequence：序列
)

// Node 是解析树上的一个节点：标量、映射（键按原文顺序保留）或序列。
// 空指针不出现：YAML 的 null 是一个 IsNull() 为真的标量节点。
type Node struct {
	kind  Kind
	text  string // Scalar：值（引号 / 块标量已解码）
	quote bool   // Scalar：来自引号或块标量——一定是字符串，不做隐式类型
	keys  []string
	vals  []*Node
	items []*Node
	line  int
	idx   map[string]int // Mapping：键 → 在 keys 里的位置；键多了（keyIndexFrom）才建
}

// add 往映射里记一个键值对。键不能重复，调用方先用 has 查过。
func (n *Node) add(key string, v *Node) {
	if at := len(n.keys); at >= keyIndexFrom {
		if n.idx == nil {
			n.idx = make(map[string]int, at+1)
			for i, k := range n.keys {
				n.idx[k] = i
			}
		}
		n.idx[key] = at
	}
	n.keys, n.vals = append(n.keys, key), append(n.vals, v)
}

// has 报告映射里有没有这个键。
func (n *Node) has(key string) bool {
	if n.idx != nil {
		_, ok := n.idx[key]
		return ok
	}
	return slices.Contains(n.keys, key)
}

// Error 是解析失败：Line 是出错的行（从 1 起；0 = 整个文件的问题）。
type Error struct {
	Line int
	Msg  string
}

func (e *Error) Error() string { return fmt.Sprintf("第 %d 行：%s", e.Line, e.Msg) }

func (n *Node) Kind() Kind { return n.kind }

// IsNull：没写值（null）。
func (n *Node) IsNull() bool { return n.kind == Scalar && !n.quote && n.text == "" }

// Line 是这个节点在文件里的行号。
func (n *Node) Line() int { return n.line }

// Len：映射的键个数 / 序列的项数 / 其余 0。
func (n *Node) Len() int {
	switch n.kind {
	case Mapping:
		return len(n.keys)
	case Sequence:
		return len(n.items)
	}
	return 0
}

// Key 是映射的第 i 个键（按原文顺序）。
func (n *Node) Key(i int) string { return n.keys[i] }

// At 是映射第 i 个键的值 / 序列的第 i 项。
func (n *Node) At(i int) *Node {
	if n.kind == Mapping {
		return n.vals[i]
	}
	return n.items[i]
}

// Get 按键取映射里的值。
func (n *Node) Get(key string) (*Node, bool) {
	if n.kind != Mapping {
		return nil, false
	}
	if n.idx != nil {
		i, ok := n.idx[key]
		if !ok {
			return nil, false
		}
		return n.vals[i], true
	}
	for i, k := range n.keys {
		if k == key {
			return n.vals[i], true
		}
	}
	return nil, false
}

// Text 是标量的字符串形式（null 是空串，数字是原文）；映射 / 序列是空串。
func (n *Node) Text() string { return n.text }

// Value 把子树换成通用的 Go 值：映射 → map[string]any，序列 → []any，标量 → nil / bool / json.Number / string。
// 执行器里现成的形状校验（map[string]any）直接认它。
func (n *Node) Value() any {
	switch n.kind {
	case Mapping:
		m := make(map[string]any, len(n.keys))
		for i, k := range n.keys {
			m[k] = n.vals[i].Value()
		}
		return m
	case Sequence:
		items := make([]any, len(n.items))
		for i, it := range n.items {
			items[i] = it.Value()
		}
		return items
	}
	if n.quote {
		return n.text
	}
	return typed(n.text)
}

// typed：普通标量的隐式类型（YAML 1.2 核心schema）。带指数的写法（1e5）少见，按字符串留着原文。
func typed(s string) any {
	switch s {
	case "", "null", "Null", "NULL", "~":
		return nil
	case "true", "True", "TRUE":
		return true
	case "false", "False", "FALSE":
		return false
	}
	if looksNumber(s) {
		return json.Number(s)
	}
	return s
}

func looksNumber(s string) bool {
	t := strings.TrimLeft(s, "+-")
	digits := 0
	dots := 0
	for i := 0; i < len(t); i++ {
		c := t[i]
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == '.':
			dots++
		default:
			return false
		}
	}
	return digits > 0 && dots <= 1
}

/* ───────── 解析 ───────── */

type parser struct {
	lines []string // 每行去掉缩进之后的内容；空行是 ""
	ind   []int    // 每行的缩进（空行是 0）
	num   []int    // 行号（从 1 起）
	i     int      // 下一个要看的行
}

func (p *parser) fail(line int, format string, a ...any) error {
	return &Error{Line: line, Msg: fmt.Sprintf(format, a...)}
}

func nullNode() *Node { return &Node{} }

// isItem：序列项的起头（"- " 或只有一个 "-"）。
func isItem(s string) bool {
	return s != "" && s[0] == '-' && (len(s) == 1 || s[1] == ' ' || s[1] == '\t')
}

// Parse 解析一份 YAML 文档，返回根节点（action.yml 的根应是映射，由调用方检查）。
func Parse(data []byte) (*Node, error) {
	if len(data) > MaxBytes {
		return nil, &Error{0, fmt.Sprintf("文件超过 %d KiB", MaxBytes/1024)}
	}
	text := strings.TrimPrefix(strings.ReplaceAll(string(data), "\r\n", "\n"), "\uFEFF")
	if strings.ContainsRune(text, 0) {
		return nil, &Error{0, "含 NUL 字符"}
	}
	raw := strings.Split(text, "\n")
	if n := len(raw); raw[n-1] == "" {
		raw = raw[:n-1]
	}
	p := &parser{}
	started := false // 见过内容行
	for no, line := range raw {
		if strings.TrimSpace(line) == "" {
			p.lines, p.ind, p.num = append(p.lines, ""), append(p.ind, 0), append(p.num, no+1)
			continue
		}
		indent := 0
		for indent < len(line) && line[indent] == ' ' {
			indent++
		}
		if line[indent] == '\t' {
			return nil, p.fail(no+1, "缩进不能用制表符（Tab），要用空格")
		}
		content := line[indent:]
		if indent == 0 && (content == "---" || strings.HasPrefix(content, "--- ") || content == "...") {
			if content == "..." {
				break
			}
			if started {
				return nil, p.fail(no+1, "一个文件里只能有一个文档")
			}
			if content = strings.TrimSpace(content[3:]); content == "" {
				continue
			}
		} else if indent == 0 && !started && strings.HasPrefix(content, "%") {
			continue // %YAML 这样的指令
		}
		started = true
		p.lines, p.ind, p.num = append(p.lines, content), append(p.ind, indent), append(p.num, no+1)
	}
	p.skip()
	if p.i >= len(p.lines) {
		return nil, &Error{0, "文件是空的"}
	}
	root, err := p.node(-1, 0)
	if err != nil {
		return nil, err
	}
	p.skip()
	if p.i < len(p.lines) {
		return nil, p.fail(p.num[p.i], "这一行接不上前面的内容")
	}
	return root, nil
}

// skip 跳过空行与注释行。
func (p *parser) skip() {
	for p.i < len(p.lines) && (p.lines[p.i] == "" || p.lines[p.i][0] == '#') {
		p.i++
	}
}

// node 解析从当前行起的一个节点。parentIndent 是它所属的键（或序列项）的缩进：节点与它的续行都必须比它深。
func (p *parser) node(parentIndent, depth int) (*Node, error) {
	p.skip()
	if p.i >= len(p.lines) || p.ind[p.i] <= parentIndent {
		return nullNode(), nil
	}
	if depth > maxDepth {
		return nil, p.fail(p.num[p.i], "嵌套超过 %d 层", maxDepth)
	}
	s, cur := p.lines[p.i], p.ind[p.i]
	if isItem(s) {
		return p.sequence(cur, depth)
	}
	if s[0] == '|' || s[0] == '>' {
		p.i++
		return p.blockScalar(s, parentIndent, p.num[p.i-1])
	}
	if _, _, ok := splitKey(s); ok {
		return p.mapping(cur, depth)
	}
	p.i++
	return p.scalarNode(s, parentIndent, depth, p.num[p.i-1])
}

// mapping 解析缩进为 cur 的块映射（当前行是第一个「键: 值」）。
func (p *parser) mapping(cur, depth int) (*Node, error) {
	m := &Node{kind: Mapping, line: p.num[p.i]}
	for {
		p.skip()
		if p.i >= len(p.lines) || p.ind[p.i] < cur {
			return m, nil
		}
		if p.ind[p.i] > cur {
			return nil, p.fail(p.num[p.i], "缩进多了一层：这一行比上一行的键深，却不是它的值")
		}
		s := p.lines[p.i]
		if isItem(s) {
			return nil, p.fail(p.num[p.i], "序列项不能与键写在同一级缩进上")
		}
		key, rest, ok := splitKey(s)
		if !ok || strings.HasPrefix(key, "? ") || key == "?" {
			return nil, p.fail(p.num[p.i], "这一行不是「键: 值」的写法")
		}
		if key[0] == '&' || key[0] == '*' || key[0] == '!' {
			return nil, p.fail(p.num[p.i], "不支持锚点 / 别名 / 标签（& * !）")
		}
		if m.has(key) {
			return nil, p.fail(p.num[p.i], "键重复了：%s", key)
		}
		v, err := p.valueAfterKey(rest, cur, depth)
		if err != nil {
			return nil, err
		}
		m.add(key, v)
	}
}

// valueAfterKey 解析「键:」后面的值。调用前当前行是这个键所在行。
func (p *parser) valueAfterKey(rest string, keyIndent, depth int) (*Node, error) {
	line := p.i
	rest = strings.TrimLeft(rest, " \t")
	p.i++
	if rest == "" || rest[0] == '#' {
		// 值在后面的行里：更深的一层是块节点；与键同级的序列项也是这个键的值；都没有就是 null
		p.skip()
		if p.i < len(p.lines) {
			if p.ind[p.i] > keyIndent {
				return p.node(keyIndent, depth+1)
			}
			if isItem(p.lines[p.i]) {
				return p.sequence(keyIndent, depth+1)
			}
		}
		return nullNode(), nil
	}
	if rest[0] == '|' || rest[0] == '>' {
		return p.blockScalar(rest, keyIndent, p.num[line])
	}
	// 写在键后面的值与它后面缩进更深一层的块节点算法相同：这个键的值算再深一层
	return p.scalarNode(rest, keyIndent, depth+1, p.num[line])
}

// sequence 解析缩进为 cur 的块序列（当前行是第一项）。
func (p *parser) sequence(cur, depth int) (*Node, error) {
	seq := &Node{kind: Sequence, line: p.num[p.i]}
	for {
		p.skip()
		if p.i >= len(p.lines) || p.ind[p.i] < cur {
			return seq, nil
		}
		if p.ind[p.i] > cur {
			return nil, p.fail(p.num[p.i], "缩进多了一层：这一行比上一项深，却不属于任何一项")
		}
		s := p.lines[p.i]
		if !isItem(s) {
			return seq, nil // 回到与序列同级的键：序列到此为止
		}
		after := strings.TrimLeft(s[1:], " \t")
		if after == "" || after[0] == '#' {
			// 「-」后面是空的：这一项是后面更深一层的一个节点（或没有）
			p.i++
			p.skip()
			if p.i < len(p.lines) && p.ind[p.i] > cur {
				item, err := p.node(cur, depth+1)
				if err != nil {
					return nil, err
				}
				seq.items = append(seq.items, item)
			} else {
				seq.items = append(seq.items, nullNode())
			}
			continue
		}
		// 「- key: value」：把这一行改写成去掉「- 」的样子，当成缩进更深一层的节点交给 node——
		// 后面与 key 同缩进的行就自然接进同一个映射
		p.lines[p.i], p.ind[p.i] = after, cur+1+(len(s)-1-len(after))
		item, err := p.node(cur, depth+1)
		if err != nil {
			return nil, err
		}
		seq.items = append(seq.items, item)
	}
}

// splitKey 在一行里找「键:」——冒号后是空格 / 制表符 / 行尾，键本身不能是空的。返回键与冒号后面的原文。
// 引号包起来的键（"a b": 1）也认。找不到返回 ok=false。
func splitKey(s string) (key, rest string, ok bool) {
	if s == "" {
		return "", "", false
	}
	if s[0] == '"' || s[0] == '\'' {
		sc := &quoteScan{quote: s[0]}
		done, err := sc.feed(s)
		if err != nil || !done {
			return "", "", false
		}
		after := s[sc.at:]
		if after == "" || after[0] != ':' || (len(after) > 1 && after[1] != ' ' && after[1] != '\t') {
			return "", "", false
		}
		return sc.b.String(), after[1:], true
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ':' && (i+1 == len(s) || s[i+1] == ' ' || s[i+1] == '\t') {
			key = strings.TrimRight(s[:i], " \t")
			return key, s[i+1:], key != ""
		}
		if c == '#' && i > 0 && (s[i-1] == ' ' || s[i-1] == '\t') {
			return "", "", false // 行尾注释：后面没有键
		}
	}
	return "", "", false
}

// stripComment 去掉行尾注释（前面有空白才算注释开头）与行尾空白。
func stripComment(s string) string {
	for i := 1; i < len(s); i++ {
		if s[i] == '#' && (s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimRight(s[:i], " \t")
		}
	}
	return strings.TrimRight(s, " \t")
}

// scalarNode 解析写在行内的一个标量位置：引号标量、流式集合、普通标量（都可以折到后面更深的行）。
// 调用前当前行已消费；parentIndent 是它所属键 / 序列项的缩进，续行必须比它深；depth 是这个位置的嵌套层数（见包注释）。
func (p *parser) scalarNode(text string, parentIndent, depth, line int) (*Node, error) {
	if c := text[0]; c == '!' || c == '&' || c == '*' {
		return nil, p.fail(line, "不支持标签 / 锚点 / 别名（! & *）")
	}
	if text == "?" || strings.HasPrefix(text, "? ") {
		return nil, p.fail(line, "不支持显式键（? ）的写法")
	}
	switch text[0] {
	case '"', '\'':
		return p.quoted(text, parentIndent, line)
	case '[', '{':
		return p.flow(text, depth, line)
	}
	return p.plain(text, parentIndent, line)
}

// plain 解析普通标量：续行折成一个空格，中间的空行折成换行。标量里不允许出现「: 」（冒号加空格）——
// YAML 把它当键值分隔符，写错了在 GitHub 上同样解析失败。
func (p *parser) plain(text string, parentIndent, line int) (*Node, error) {
	var b strings.Builder
	add := func(s string, at int) error {
		if _, _, ok := splitKey(s); ok {
			return p.fail(at, "标量里出现了「: 」（冒号加空格）——值里有这种写法要用引号包起来")
		}
		b.WriteString(s)
		return nil
	}
	if err := add(stripComment(text), line); err != nil {
		return nil, err
	}
	breaks := 0
	for p.i < len(p.lines) {
		if p.lines[p.i] == "" {
			breaks++
			p.i++
			continue
		}
		if p.ind[p.i] <= parentIndent || p.lines[p.i][0] == '#' || isItem(p.lines[p.i]) {
			break
		}
		at := p.num[p.i]
		more := stripComment(p.lines[p.i])
		p.i++
		if more == "" {
			continue
		}
		if breaks == 0 {
			b.WriteByte(' ')
		} else {
			b.WriteString(strings.Repeat("\n", breaks))
			breaks = 0
		}
		if err := add(more, at); err != nil {
			return nil, err
		}
	}
	return &Node{kind: Scalar, text: b.String(), line: line}, nil
}

// quoted 解析引号标量；一行没闭合就折到后面更深的行。
func (p *parser) quoted(text string, parentIndent, line int) (*Node, error) {
	sc := &quoteScan{quote: text[0]}
	done, err := sc.feed(text)
	chunk := text
	for err == nil && !done {
		if p.i >= len(p.lines) || (p.lines[p.i] != "" && p.ind[p.i] <= parentIndent) {
			return nil, p.fail(line, "引号没有闭合")
		}
		chunk = "\n" + p.lines[p.i]
		p.i++
		done, err = sc.feed(chunk)
	}
	if err == nil {
		_, err = sc.tail(chunk[sc.at:]) // 闭合引号之后只能是空白或注释
	}
	if err != nil {
		return nil, &Error{Line: line, Msg: err.Error()}
	}
	return &Node{kind: Scalar, text: sc.b.String(), quote: true, line: line}, nil
}

// blockScalar 解析块标量（| 字面 / > 折叠）。内容行比 parentIndent 深；缩进以第一条非空内容行为准（或按指示里的数字）。
// 调用前当前行（标量开头那一行）已消费。
func (p *parser) blockScalar(head string, parentIndent, line int) (*Node, error) {
	style, chomp, explicit, i := head[0], byte(0), 0, 1
	for ; i < len(head); i++ {
		c := head[i]
		switch {
		case c >= '1' && c <= '9' && explicit == 0:
			explicit = int(c - '0')
		case (c == '-' || c == '+') && chomp == 0:
			chomp = c
		case c == ' ' || c == '\t':
			if rest := strings.TrimLeft(head[i:], " \t"); rest != "" && rest[0] != '#' {
				return nil, p.fail(line, "块标量的开头写法不认识：%s", head)
			}
			i = len(head)
		default:
			return nil, p.fail(line, "块标量的开头写法不认识：%s", head)
		}
	}
	content := 0
	if explicit > 0 {
		content = parentIndent + explicit
	}
	var raw []string
	for p.i < len(p.lines) {
		if p.lines[p.i] == "" {
			raw = append(raw, "")
			p.i++
			continue
		}
		if p.ind[p.i] <= parentIndent {
			break
		}
		if content == 0 {
			content = p.ind[p.i]
		}
		if p.ind[p.i] < content {
			break
		}
		raw = append(raw, strings.Repeat(" ", p.ind[p.i]-content)+p.lines[p.i])
		p.i++
	}
	var text string
	if style == '|' {
		if len(raw) > 0 {
			text = strings.Join(raw, "\n") + "\n"
		}
	} else {
		text = foldLines(raw)
	}
	switch {
	case chomp == '-':
		text = strings.TrimRight(text, "\n")
	case chomp == '+':
		// 保留末尾的全部换行
	case strings.TrimRight(text, "\n") != "":
		text = strings.TrimRight(text, "\n") + "\n" // 缺省（clip）：内容末尾恰好一个换行
	default:
		text = ""
	}
	return &Node{kind: Scalar, text: text, quote: true, line: line}, nil
}

// foldLines 是 > 的折叠：相邻的内容行并成一行（换行变空格），空行变换行，缩进更深的行原样保留。
func foldLines(raw []string) string {
	var b strings.Builder
	started, breaks, prevMore := false, 0, false
	for _, l := range raw {
		if strings.TrimRight(l, " \t") == "" {
			breaks++
			continue
		}
		more := l[0] == ' ' || l[0] == '\t'
		switch {
		case !started:
		case breaks > 0:
			b.WriteString(strings.Repeat("\n", breaks))
		case more || prevMore:
			b.WriteByte('\n')
		default:
			b.WriteByte(' ')
		}
		b.WriteString(l)
		started, breaks, prevMore = true, 0, more
	}
	b.WriteString(strings.Repeat("\n", breaks))
	return b.String()
}

// flow 解析流式集合（[] {}），可以跨行。括号没闭合之前后面的行都算它的（闭合的括号可以写在缩进更浅的一行上）。
// depth 是这个集合的嵌套层数：流式集合里的集合一层层往里加，同块式写法一样受 maxDepth 的限制。
func (p *parser) flow(text string, depth, line int) (*Node, error) {
	var b strings.Builder
	st := &flowState{}
	b.WriteString(text)
	st.scan(text)
	for st.open() {
		if p.i >= len(p.lines) {
			return nil, p.fail(line, "流式集合没有闭合：%s", clipText(text, 60))
		}
		b.WriteByte('\n')
		b.WriteString(p.lines[p.i])
		st.scan(p.lines[p.i])
		p.i++
	}
	f := &flowP{s: b.String(), line: line}
	n, err := f.node(depth)
	if err != nil {
		return nil, err
	}
	f.ws()
	if f.i < len(f.s) && f.s[f.i] != '#' {
		return nil, p.fail(line, "流式集合后面还有内容")
	}
	return n, nil
}

func clipText(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

/* ───────── 引号标量的扫描 ───────── */

// quoteScan 扫描引号标量的内容。可以分几次喂（每次一行）：换行按 YAML 折叠——一个换行变空格，
// 连续多个空行变换行；双引号里行尾的 \ 让换行不算数。
type quoteScan struct {
	quote    byte
	b        strings.Builder
	breaks   int  // 待折叠的换行个数
	at       int  // 闭合时：闭合引号在最后喂的那段文本里的位置（之后）
	cont     bool // 双引号里行尾的 \：接下来这个换行不算
	openSeen bool // 已经越过开头的引号
}

func (s *quoteScan) put(str string) {
	if s.breaks > 0 {
		if s.breaks == 1 {
			s.b.WriteByte(' ')
		} else {
			s.b.WriteString(strings.Repeat("\n", s.breaks-1))
		}
		s.breaks = 0
	}
	s.b.WriteString(str)
}

// tail：闭合引号之后只能是空白或注释。
func (s *quoteScan) tail(rest string) (bool, error) {
	rest = strings.TrimLeft(rest, " \t")
	if rest == "" || rest[0] == '#' {
		return true, nil
	}
	return false, fmt.Errorf("引号标量后面还有内容：%s", clipText(rest, 40))
}

// feed 喂一段文本，第一段以开头的引号起头；返回标量是否闭合（闭合之后的内容由调用方检查）。
func (s *quoteScan) feed(text string) (bool, error) {
	i := 0
	if !s.openSeen {
		s.openSeen, i = true, 1
	}
	for ; i < len(text); i++ {
		c := text[i]
		if s.quote == '\'' {
			switch {
			case c == '\'':
				if i+1 < len(text) && text[i+1] == '\'' {
					s.put("'")
					i++
					continue
				}
				s.at = i + 1
				return true, nil
			case c == '\n':
				if s.cont {
					s.cont = false
				} else {
					s.breaks++
				}
			case s.breaks > 0 && (c == ' ' || c == '\t'):
				// 折行之后的行首空白不算内容
			default:
				s.put(string(c))
			}
			continue
		}
		switch {
		case c == '"':
			s.at = i + 1
			return true, nil
		case c == '\n':
			if s.cont {
				s.cont = false
			} else {
				s.breaks++
			}
		case s.breaks > 0 && (c == ' ' || c == '\t'):
			// 折行之后的行首空白不算内容
		case c == '\\':
			if i+1 >= len(text) {
				s.cont = true // 行尾的 \：如果后面是换行，换行不算
				continue
			}
			i++
			var out string
			switch e := text[i]; e {
			case 'n':
				out = "\n"
			case 't':
				out = "\t"
			case 'r':
				out = "\r"
			case '0':
				out = "\x00"
			case 'a':
				out = "\a"
			case 'b':
				out = "\b"
			case 'e':
				out = "\x1b"
			case 'f':
				out = "\f"
			case 'v':
				out = "\v"
			case '"', '\\', '/':
				out = string(e)
			case ' ':
				out = " "
			case 'x', 'u', 'U':
				width := map[byte]int{'x': 2, 'u': 4, 'U': 8}[e]
				if i+width >= len(text) {
					return false, fmt.Errorf("\\%c 的十六进制位数不够", e)
				}
				var r rune
				for k := 1; k <= width; k++ {
					d := hexDigit(text[i+k])
					if d < 0 {
						return false, fmt.Errorf("\\%c 后面不是十六进制数字", e)
					}
					r = r<<4 | rune(d)
				}
				if r > 0x10FFFF || (r >= 0xD800 && r <= 0xDFFF) {
					return false, fmt.Errorf("\\%c 的码点不合法", e)
				}
				out, i = string(r), i+width
			default:
				return false, fmt.Errorf(`双引号里的转义 \%s 不认识`, string(e))
			}
			s.put(out)
		default:
			s.put(string(c))
		}
	}
	return false, nil
}

func hexDigit(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

/* ───────── 流式集合 ───────── */

// flowState 记流式集合扫到哪里：括号深度、是否在引号里。用来判断一份跨行的流式集合闭合了没有。
type flowState struct {
	depth int
	quote byte
	esc   bool
}

func (s *flowState) open() bool { return s.depth > 0 || s.quote != 0 }

func (s *flowState) scan(text string) {
	for i := 0; i < len(text); i++ {
		c := text[i]
		if s.quote != 0 {
			if s.quote == '"' && s.esc {
				s.esc = false
			} else if s.quote == '"' && c == '\\' {
				s.esc = true
			} else if c == s.quote {
				s.quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			s.quote = c
		case '[', '{':
			s.depth++
		case ']', '}':
			s.depth--
		case '#':
			return
		}
	}
}

// flowP 解析已经拼成一串的流式集合。
type flowP struct {
	s    string
	i    int
	line int
}

func (f *flowP) fail(format string, a ...any) error {
	return &Error{Line: f.line, Msg: fmt.Sprintf(format, a...)}
}

func (f *flowP) ws() {
	for f.i < len(f.s) && (f.s[f.i] == ' ' || f.s[f.i] == '\t' || f.s[f.i] == '\n') {
		f.i++
	}
}

// node 读流式集合里的一个值；depth 是它所在的嵌套层数（它要是集合，就是这个集合的层数）。
func (f *flowP) node(depth int) (*Node, error) {
	f.ws()
	if f.i >= len(f.s) {
		return nullNode(), nil
	}
	switch c := f.s[f.i]; c {
	case '[':
		return f.sequence(depth)
	case '{':
		return f.mapping(depth)
	case '"', '\'':
		sc := &quoteScan{quote: c}
		done, err := sc.feed(f.s[f.i:])
		if err != nil {
			return nil, f.fail("%s", err.Error())
		}
		if !done {
			return nil, f.fail("引号没有闭合")
		}
		f.i += sc.at
		return &Node{kind: Scalar, text: sc.b.String(), quote: true, line: f.line}, nil
	case ']', '}', ',', '#':
		return nullNode(), nil // 没写值
	}
	start := f.i
	for f.i < len(f.s) {
		c := f.s[f.i]
		if c == ',' || c == ']' || c == '}' {
			break
		}
		if c == ':' && (f.i+1 == len(f.s) || strings.IndexByte(" \t\n,]}", f.s[f.i+1]) >= 0) {
			break
		}
		if c == '#' && f.i > start && (f.s[f.i-1] == ' ' || f.s[f.i-1] == '\t') {
			break
		}
		f.i++
	}
	text := strings.TrimRight(f.s[start:f.i], " \t\n")
	if text == "" {
		return nullNode(), nil
	}
	if text[0] == '!' || text[0] == '&' || text[0] == '*' {
		return nil, f.fail("不支持标签 / 锚点 / 别名（! & *）")
	}
	return &Node{kind: Scalar, text: text, line: f.line}, nil
}

// sequence 读流式序列 []，depth 是它的嵌套层数；里面的每一项算再深一层。
func (f *flowP) sequence(depth int) (*Node, error) {
	if depth > maxDepth {
		return nil, f.fail("嵌套超过 %d 层", maxDepth)
	}
	seq := &Node{kind: Sequence, line: f.line}
	f.i++
	for {
		f.ws()
		if f.i >= len(f.s) {
			return nil, f.fail("流式集合没有闭合")
		}
		if f.s[f.i] == ']' {
			f.i++
			return seq, nil
		}
		item, err := f.node(depth + 1)
		if err != nil {
			return nil, err
		}
		seq.items = append(seq.items, item)
		if err := f.nextOf(']'); err != nil {
			return nil, err
		}
		if f.s[f.i] == ']' {
			f.i++
			return seq, nil
		}
	}
}

// mapping 读流式映射 {}，depth 是它的嵌套层数；里面每个键的值算再深一层。
func (f *flowP) mapping(depth int) (*Node, error) {
	if depth > maxDepth {
		return nil, f.fail("嵌套超过 %d 层", maxDepth)
	}
	m := &Node{kind: Mapping, line: f.line}
	f.i++
	for {
		f.ws()
		if f.i >= len(f.s) {
			return nil, f.fail("流式集合没有闭合")
		}
		if f.s[f.i] == '}' {
			f.i++
			return m, nil
		}
		keyNode, err := f.key()
		if err != nil {
			return nil, err
		}
		key := keyNode.Text()
		if m.has(key) {
			return nil, f.fail("键重复了：%s", key)
		}
		f.ws()
		if f.i >= len(f.s) || f.s[f.i] != ':' {
			return nil, f.fail("流式映射里「%s」后面缺冒号", clipText(key, 30))
		}
		f.i++
		v, err := f.node(depth + 1)
		if err != nil {
			return nil, err
		}
		m.add(key, v)
		if err := f.nextOf('}'); err != nil {
			return nil, err
		}
		if f.s[f.i] == '}' {
			f.i++
			return m, nil
		}
	}
}

// key 读流式映射里的一个键（引号或普通标量，到冒号为止）。
func (f *flowP) key() (*Node, error) {
	f.ws()
	if f.i < len(f.s) && (f.s[f.i] == '"' || f.s[f.i] == '\'') {
		return f.node(0) // 引号包起来的键：是标量，不占嵌套层数
	}
	start := f.i
	for f.i < len(f.s) && f.s[f.i] != ':' && f.s[f.i] != ',' && f.s[f.i] != '}' {
		f.i++
	}
	key := strings.TrimSpace(f.s[start:f.i])
	if key == "" {
		return nil, f.fail("流式映射里的键是空的")
	}
	return &Node{kind: Scalar, text: key, quote: true}, nil
}

// nextOf：一项之后是逗号（越过它）或结尾的闭合括号 close；别的写法都是错。
func (f *flowP) nextOf(close byte) error {
	f.ws()
	if f.i >= len(f.s) {
		return f.fail("流式集合没有闭合")
	}
	switch f.s[f.i] {
	case close:
		return nil
	case ',':
		f.i++
		return nil
	}
	return f.fail("流式集合里这一处写法不对：%s", clipText(f.s[f.i:], 30))
}
