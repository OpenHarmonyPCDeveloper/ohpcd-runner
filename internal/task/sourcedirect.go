// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

// 直连取源码（协议次版本 1.2，PROTOCOL §3.23）：认领应答带 source.mode = direct 时，工位自己向代码托管平台取源码，
// 取不到再按规则退回控制面转发。它是原有取源码做法（source.go 的 run.source，经控制面要归档）前面的一层：
// 执行器拿到的仍是同一个取源码接口（executor.SourceFetcher），调用它的那一行不用改。
//
// 两种取法共用的规矩：地址只收 https、不带用户名口令，主机名（连端口）必须在允许名单里（defaultSourceHosts，工位可以追加）——
// 地址来自控制面，这一步却在宿主侧、有网络，名单限定它最多让工位向哪几台主机发请求。不在名单里按「直连取不到」处理
// （走退回规则），原因里不带地址。
//
// 两种取法：
//   - archive：向平台要按提交号打的归档（tar.gz）。只收 https，跳转至多 3 次而且只能留在同一个主机名下，请求不带凭据
//     （私有仓库的限时凭据在换来的地址里）。归档先落到任务目录之外的临时文件，核对过大小与 gzip 魔数再交给解包器——
//     解包器只认 tar.gz，也只会在解到一半时才发现超限，那时已经没法退回了。
//   - git：没有归档接口的平台（只有公开仓库会用）。在临时目录里按提交号浅取，核对提交号，再用 git archive 导出、
//     压成 gzip 交给同一个解包器。不跟随平台的跳转（gitHardening）。
//
// 退回转发的规则（§3.23）：平台回 404 / 410，或取回的内容核对不过，这一步失败，不退回；限流、平台故障、连不上、超时、
// 超过大小上限、本机没有可用的取源码工具，认领应答允许退回（fallback = relay）就改走控制面转发，否则按基础设施错误处理。
//
// 换来的下载地址里带着只对本任务、本仓库有效的限时凭据，属于机密：只留在内存里，不写任务目录、日志、产物，不进命令行参数；
// 进日志脱敏表（做法同模型密钥）。写进结果上报与日志的「原因」一律经 sourceReason 去掉地址。

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// directSourceTimeout 是一次直连取源码（换地址、下载或浅取）的用时上限：到了还没取完就按直连取不到处理，
// 剩下的时间留给退回之后的转发（取包加解包合计的上限是 15 分钟，见 PROTOCOL §3.15）。
const directSourceTimeout = 10 * time.Minute

// maxSourceErrorChars 是结果上报里 source.error 的长度上限（PROTOCOL §3.23：不超过 200 个字符；这里按字节截，只会更短）。
const maxSourceErrorChars = 200

// gitStderrTail 是一条 git 命令的标准错误留下来的末尾字节数：只用来归类失败的原因，不进日志之外的地方。
const gitStderrTail = 4 << 10

// sourceSHARe 是按提交号浅取时能接受的提交号：完整的 40 位十六进制。它要作为参数交给 git，别的写法一律不收。
var sourceSHARe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// gitHTTPStatusRe 从 git 的报错里找出托管平台回的 HTTP 状态（「The requested URL returned error: 404」）。
var gitHTTPStatusRe = regexp.MustCompile(`returned error: ([0-9]{3})\b`)

// sourceURLRe 匹配文字里的地址：写进结果上报与日志的原因里不留地址。
var sourceURLRe = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)

/* ───────── 记录「实际上怎么取的」 ───────── */

// sourceRecord 记录一个任务的源码实际上是怎么取的（PROTOCOL §3.23）：结果上报的 source 对象从这里来。
// 零值可用。取源码发生在执行器的协程里，收尾上报在另一条路径上，所以自己带锁。
//
// 一个作业取了多次源码时（有几个 actions/checkout 步骤就取几次）记**最后一次**的方式、摘要与字节数；
// Fallback 只要发生过一次退回就是真；Error 是最近一次退回或失败的原因。
type sourceRecord struct {
	mu     sync.Mutex
	seen   bool                  // 这个任务取过源码
	last   protocol.ResultSource // 最后一次取源码的方式
	fell   bool                  // 发生过「直连失败、退回控制面转发」
	reason string                // 最近一次退回或失败的原因（已经去掉地址）
	urls   []string              // 加进日志脱敏表的取源码地址，任务结束时注销
}

// note 记下一次取源码：v 是这一次的方式，reason 是这一次退回或失败的原因（没有就是空），fell 表示这一次是退回。
func (s *sourceRecord) note(v protocol.ResultSource, reason string, fell bool) {
	reason = sourceReason(reason)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = true
	s.last = v
	if fell {
		s.fell = true
	}
	if reason != "" {
		s.reason = reason
	}
}

// digest 记下最后那一次取到的归档的摘要与字节数（sha 为空 = 没有读完整份，只有字节数）。
func (s *sourceRecord) digest(sha string, n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last.ArchiveSha256, s.last.ArchiveBytes = sha, n
}

