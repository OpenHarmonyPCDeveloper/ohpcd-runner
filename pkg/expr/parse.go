// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// Package expr 实现 GitHub Actions 表达式的解析、校验与求值（PROTOCOL §3.13「表达式」）。
//
// 控制面的实现与这里遵守同一份语义：可执行的规格是语料
// protocol/expr-cases.json——每一条都必须给出同样的结果。要改语义，先改语料，再让各边同时过。
//
// 语言：字面量（null / true / false / NaN / Infinity / 数字 / 字符串）、上下文取值（a.b、a['b']、a[b]、a[0]、
// a.*、a[*]）、! < <= > >= == != && ||（没有算术：1 + 2 就是语法错误）、contains / startsWith / endsWith /
// format / join / toJSON / fromJSON / case、状态函数 success() / failure() / cancelled() / always()、
// 字符串模板（`${{ … }}` 与文字混排）。hashFiles 是 Runner 独有的函数：引擎自己不读文件，由调用方传入
// 「宿主能力」（HashFilesFunc）；没有宿主能力时 hashFiles(...) 的结果是空串。
//
// 上下文名、函数名、属性名都不分大小写（EvalOptions.CaseSensitiveRoots 列出的根，第一层的键除外）；取不到的
// 成员是 null。求不出来的表达式一律返回 *Error：不许猜成 true 也不许猜成 false，由调用方决定怎么处置。
package expr

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Code 是稳定的错误类别，三份实现共用同一组，语料按它断言。
type Code string

const (
	// CodeSyntax：语法错误（写错的字面量、缺括号、算术、字面量后面直接取属性、空的 ${{ }}……）
	CodeSyntax Code = "syntax"
	// CodeMixed：if 里把 ${{ }} 和别的文字混在了一起
	CodeMixed Code = "mixed"
	// CodeRoot：引用了这里不可用的上下文名
	CodeRoot Code = "root"
	// CodeFunction：调用了不认识的函数
	CodeFunction Code = "function"
	// CodeArgument：函数参数个数或类型不对；format 的格式串写错；字符串位置上出现了数组或对象；
	// 表达式产生的字符串（format、join、toJSON 的结果、字符串模板的结果）超过 MaxOutput；
	// 一次求值里的函数调用次数或产生的字符串总长度超过 MaxCalls、MaxTotalOutput
	CodeArgument Code = "argument"
)

// Error 是表达式有误：语法错、引用了这里不可用的上下文、不认识的函数、参数不对……
type Error struct {
	Code Code
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

func newErr(code Code, format string, a ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, a...)}
}

// 长度与嵌套深度的上限（防资源耗尽）。各份实现自定，只要超限报错：长度与嵌套层数在解析时查，按语法错误处理；
// 结果的长度、函数调用的次数、产生的字符串总长度在求值时查，按 argument 错误处理。
const (
	// MaxLength 是一个表达式的长度上限（按字符数计）
	MaxLength = 21000
	// MaxDepth 是括号、函数参数、下标的嵌套层数上限
	MaxDepth = 50
	// MaxOutput 是一个表达式写出的文本的上限（按字节数计）。产生字符串的运算都受它约束：format、join、toJSON
	// 的结果，字符串模板的结果（两个分支都是）。引用上下文里的值、字面量是原样返回，不在求值器里逐个量长度。
	// 取 1 MiB：与 Runner 给单步输出、环境变量文件的上限（1 MiB）相同——上下文里的一整个值原样放进
	// format 或模板都放得下，正常的使用碰不到它。要挡的是层层放大的写法，例如 format('{0}{0}{0}{0}', format(…))：
	// 一层放大四倍，十几层就是上亿字节；join 是「元素个数 × 分隔符长度」；嵌套的 toJSON 每层把引号与反斜杠
	// 各转义成两个字符。超限是 argument 错误；各运算都是拼之前或边拼边判断，不会先整个拼出来再量。
	MaxOutput = 1 << 20
	// MaxCalls 是一次求值里函数调用的次数上限。MaxOutput 只管一个运算的结果，管不了运算的个数：把几百个「结果
	// 刚好不到 1 MiB」的运算用 && 串起来，每个都要把 1 MiB 的字符串真正拼出来，单次求值就要花掉数秒的处理器时间。
	// 求值时走到的每次函数调用都算一次（状态函数、hashFiles 也算）；&& / || 短路掉的一边、case 与 format 用不到的
	// 参数里的调用没有求值，不算。超过是 argument 错误。
	//
	// 「一次求值」是一次最外层的 Evaluate / EvaluateTemplate（EvaluateCondition 经由 Evaluate）：嵌套的函数调用、模板里
	// 的各个表达式共用一份，下一次求值重新计。MaxCalls、MaxTotalOutput 与控制面的实现取值相同、计法也相同
	// （同一段表达式在两边必须得到同样的结果）。
	MaxCalls = 1000
	// MaxTotalOutput 是一次求值里产生的字符串的总长度上限（按字节数计）。计入的只有两处：每个函数调用返回的
	// 字符串（format、join、toJSON 新拼出来的结果，与 case 的结果、join 的标量这样原样返回参数的，一样计入）、
	// 与文字混排的字符串模板渲染出的文本。引用上下文里的值、字面量不经过求值器拼装，不计；整段恰好是一个表达式
	// 的模板没有拼出新的字符串（里面的函数调用已经各自计入），也不计。超过是 argument 错误。
	MaxTotalOutput = 4 << 20

	int32Max = 2147483647
)

