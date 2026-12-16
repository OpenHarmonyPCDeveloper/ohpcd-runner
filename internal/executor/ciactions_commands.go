// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"unicode"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

/* ───────── 工作流命令 ───────── */

// 工作流命令（PROTOCOL §3.13「工作流命令」）：步骤的输出里独占一行的 `::命令 属性=值,…::数据`，同 actions/runner 的
// ActionCommandManager 与各个 IActionCommandExtension。命令名不分大小写。旧的写法 `##[命令 属性=值;…]数据`
// （一行里任何位置出现都算）同样认，新写法解析不出来时才按它试。
//
// 子进程的输出先经过这里再到作业日志：命令行由这里处理，不进日志（命令自己要写进日志的除外）；其余的行原样交给作业日志。
// 处理在打码之前——::add-mask:: 登记的值从这一行之后的输出起生效，那一行本身也不会进日志。
//
// 作用范围（同 actions/runner）：
//   - add-mask 登记的值：这个作业之后的所有输出（SecretMasker 是整个作业共用的）
//   - stop-commands 的记号、echo 开关：当前这一个进程的输出（每个步骤各有一个 ActionCommandManager）
//   - set-output 写的输出：与这一步用 GITHUB_OUTPUT 写的合并
//
// 与 GitHub 不同的地方（有意）：
//   - debug 命令一律不显示（这里没有调试模式；GitHub 只在 ACTIONS_STEP_DEBUG 打开时显示）
//   - warning / error / notice 写成 ##[warning] 等一行进日志（GitHub 的日志里也是这一行），另外各记一条注解（PROTOCOL §3.13；
//     Runner 自己写的错误与提醒、问题匹配器的命中也一样记，见 ciactions_annotation.go）
//   - add-matcher / remove-matcher 是问题匹配器：命中的输出行换成一行提示（见 ciactions_matcher.go）
//   - save-state 收下这一行：pre / post 钩子不执行，存下的状态没有用处
//   - 这些值留在 Runner 进程自己的内存里，所以有条数与合计字节数的上限：add-mask 登记的值到了上限就不登记（日志里留一行提醒，
//     见 mask.go）；set-output 写的输出到了上限按命令处理出错，这一步失败（上限与 GITHUB_OUTPUT 的相同，见 setOutputLocked）

// maxCommandLine：一行至多这么长还看成命令。更长的行原样输出，到换行为止不再看成命令（自定：只为不把输出攒在内存里）。
const maxCommandLine = 64 * 1024

// maxIssueMessage：warning / error / notice 的说明至多这么多个字符（同 actions/runner 的 _maxIssueMessageLength）。
const maxIssueMessage = 4096

// maxOutputs：一个进程里 ::set-output:: 写的输出至多这么多条（自定的上限）。条数按名字算，同名后写的盖先写的只算一条；
// 合计字节数另有一个上限，与 GITHUB_OUTPUT 的相同（actionsFileLimit，见 setOutputLocked）。
// 只挡「名字极多、每个都很短」的写法：这种写法写满合计上限能有上百万条，映射本身占的内存是内容的几十倍。
const maxOutputs = 10000

// workflowCommands 是认得的命令（小写）。不在表里的 `::名字::` 不是命令，照普通输出走。
var workflowCommands = map[string]bool{
	"add-mask": true, "set-output": true, "save-state": true, "set-env": true, "add-path": true,
	"add-matcher": true, "remove-matcher": true, "debug": true, "warning": true, "error": true,
	"notice": true, "group": true, "endgroup": true, "echo": true, "stop-commands": true,
}

// omitEcho：echo 打开时也不回显原命令行的命令（它们往日志里写的是别的内容，或者什么都不写）。
var omitEcho = map[string]bool{"add-mask": true, "debug": true, "warning": true, "error": true, "notice": true}

// 与 actions/runner 的 Constants.Runner 里的几句说明相同。
const (
	commandDisabledMessage = "The `{command}` command is disabled. Please upgrade to using Environment Files or opt into " +
		"unsecure command execution by setting the `ACTIONS_ALLOW_UNSECURE_COMMANDS` environment variable to `true`. " +
		"For more information see: https://github.blog/changelog/2020-10-01-github-actions-deprecating-set-env-and-add-path-commands/"
	stopTokenInvalidMessage = "You cannot use a endToken that is an empty string, the string 'pause-logging', or another " +
		"workflow command. For more information see: https://docs.github.com/actions/learn-github-actions/workflow-commands-for-github-actions" +
		"#example-stopping-and-starting-workflow-commands or opt into insecure command execution by setting the " +
		"`ACTIONS_ALLOW_UNSECURE_STOPCOMMAND_TOKENS` environment variable to `true`."
)