// report 返回写进 /result 的 source 对象；这个任务没有取过源码时为 nil（请求体里也就没有这个键）。
func (s *sourceRecord) report() *protocol.ResultSource {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.seen {
		return nil
	}
	out := s.last
	out.Fallback, out.Error = s.fell, s.reason
	return &out
}

// keepSecret 把一个取源码地址登记进日志脱敏表（做法同模型密钥），任务结束时经 forgetSecrets 注销。
func (s *sourceRecord) keepSecret(red *logx.Redactor, rawURL string) {
	if red == nil || rawURL == "" {
		return
	}
	parts := secretURLParts(rawURL)
	red.Add(parts...)
	s.mu.Lock()
	s.urls = append(s.urls, parts...)
	s.mu.Unlock()
}

func (s *sourceRecord) forgetSecrets(red *logx.Redactor) {
	if red == nil {
		return
	}
	s.mu.Lock()
	urls := s.urls
	s.urls = nil
	s.mu.Unlock()
	if len(urls) > 0 {
		red.Forget(urls...)
	}
}

// minRedactedChars 与 logx.Redactor.Add 收不收的下限一致（短于 6 个字符的值它不登记）。
const minRedactedChars = 6

// secretURLParts 列出一个取源码地址里不能进日志的几段，供脱敏表登记。
//
// logx 的脱敏是对每个登记值轮流做「文本里有这一段就换成 ***」，先后次序是随机的。互相包含的几段（整个地址与
// 其中的某个值）谁先换，结果就不同：先换了值，整个地址就对不上、换不掉，主机名与路径就留在日志里。所以这里登记的
// 几段互不包含，结果与次序无关：
//   - 问号之前的部分（协议、主机名、路径；有查询串时连同问号）——没有查询串时就是整个地址；
//   - 查询串里每个参数的值；值太短、脱敏表不收的时候改登记整个「名=值」；
//   - 井号之后的部分（如果有）。
//
// 这样主机名、路径、每个值都会被遮掉，日志里留下来的只有参数名（token=、sig= 之类），参数名本身不是机密。
// 日志的一行是 JSON，& < > 写出来是 \u0026 这样的转义，所以每一段另外登记按 JSON 转义之后的写法。
func secretURLParts(rawURL string) []string {
	head, query, hasQuery := strings.Cut(rawURL, "?")
	var parts []string
	add := func(p string) {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if !hasQuery {
		add(rawURL)
	} else {
		add(head + "?")
		if i := strings.IndexByte(query, '#'); i >= 0 {
			add(query[i:])
			query = query[:i]
		}
		for _, kv := range strings.Split(query, "&") {
			_, v, hasValue := strings.Cut(kv, "=")
			switch {
			case hasValue && len(v) >= minRedactedChars:
				add(v)
			case len(kv) >= minRedactedChars:
				add(kv)
			}
		}
	}
	var escaped []string
	for _, p := range parts {
		if e := jsonEscaped(p); e != p {
			escaped = append(escaped, e)
		}
	}
	return append(parts, escaped...)
}

// jsonEscaped 把 JSON 编码会转义的几个字符（& < >）换成转义之后的写法。
func jsonEscaped(s string) string {
	return strings.NewReplacer("&", `\u0026`, "<", `\u003c`, ">", `\u003e`).Replace(s)
}

// sourceReason 把一段说明整理成可以写进结果上报与日志的文字：地址换成占位符，换行与控制字符换成空格，
// 非法的 UTF-8 去掉，截到 maxSourceErrorChars 个字节以内。
func sourceReason(text string) string {
	text = strings.ToValidUTF8(text, "")
	text = sourceURLRe.ReplaceAllString(text, "<地址>")
	text = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, text)
	return strings.TrimSpace(logx.Clip(strings.Join(strings.Fields(text), " "), maxSourceErrorChars))
}

/* ───────── 取源码的入口：直连是原有做法前面的一层 ───────── */

