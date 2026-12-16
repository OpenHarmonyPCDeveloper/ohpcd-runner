// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"bytes"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// 日志打码（PROTOCOL §3.13「secrets 上下文」）：一个作业用到的密钥值，在它的输出里一律换成 ***。
//
// 打码在 Runner 这里做，不等上传之后：明文只在工位进程的内存里有过，日志文件与结果文件里从一开始就是打过码的。
//
// 一个作业用同一个打码器：作业日志（到了就打码）、结果文件里的输出尾段与摘要、作业级输出都经它。作业开始时把仓库密钥登记齐，
// 之后 ::add-mask:: 还会往里登记（工作流命令，见 ciactions_commands.go）——那是在收输出的协程里发生的，所以这里自己带锁。
//
// 这里的登记与过滤花的是 Runner 进程自己的内存与处理器时间（任务的资源上限管不到它），所以登记的值有上限：
//   - 仓库密钥由控制面给出，一个都不能漏登记，不受上限的约束；
//   - 作业自己经输出登记的值（::add-mask:: 的值）是作业说了算的内容，至多 maxMaskValues 条、
//     合计 maxMaskBytes 字节——到了上限，再来的不登记（调用方在日志里提醒）；
//   - ::stop-commands:: 的记号不占上面两项的名额（记号任何时候都不该出现在日志里，作业把 ::add-mask:: 的名额占满了也一样），
//     但另外有自己的上限（见 addStopToken）。
//
// 过滤按首字节先挑出可能开头的值再比较：输出每个字节的代价只跟「首字节与它相同的已登记值」有关。

// maskText 是密钥值在输出里的替身（同 GitHub）。
const maskText = "***"

// 作业经输出登记的值（::add-mask:: 的值）至多这么多条、合计这么多字节（自定的上限）。
// 要打码的值通常是几个到几十个字节的令牌、口令；100 条、合计 64 KiB 连一整段很长的值或证书都放得下。
// 再多就只可能是拿输出耗 Runner：过滤每个输出字节至多比较一遍这些值，64 KiB 是这个代价的上限。
const (
	maxMaskValues = 100
	maxMaskBytes  = 64 * 1024

	// maxStopTokens：一个作业经 ::stop-commands:: 登记的记号至多这么多条（合计字节数同 maxMaskBytes）。
	// 记号一个作业通常只有一两个；再多就只可能是拿命令耗 Runner。
	maxStopTokens = 1000
)

// 正则形式的掩码提示（GitHub 任务来源随作业消息下发，同官方客户端的 AddRegex）：至多这么多条、每条至多这么多字节
// （自定的上限）。这里的正则只按整行匹配：一行没结束之前输出先压着，所以还限定压着的一行至多 maxRegexLineBytes 字节，
// 到了就把已有的这一截先放出去。正则的写法是 RE2 的（不支持反向引用、环视），匹配的代价与输出长度成正比。
const (
	maxRegexMasks        = 100
	maxRegexPatternBytes = 4096
	maxRegexLineBytes    = 64 * 1024
)

// masker 记着一个作业用到的密钥值，把它们在输出里换掉。
//
// 空值不登记（没什么可挡）。值按字节原样匹配（密钥是 UTF-8 文本，一段输出里出现同样的字节才算）。
type masker struct {
	mu      sync.RWMutex
	values  []string            // 登记的值，长的在前
	byFirst [256][]string       // 首字节 → 以它开头的值（顺序同 values：长的在前），过滤时先按它筛
	seen    map[string]struct{} // 登记过的值：去重用
	longest int                 // 最长的值有几个字节
	multi   bool                // 有带换行的值（多行密钥）：压尾巴时不能按行切

	job      int // 作业经输出登记的条数（addJob）
	jobBytes int // 作业经输出登记的合计字节数

	stopTokens int // ::stop-commands:: 登记的记号条数
	stopBytes  int // ::stop-commands:: 登记的记号合计字节数

	regexes []*regexp.Regexp // 正则形式的掩码提示（按整行匹配，匹配到的部分换成 ***）
}

// Add 登记一个不占上限的值：仓库密钥。同一个值登记两次只算一次。
// nil 指针与空值都不登记。
func (m *masker) Add(value string) {
	if m == nil || value == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addLocked(value)
}

// addJob 登记作业自己经输出交来的一组值（一条 ::add-mask:: 的值与它的各行）。
// 这一组要么全部登记，要么因为到了 maxMaskValues / maxMaskBytes 一条都不登记——返回 false，由调用方提醒。
// 空值、已经登记过的值不占名额。nil 指针不登记任何东西。
func (m *masker) addJob(values ...string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var fresh []string
	size := 0
	for _, v := range values {
		if v == "" {
			continue
		}
		if _, dup := m.seen[v]; dup || slices.Contains(fresh, v) {
			continue
		}
		fresh = append(fresh, v)
		size += len(v)
	}
	if m.job+len(fresh) > maxMaskValues || m.jobBytes+size > maxMaskBytes {
		return false
	}
	for _, v := range fresh {
		m.addLocked(v)
	}
	m.job, m.jobBytes = m.job+len(fresh), m.jobBytes+size
	return true
}

