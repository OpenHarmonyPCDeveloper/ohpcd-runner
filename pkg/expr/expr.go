// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package expr

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// statusFunctions 是状态函数（名字一律按小写比较）。
var statusFunctions = map[string]bool{
	"always": true, "cancelled": true, "failure": true, "success": true,
}

// functions 是两份实现（这里与控制面的 Go 实现）共有的函数（小写名）。
var functions = map[string]bool{
	"contains": true, "endswith": true, "format": true, "fromjson": true,
	"join": true, "startswith": true, "tojson": true, "case": true,
}

// Status 是状态函数的取值：由调用方按「到目前为止作业里有没有步骤失败 / 被取消」给出。
type Status struct {
	Success   bool
	Failure   bool
	Cancelled bool
}

// HashFilesFunc 是 hashFiles 的宿主能力：引擎自己不读文件，由执行器接线时传入。
// patterns 是相对根目录的 glob 模式（每个参数已按 ToText 转成文本），followSymlinks 是有没有带
// --follow-symbolic-links。返回 64 位十六进制的摘要；没有匹配的文件返回空串；读不了、超时返回错误。
type HashFilesFunc func(patterns []string, followSymlinks bool) (string, error)

// EvalOptions 是一次求值的参数。
type EvalOptions struct {
	Status Status // 状态函数的取值
	// AllowedRoots 是这个位置能引用的上下文根（不分大小写）；nil 表示一个都不能引用。
	AllowedRoots []string
	// CaseSensitiveRoots：这些上下文根下面第一层的键区分大小写（其余都不区分；GitHub 的 env 在 Linux / macOS 工位上如此）。
	CaseSensitiveRoots []string
	// HashFiles 是 hashFiles 的宿主能力；nil 时 hashFiles(...) 的结果是空串。
	HashFiles HashFilesFunc
}

// Object 是表达式值里保持键顺序的映射（Decode 出来的对象都是它）。
// toJSON 的输出顺序、a.* 的取值顺序要和另外两份实现一致，普通的 map 做不到。
type Object struct {
	keys []string
	vals map[string]any
}

// NewObject 建一个空对象。
func NewObject() *Object { return &Object{vals: map[string]any{}} }

// Set 写入一个键；键已存在时保持原来的位置、盖掉原来的值。
func (o *Object) Set(key string, value any) {
	if _, exists := o.vals[key]; !exists {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = value
}

// Get 取一个键的值（区分大小写的精确查找）。
func (o *Object) Get(key string) (any, bool) {
	v, ok := o.vals[key]
	return v, ok
}

// Has 报告键在不在。
func (o *Object) Has(key string) bool {
	_, ok := o.vals[key]
	return ok
}

// Len 是键的个数。
func (o *Object) Len() int { return len(o.keys) }

// Keys 按先后顺序返回键。
func (o *Object) Keys() []string { return slices.Clone(o.keys) }

// At 按位置取第 i 个键值对。
func (o *Object) At(i int) (string, any) {
	key := o.keys[i]
	return key, o.vals[key]
}

/* ───────── 值 ───────── */

// filtered 是对象筛选（a.*、a[*]）以及在筛选结果上继续取成员得到的数组：在它上面再取成员时
// 逐个元素处理、把结果平铺（见 filteredMember）。它也是数组，其余场合与 []any 同样对待。
type filtered []any

func asList(v any) ([]any, bool) {
	switch x := v.(type) {
	case []any:
		return x, true
	case filtered:
		return x, true
	}
	return nil, false
}

func isList(v any) bool {
	_, ok := asList(v)
	return ok
}

func isObject(v any) bool {
	switch v.(type) {
	case *Object, map[string]any:
		return true
	}
	return false
}

// isComposite 报告 v 是不是数组或对象。
func isComposite(v any) bool { return isList(v) || isObject(v) }

// isScalar：null、布尔、数字、字符串是标量；数组、对象不是。
func isScalar(v any) bool { return !isComposite(v) }

func isBool(v any) bool {
	_, ok := v.(bool)
	return ok
}

// toFloat 把上下文里的各种数字（float64、整数、json.Number）取成 float64；布尔、字符串、数组、对象不是数字。
func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case int32:
		return float64(x), true
	case uint64:
		return float64(x), true
	case uint32:
		return float64(x), true
	case json.Number:
		f, err := strconv.ParseFloat(x.String(), 64)
		return f, err == nil || isRangeErr(err)
	}
	return 0, false
}