// fetchSource 是交给执行器的取源码通道（PROTOCOL §3.15、§3.23）。认领应答没有要求直连（没有 source，
// 或 mode 不是 direct）时原样走 run.source——经控制面转发，与改动前完全一致。
func (r *run) fetchSource(ctx context.Context, taskID string, spec executor.SourceSpec) (io.ReadCloser, int64, error) {
	if ctx == nil {
		ctx = r.abort
	}
	if taskID != "" && taskID != r.task.TaskID {
		return nil, -1, executor.Fail("源码包只能取本任务的：" + logx.Clip(taskID, 100))
	}
	plan := r.claim.Source
	if !plan.IsDirect() {
		if plan != nil && plan.Problem() != nil {
			r.log.Warn("task 认领应答里的 source 不合法，按经控制面转发处理", r.kv()...)
		}
		return r.relaySource(ctx, taskID, spec, nil)
	}
	got, method, fault := r.directSource(ctx, spec)
	if fault == nil {
		r.src.note(protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: method, ArchiveSha256: got.sha, ArchiveBytes: got.n}, "", false)
		r.log.Info("task 直连取到源码", r.kv("method", method, "provider", plan.Provider, "bytes", got.n, "sha256", got.sha)...)
		return got.body, got.n, nil
	}
	if fault.fatal != nil {
		return nil, -1, fault.fatal
	}
	if fault.reject {
		// 平台说没有这个提交（404 / 410），或取回的内容核对不过：与现状一致，这一步失败，不退回
		r.src.note(protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: method}, fault.reason, false)
		r.log.Warn("task 直连没有取到源码：托管平台的明确回答，这一步失败", r.kv("method", method, "reason", fault.reason)...)
		return nil, -1, executor.Fail("托管平台没有给出源码：" + fault.reason)
	}
	if stop := stopped(ctx); stop != nil {
		return nil, -1, stop // 调用方已经结束（租约丢失、工位关停、到了这一步的时间上限）：不退回
	}
	if !fault.may {
		r.src.note(protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: method}, fault.reason, false)
		r.log.Warn("task 直连没有取到源码，这个任务不允许退回控制面转发", r.kv("method", method, "reason", fault.reason)...)
		return nil, -1, executor.Infra("直连取源码失败，而且这个任务不允许退回控制面转发：" + fault.reason)
	}
	r.log.Warn("task 直连没有取到源码，退回控制面转发", r.kv("method", method, "reason", fault.reason)...)
	return r.relaySource(ctx, taskID, spec, fault)
}

// relaySource 经控制面转发取源码包：就是原来的 run.source，外面记下「实际上怎么取的」。
// fell 非 nil 表示这一次是直连失败后的退回。读的时候顺手算摘要、数字节，控制面可以据此核对转发的流量。
func (r *run) relaySource(ctx context.Context, taskID string, spec executor.SourceSpec, fell *directFault) (io.ReadCloser, int64, error) {
	rec := protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl}
	reason := ""
	if fell != nil {
		reason = fell.reason
	}
	body, n, err := r.source(ctx, taskID, spec)
	if err != nil {
		if reason == "" {
			reason = err.Error()
		}
		r.src.note(rec, reason, fell != nil)
		return nil, -1, err
	}
	r.src.note(rec, reason, fell != nil)
	return &sourcedBody{ReadCloser: body, rec: &r.src, h: sha256.New()}, n, nil
}

// sourcedBody 是经控制面转发来的源码包：读的时候算摘要、数字节，读完整份之后记进结果上报。
type sourcedBody struct {
	io.ReadCloser
	rec *sourceRecord
	h   hash.Hash
	n   int64
	eof bool
}

func (b *sourcedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.n += int64(n)
		_, _ = b.h.Write(p[:n])
	}
	if err == io.EOF {
		b.eof = true
	}
	return n, err
}

func (b *sourcedBody) Close() error {
	err := b.ReadCloser.Close()
	sha := ""
	if b.eof {
		sha = hex.EncodeToString(b.h.Sum(nil))
	}
	b.rec.digest(sha, b.n)
	return err
}

/* ───────── 直连 ───────── */

// fetched 是直连取到的一份源码：body 交给解包器（调用方负责关闭），sha / n 是归档的摘要与字节数（git 方式没有）。
type fetched struct {
	body io.ReadCloser
	n    int64
	sha  string
}

// directFault 是一次直连没有取到源码。
//
//   - fatal 非 nil：任务级的错误（租约丢失、工位令牌失效、任务已交还、调用方取消、工位自己的磁盘问题），原样返回；
//   - reject：平台的明确回答——没有这个提交（404 / 410），或者取回的内容核对不过。这一步失败，不退回；
//   - 其余：直连取不到（限流、平台故障、连不上、超时、超过大小上限、本机没有可用的取源码工具……），
//     认领应答允许退回（may）就改走控制面转发，否则按基础设施错误处理。
type directFault struct {
	reason string // 去掉地址之后的说明
	reject bool
	may    bool // 这个任务允许直连失败后退回控制面转发
	fatal  error
}

// sourceAttempt 是一次直连取源码：parent 是调用方（这一步）的上下文，limit 是直连自己的时限。
type sourceAttempt struct {
	parent context.Context
	limit  context.Context
	cancel context.CancelFunc
	may    bool
}

// stopped：调用方（这一步）的上下文已经结束时，返回要原样交回的错误；没有结束返回 nil。
// 到了这一步 / 作业的时间上限按基础设施错误上报（退回去的转发同样来不及）；其余情形（租约丢失、工位关停、
// 控制面请求取消）把上下文的错误原样交回，由上层归类。
func stopped(ctx context.Context) error {
	err := ctx.Err()
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return executor.Infra("取源码没有在这一步限定的时间内完成")
	}
	return err
}

// broke 把一次中断归类：调用方已经结束的是任务级错误（见 stopped）；只有直连自己的时限到了才算超时；其余是网络问题。
func (a *sourceAttempt) broke(err error) *directFault {
	if stop := stopped(a.parent); stop != nil {
		return &directFault{fatal: stop}
	}
	if a.limit.Err() != nil {
		return &directFault{reason: "直连超时", may: a.may}
	}
	return &directFault{reason: netReason(err), may: a.may}
}