// Kind 决定 Node 的其余字段怎么读。
type Kind uint8

// Kind 的取值。
const (
	KindLiteral Kind = iota // KindLiteral：字面量，值在 Value
	KindRef                 // KindRef：引用上下文根，Root 是上下文根名（照写法保存）
	KindProp                // KindProp：取属性，Args[0] 是基对象，Name 是属性名（照写法保存）
	KindIndex               // KindIndex：取下标，Args[0] 是基对象，Args[1] 是下标表达式
	KindWild                // KindWild：对象筛选 a.* / a[*]，Args[0] 是基对象
	KindGroup               // KindGroup：括号括起来的表达式，Args[0]（括号之后可以继续取成员）
	KindCall                // KindCall：函数调用，Name（照写法保存）、Args 是参数
	KindUnary               // KindUnary：取反，Op 是 "!"，Args[0]
	KindBinary              // KindBinary：二元运算，Op 是运算符，Args 是左右两个操作数
)

// Node 是表达式的一个节点。成员类节点把基对象放在 Args[0]，沿 Args 递归就能走完整棵树。
type Node struct {
	Kind  Kind
	Value any
	Root  string
	Name  string
	Op    string
	Args  []*Node
}

// walk 先序遍历 node 和它的全部子节点。
func walk(n *Node, fn func(*Node)) {
	fn(n)
	for _, child := range n.Args {
		walk(child, fn)
	}
}

// UsesStatusFunction 报告表达式里有没有显式调用状态函数。
//
// Actions 的规则：if 不含任何状态函数时自动等价于 success() && (<条件>)。必须静态扫 AST，不能靠
// 「求值时有没有调到」——false && failure() 短路后根本不会调。
func UsesStatusFunction(n *Node) bool {
	found := false
	walk(n, func(item *Node) {
		if item.Kind == KindCall && statusFunctions[strings.ToLower(item.Name)] {
			found = true
		}
	})
	return found
}

// CollectRoots 把表达式引用的上下文根（github / needs / …，照写法）逐个交给 fn——校验时用它拒绝未知上下文。
func CollectRoots(n *Node, fn func(root string)) {
	walk(n, func(item *Node) {
		if item.Kind == KindRef {
			fn(item.Root)
		}
	})
}

// Calls 报告表达式里有没有调用某个函数（名字不分大小写）。静态扫 AST，求值时走不到的分支也算。
func Calls(n *Node, name string) bool {
	low := strings.ToLower(name)
	found := false
	walk(n, func(item *Node) {
		if item.Kind == KindCall && strings.ToLower(item.Name) == low {
			found = true
		}
	})
	return found
}

/* ───────── 词法 ───────── */

type tokenKind uint8

const (
	tokStr tokenKind = iota
	tokNum
	tokIdent
	tokSym
	tokEOF
)

type token struct {
	kind tokenKind
	str  string  // 字符串的值、标识符 / 函数名 / 上下文名、符号
	num  float64 // 数字
}

var symbols = []string{"&&", "||", "==", "!=", "<=", ">=", "<", ">", "!", "(", ")", "[", "]", ".", ",", "*"}

// numberStop：数字记号一直读到这些字符或空白之前为止（"." 不算，它可以出现在数字里）。
const numberStop = "[](),!<>=&|"