/* ───────── 解析 ───────── */

// workflowCommand 是解析出来的一条命令。
type workflowCommand struct {
	name  string            // 小写
	props map[string]string // 属性：键是小写（取值不分大小写），值已反转义
	data  string            // 命令的数据，已反转义
}

// parseWorkflowCommand 同 actions/runner 的 ActionCommand.TryParseV2：行首的空白之后是 `::命令 [属性=值,…]::数据`，
// 命令要在认得的表里（或者是正在等着的那一个 stop-commands 记号）才算命令，否则返回 false、这一行照普通输出走。
func parseWorkflowCommand(line, stopToken string) (workflowCommand, bool) {
	line = strings.TrimLeftFunc(line, unicode.IsSpace)
	if !strings.HasPrefix(line, "::") {
		return workflowCommand{}, false
	}
	end := strings.Index(line[2:], "::")
	if end < 0 {
		return workflowCommand{}, false
	}
	end += 2
	info := line[2:end]
	name, propsText := info, ""
	if sp := strings.IndexByte(info, ' '); sp >= 0 {
		name, propsText = info[:sp], info[sp+1:]
	}
	cmd := workflowCommand{name: strings.ToLower(name)}
	if !workflowCommands[cmd.name] && !(stopToken != "" && strings.EqualFold(cmd.name, stopToken)) {
		return workflowCommand{}, false
	}
	// 属性用逗号隔开，每个是 `键=值`；键或值缺一个的项不算（同 RemoveEmptyEntries）
	if propsText != "" {
		cmd.props = map[string]string{}
		for _, item := range strings.Split(strings.TrimSpace(propsText), ",") {
			kv := strings.SplitN(item, "=", 2)
			if len(kv) != 2 || kv[0] == "" || kv[1] == "" {
				continue
			}
			cmd.props[strings.ToLower(kv[0])] = unescape(kv[1], "%0D", "%0A", "%3A", "%2C", "%25")
		}
	}
	cmd.data = unescape(line[end+2:], "%0D", "%0A", "%25")
	return cmd, true
}

// parseLegacyWorkflowCommand 是旧的写法（actions/runner 的 ActionCommand.TryParse）：一行里任何位置的
// `##[命令 属性=值;…]`，右括号之后的文字是数据。新写法解析不出来时才按它试（同 actions/runner）。
func parseLegacyWorkflowCommand(line, stopToken string) (workflowCommand, bool) {
	start := strings.Index(line, "##[")
	if start < 0 {
		return workflowCommand{}, false
	}
	end := strings.IndexByte(line[start+3:], ']')
	if end < 0 {
		return workflowCommand{}, false
	}
	end += start + 3
	info := line[start+3 : end]
	name, propsText := info, ""
	if sp := strings.IndexByte(info, ' '); sp >= 0 {
		name, propsText = info[:sp], info[sp+1:]
	}
	cmd := workflowCommand{name: strings.ToLower(name)}
	if !workflowCommands[cmd.name] && !(stopToken != "" && strings.EqualFold(cmd.name, stopToken)) {
		return workflowCommand{}, false
	}
	// 属性用分号隔开（不去首尾空白）；值里的转义与数据是同一套
	if propsText != "" {
		cmd.props = map[string]string{}
		for _, item := range strings.Split(propsText, ";") {
			kv := strings.SplitN(item, "=", 2)
			if item == "" || len(kv) != 2 || kv[0] == "" || kv[1] == "" {
				continue
			}
			cmd.props[strings.ToLower(kv[0])] = legacyUnescape(kv[1])
		}
	}
	cmd.data = legacyUnescape(line[end+1:])
	return cmd, true
}

// unescape 把转义还原：依次把每个 code 换回它代表的字符（%0D → 回车、%0A → 换行、%3A → 冒号、%2C → 逗号、%25 → 百分号）。
// 与 actions/runner 一样区分大小写（只认大写的 %0A，不认 %0a），%25 排在最后，所以 %250A 还原成 %0A 而不是换行。
func unescape(s string, codes ...string) string {
	replacements := map[string]string{"%0D": "\r", "%0A": "\n", "%3A": ":", "%2C": ",", "%25": "%", "%3B": ";", "%5D": "]"}
	for _, code := range codes {
		s = strings.ReplaceAll(s, code, replacements[code])
	}
	return s
}