func isRangeErr(err error) bool {
	ne, ok := err.(*strconv.NumError)
	return ok && ne.Err == strconv.ErrRange
}

func isNumber(v any) bool {
	_, ok := toFloat(v)
	return ok
}

// num 是值 → 数字（数组下标、类型转换用）：null → 0，true → 1，false → 0，字符串按数字规则解析（解析不了是 NaN）。
func num(v any) float64 {
	switch x := v.(type) {
	case nil:
		return 0
	case bool:
		if x {
			return 1
		}
		return 0
	case string:
		return parseNumber(x)
	}
	if f, ok := toFloat(v); ok {
		return f
	}
	return math.NaN()
}

func typeName(v any) string {
	switch {
	case v == nil:
		return "null"
	case isBool(v):
		return "bool"
	case isNumber(v):
		return "number"
	case isList(v):
		return "array"
	case isObject(v):
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

// Truthy 是真值表：假值只有 null、false、等于 0 的数字（含 NaN、-0）、空串；其余（空数组、空对象……）都为真。
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	}
	if f, ok := toFloat(v); ok {
		return f == f && f != 0
	}
	return true
}

// formatNumber 是数字 → 文本：与 GitHub 相同的写法，15 位有效数字（1e15 写成 1E+15，负零写成 0）。
func formatNumber(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == 0:
		return "0"
	}
	sign := ""
	if math.Signbit(f) {
		sign = "-"
	}
	// 15 位有效数字：写成 d.dddddddddddddd e±xx 后去掉末尾的 0
	mantissa, exponent, _ := strings.Cut(strconv.FormatFloat(math.Abs(f), 'e', 14, 64), "e")
	digits := strings.TrimRight(strings.Replace(mantissa, ".", "", 1), "0")
	exp, _ := strconv.Atoi(exponent)
	if exp >= -5 && exp <= 14 {
		if exp < 0 {
			return sign + "0." + strings.Repeat("0", -exp-1) + digits
		}
		whole := digits[:min(len(digits), exp+1)] + strings.Repeat("0", exp+1-min(len(digits), exp+1))
		if len(digits) > exp+1 {
			return sign + whole + "." + digits[exp+1:]
		}
		return sign + whole
	}
	text := digits[:1]
	if len(digits) > 1 {
		text += "." + digits[1:]
	}
	if exp >= 0 {
		return sign + text + "E+" + pad2(exp)
	}
	return sign + text + "E-" + pad2(-exp)
}

func pad2(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

// ToText 是值 → 文本：null → 空串；布尔 → true / false；数字按 formatNumber；字符串原样；数组 → Array；对象 → Object。
func ToText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case bool:
		if x {
			return "true"
		}
		return "false"
	case string:
		return x
	}
	if f, ok := toFloat(v); ok {
		return formatNumber(f)
	}
	if isList(v) {
		return "Array"
	}
	if isObject(v) {
		return "Object"
	}
	return ""
}

// keyText 是下标值 → 对象的键：与 ToText 相同，但数组、对象取不到键。
func keyText(key any) (string, bool) {
	if !isScalar(key) {
		return "", false
	}
	return ToText(key), true
}

// eachMember 按顺序遍历对象的键值对，fn 返回 false 时停止。*Object 按写入顺序；普通的 map 没有顺序，
// 按键的字节序排——同一次求值的结果才是确定的。
func eachMember(v any, fn func(key string, val any) bool) {
	switch o := v.(type) {
	case *Object:
		for i := 0; i < o.Len(); i++ {
			key, val := o.At(i)
			if !fn(key, val) {
				return
			}
		}
	case map[string]any:
		keys := make([]string, 0, len(o))
		for key := range o {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			if !fn(key, o[key]) {
				return
			}
		}
	}
}

func memberCount(v any) int {
	switch o := v.(type) {
	case *Object:
		return o.Len()
	case map[string]any:
		return len(o)
	}
	return 0
}

// objectID 返回对象的身份（*Object 的指针、map 的头指针）：判断「是不是同一个对象」、
// 「这个对象是不是区分大小写的根」都用它。
func objectID(v any) (uintptr, bool) {
	switch v.(type) {
	case *Object, map[string]any:
		return reflect.ValueOf(v).Pointer(), true
	}
	return 0, false
}