// directSource 按认领应答的 source 直连取源码；返回取到的一份，以及实际用的办法（archive / git）。
func (r *run) directSource(ctx context.Context, spec executor.SourceSpec) (*fetched, string, *directFault) {
	plan := r.claim.Source
	method, rawURL := plan.Method, plan.URL
	a := &sourceAttempt{parent: ctx, may: protocol.FallbackAllowed(plan.Fallback)}
	a.limit, a.cancel = context.WithTimeout(ctx, r.directTimeout())
	defer a.cancel()
	// 私有仓库的归档地址不在认领应答里给（它只有几分钟有效）：到这一步才换
	if rawURL == "" {
		ticket, fault := r.sourceTicket(a)
		if fault != nil {
			return nil, method, fault
		}
		r.src.keepSecret(r.log.Redactor(), ticket.URL)
		rawURL = ticket.URL
		if ticket.Method != "" {
			method = ticket.Method
		}
		if ticket.Fallback != "" {
			a.may = protocol.FallbackAllowed(ticket.Fallback)
		}
	}
	if p := sourceURLProblem(rawURL, method == protocol.SourceMethodGit, r.deps.SourceHosts); p != "" {
		return nil, method, &directFault{reason: p, may: a.may}
	}
	switch method {
	case protocol.SourceMethodArchive:
		got, fault := r.directArchive(a, rawURL)
		return got, method, fault
	case protocol.SourceMethodGit:
		got, fault := r.directGit(a, rawURL, spec.Sha)
		return got, method, fault
	}
	return nil, method, &directFault{reason: "控制面给的取源码办法工位不认识", may: a.may}
}

// sourceTicket 向控制面换取限时下载地址（PROTOCOL §3.23 的 source-ticket）。应答里的地址属于机密，只留在内存里。
//
// 这是任务级接口：有任务级凭据时带任务级凭据去调（协议 1.3）。它收到的拒绝里只有 401 与 409 fencing_conflict 算「凭据被拒」
// （经 guard 处理，见下）；其余的（409 source_mode_conflict、429 source_ticket_limit、422 validation_error、502 upstream_error）
// 都只是「这次换不到地址」，任务照常进行：按认领应答给的退回规则，允许退回就经控制面转发，不允许就按基础设施错误上报失败。
func (r *run) sourceTicket(a *sourceAttempt) (*protocol.SourceTicket, *directFault) {
	if r.handedFlag.Load() {
		// 已交还控制面（协议 1.1）：租约不在手里，不去碰控制面
		return nil, &directFault{fatal: errHandedBack}
	}
	ticket, err := r.deps.Client.SourceTicket(a.limit, r.taskToken(), r.task.TaskID, r.lease.FencingToken)
	err = r.guard(r.scoped(err))
	if err != nil {
		switch {
		case errors.Is(err, errLeaseLost), errors.Is(err, errUnauthorized), errors.Is(err, errHandedBack), errors.Is(err, errCredentialRejected):
			return nil, &directFault{fatal: err}
		}
		if stop := stopped(a.parent); stop != nil {
			return nil, &directFault{fatal: stop}
		}
		if a.limit.Err() != nil {
			return nil, &directFault{reason: "向控制面换下载地址超时", may: a.may}
		}
		var pe *protocol.ProtocolError
		if errors.As(err, &pe) {
			if pe.Status == http.StatusConflict && pe.Code == "source_mode_conflict" {
				// 控制面说这个任务现在不用直连（认领之后直连开关被关掉、仓库登记有变化；或者仓库是公开的、不需要换地址）。
				// 它是 409，但不是「凭据被拒」（那是 409 fencing_conflict 与 401）：不停任务，按退回规则处理——允许退回就照旧经控制面转发
				return nil, &directFault{reason: "控制面说这个任务没有走直连（409 source_mode_conflict）", may: a.may}
			}
			return nil, &directFault{reason: fmt.Sprintf("控制面没有换来下载地址（HTTP %d %s）", pe.Status, pe.Code), may: a.may}
		}
		return nil, &directFault{reason: "控制面不可达，换不到下载地址", may: a.may}
	}
	if ticket == nil || ticket.URL == "" {
		return nil, &directFault{reason: "控制面换来的下载地址是空的", may: a.may}
	}
	return ticket, nil
}

// defaultSourceHosts 是直连取源码缺省允许访问的主机（PROTOCOL §3.23）：只有代码托管平台。
//
// 直连用的地址来自控制面，而取源码这一步在宿主侧、有网络（作业进程没有）。控制面被攻破或配置写错时，
// 这份名单限定它最多让工位向哪几台主机发请求——不会被引到回环地址或局域网里去，取回的内容也不会被解进任务目录。
// 名单只能追加（Deps.SourceHosts，给自建的托管平台用），没有去掉这几项的开关。
// gitcode.com 与 atomgit.com 解析到同一个地址，是同一个平台的两个域名，同一个仓库在两个域名下都读得到。
var defaultSourceHosts = []string{"github.com", "codeload.github.com", "atomgit.com", "gitcode.com"}