// legacyUnescape 是旧写法的数据与属性值的还原（actions/runner 的 ActionCommand.Unescape）。
func legacyUnescape(s string) string { return unescape(s, "%3B", "%0D", "%0A", "%5D", "%25") }

/* ───────── 处理器 ───────── */

// commandFilter 是一个进程的工作流命令处理：stdout 与 stderr 每到达一段就调一次，两个流各在一个协程里调。
// 它包在作业日志外面，没有日志（next 为 nil）时命令照样处理。
type commandFilter struct {
	mask *masker              // 这个作业的打码器：add-mask 往里登记
	next isolation.OutputSink // 之后的去处（作业日志；nil = 这个作业没有日志）
	r    *actionsRun          // 这个作业（读问题匹配器的文件要用它的工作目录）；单测里不起作业时为 nil

	mu          sync.Mutex
	partial     map[string][]byte // 每一路还没凑齐的最后一行
	overlong    map[string]bool   // 这一路当前的行已经超过上限：到换行为止不再看成命令
	stopToken   string            // 非空 = stop-commands 生效中，等这个记号
	echo        bool              // echo on：处理过的命令行也回显进日志（缺省关，同 GitHub）
	allowLegacy bool              // ACTIONS_ALLOW_UNSECURE_COMMANDS=true：set-env / add-path 可以用
	allowStop   bool              // ACTIONS_ALLOW_UNSECURE_STOPCOMMAND_TOKENS=true：stop-commands 的记号不做检查
	outputs     map[string]string // set-output 写的输出
	outputBytes int               // outputs 的合计字节数（名字 + 值）
	problem     string            // 第一条命令处理错误（这一步因此失败）

	annotations        []annotation // 这一层输出里的注解（warning / error / notice 命令、问题匹配器命中、命令处理出错）：正常并进作业的运行时；r 为 nil（单测里不起作业）时记在这里
	annotationsDropped int          // r 为 nil 时超出上限没记下的条数

	// set-env / add-path 生效时要改的东西（只在 allowLegacy 时用到）
	setEnv  func(key, value string)
	addPath func(dir string)
}

// newCommandFilter 给一个进程建处理器。stepEnv / files 用来算这个进程的环境（看有没有打开不安全命令）。
func newCommandFilter(r *actionsRun, lg *jobLog, stepEnv map[string]string, files stepFiles) *commandFilter {
	f := &commandFilter{mask: r.mask, next: lg.sink(), r: r, partial: map[string][]byte{}, overlong: map[string]bool{},
		outputs: map[string]string{}}
	processEnv := r.processEnv(stepEnv, files)
	f.allowLegacy = envFlag(processEnv, "ACTIONS_ALLOW_UNSECURE_COMMANDS")
	f.allowStop = envFlag(processEnv, "ACTIONS_ALLOW_UNSECURE_STOPCOMMAND_TOKENS")
	f.setEnv = func(key, value string) { r.fileEnv[key] = value }
	f.addPath = func(dir string) { r.paths.add(dir, r.windows) }
	return f
}

// clipExact 截到 n 个字符（超出的直接去掉，不加省略号；同 actions/runner 对说明的截法）。
func clipExact(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// envFlag 是一个开关型的环境变量：值不分大小写等于 true 才算打开（同 actions/runner 的 bool.TryParse；这里另外去掉首尾空白）。
func envFlag(list []string, key string) bool {
	return strings.EqualFold(strings.TrimSpace(getEnv(list, key)), "true")
}

// sink 把它交给隔离后端当输出入口（RunSpec.Output）。
func (f *commandFilter) sink() isolation.OutputSink { return f }

// WriteOutput 实现 isolation.OutputSink。不返回错误——日志收不下来只影响日志，不影响子进程。
func (f *commandFilter) WriteOutput(stream string, p []byte) {
	if len(p) == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.partial[stream] = append(f.partial[stream], p...)
	for {
		buf := f.partial[stream]
		nl := bytes.IndexByte(buf, '\n')
		if nl < 0 {
			if !f.overlong[stream] && len(buf) > maxCommandLine {
				// 这一行已经长得不可能是命令：原样放出去，到换行为止不再攒
				f.overlong[stream] = true
				f.emit(stream, buf)
				f.partial[stream] = nil
			}
			return
		}
		line := buf[:nl+1]
		f.partial[stream] = buf[nl+1:]
		if f.overlong[stream] {
			f.emit(stream, line) // 超长那一行的最后一段
			delete(f.overlong, stream)
			continue
		}
		f.handleLocked(stream, line)
	}
}

// finish 是进程结束时的收尾：还没凑齐的最后一行（结尾没有换行）也当一行处理，同读行器的行为。
// 必须在进程结束之后、这一步的日志收尾之前调，而且只调一次。
func (f *commandFilter) finish() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, stream := range []string{isolation.StreamOut, isolation.StreamErr} {
		rest := f.partial[stream]
		f.partial[stream] = nil
		if len(rest) == 0 {
			continue
		}
		if f.overlong[stream] {
			f.emit(stream, rest)
			delete(f.overlong, stream)
			continue
		}
		f.handleLocked(stream, rest)
	}
}