// sameObject 报告两个数组或对象是不是同一个对象（== 的规则）：同一路径取两次是同一个对象，
// 分别由 fromJSON、a.* 生成的两个对象不是。
func sameObject(a, b any) bool {
	if x, ok := a.(*Object); ok {
		y, ok := b.(*Object)
		return ok && x == y
	}
	if x, ok := a.(map[string]any); ok {
		y, ok := b.(map[string]any)
		return ok && reflect.ValueOf(x).Pointer() == reflect.ValueOf(y).Pointer()
	}
	x, okA := asList(a)
	y, okB := asList(b)
	if !okA || !okB {
		return false
	}
	// 切片没有身份：按底层数组的地址、长度、容量认。引擎与 Decode 造出来的数组容量至少是 1，
	// 空数组才各有各的地址（容量 0 的空切片共用一个地址）
	return len(x) == len(y) && cap(x) == cap(y) && reflect.ValueOf(x).Pointer() == reflect.ValueOf(y).Pointer()
}

// newArray 造一个与 source 各自独立的新数组（容量至少是 1，见 sameObject）。
func newArray(source []any) []any {
	out := make([]any, 0, len(source)+1)
	return append(out, source...)
}

// dictGet 按键取对象的值。区分大小写时只认一样的键；不区分时只差大小写的几个键里取后写入的那个
// （*Object 按写入顺序；map 没有顺序，取字节序最大的那个键，结果才是确定的）。
func dictGet(v any, key string, caseSensitive bool) (any, bool) {
	if !isObject(v) {
		return nil, false
	}
	if caseSensitive {
		if o, ok := v.(*Object); ok {
			val, found := o.Get(key)
			return val, found
		}
		val, found := v.(map[string]any)[key]
		return val, found
	}
	low := strings.ToLower(key)
	if o, isMap := v.(map[string]any); isMap {
		best := ""
		var found any
		for k, val := range o {
			if strings.ToLower(k) == low && (best == "" || k > best) {
				best, found = k, val
			}
		}
		return found, best != ""
	}
	var found any
	ok := false
	eachMember(v, func(k string, val any) bool {
		if strings.ToLower(k) == low {
			found, ok = val, true
		}
		return true
	})
	return found, ok
}

/* ───────── 取成员 ───────── */

// scope 是一次求值用到的上下文。
type scope struct {
	values map[string]any // 小写的根名 → 值
	status Status
	// sensitive 是第一层的键区分大小写的那些根值（按身份认）
	sensitive map[uintptr]bool
	hashFiles HashFilesFunc // hashFiles 的宿主能力；nil = 没有，hashFiles(...) 得空串
	budget    *budget       // 这次最外层求值的总预算（模板的各个片段共用同一个）
}

func newScope(ctx map[string]any, opt EvalOptions, b *budget) *scope {
	s := &scope{values: make(map[string]any, len(ctx)), status: opt.Status, hashFiles: opt.HashFiles, budget: b}
	caseSensitive := make(map[string]bool, len(opt.CaseSensitiveRoots))
	for _, root := range opt.CaseSensitiveRoots {
		caseSensitive[strings.ToLower(root)] = true
	}
	if len(caseSensitive) > 0 {
		s.sensitive = map[uintptr]bool{}
	}
	for key, value := range ctx {
		low := strings.ToLower(key)
		if _, exists := s.values[low]; !exists {
			s.values[low] = value
		}
		if caseSensitive[low] {
			if id, ok := objectID(value); ok {
				s.sensitive[id] = true
			}
		}
	}
	return s
}

// caseSensitive 报告这个对象是不是「第一层的键区分大小写」的根值。
func (s *scope) caseSensitive(v any) bool {
	if len(s.sensitive) == 0 {
		return false
	}
	id, ok := objectID(v)
	return ok && s.sensitive[id]
}

// wildcard 是 a.*、a[*]：对象取全部值，数组取全部元素，其它得空数组。
// 在筛选结果上再筛选时逐个元素处理：对象取全部值，数组取全部元素，null 与标量元素跳过。
func wildcard(base any) filtered {
	if f, ok := base.(filtered); ok {
		out := make(filtered, 0, len(f)+1)
		for _, item := range f {
			switch {
			case isObject(item):
				eachMember(item, func(_ string, val any) bool {
					out = append(out, val)
					return true
				})
			case isList(item):
				list, _ := asList(item)
				out = append(out, list...)
			}
		}
		return out
	}
	switch {
	case isObject(base):
		out := make(filtered, 0, memberCount(base)+1)
		eachMember(base, func(_ string, val any) bool {
			out = append(out, val)
			return true
		})
		return out
	case isList(base):
		list, _ := asList(base)
		return filtered(newArray(list))
	}
	return make(filtered, 0, 1)
}