var identStart = func(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
var identChar = func(c byte) bool { return identStart(c) || c >= '0' && c <= '9' || c == '-' }

// isLogical：这些符号之后的 "." 开头的记号是数字（.5），不是取属性。
func isLogical(sym string) bool {
	return slices.Contains([]string{"!", "==", "!=", "<", "<=", ">", ">=", "&&", "||"}, sym)
}

var decimalRe = regexp.MustCompile(`^[+-]?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)

// numberLiteral 把数字记号的文本解析成数值；解析不出返回 false（调用方转成语法错误）。
//
// 十六进制、八进制按 32 位有符号整数解析（前缀的 x / o 必须是小写）：十六进制至多 8 个数字，超出算解析失败；
// 八进制对 2^32 取模。十进制按双精度解析，超出范围的到 ±Infinity 或 0。
func numberLiteral(text string) (float64, bool) {
	if strings.HasPrefix(text, "0x") || strings.HasPrefix(text, "0o") {
		return radixLiteral(text)
	}
	if decimalRe.MatchString(text) {
		// "1." 这种写法：去掉末尾的小数点再解析，数值相同
		if f, err := strconv.ParseFloat(strings.TrimSuffix(text, "."), 64); err == nil || errors.Is(err, strconv.ErrRange) {
			return f, true
		}
		return 0, false
	}
	switch text {
	case "Infinity":
		return math.Inf(1), true
	case "-Infinity":
		return math.Inf(-1), true
	}
	return 0, false
}

func radixLiteral(text string) (float64, bool) {
	digits := text[2:]
	if digits == "" {
		return 0, false
	}
	var value uint64
	if text[1] == 'x' {
		if len(digits) > 8 {
			return 0, false
		}
		v, err := strconv.ParseUint(digits, 16, 32)
		if err != nil {
			return 0, false
		}
		value = v
	} else {
		for i := 0; i < len(digits); i++ {
			d := digits[i]
			if d < '0' || d > '7' {
				return 0, false
			}
			value = (value*8 + uint64(d-'0')) & 0xFFFFFFFF
		}
	}
	if value >= 0x80000000 {
		return float64(int64(value) - 1<<32), true // 按补码回绕
	}
	return float64(value), true
}

// parseNumber 是「字符串转数字」的规则（比较、数组下标、join 的分隔符用）：去掉首尾空白，空串是 0；
// 其余按数字记号的规则解析，解析不出是 NaN。
func parseNumber(text string) float64 {
	text = trimBlank(text)
	if text == "" {
		return 0
	}
	if f, ok := numberLiteral(text); ok {
		return f
	}
	return math.NaN()
}

// isBlank 报告 r 是不是空白（同 Python 的 str.isspace()：Unicode 空白，另有 U+001C–U+001F 四个分隔符）。
func isBlank(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

func trimBlank(s string) string { return strings.TrimFunc(s, isBlank) }

// readString 从 start（引号）读到字符串结束：连续两个相同引号表示一个引号，反斜杠是普通字符。
func readString(src string, start int) (string, int, error) {
	quote := src[start]
	var b strings.Builder
	for i := start + 1; i < len(src); {
		if src[i] == quote {
			if i+1 < len(src) && src[i+1] == quote {
				b.WriteByte(quote)
				i += 2
				continue
			}
			return b.String(), i + 1, nil
		}
		b.WriteByte(src[i])
		i++
	}
	return "", 0, newErr(CodeSyntax, "字符串没有闭合")
}

// tokenize 把源码切成记号，末尾补一个 eof。
func tokenize(src string) ([]token, error) {
	out := make([]token, 0, 16)
	i, n := 0, len(src)
	for i < n {
		ch, width := utf8.DecodeRuneInString(src[i:])
		switch {
		case isBlank(ch):
			i += width
			continue
		case ch == '\'' || ch == '"':
			value, next, err := readString(src, i)
			if err != nil {
				return nil, err
			}
			out = append(out, token{kind: tokStr, str: value})
			i = next
			continue
		case ch >= '0' && ch <= '9' || ch == '+' || ch == '-' || ch == '.' && dotStartsNumber(out):
			j := i
			for j < n {
				c, w := utf8.DecodeRuneInString(src[j:])
				if isBlank(c) || strings.ContainsRune(numberStop, c) {
					break
				}
				j += w
			}
			value, ok := numberLiteral(src[i:j])
			if !ok {
				return nil, newErr(CodeSyntax, "写错的数字：%q", clip(src[i:j], 20))
			}
			out = append(out, token{kind: tokNum, num: value})
			i = j
			continue
		case identStart(src[i]):
			j := i + 1
			for j < n && identChar(src[j]) {
				j++
			}
			out = append(out, token{kind: tokIdent, str: src[i:j]})
			i = j
			continue
		}
		matched := false
		for _, sym := range symbols {
			if strings.HasPrefix(src[i:], sym) {
				out = append(out, token{kind: tokSym, str: sym})
				i += len(sym)
				matched = true
				break
			}
		}
		if !matched {
			return nil, newErr(CodeSyntax, "无法识别的字符 %q（位置 %d）", ch, i)
		}
	}
	return append(out, token{kind: tokEOF}), nil
}

// dotStartsNumber：以 "." 开头的数字只在表达式开头、逗号、左括号、左下标、逻辑运算符之后才算数字。
func dotStartsNumber(out []token) bool {
	if len(out) == 0 {
		return true
	}
	last := out[len(out)-1]
	return last.kind == tokSym && (last.str == "," || last.str == "(" || last.str == "[" || isLogical(last.str))
}

func clip(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}

func (t token) text() string {
	switch t.kind {
	case tokNum:
		return formatNumber(t.num)
	case tokStr:
		return t.str
	case tokEOF:
		return ""
	}
	return t.str
}

/* ───────── 语法 ───────── */

// 递归下降，优先级从松到紧：|| → && → 相等 → 比较 → ! → 后缀 → 主表达式。
// 相等与比较都是左结合、可以连写（1 < 2 == true 先算 1 < 2）。

type parser struct {
	toks  []token
	pos   int
	depth int
}

// parseAbort 是递归下降中途出错时抛出的错误；Parse 统一收住，转成返回值。
type parseAbort struct{ err *Error }

func fail(code Code, format string, a ...any) {
	panic(parseAbort{newErr(code, format, a...)})
}

// Parse 把一个表达式解析成 AST；语法错误返回 *Error。
func Parse(src string) (n *Node, err error) {
	if utf8.RuneCountInString(src) > MaxLength {
		return nil, newErr(CodeSyntax, "表达式超过 %d 个字符", MaxLength)
	}
	toks, tokErr := tokenize(src)
	if tokErr != nil {
		return nil, tokErr
	}
	p := &parser{toks: toks}
	defer func() {
		if r := recover(); r != nil {
			abort, ok := r.(parseAbort)
			if !ok {
				panic(r)
			}
			n, err = nil, abort.err
		}
	}()
	return p.parse(), nil
}

// ParseCondition 把 if 的取值解析成 AST：接受布尔字面量、裸表达式、或整段 `${{ … }}`。
// 文本里既有 ${{ }} 又有别的字符（上下文插值混排）不是条件——那是字符串模板。
func ParseCondition(raw any) (*Node, error) {
	if b, ok := raw.(bool); ok {
		return &Node{Kind: KindLiteral, Value: b}, nil
	}
	text, ok := raw.(string)
	if !ok || trimBlank(text) == "" {
		return nil, newErr(CodeSyntax, "if 必须是非空字符串或布尔值")
	}
	text = trimBlank(text)
	if strings.HasPrefix(text, "${{") && strings.HasSuffix(text, "}}") {
		return Parse(text[3 : len(text)-2])
	}
	if strings.Contains(text, "${{") || strings.Contains(text, "}}") {
		return nil, newErr(CodeMixed, "if 里混排了 ${{ }} 插值：%q", clip(text, 60))
	}
	return Parse(text)
}

func (p *parser) peek() token { return p.toks[p.pos] }

func (p *parser) take() token {
	t := p.toks[p.pos]
	p.pos++
	return t
}

func (p *parser) isSym(sym string) bool {
	t := p.peek()
	return t.kind == tokSym && t.str == sym
}

func (p *parser) expectSym(sym string) {
	t := p.take()
	if t.kind != tokSym || t.str != sym {
		fail(CodeSyntax, "期望 %q，得到 %q", sym, t.text())
	}
}

func (p *parser) parse() *Node {
	node := p.orExpr()
	if t := p.peek(); t.kind != tokEOF {
		fail(CodeSyntax, "%q 之后还有多余的内容", t.text())
	}
	return node
}

// nested 是带深度计数的子表达式（括号、函数参数、下标都从这里进来）。
func (p *parser) nested(body func() *Node) *Node {
	p.depth++
	if p.depth > MaxDepth {
		fail(CodeSyntax, "表达式嵌套超过 %d 层", MaxDepth)
	}
	defer func() { p.depth-- }()
	return body()
}

func (p *parser) orExpr() *Node {
	node := p.andExpr()
	for p.isSym("||") {
		p.take()
		node = &Node{Kind: KindBinary, Op: "||", Args: []*Node{node, p.andExpr()}}
	}
	return node
}

func (p *parser) andExpr() *Node {
	node := p.equality()
	for p.isSym("&&") {
		p.take()
		node = &Node{Kind: KindBinary, Op: "&&", Args: []*Node{node, p.equality()}}
	}
	return node
}

func (p *parser) equality() *Node {
	node := p.comparison()
	for p.isSym("==") || p.isSym("!=") {
		op := p.take().str
		node = &Node{Kind: KindBinary, Op: op, Args: []*Node{node, p.comparison()}}
	}
	return node
}

func (p *parser) comparison() *Node {
	node := p.unary()
	for {
		t := p.peek()
		if t.kind != tokSym || !slices.Contains([]string{"<", "<=", ">", ">="}, t.str) {
			return node
		}
		p.take()
		node = &Node{Kind: KindBinary, Op: t.str, Args: []*Node{node, p.unary()}}
	}
}

func (p *parser) unary() *Node {
	if p.isSym("!") {
		p.take()
		return &Node{Kind: KindUnary, Op: "!", Args: []*Node{p.unary()}}
	}
	return p.postfix()
}

func (p *parser) postfix() *Node {
	node := p.primary()
	for {
		var step *Node
		switch {
		case p.isSym("."):
			p.take()
			t := p.take()
			if t.kind == tokSym && t.str == "*" {
				step = &Node{Kind: KindWild, Args: []*Node{node}}
			} else if t.kind == tokIdent {
				step = &Node{Kind: KindProp, Name: t.str, Args: []*Node{node}}
			} else {
				fail(CodeSyntax, ". 之后应该是属性名或 *，得到 %q", t.text())
			}
		case p.isSym("["):
			p.take()
			if p.isSym("*") {
				p.take()
				step = &Node{Kind: KindWild, Args: []*Node{node}}
			} else {
				step = &Node{Kind: KindIndex, Args: []*Node{node, p.nested(p.orExpr)}}
			}
			p.expectSym("]")
		default:
			return node
		}
		// 取属性、取下标只能接在上下文名、函数调用、括号、下标、*、属性名之后
		if node.Kind == KindLiteral {
			fail(CodeSyntax, "字面量后面不能直接取属性或下标，要加括号")
		}
		node = step
	}
}

func (p *parser) primary() *Node {
	t := p.take()
	switch t.kind {
	case tokStr, tokNum:
		return &Node{Kind: KindLiteral, Value: t.value()}
	case tokSym:
		if t.str == "(" {
			node := p.nested(p.orExpr)
			p.expectSym(")")
			return &Node{Kind: KindGroup, Args: []*Node{node}}
		}
	case tokIdent:
		switch t.str {
		case "true":
			return &Node{Kind: KindLiteral, Value: true}
		case "false":
			return &Node{Kind: KindLiteral, Value: false}
		case "null":
			return &Node{Kind: KindLiteral}
		case "NaN":
			return &Node{Kind: KindLiteral, Value: math.NaN()}
		case "Infinity":
			return &Node{Kind: KindLiteral, Value: math.Inf(1)}
		}
		if p.isSym("(") {
			p.take()
			var args []*Node
			if !p.isSym(")") {
				args = append(args, p.nested(p.orExpr))
				for p.isSym(",") {
					p.take()
					args = append(args, p.nested(p.orExpr))
				}
			}
			p.expectSym(")")
			checkArity(t.str, len(args))
			return &Node{Kind: KindCall, Name: t.str, Args: args}
		}
		return &Node{Kind: KindRef, Root: t.str}
	case tokEOF:
		fail(CodeSyntax, "表达式是空的")
	}
	fail(CodeSyntax, "无法识别的记号 %q", t.text())
	return nil
}

func (t token) value() any {
	if t.kind == tokStr {
		return t.str
	}
	return t.num
}

// arity 是各函数的参数个数（最少，最多）；case 另外要求奇数个。
var arity = map[string][2]int{
	"always":     {0, 0},
	"cancelled":  {0, 0},
	"case":       {3, 255},
	"contains":   {2, 2},
	"endswith":   {2, 2},
	"failure":    {0, 0},
	"format":     {1, 255},
	"fromjson":   {1, 1},
	"hashfiles":  {1, 255},
	"join":       {1, 2},
	"startswith": {2, 2},
	"success":    {0, 0},
	"tojson":     {1, 1},
}

// checkArity 在解析时按函数表检查参数个数，少了或多了都是 argument 错误。
// 不认识的函数名不在这里拦（由 Validate 报 function）。
func checkArity(name string, count int) {
	limits, known := arity[strings.ToLower(name)]
	if !known {
		return
	}
	if count < limits[0] || count > limits[1] || strings.EqualFold(name, "case") && count%2 == 0 {
		fail(CodeArgument, "%s() 的参数个数不对（得到 %d 个）", name, count)
	}
}