// addStopToken 登记一个 ::stop-commands:: 的记号（同 actions/runner：超过 6 个字符的才登记），登记之后它不进日志。
// 记号不占 addJob 的名额，但有它自己的上限：到了上限（maxStopTokens 条、合计 maxMaskBytes 字节）返回 false，
// 调用方让这条命令不生效——没有登记的记号挡不住。已经登记过的（比如它同时是一个仓库密钥）直接算成功。
// nil 指针不登记。
func (m *masker) addStopToken(token string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dup := m.seen[token]; dup {
		return true
	}
	if m.stopTokens >= maxStopTokens || m.stopBytes+len(token) > maxMaskBytes {
		return false
	}
	m.addLocked(token)
	m.stopTokens++
	m.stopBytes += len(token)
	return true
}

// addLocked 登记一个值；已经登记过的不再登记。调用方持锁。
func (m *masker) addLocked(value string) {
	if _, dup := m.seen[value]; dup {
		return
	}
	if m.seen == nil {
		m.seen = map[string]struct{}{}
	}
	m.seen[value] = struct{}{}
	// values 一直是「长的在前」的有序序列：新值插到第一个比它短的值之前（一样长的排在后面，同稳定排序的结果），
	// 不必每登记一次就把全部的值重排一遍。先换长的：一个值是另一个的开头时，长的整个换掉，不会剩下半截。
	at := sort.Search(len(m.values), func(i int) bool { return len(m.values[i]) < len(value) })
	m.values = slices.Insert(m.values, at, value)
	first := &m.byFirst[value[0]]
	at = sort.Search(len(*first), func(i int) bool { return len((*first)[i]) < len(value) })
	*first = slices.Insert(*first, at, value)
	if len(value) > m.longest {
		m.longest = len(value)
	}
	if strings.ContainsRune(value, '\n') {
		m.multi = true
	}
}

// AddRegex 登记一条正则形式的掩码提示：输出里与它匹配的部分换成 ***（同官方客户端的 AddRegex）。
// 这里的正则只按行匹配：^ 与 $ 是一行的开头与结尾。写法是 RE2 的（不支持反向引用、环视）：编不过、超过条数或
// 长度上限的都不登记，返回 false，由调用方提醒。nil 指针不登记。
func (m *masker) AddRegex(pattern string) bool {
	if m == nil || pattern == "" || len(pattern) > maxRegexPatternBytes {
		return false
	}
	re, err := regexp.Compile("(?m:" + pattern + ")")
	if err != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.regexes) >= maxRegexMasks {
		return false
	}
	m.regexes = append(m.regexes, re)
	return true
}