// filteredMember 在筛选结果上继续取成员：逐个元素处理，结果平铺；null、标量元素跳过。
// key 是下标表达式的值——即使它等于字符串 "*" 也按普通的键处理，通配符只认写出来的 *。
func filteredMember(items filtered, key any, sc *scope) filtered {
	out := make(filtered, 0, 1)
	text, hasText := keyText(key)
	for _, item := range items {
		switch {
		case isObject(item):
			if !hasText {
				continue
			}
			if val, ok := dictGet(item, text, sc.caseSensitive(item)); ok {
				out = append(out, val)
			}
		case isList(item):
			number := num(key)
			if math.IsNaN(number) || number < 0 || number > int32Max {
				continue
			}
			if list, _ := asList(item); int(math.Floor(number)) < len(list) {
				out = append(out, list[int(math.Floor(number))])
			}
		}
	}
	return out
}

// member 取一个成员：key 是属性名、下标表达式的值，或写出来的通配符 "*"。
func member(base, key any, sc *scope) any {
	if f, ok := base.(filtered); ok {
		return filteredMember(f, key, sc)
	}
	if list, ok := asList(base); ok {
		if !isScalar(key) {
			return nil
		}
		number := num(key)
		if math.IsNaN(number) || number < 0 || number > int32Max {
			return nil
		}
		index := int(math.Floor(number))
		if index >= len(list) {
			return nil
		}
		return list[index]
	}
	if isObject(base) {
		text, ok := keyText(key)
		if !ok {
			return nil
		}
		if val, found := dictGet(base, text, sc.caseSensitive(base)); found {
			return val
		}
	}
	return nil
}

/* ───────── 相等与排序 ───────── */

// coerce 在比较之前把两边转成同一类：数字与字符串比时字符串转成数字；布尔、null 转成数字。
func coerce(a, b any) (any, any) {
	for range 4 {
		_, aStr := a.(string)
		_, bStr := b.(string)
		switch {
		case isNumber(a) && bStr:
			b = parseNumber(b.(string))
		case isNumber(b) && aStr:
			a = parseNumber(a.(string))
		case isBool(a):
			a = num(a)
		case isBool(b):
			b = num(b)
		case a == nil:
			a = 0.0
		case b == nil:
			b = 0.0
		default:
			return a, b
		}
	}
	return a, b
}

// looseEq 是 == 的规则：先转换类型再比较；NaN 不等于任何值；字符串不分大小写。
// 数组、对象只在是同一个对象时相等。
func looseEq(a, b any) bool {
	a, b = coerce(a, b)
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if isBool(a) || isBool(b) {
		x, okA := a.(bool)
		y, okB := b.(bool)
		return okA && okB && x == y
	}
	if isNumber(a) && isNumber(b) {
		return num(a) == num(b)
	}
	if x, ok := a.(string); ok {
		if y, ok := b.(string); ok {
			return strings.ToLower(x) == strings.ToLower(y)
		}
	}
	if isComposite(a) || isComposite(b) {
		return sameObject(a, b)
	}
	return false
}

func ordered(op string, cmp int) bool {
	switch op {
	case "<":
		return cmp < 0
	case "<=":
		return cmp <= 0
	case ">":
		return cmp > 0
	}
	return cmp >= 0
}