// handleLocked 处理凑齐的一行（raw 带结尾的换行；最后一行可能不带）。调用方持锁。
func (f *commandFilter) handleLocked(stream string, raw []byte) {
	text := strings.TrimSuffix(string(raw), "\n")
	text = strings.TrimSuffix(text, "\r") // CRLF 结尾的行
	if cmd, ok := parseWorkflowCommand(text, f.stopToken); ok {
		f.processLocked(stream, text, cmd)
		return
	}
	if cmd, ok := parseLegacyWorkflowCommand(text, f.stopToken); ok {
		f.processLocked(stream, text, cmd)
		return
	}
	f.regularLocked(stream, text, raw)
}

// regularLocked 是一行没当成命令处理的输出：先过这个作业的问题匹配器，命中了换成一行提示；没命中的原样交给作业日志。
// text 是 raw 去掉结尾的换行；调用方持锁。
func (f *commandFilter) regularLocked(stream, text string, raw []byte) {
	if f.r != nil {
		if level, stripped, hit := f.r.matchers.matchIssue(text); level != "" {
			f.noteMatchLocked(level, hit)
			f.emitLine(stream, "##["+level+"]"+stripped)
			return
		}
	}
	f.emit(stream, raw)
}

// loadMatchersLocked 读 add-matcher 指的文件并解析校验；有问题时按命令处理出错记下来，返回 nil。调用方持锁。
func (f *commandFilter) loadMatchersLocked(stream, line, name string) []issueMatcher {
	data, problem := f.r.readMatcherFile(name)
	if problem == "" {
		var parsed []issueMatcher
		if parsed, problem = parseMatchers(data, true); problem == "" {
			return parsed
		}
	}
	f.failLocked(stream, line, problem)
	return nil
}