// sourceHostAllowed：地址里的主机名（连端口）在不在允许名单里。比法与 sameHost 一致——不分大小写，连端口一起比，
// 所以名单里写 github.com 就只匹配不带端口的地址，写了端口的要另列一项（git.example.com:8443）。
// 名单里只有主机名：地址的主机名部分是 IP 字面量（IPv4，或带方括号的 IPv6）时一律不算在名单里，追加的名单里写了
// IP 字面量也不起作用——所以回环地址、局域网地址不可能被放行。
func sourceHostAllowed(host string, extra []string) bool {
	for i := 0; i < len(host); i++ {
		if host[i] > 0x7f {
			return false // 主机名只由 ASCII 字符组成；别的写法不参与比对
		}
	}
	name := host
	if strings.HasPrefix(host, "[") {
		if i := strings.IndexByte(host, ']'); i > 0 {
			name = host[1:i]
		}
	} else if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	if net.ParseIP(name) != nil {
		return false
	}
	for _, list := range [][]string{defaultSourceHosts, extra} {
		for _, h := range list {
			if sameHost(h, host) {
				return true
			}
		}
	}
	return false
}

// sourceURLProblem 检查直连用的地址，归档与 git 两种办法都先过这一道（在 directSource 里）：只收 https，不带用户名口令，
// 主机名在允许名单里（见 sourceHostAllowed）。git 方式的地址另不许带查询串与片段——git 的地址里不放凭据，
// 私有仓库的限时凭据只会出现在归档地址里。返回的说明里不带地址。
func sourceURLProblem(rawURL string, git bool, extraHosts []string) string {
	u, err := url.Parse(rawURL)
	switch {
	case err != nil || u.Scheme != "https" || u.Host == "":
		return "取源码地址不是 https 地址"
	case u.User != nil:
		return "取源码地址里带了用户名或口令"
	case !sourceHostAllowed(u.Host, extraHosts):
		return "取源码地址的主机名不在允许名单里"
	case git && (u.RawQuery != "" || u.ForceQuery || u.Fragment != ""):
		return "git 取源码的地址里不得带查询串"
	}
	return ""
}

// sameHost：两个地址是不是同一个主机名（连端口一起比，不分大小写）。
func sameHost(a, b string) bool { return strings.EqualFold(a, b) }

/* ───────── 归档方式 ───────── */

// directArchive 按地址向托管平台取归档。规则与下载动作包一致：只收 https，请求不带任何凭据，跳转最多
// maxArchiveRedirects 次；但跳转只能留在**同一个主机名**下（比动作包的「同一站点」更严，PROTOCOL §3.23）——
// 归档地址来自控制面或平台的跳转，工位不该被它引到别的主机上去。
func (r *run) directArchive(a *sourceAttempt, rawURL string) (*fetched, *directFault) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, &directFault{reason: "取源码地址非法", may: a.may}
	}
	host := u.Host
	for hops := 0; ; hops++ {
		req, err := http.NewRequestWithContext(a.limit, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, &directFault{reason: "取源码地址非法", may: a.may}
		}
		req.Header.Set("Accept", "application/gzip")
		resp, err := r.deps.Client.HTTPClient().Do(req)
		if err != nil {
			return nil, a.broke(err)
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := resp.Header.Get("Location")
			resp.Body.Close()
			next, perr := u.Parse(loc)
			if loc == "" || perr != nil || hops >= maxArchiveRedirects || next.Scheme != "https" || next.Host == "" ||
				next.User != nil || !sameHost(next.Host, host) {
				return nil, &directFault{reason: fmt.Sprintf("托管平台的跳转不被允许（只能跳到同一个主机名的 https 地址，最多 %d 次）", maxArchiveRedirects), may: a.may}
			}
			u = next
			continue
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
			// 提交不存在或已无权访问：与现状一致，这一步判为失败，不退回
			resp.Body.Close()
			return nil, &directFault{reason: fmt.Sprintf("托管平台返回 HTTP %d", resp.StatusCode), reject: true, may: a.may}
		}
		if resp.StatusCode != http.StatusOK {
			// 限流（429）、平台故障（5xx）、别的状态码：直连取不到，按退回规则处理
			resp.Body.Close()
			return nil, &directFault{reason: fmt.Sprintf("托管平台返回 HTTP %d", resp.StatusCode), may: a.may}
		}
		return r.spoolSource(a, resp)
	}
}