// compare 是比较运算：== / != 走 looseEq；排序只在两边是同一类时才有意义（数字按数值、字符串不分大小写地
// 按字典序、布尔 false < true），类型不同或有 NaN 时四个结果都是假。
func compare(op string, a, b any) bool {
	if op == "==" {
		return looseEq(a, b)
	}
	if op == "!=" {
		return !looseEq(a, b)
	}
	a, b = coerce(a, b)
	switch {
	case isBool(a) && isBool(b):
		return ordered(op, boolRank(a.(bool))-boolRank(b.(bool)))
	case isNumber(a) && isNumber(b):
		x, y := num(a), num(b)
		if math.IsNaN(x) || math.IsNaN(y) {
			return false
		}
		switch {
		case x < y:
			return ordered(op, -1)
		case x > y:
			return ordered(op, 1)
		}
		return ordered(op, 0)
	}
	if x, ok := a.(string); ok {
		if y, ok := b.(string); ok {
			return ordered(op, strings.Compare(strings.ToLower(x), strings.ToLower(y)))
		}
	}
	return false
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

/* ───────── 求值 ───────── */

// budget 是一次最外层求值的总预算：函数调用的次数、产生的字符串的累计长度（上限与计法见 MaxCalls、MaxTotalOutput）。
// 嵌套的函数调用、模板里的各个表达式共用同一个 budget。计法与控制面的 exprBudget 相同，两处要一起改。
type budget struct {
	calls  int // 已经开始的函数调用次数
	output int // 函数调用返回的字符串、混排的模板渲染出的文本，累计的字节数
}

// tooManyCalls 是一次求值里的函数调用超过 MaxCalls 时的错误（文案与控制面的实现相同）。
func tooManyCalls() *Error {
	return newErr(CodeArgument, "一次求值里的函数调用超过 %d 次", MaxCalls)
}

// totalOutputTooLong 是一次求值里产生的字符串合计超过 MaxTotalOutput 时的错误（文案与控制面的实现相同）。
func totalOutputTooLong() *Error {
	return newErr(CodeArgument, "一次求值里产生的字符串合计太长了（上限 %d 字节）", MaxTotalOutput)
}

// startCall 在一次函数调用开始之前记一次；超过 MaxCalls 时返回错误，这一次调用不再执行。
func (b *budget) startCall() error {
	b.calls++
	if b.calls > MaxCalls {
		return tooManyCalls()
	}
	return nil
}

// chargeString 把一段刚产生的字符串计入；累计超过 MaxTotalOutput 时返回错误。
// 每计入一段就判断一次，累计数至多超出上限一段的长度，相加不会溢出。
func (b *budget) chargeString(s string) error {
	b.output += len(s)
	if b.output > MaxTotalOutput {
		return totalOutputTooLong()
	}
	return nil
}

// thunk 是还没求值的参数（case、format、&& / || 用不到的参数不求值）。
type thunk struct {
	node *Node
	sc   *scope
}

func (t thunk) eval() (any, error) { return evalNode(t.node, t.sc) }

// Validate 在求值之前校验整棵表达式：引用的上下文根必须在 allowedRoots 内（不分大小写），调用的函数必须认识。
// 写错的上下文名、函数名即使位于求值时走不到的分支（case 的另一个值、&& 的右边），也会在这里报出来。
func Validate(n *Node, allowedRoots []string) error {
	allowed := make(map[string]bool, len(allowedRoots))
	for _, root := range allowedRoots {
		allowed[strings.ToLower(root)] = true
	}
	var unknown []string
	seen := map[string]bool{}
	CollectRoots(n, func(root string) {
		if !allowed[strings.ToLower(root)] && !seen[root] {
			seen[root] = true
			unknown = append(unknown, root)
		}
	})
	slices.Sort(unknown)
	if len(unknown) > 0 {
		return newErr(CodeRoot, "此处不可用的上下文：%s", strings.Join(unknown, ", "))
	}
	return checkCalls(n)
}

// checkCalls：不认识的函数 → function 错误。Runner 实现了 hashFiles，它在这里是认识的。
func checkCalls(n *Node) error {
	var bad *Node
	walk(n, func(item *Node) {
		if bad == nil && item.Kind == KindCall {
			name := strings.ToLower(item.Name)
			if !functions[name] && !statusFunctions[name] && name != "hashfiles" {
				bad = item
			}
		}
	})
	if bad != nil {
		return newErr(CodeFunction, "不支持的函数：%s()", bad.Name)
	}
	return nil
}

// Evaluate 在给定上下文下求值：先 Validate 再求值。`&&` / `||` 返回操作数的值——要布尔由调用方套 Truthy。
// 每次调用各有一份总预算（MaxCalls、MaxTotalOutput），用完是 argument 错误。
func Evaluate(n *Node, ctx map[string]any, opt EvalOptions) (any, error) {
	return evaluateWithBudget(n, ctx, opt, &budget{})
}

// evaluateWithBudget 用一份已有的预算求值。Evaluate 与 EvaluateTemplate 都从这里进来：模板的各个片段各求值一次，
// 但共用同一份预算（一次最外层求值一份）。
func evaluateWithBudget(n *Node, ctx map[string]any, opt EvalOptions, b *budget) (any, error) {
	if err := Validate(n, opt.AllowedRoots); err != nil {
		return nil, err
	}
	return evalNode(n, newScope(ctx, opt, b))
}

// EvaluateCondition 是 if 的完整求值：解析 →（没有状态函数就补 success() &&）→ 求值 → 真值。
// 布尔字面量也不含状态函数：Actions 里 if: true 同样等价于 success() && true。
func EvaluateCondition(raw any, ctx map[string]any, opt EvalOptions) (bool, error) {
	n, err := ParseCondition(raw)
	if err != nil {
		return false, err
	}
	if !UsesStatusFunction(n) && !opt.Status.Success {
		return false, nil
	}
	v, err := Evaluate(n, ctx, opt)
	if err != nil {
		return false, err
	}
	return Truthy(v), nil
}

func evalNode(n *Node, sc *scope) (any, error) {
	switch n.Kind {
	case KindLiteral:
		return n.Value, nil
	case KindGroup:
		return evalNode(n.Args[0], sc)
	case KindProp:
		base, err := evalNode(n.Args[0], sc)
		if err != nil {
			return nil, err
		}
		return member(base, n.Name, sc), nil
	case KindIndex:
		base, err := evalNode(n.Args[0], sc)
		if err != nil {
			return nil, err
		}
		key, err := evalNode(n.Args[1], sc)
		if err != nil {
			return nil, err
		}
		return member(base, key, sc), nil
	case KindWild:
		base, err := evalNode(n.Args[0], sc)
		if err != nil {
			return nil, err
		}
		return wildcard(base), nil
	case KindRef:
		low := strings.ToLower(n.Root)
		value, ok := sc.values[low]
		if !ok {
			return nil, newErr(CodeRoot, "未知的上下文：%s", n.Root)
		}
		return value, nil
	case KindCall:
		args := make([]thunk, len(n.Args))
		for i, arg := range n.Args {
			args[i] = thunk{arg, sc}
		}
		// 先记次数再调用：超过 MaxCalls 的那一次不执行，它的参数（里面可能还有调用）也就不求值
		if err := sc.budget.startCall(); err != nil {
			return nil, err
		}
		v, err := call(strings.ToLower(n.Name), args, sc)
		if err != nil {
			return nil, err
		}
		// 返回的是字符串就计入总长度。不区分是新拼出来的还是原样返回参数的：只按「函数调用返回了字符串」
		// 这一条计，不必逐个函数记住哪些分支算新拼的——那条清单在两份实现里迟早对不上。
		if s, ok := v.(string); ok {
			if err := sc.budget.chargeString(s); err != nil {
				return nil, err
			}
		}
		return v, nil
	case KindUnary:
		v, err := evalNode(n.Args[0], sc)
		if err != nil {
			return nil, err
		}
		return !Truthy(v), nil
	}
	// 二元运算：&& / || 短路，返回操作数的值
	left, err := evalNode(n.Args[0], sc)
	if err != nil {
		return nil, err
	}
	if n.Op == "&&" && !Truthy(left) {
		return left, nil
	}
	if n.Op == "||" && Truthy(left) {
		return left, nil
	}
	right, err := evalNode(n.Args[1], sc)
	if err != nil {
		return nil, err
	}
	if n.Op == "&&" || n.Op == "||" {
		return right, nil
	}
	return compare(n.Op, left, right), nil
}

// call 按函数求值：args[i].eval() 求第 i 个参数，用不到的参数不求值。
func call(name string, args []thunk, sc *scope) (any, error) {
	if statusFunctions[name] {
		switch name {
		case "always":
			return true, nil
		case "failure":
			return sc.status.Failure, nil
		case "cancelled":
			return sc.status.Cancelled, nil
		}
		return sc.status.Success, nil
	}
	if name == "hashfiles" {
		return hashFiles(args, sc)
	}
	// format、case 是惰性的：用不到的参数不求值；其余函数的参数都先求出来
	if name == "format" {
		first, err := args[0].eval()
		if err != nil {
			return nil, err
		}
		return formatString(ToText(first), args[1:])
	}
	if name == "case" {
		// case(条件1, 值1, 条件2, 值2, …, 缺省值)：条件依次求值，第一个为真的条件对应的值就是结果
		for position := 0; position+1 < len(args); position += 2 {
			matched, err := args[position].eval()
			if err != nil {
				return nil, err
			}
			if want, ok := matched.(bool); !ok {
				return nil, newErr(CodeArgument, "case 的条件必须是布尔值")
			} else if want {
				return args[position+1].eval()
			}
		}
		return args[len(args)-1].eval()
	}
	values := make([]any, len(args))
	for i := range args {
		v, err := args[i].eval()
		if err != nil {
			return nil, err
		}
		values[i] = v
	}
	switch name {
	case "contains":
		haystack, needle := values[0], values[1]
		if isScalar(haystack) && isScalar(needle) {
			return strings.Contains(strings.ToLower(ToText(haystack)), strings.ToLower(ToText(needle))), nil
		}
		if list, ok := asList(haystack); ok {
			for _, item := range list {
				if looseEq(item, needle) {
					return true, nil
				}
			}
		}
		return false, nil
	case "startswith", "endswith":
		if !isScalar(values[0]) || !isScalar(values[1]) {
			return false, nil
		}
		text := strings.ToLower(ToText(values[0]))
		part := strings.ToLower(ToText(values[1]))
		if name == "startswith" {
			return strings.HasPrefix(text, part), nil
		}
		return strings.HasSuffix(text, part), nil
	case "join":
		separator := ","
		if len(values) == 2 && isScalar(values[1]) {
			separator = ToText(values[1])
		}
		if list, ok := asList(values[0]); ok {
			return joinText(list, separator)
		}
		if isObject(values[0]) {
			return "", nil
		}
		return ToText(values[0]), nil
	case "tojson":
		return toJSON(values[0], 0)
	case "fromjson":
		v, err := decodeJSON(ToText(values[0]))
		if err != nil {
			return nil, newErr(CodeArgument, "fromJSON() 的参数不是合法 JSON")
		}
		return dedupeKeys(v), nil
	}
	return nil, newErr(CodeFunction, "不支持的函数：%s()", name)
}

// joinText 是 join 对数组的拼接：元素的文本（ToText）之间夹着分隔符。
//
// 结果的长度是「元素个数 × 分隔符的长度」。join 的做法是「拼之前判断总长度」：先把总长度算出来
// （算到超过 MaxOutput 就不再往下算），超过上限返回 argument 错误、不拼接。所以真要拼的时候结果一定放得下，
// 只按算好的长度分配一次。
func joinText(list []any, separator string) (string, error) {
	total := 0
	for i, item := range list {
		total += len(ToText(item))
		if i > 0 {
			total += len(separator)
		}
		if total > MaxOutput {
			return "", outputTooLong("join 的结果")
		}
	}
	parts := make([]string, len(list))
	for i, item := range list {
		parts[i] = ToText(item)
	}
	return strings.Join(parts, separator), nil
}

// hashFiles(模式, …)：每个参数按 ToText 转成文本作为匹配模式；第一个参数以 -- 开头时，等于
// --follow-symbolic-links（不分大小写）表示跟随符号链接，其它 -- 开头的是 argument 错误。
// 没有宿主能力（sc.hashFiles 为 nil）时结果是空串。
func hashFiles(args []thunk, sc *scope) (any, error) {
	patterns := make([]string, 0, len(args))
	follow := false
	for i := range args {
		v, err := args[i].eval()
		if err != nil {
			return nil, err
		}
		text := ToText(v)
		if i == 0 && strings.HasPrefix(text, "--") {
			if strings.EqualFold(text, "--follow-symbolic-links") {
				follow = true
				continue
			}
			return nil, newErr(CodeArgument, "hashFiles() 的选项不认识：%s（只有 --follow-symbolic-links）", text)
		}
		patterns = append(patterns, text)
	}
	if sc.hashFiles == nil {
		return "", nil
	}
	return sc.hashFiles(patterns, follow)
}

// formatString 是 format 的格式串：{{ 与 }} 是转义；{n} 是第 n 个参数（从 0 数）；其它花括号写法都是错的。
//
// 每个参数至多求值一次：格式串里反复引用同一个参数（{0}{0}{0}）时用第一次求出的文本，不重新求值——
// 嵌套的 format 一层放大一层，重新求值的次数跟着放大。
//
// 结果的文本至多 MaxOutput 字节，做法是「边拼边判断」：写进 outputBuilder，写满就停并报 argument 错误，
// 写满之后的参数不再求值（outputBuilder）。
func formatString(format string, args []thunk) (string, error) {
	texts := make([]string, len(args)) // 求值过的参数的文本
	ready := make([]bool, len(args))   // 这个参数求值过没有
	b := newOutput("format 的结果")
	for i, n := 0, len(format); i < n; {
		if b.err != nil {
			return "", b.err // 写满了：后面的格式串不看，参数也不求值
		}
		switch format[i] {
		case '{':
			if strings.HasPrefix(format[i:], "{{") {
				b.write("{")
				i += 2
				continue
			}
			j := i + 1
			for j < n && format[j] >= '0' && format[j] <= '9' {
				j++
			}
			index := format[i+1 : j]
			// 落单的 {、{数字:说明}、{-1}、{ {0} } 这类写法都是错的
			if index == "" || j >= n || format[j] != '}' {
				return "", newErr(CodeArgument, "format 的格式串写错了：%q", clip(format, 40))
			}
			number, inRange := smallInt(index)
			if !inRange || number >= len(args) {
				return "", newErr(CodeArgument, "format 引用了第 %s 个参数，但没有这么多参数", index)
			}
			if !ready[number] {
				v, err := args[number].eval()
				if err != nil {
					return "", err
				}
				texts[number], ready[number] = ToText(v), true
			}
			b.write(texts[number])
			i = j + 1
		case '}':
			if strings.HasPrefix(format[i:], "}}") {
				b.write("}")
				i += 2
				continue
			}
			return "", newErr(CodeArgument, "format 的格式串写错了：%q", clip(format, 40))
		default:
			// 不含花括号的一段字面量整段写
			j := i + 1
			for j < n && format[j] != '{' && format[j] != '}' {
				j++
			}
			b.write(format[i:j])
			i = j
		}
	}
	if b.err != nil {
		return "", b.err
	}
	return b.text(), nil
}

// outputBuilder 是产生字符串的运算共用的拼装器（format、toJSON、与文字混排的字符串模板）。这些运算的做法都是
// 「边拼边判断」：文本写进一个至多 MaxOutput 字节的缓冲区，写入前先看长度，第一次写不下时记下 argument 错误，
// 之后的写入都不再做——不会先拼出超长的文本再量，占的内存至多是上限的常数倍。what 说明这是哪个运算的结果
// （用在错误信息里）；调用方在求值下一个参数之前看一眼 err，写满之后就不再往下求值。
type outputBuilder struct {
	b    strings.Builder
	what string
	err  error
}

// newOutput 建一个拼装器；what 是结果的名字（如「format 的结果」），用在错误信息里。
func newOutput(what string) *outputBuilder { return &outputBuilder{what: what} }

// write 写入一段文本；已经写不下（err 不为 nil）时什么也不做。
func (o *outputBuilder) write(s string) {
	if o.err == nil {
		if len(s) > MaxOutput-o.b.Len() {
			o.err = outputTooLong(o.what)
			return
		}
		o.b.WriteString(s)
	}
}

// writeRune 写入一个字符，规则同 write。
func (o *outputBuilder) writeRune(r rune) {
	if o.err == nil {
		if utf8.RuneLen(r) > MaxOutput-o.b.Len() {
			o.err = outputTooLong(o.what)
			return
		}
		o.b.WriteRune(r)
	}
}

// fail 记下一个错误；已经有错误时保留最先的那个。
func (o *outputBuilder) fail(err error) {
	if o.err == nil {
		o.err = err
	}
}

// text 返回拼好的文本；err 为 nil 时才是完整的结果。
func (o *outputBuilder) text() string { return o.b.String() }

// outputTooLong 是结果文本超过 MaxOutput 时的错误；what 说明是哪个结果（如「format 的结果」）。
func outputTooLong(what string) *Error {
	return newErr(CodeArgument, "%s太长了（上限 %d 字节）", what, MaxOutput)
}

// smallInt 把格式串里的下标（一串数字）取成整数；超出 int 范围时 ok 为假（一定超出参数个数）。
func smallInt(digits string) (int, bool) {
	trimmed := strings.TrimLeft(digits, "0")
	if len(trimmed) > 9 {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	return n, err == nil
}