// mask 把 b 里所有登记过的值换成 ***，与正则提示匹配的部分也一样。b 不被改动；没有可换的就原样返回 b。
func (m *masker) mask(b []byte) []byte {
	if m == nil || len(b) == 0 {
		return b
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.maskLocked(b)
}

// maskLocked 把登记过的值与正则匹配的部分都换成 ***。调用方持锁。
// 两类匹配都按原文找（同官方客户端）：重叠或者挨着的几段并成一段，换成一个 ***。
func (m *masker) maskLocked(b []byte) []byte {
	if len(m.values) == 0 && len(m.regexes) == 0 {
		return b
	}
	if len(m.regexes) == 0 {
		out := b
		for _, v := range m.values {
			if bytes.Contains(out, []byte(v)) {
				out = bytes.ReplaceAll(out, []byte(v), []byte(maskText))
			}
		}
		return out
	}
	out, _ := m.maskAt(b, len(b), m.regexRanges(b))
	return out
}

// regexRanges 报告 b 里与正则提示匹配的各个区段：按起点排好，重叠或者挨着的并成一段。
// 空的匹配（比如 a* 在任何位置都能匹配出空串）不算：它没有挡住任何内容。
func (m *masker) regexRanges(b []byte) [][2]int {
	var ranges [][2]int
	for _, re := range m.regexes {
		for _, hit := range re.FindAllIndex(b, -1) {
			if hit[1] > hit[0] {
				ranges = append(ranges, [2]int{hit[0], hit[1]})
			}
		}
	}
	if len(ranges) < 2 {
		return ranges
	}
	sort.Slice(ranges, func(i, j int) bool { return ranges[i][0] < ranges[j][0] })
	merged := ranges[:1]
	for _, r := range ranges[1:] {
		last := &merged[len(merged)-1]
		if r[0] <= last[1] {
			if r[1] > last[1] {
				last[1] = r[1]
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged
}

// maskAt 把 buf 里从 cut 之前开始的密钥值都换成 ***，再把 ranges（buf 前一段里与正则提示匹配的区段）也换掉。
// 返回打码之后的内容与还没有处理的起点：密钥可能伸到 cut 之后，它整个换掉，所以这个起点可以在 cut 之后。
// 调用方持锁。
func (m *masker) maskAt(buf []byte, cut int, ranges [][2]int) (out []byte, pos int) {
	out = make([]byte, 0, cut)
	ri := 0
	for pos < cut {
		n := 0
		// 以这个位置的字节开头的密钥才可能是开头——先按首字节筛，再逐个比较
		for _, v := range m.byFirst[buf[pos]] {
			if startsWithAt(buf, pos, v) {
				n = len(v)
				break
			}
		}
		if n > 0 {
			out = append(out, maskText...)
			pos += n // 这个密钥可能伸到切点之后：整个换掉，一起放出去
			continue
		}
		for ri < len(ranges) && ranges[ri][1] <= pos {
			ri++
		}
		if ri < len(ranges) && ranges[ri][0] <= pos {
			// 正则匹配的一段：整段换成 ***。从它中间接上来的（前面一个密钥伸进了这一段）不重复换
			if ranges[ri][0] == pos {
				out = append(out, maskText...)
			}
			pos = ranges[ri][1]
			ri++
			continue
		}
		out = append(out, buf[pos])
		pos++
	}
	return out, pos
}

// filter 是输出到达时调用：held 是这一路上一次压着没放的尾巴，p 是刚到的字节。
// 返回现在可以放出去的（已打码，可能为空）和这次要继续压着的尾巴。
//
// 尾巴这么定：最长的密钥值少一个字节。输出是一段一段到达的，一个密钥可能正好被切在两段的接缝上——
// 结尾的这么一截先不放，等下一段到了拼起来再看；放到这里正好跨在界线上的密钥整个换掉再放，放出去的部分里不留半截。
// 到了一步的结束（这一路不会再有输出了）才由 release 把剩下的尾巴放出来。
//
// 有正则提示时正则只按整行匹配：没结束的那一行也压着（至多压 maxRegexLineBytes 字节，到了就先把已有的这一截放出去）。
// 登记的值都不带换行时，换行处不可能有密钥跨着，所以可以一直处理到最后一个换行。
func (m *masker) filter(held, p []byte) (out, keep []byte) {
	buf := make([]byte, 0, len(held)+len(p))
	buf = append(buf, held...)
	buf = append(buf, p...)
	if m == nil {
		return buf, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.longest <= 1 && len(m.regexes) == 0 {
		// 没登记过密钥，或者密钥只有一个字节（没有「开头的一截」可言）：到了就放
		return m.maskLocked(buf), nil
	}
	cut := len(buf)
	if m.longest > 1 {
		cut = len(buf) - (m.longest - 1)
		// 不在多字节字符的中间切：切点往后退到下一个字符的开头（退掉的这一截跟着压着）
		for cut > 0 && !utf8.RuneStart(buf[cut]) {
			cut--
		}
	}
	var ranges [][2]int
	if len(m.regexes) > 0 {
		if m.multi {
			// 有带换行的值：密钥自己可能跨着换行，只在原来能放出去的那一段里找完整行
			if at := bytes.LastIndexByte(buf[:max(cut, 0)], '\n'); at >= 0 {
				cut = at + 1
			} else if cut >= len(buf) && len(buf) < maxRegexLineBytes {
				cut = 0
			}
		} else {
			// 登记的值都不带换行：换行处一定没有密钥跨着，可以一直处理到最后一个换行
			if at := bytes.LastIndexByte(buf, '\n'); at >= 0 {
				cut = at + 1
			} else if len(buf) < maxRegexLineBytes {
				cut = 0
			}
		}
		// 都没有可处理的（压着的没到上限）：整段继续压着
		if cut > 0 {
			ranges = m.regexRanges(buf[:cut])
		}
	}
	if cut <= 0 {
		return nil, buf
	}
	out, pos := m.maskAt(buf, cut, ranges)
	return out, buf[pos:]
}

// startsWithAt 报告 buf 从 at 起是不是以 v 开头。
func startsWithAt(buf []byte, at int, v string) bool {
	return len(buf)-at >= len(v) && string(buf[at:at+len(v)]) == v
}

// release 是一路输出结束时的收尾：压着的尾巴没有后文了，打码之后全部放出。
func (m *masker) release(held []byte) []byte {
	if len(held) == 0 {
		return nil
	}
	if m == nil {
		return held
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.maskLocked(held)
}