// spoolSource 把取到的归档落到任务目录之外的临时文件，边写边算 sha256，写完核对大小、有没有传完、是不是 gzip；
// 都过了才把文件交给解包器。任何一项不过都算直连取不到（按退回规则处理），这时任务目录里还没有写入任何东西。
func (r *run) spoolSource(a *sourceAttempt, resp *http.Response) (*fetched, *directFault) {
	max := r.directMaxBytes()
	if resp.ContentLength > max {
		resp.Body.Close()
		return nil, &directFault{reason: overSourceLimit(max), may: a.may}
	}
	dir, ferr := r.sourceTmpDir()
	if ferr != nil {
		resp.Body.Close()
		return nil, &directFault{fatal: ferr}
	}
	f, err := os.CreateTemp(dir, "source-*.tar.gz")
	if err != nil {
		resp.Body.Close()
		return nil, &directFault{fatal: executor.Infra("直连取源码：建不出临时文件：" + err.Error())}
	}
	path := f.Name()
	handed := false
	defer func() {
		f.Close()
		if !handed {
			os.Remove(path)
		}
	}()
	h := sha256.New()
	n, err := copySource(f, h, resp.Body, max)
	resp.Body.Close()
	switch {
	case err == nil:
	case errors.Is(err, errSourceTooLarge):
		return nil, &directFault{reason: overSourceLimit(max), may: a.may}
	case errors.Is(err, errSourceTruncated):
		return nil, &directFault{reason: "源码归档没有传完", may: a.may}
	default:
		if f, _ := executor.AsFailure(err); f != nil && f.IsInfra {
			// 写临时文件失败：工位自己的问题（磁盘满之类），不是托管平台的错
			return nil, &directFault{fatal: err}
		}
		return nil, a.broke(err) // 读出错：网络问题，交给 broke 归类（超时 / 连不上 / 调用方取消）
	}
	if n > max {
		return nil, &directFault{reason: overSourceLimit(max), may: a.may}
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength {
		return nil, &directFault{reason: "源码归档没有传完", may: a.may}
	}
	head := make([]byte, 2)
	if _, err := f.ReadAt(head, 0); err != nil || head[0] != 0x1f || head[1] != 0x8b {
		// 200 但不是归档（登录页、错误页、网关的应答）：解包器会拒收，那时这一步就只能失败了，所以在这里拦下
		return nil, &directFault{reason: "托管平台返回的不是源码归档", may: a.may}
	}
	if err := f.Close(); err != nil {
		return nil, &directFault{fatal: executor.Infra("直连取源码：写临时文件失败：" + err.Error())}
	}
	body, err := os.Open(path)
	if err != nil {
		return nil, &directFault{fatal: executor.Infra("直连取源码：读不了临时文件：" + err.Error())}
	}
	handed = true
	return &fetched{body: &spooledArchive{ReadCloser: body, path: path}, n: n, sha: hex.EncodeToString(h.Sum(nil))}, nil
}

// errSourceTooLarge：归档读到一半超过了大小上限（应答头里没说有多大，读到才发现）。
var errSourceTooLarge = errors.New("source archive too large")

// errSourceTruncated：连接在归档传完之前断了（应答头说了有多长，实际没收到那么多）。
var errSourceTruncated = errors.New("source archive truncated")

// copySource 把归档从网络读出来写进文件与摘要：读到超过上限就停（errSourceTooLarge）；
// 写文件出错是工位自己的问题（executor.Infra）；读出错是网络问题，交给调用方归类。
func copySource(f *os.File, h hash.Hash, body io.Reader, max int64) (int64, error) {
	buf := make([]byte, 256<<10)
	var n int64
	for {
		m, rerr := body.Read(buf)
		if m > 0 {
			_, _ = h.Write(buf[:m])
			if _, werr := f.Write(buf[:m]); werr != nil {
				return n, executor.Infra("直连取源码：写临时文件失败：" + werr.Error())
			}
			n += int64(m)
			if n > max {
				return n, errSourceTooLarge
			}
		}
		if rerr == io.EOF {
			return n, nil
		}
		if errors.Is(rerr, io.ErrUnexpectedEOF) {
			return n, errSourceTruncated
		}
		if rerr != nil {
			return n, rerr
		}
	}
}

// spooledArchive 是落在临时文件里的归档：读的时候不再碰网络，Close 时删掉临时文件。
type spooledArchive struct {
	io.ReadCloser
	path string
}

func (s *spooledArchive) Close() error {
	err := s.ReadCloser.Close()
	_ = os.Remove(s.path)
	return err
}

func overSourceLimit(max int64) string {
	return fmt.Sprintf("源码归档超过大小上限（压缩后 %d MiB）", max>>20)
}

// sourceTmpDir 是直连取源码落临时文件的地方：任务目录旁边的辅助目录——强隔离的作业进程看不到它，
// 任务结束时随任务目录一并清掉。目录不存在就建出来；建不出来时返回的错是基础设施错误。
// 任务目录还没有准备好时（r.dir 为 nil，只有直接调用的测试会这样）用系统临时目录。
func (r *run) sourceTmpDir() (string, error) {
	if r.dir == nil {
		return "", nil
	}
	dir := r.dir.AuxDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", executor.Infra("直连取源码：建不出放临时文件的目录：" + err.Error())
	}
	return dir, nil
}