// processLocked 处理一条认得的命令。命令行不进日志；要写进日志的由各命令自己写。调用方持锁。
func (f *commandFilter) processLocked(stream, line string, cmd workflowCommand) {
	// stop-commands 生效中：只认恢复用的那个记号，其余的行（看着像命令的也是）都照普通输出走
	if f.stopToken != "" {
		if strings.EqualFold(cmd.name, f.stopToken) {
			f.stopToken = ""
			f.emitLine(stream, line) // 恢复的这一行照原样进日志（记号已登记打码，作业日志里是 ***）
			return
		}
		f.regularLocked(stream, line, []byte(line+"\n"))
		return
	}
	if cmd.name == "stop-commands" {
		token := cmd.data
		// 记号不能是空的、pause-logging、或一个认得的命令名（都不分大小写，同 actions/runner 的 _registeredCommands）
		if !f.allowStop && (token == "" || strings.EqualFold(token, "pause-logging") || workflowCommands[strings.ToLower(token)]) {
			f.failLocked(stream, line, stopTokenInvalidMessage)
			return
		}
		if len(token) > 6 {
			// 记号不进日志（同 actions/runner：超过 6 个字符的才登记）。记号不占 ::add-mask:: 那两个上限的名额，自己另外有上限：
			// 到了上限就不登记，这条命令不生效（没有登记的记号挡不住），日志里留一行提醒，这一步不算失败。
			// 这个作业没有打码器时（测试里才会这样）没有登记这一步，命令照常生效
			if f.mask != nil && !f.mask.addStopToken(token) {
				f.runnerNoteLocked(stream, "warning", "::stop-commands:: 的记号没有登记："+stopTokenLimitNote()+"。这条命令不生效")
				return
			}
		}
		f.stopToken = token
		f.emitLine(stream, line)
		return
	}
	if f.echo && !omitEcho[cmd.name] {
		f.emitLine(stream, line)
	}
	switch cmd.name {
	case "add-mask":
		if strings.TrimSpace(cmd.data) == "" {
			f.runnerNoteLocked(stream, "warning", "Can't add secret mask for empty string in ##[add-mask] command.")
			return
		}
		if f.echo {
			f.sayLocked(stream, "::add-mask::***")
		}
		// 整个值登记一次；再按行拆开各登记一次（输出是一行一行处理的，跨行的值只有各行的部分能挡住）。
		// 这一组值要么全部登记，要么（已经到了条数或合计字节数的上限）一条都不登记：日志里留一行提醒，这一步不算失败
		values := []string{cmd.data}
		for _, piece := range strings.FieldsFunc(cmd.data, func(r rune) bool { return r == '\r' || r == '\n' }) {
			values = append(values, strings.TrimSpace(piece))
		}
		if f.mask != nil && !f.mask.addJob(values...) {
			f.runnerNoteLocked(stream, "warning", "::add-mask:: 的值没有登记："+maskLimitNote()+"。这一条被忽略，之后的输出里它不会被挡住")
		}
	case "set-output":
		name := cmd.props["name"]
		if name == "" {
			f.failLocked(stream, line, "Required field 'name' is missing in ##[set-output] command.")
			return
		}
		// 这条输出留在这个进程的内存里，条数与合计字节数都有上限（同 GITHUB_OUTPUT）：超限按命令处理出错，这一步失败
		if problem := f.setOutputLocked(name, cmd.data); problem != "" {
			f.failLocked(stream, line, problem)
		}
	case "save-state":
		if cmd.props["name"] == "" {
			f.failLocked(stream, line, "Required field 'name' is missing in ##[save-state] command.")
		}
	case "set-env":
		if !f.allowLegacy {
			f.failLocked(stream, line, strings.ReplaceAll(commandDisabledMessage, "{command}", "set-env"))
			return
		}
		name := cmd.props["name"]
		if name == "" {
			f.failLocked(stream, line, "Required field 'name' is missing in ##[set-env] command.")
			return
		}
		if strings.EqualFold(name, "NODE_OPTIONS") {
			f.runnerNoteLocked(stream, "error", "Can't update NODE_OPTIONS environment variable using ::set-env:: command.")
			return
		}
		f.setEnv(name, cmd.data)
	case "add-path":
		if !f.allowLegacy {
			f.failLocked(stream, line, strings.ReplaceAll(commandDisabledMessage, "{command}", "add-path"))
			return
		}
		if cmd.data == "" {
			f.failLocked(stream, line, "Required argument path is null or empty.")
			return
		}
		// 整个作业累计的目录到了上限、这一条又是新目录：按命令处理出错，这一步失败（上限与 GITHUB_PATH 共用，见 pathList）
		if f.r != nil && f.r.paths.fullFor(cmd.data, f.r.windows) {
			f.failLocked(stream, line, fmt.Sprintf("PATH 上累计的目录超过 %d 条（上限），::add-path:: 的这一条不生效", actionsPathMaxEntries))
			return
		}
		f.addPath(cmd.data)
	case "add-matcher":
		if cmd.data == "" {
			f.runnerNoteLocked(stream, "warning", "File path must be specified.") // 同 actions/runner：只提醒，这一步不算失败
			return
		}
		if f.r == nil {
			return
		}
		added := f.loadMatchersLocked(stream, line, cmd.data)
		// 上限按真正会多出来的个数算（顶掉同名旧匹配器的不算）
		extra := 0
		for i := range added {
			if !f.r.matchers.has(added[i].owner) {
				extra++
			}
		}
		if extra > 0 && len(f.r.matchers.list)+extra > maxMatchers {
			f.failLocked(stream, line, fmt.Sprintf("一个作业同时登记的问题匹配器最多 %d 个（自定的上限）", maxMatchers))
			return
		}
		f.r.matchers.add(added)
	case "remove-matcher":
		owner, file := cmd.props["owner"], cmd.data
		switch {
		case owner != "" && file != "":
			f.runnerNoteLocked(stream, "warning", "Either specify an owner name or a file path in ##[remove-matcher] command. Both values cannot be set.")
			return
		case owner == "" && file == "":
			f.runnerNoteLocked(stream, "warning", "Either an owner name or a file path must be specified in ##[remove-matcher] command.")
			return
		case owner != "":
			if f.r != nil {
				f.r.matchers.remove([]string{owner})
			}
			return
		}
		// 按文件移除：文件里列出的 owner 全部移除。只认 owner、不校验定义（同 actions/runner）；文件读不了时这一步失败
		if f.r == nil {
			return
		}
		data, problem := f.r.readMatcherFile(file)
		if problem == "" {
			var items []issueMatcher
			if items, problem = parseMatchers(data, false); problem == "" {
				for i := range items {
					f.r.matchers.remove([]string{items[i].owner})
				}
				return
			}
		}
		f.failLocked(stream, line, problem)
	case "debug":
		// 没有调试模式：不显示（同 GitHub 没打开 ACTIONS_STEP_DEBUG 时）
	case "warning", "error", "notice":
		f.noteCommandLocked(cmd)
		f.sayLocked(stream, "##["+cmd.name+"]"+clipExact(cmd.data, maxIssueMessage))
	case "group":
		f.sayLocked(stream, "##[group]"+cmd.data)
	case "endgroup":
		f.sayLocked(stream, "##[endgroup]")
	case "echo":
		if cmd.data == "" {
			f.failLocked(stream, line, "Required argument value is null or empty.")
			return
		}
		switch strings.ToUpper(strings.TrimSpace(cmd.data)) {
		case "ON":
			f.echo = true
		case "OFF":
			f.echo = false
		default:
			f.failLocked(stream, line, "Invalid echo command value. Possible values can be: 'on', 'off'. Current value is: '"+cmd.data+"'.")
		}
	}
}