func (r *run) directTimeout() time.Duration {
	if r.srcTimeout > 0 {
		return r.srcTimeout
	}
	return directSourceTimeout
}

func (r *run) directMaxBytes() int64 {
	if r.srcMaxBytes > 0 {
		return r.srcMaxBytes
	}
	return executor.SourceArchiveMaxBytes
}

// netReason 把连不上托管平台的错误归成一句不含地址的说明（url.Error 的句子里带着完整地址，不能用）。
func netReason(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		err = ue.Err
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "解析不了托管平台的主机名"
	}
	var unknown *x509.UnknownAuthorityError
	var verify *tls.CertificateVerificationError
	if errors.As(err, &unknown) || errors.As(err, &verify) {
		return "与托管平台建立加密连接失败（证书不被信任）"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "连接托管平台超时"
	}
	return "连不上托管平台"
}

/* ───────── git 方式 ───────── */

// directGit 用 git 按提交号浅取（没有归档接口的平台，只有公开仓库会用）：在临时目录里取回这一个提交，
// 用 git rev-parse 核对提交号，核对过了再用 git archive 导出成 tar 流，压成 gzip 交给同一个解包器。
// 提交号以任务里给的为准（完整的 40 位），工位只取这一个提交。
func (r *run) directGit(a *sourceAttempt, rawURL, sha string) (*fetched, *directFault) {
	sha = strings.ToLower(strings.TrimSpace(sha))
	if !sourceSHARe.MatchString(sha) {
		return nil, &directFault{reason: "任务没有给出完整的 40 位提交号，没法按提交号浅取", may: a.may}
	}
	bin, err := r.lookupGit()
	if err != nil {
		// 本机找不到 git：按「没有可用的取源码工具」处理，走退回规则
		return nil, &directFault{reason: "本机没有可用的取源码工具（找不到 git）", may: a.may}
	}
	root, ferr := r.sourceTmpDir()
	if ferr != nil {
		return nil, &directFault{fatal: ferr}
	}
	dir, err := os.MkdirTemp(root, "source-git-")
	if err != nil {
		return nil, &directFault{fatal: executor.Infra("直连取源码：建不出临时目录：" + err.Error())}
	}
	kept := false
	defer func() {
		if !kept {
			os.RemoveAll(dir)
		}
	}()
	// 地址已经校验过：https、不带凭据、不带查询串——所以可以放心的作为参数交给 git
	for _, args := range [][]string{
		{"init", "--quiet"},
		{"fetch", "--depth=1", "--no-tags", rawURL, sha},
	} {
		if fault := r.git(a, bin, dir, args, nil); fault != nil {
			return nil, fault
		}
	}
	var out strings.Builder
	if fault := r.git(a, bin, dir, []string{"rev-parse", "--verify", sha + "^{commit}"}, &out); fault != nil {
		return nil, fault
	}
	if got := strings.TrimSpace(out.String()); !strings.EqualFold(got, sha) {
		// 取回的内容不是要求的提交：按取失败处理，不退回（退回去的转发还会自己核对一遍，这里不必绕）
		return nil, &directFault{reason: "取回的内容不是要求的提交（git 核对提交号不一致）", reject: true, may: a.may}
	}
	// 导出与解包要并行进行（归档可能很大，不落中间文件），所以 git archive 跑在调用方的上下文里：
	// 解包结束或出错时调用方 Close，这里随之停下并清掉临时目录
	ctx, cancel := context.WithCancel(a.parent)
	pr, pw := io.Pipe()
	go r.gitArchive(ctx, bin, dir, sha, pw)
	kept = true
	return &fetched{body: &gitArchiveStream{PipeReader: pr, cancel: cancel}}, nil
}

// gitArchiveStream 是 git archive 导出的 tar.gz 流：Close 时让 git 停下。
type gitArchiveStream struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (g *gitArchiveStream) Close() error {
	g.cancel()
	return g.PipeReader.Close()
}

// gitArchive 用 git archive 把这一个提交导出成 tar，压成 gzip 写进 pipe，写完关掉 pipe 并清掉临时目录。
func (r *run) gitArchive(ctx context.Context, bin, dir, sha string, pipe *io.PipeWriter) {
	gz, err := gzip.NewWriterLevel(pipe, gzip.BestSpeed)
	if err != nil {
		pipe.CloseWithError(err)
		os.RemoveAll(dir)
		return
	}
	_, gerr := r.gitRunner()(ctx, bin, dir, []string{"archive", "--format=tar", sha}, gz)
	if cerr := gz.Close(); gerr == nil {
		gerr = cerr
	}
	if gerr != nil {
		pipe.CloseWithError(fmt.Errorf("git archive 导出失败：%w", gerr))
	} else {
		pipe.Close()
	}
	os.RemoveAll(dir)
}

// git 跑一条取源码用的 git 命令（stdout 收命令的标准输出；nil = 不收），出错时按这条命令是干什么的归类。
func (r *run) git(a *sourceAttempt, bin, dir string, args []string, stdout io.Writer) *directFault {
	if stdout == nil {
		stdout = io.Discard
	}
	tail, err := r.gitRunner()(a.limit, bin, dir, args, stdout)
	if err == nil {
		return nil
	}
	if fault := a.broke(err); fault.fatal != nil {
		return fault
	}
	switch args[0] {
	case "fetch":
		if code := gitHTTPStatusRe.FindStringSubmatch(tail); code != nil {
			if code[1] == "404" || code[1] == "410" {
				// 平台说没有这个提交：与归档方式的 404 / 410 同样处理，这一步失败，不退回
				return &directFault{reason: "托管平台返回 HTTP " + code[1], reject: true, may: a.may}
			}
			return &directFault{reason: "托管平台返回 HTTP " + code[1], may: a.may}
		}
		return &directFault{reason: "用 git 浅取失败", may: a.may}
	case "rev-parse":
		return &directFault{reason: "用 git 核对提交号失败", reject: true, may: a.may}
	case "init":
		return &directFault{reason: "本机没有可用的取源码工具（git 起不来临时仓库）", may: a.may}
	}
	return &directFault{reason: "用 git 导出源码失败", may: a.may}
}

func (r *run) lookupGit() (string, error) {
	if r.gitBin != nil {
		return r.gitBin()
	}
	return exec.LookPath("git")
}

// gitRunner 是取源码时跑一条 git 命令的函数（真实实现见 realGit；测试可以换成假的，或用 runGit 带上测试用的配置）。
type gitRunner func(ctx context.Context, bin, dir string, args []string, stdout io.Writer) (string, error)

func (r *run) gitRunner() gitRunner {
	if r.gitRun != nil {
		return r.gitRun
	}
	return r.realGit
}

// gitHardening 是每条 git 命令都带上的全局配置：只允许 https 这一种传输；不跟随平台的跳转。
// 取源码的地址已经校验过是 https、主机名在允许名单里，这里再保证它不会被别的传输（本地路径、外部助手）接走。
// git 缺省会跟着第一跳跳转走，跳到哪里不受工位控制，而允许名单只核对过最初那个地址——所以跳转一律不跟随
// （PROTOCOL §3.23：跳转只能留在同一个主机名）。平台跳转时（例如仓库改了名）直连取不到，按规则退回控制面转发。
//
// 配置项的写法以 git 的文档为准，写错了 git 不认、这一项就不起作用：放行某种传输是 protocol.<名字>.allow，
// 不跟随跳转是 http.followRedirects=false（有效值只有 true / false / initial）。TestSourceDirectGitOverHTTPS 用真实的 git
// 带着这一套配置经 https 取一次源码，守着这两项。
var gitHardening = []string{"-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "http.followRedirects=false"}

// realGit 是真实的 git 调用，配置项只带 gitHardening。
func (r *run) realGit(ctx context.Context, bin, dir string, args []string, stdout io.Writer) (string, error) {
	home, _ := r.sourceTmpDir() // 只是给 git 当 HOME：建不出来也不碍事，runGit 会改用临时仓库目录
	return runGit(ctx, bin, dir, home, gitHardening, args, stdout)
}

// runGit 跑一条 git 命令：git [pre 里的配置] -C <dir> <args>。stdout 收命令的标准输出（nil = 不收），
// 标准错误的末尾带回来——只用来归类失败的原因，不进日志之外的地方。
//
// 不读宿主的 git 配置（系统级 / 用户级）、不提示输入（同 resolveActionRef）：宿主用户的全局配置里可能有凭据助手、
// 代理，或把地址改写成带凭据的写法（url.insteadOf）——公开仓库取源码不带任何凭据，这些一律不生效。
// 环境变量只给 PATH、HOME 与下面这几项 Git 设置：宿主环境里的 GIT_* 一个都不带。
func runGit(ctx context.Context, bin, dir, home string, pre, args []string, stdout io.Writer) (string, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if home == "" {
		home = dir
	}
	_ = os.MkdirAll(home, 0o755)
	full := append(append(append([]string{}, pre...), "-C", dir), args...)
	cmd := exec.CommandContext(ctx, bin, full...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "LC_ALL=C"}
	var tail tailBuffer
	cmd.Stdout, cmd.Stderr = stdout, &tail
	cmd.WaitDelay = 3 * time.Second // 进程退了还有子孙攥着管道时，别让 Wait 一直等
	// 这是 Runner 自己直接启动的子进程：登记在册，任务结束时清理残留进程才不会把它当成孤儿（见 isolation 的 reaper.go）
	if err := cmd.Start(); err != nil {
		return tail.String(), err
	}
	isolation.Started(cmd.Process.Pid)
	err := cmd.Wait()
	isolation.Finished(cmd.Process.Pid)
	return tail.String(), err
}

// tailBuffer 只留最后 gitStderrTail 个字节。
type tailBuffer struct {
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	if len(b.buf) > gitStderrTail {
		b.buf = append(b.buf[:0], b.buf[len(b.buf)-gitStderrTail:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string { return string(b.buf) }