// setOutputLocked 记下一条 ::set-output:: 写的输出，返回超限的原因（空 = 记下了，超限的这一条不记）。调用方持锁。
// 上限与这一步用 GITHUB_OUTPUT 写输出时相同：合计（名字 + 值）至多 actionsFileLimit；同名后写的盖先写的，只算一条、
// 字节按盖掉之后的算。另外条数至多 maxOutputs。
func (f *commandFilter) setOutputLocked(name, value string) string {
	old, seen := f.outputs[name]
	size := f.outputBytes + len(value)
	if seen {
		size -= len(old)
	} else {
		size += len(name)
	}
	if size > actionsFileLimit {
		return fmt.Sprintf("::set-output:: 写的输出合计超过 %d KiB（与 GITHUB_OUTPUT 的上限相同）", actionsFileLimit/1024)
	}
	if !seen && len(f.outputs) >= maxOutputs {
		return fmt.Sprintf("::set-output:: 写的输出最多 %d 条（自定的上限）", maxOutputs)
	}
	f.outputs[name] = value
	f.outputBytes = size
	return ""
}

// maskLimitNote：作业经输出登记的值（::add-mask:: 的值）到了上限时，提醒里说明上限的那一句。
func maskLimitNote() string {
	return fmt.Sprintf("这个作业经输出登记的值已经到了上限（至多 %d 条、合计 %d KiB）", maxMaskValues, maxMaskBytes/1024)
}

// stopTokenLimitNote：作业经 ::stop-commands:: 登记的记号到了上限时，提醒里说明上限的那一句。
func stopTokenLimitNote() string {
	return fmt.Sprintf("这个作业登记的记号已经到了上限（至多 %d 条、合计 %d KiB）", maxStopTokens, maxMaskBytes/1024)
}

// failLocked 是命令处理出错（同 actions/runner：日志里留两行、各记一条错误注解，这一步因此失败）。调用方持锁。
func (f *commandFilter) failLocked(stream, line, message string) {
	f.runnerNoteLocked(stream, "error", "Unable to process command '"+line+"' successfully.")
	f.runnerNoteLocked(stream, "error", message)
	if f.problem == "" {
		f.problem = message
	}
}

// runnerNoteLocked 是 Runner 自己写进日志的一行提示，同时记一条注解（同 actions/runner 的 context.Warning / context.Error）。
// level 取 error / warning。调用方持锁。
func (f *commandFilter) runnerNoteLocked(stream, level, message string) {
	f.sayLocked(stream, "##["+level+"]"+message)
	f.noteLocked(annotation{Level: annotationLevel(level), Message: clipExact(message, maxIssueMessage), Source: "runner"})
}

func (f *commandFilter) sayLocked(stream, text string) { f.emitLine(stream, text) }

func (f *commandFilter) emitLine(stream, text string) { f.emit(stream, []byte(text+"\n")) }

// emit 把一段（不是命令、或者命令要写进日志的）输出交给作业日志；这个作业没有日志就丢掉。
func (f *commandFilter) emit(stream string, p []byte) {
	if f.next != nil {
		f.next.WriteOutput(stream, p)
	}
}
