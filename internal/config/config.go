// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// Package config：Runner 配置——命令行参数 > 环境变量 OHPCD_RUNNER_* > 默认值。
//
// 票据 / 令牌这类敏感值只走文件或环境变量，不收命令行裸参数（argv 在 ps 里人人可见）。
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/secrets"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// ErrConfig 是配置错误（退出码 4）。
var ErrConfig = errors.New("配置错误")

func errf(format string, a ...any) error {
	return fmt.Errorf("%w：%s", ErrConfig, fmt.Sprintf(format, a...))
}

// 内置执行器承接的任务类型（payload.type）。
const (
	CIJob     = "ci.job"
	CIActions = "ci.actions" // Actions 作业的 run 步骤（PROTOCOL §3.13）
)

// ci.actions 作业日志的大小上限（整份日志文件的字节数，含 JSON 包装与 base64；PROTOCOL §3.14）：缺省值与合法范围。
// 控制面的 OHPCD_CONTROL_JOB_LOG_MAX_BYTES 限制的是上传的请求体字节数，两边应配成相同的值。
const (
	DefaultJobLogMaxBytes int64 = 16 << 20
	MinJobLogMaxBytes     int64 = 64 << 10
	MaxJobLogMaxBytes     int64 = 64 << 20
)

// Actions 作业被请求取消之后，收尾步骤（if: always() 等）的宽限期（PROTOCOL §3.4）：环境变量 OHPCD_RUNNER_CANCEL_GRACE_SECONDS
// 的缺省值与上限，单位秒。0 与不合法的值都按缺省值处理（不走配置错误——它只影响收尾步骤能跑多久）。
const (
	DefaultCancelGraceSeconds = 300
	MaxCancelGraceSeconds     = 3600
)

// 日志文件按大小轮转的缺省值与合法范围：单个文件 64 KiB..1 GiB（缺省 5 MiB），保留 1..100 个旧文件（缺省 3 个）。
const (
	DefaultLogMaxBytes int64 = 5 << 20
	MinLogMaxBytes     int64 = 64 << 10
	MaxLogMaxBytes     int64 = 1 << 30
	DefaultLogKeep           = 3
	MaxLogKeep               = 100
)

// 任务运行期间带任务的心跳间隔的上限（协议 1.1）：取消请求靠这种心跳带回（PROTOCOL §3.4），间隔越短发现得越快。
// 环境变量 OHPCD_RUNNER_TASK_HEARTBEAT_SECONDS 的缺省值与下限，单位秒。控制面在注册应答里给了更短的间隔就按控制面的来。
// 0 与不合法的值都按缺省值处理（它只影响取消被发现得有多快）。空闲工位的心跳间隔不受它影响。
const (
	DefaultTaskHeartbeatSeconds = 10
	MinTaskHeartbeatSeconds     = 1
	MaxTaskHeartbeatSeconds     = 300
)

// 认领节拍：空闲工位两次认领之间的间隔（OHPCD_RUNNER_POLL_MS）与认领长轮询的等待时长（OHPCD_RUNNER_CLAIM_WAIT_MS），
// 单位毫秒。长轮询打开时等待时长才是认领等待的上限，轮询间隔只在控制面不支持长轮询（或长轮询被关掉）时起作用；
// 等待时长必须明显短于认领请求的超时（普通超时 15 秒之上再加这么多）。
const (
	DefaultPollMS      = 2000
	DefaultClaimWaitMS = 10000
	MaxClaimWaitMS     = 60_000
)

// Limits 是每个任务的资源上限，值是 systemd 属性的原样写法（systemd-run -p）。
type Limits struct {
	MemoryMax string // MemoryMax：数字 + 可选单位 K/M/G/T
	CPUQuota  string // CPUQuota：百分比
	TasksMax  int    // TasksMax：进程数
}

var (
	systemdBytesRe   = regexp.MustCompile(`^\d+([KMGT])?$`)
	systemdPercentRe = regexp.MustCompile(`^\d+%$`)
)

// WithDefaults 补缺省值：Config 可能由调用方直接构造（不经 FromEnv），零值不能原样交给 systemd-run。
func (l Limits) WithDefaults() Limits {
	if l.MemoryMax == "" {
		l.MemoryMax = "2G"
	}
	if l.CPUQuota == "" {
		l.CPUQuota = "200%"
	}
	if l.TasksMax == 0 {
		l.TasksMax = 512
	}
	return l
}

// ValidateLimits 核对三项上限的写法（WithDefaults 之后调用）。Config.Validate 用它；github run 不经过
// Config.Validate（它没有控制面地址、主机名这些），也用它核对同一组参数。
func ValidateLimits(l Limits) error {
	if !systemdBytesRe.MatchString(l.MemoryMax) {
		return errf("memory-max 要写成数字加可选单位 K/M/G/T（如 2G），收到：%q", l.MemoryMax)
	}
	if !systemdPercentRe.MatchString(l.CPUQuota) {
		return errf("cpu-quota 要写成百分比（如 200%%），收到：%q", l.CPUQuota)
	}
	if l.TasksMax < 8 || l.TasksMax > 100_000 {
		return errf("tasks-max 必须在 8..100000，收到：%d", l.TasksMax)
	}
	return nil
}

// Executor 是宿主应用挂进来的外部任务处理程序：任务类型 → 一条 shell 命令行。
type Executor struct {
	Type    string
	Command string
}

// Config 是运行一个工位的全部配置：命令行参数与环境变量解析、校验之后的结果。
type Config struct {
	BaseURL  string
	Hostname string
	OS       string

	Capabilities  []string
	TaskTypes     []string // 会跑的任务类型（payload.type）；认领按它过滤
	MaxConcurrent int

	StateDir string // 身份文件 / 主机 id（权限敏感）
	WorkRoot string // 每个任务一个一次性目录

	PollInterval     time.Duration
	ClaimWait        time.Duration // 认领长轮询：没有任务时请控制面最多等这么久（PROTOCOL §3.2）；0 = 关闭，只按 PollInterval 轮询
	Isolation        string        // auto | strong | workspace | degraded
	Limits           Limits        // 每个任务的资源上限（Linux strong：没有 cgroup 上限就不算 strong）
	StepTimeout      time.Duration
	ExternalTimeout  time.Duration // 外部执行器的整体上限（agent 主循环可能很长）
	ArtifactMaxBytes int64
	LogLevel         string
	BasePath         string // 任务子进程的 PATH（宿主可以把自己的工具链路径传进来）
	TaskHome         string // 任务子进程的 HOME（宿主集成的执行器要操作用户真实环境时给）；空 = 一次性目录里的 .home

	// JobLogMaxBytes 是 ci.actions 作业日志的大小上限——整份日志文件的字节数，含 JSON 包装与 base64（PROTOCOL §3.14）；
	// 0 = 取缺省值。日志不会超过它，所以与控制面按请求体字节数定的上限配成相同的值即可
	JobLogMaxBytes int64

	// CancelGrace 是 ci.actions 的作业被请求取消之后，收尾步骤（if: always() 等）最长还能跑多久（PROTOCOL §3.4）：
	// 到期任务还没结束就强制停止、按失败上报。0 = 取缺省值（5 分钟），最长 1 小时
	CancelGrace time.Duration

	// TaskHeartbeat 是任务运行期间带任务的心跳间隔的上限（协议 1.1）：实际节拍是它与工位级心跳间隔、租约 TTL 的三分之一
	// 三者取小（PROTOCOL §3.4）。0 = 取缺省值（10 秒），最短 1 秒。空闲工位的心跳不受它影响。
	TaskHeartbeat time.Duration

	TicketFile   string            // 一次性票据文件：令牌失效 / 级别变化时读到就拿来重新注册，成功即删
	TicketEnv    string            // 环境变量里的票据（备用）
	Executors    map[string]string // 外部执行器：类型 → 命令行
	CABundlePath string            // 根证书 PEM（宿主没有可读系统根证书时）

	// SourceHosts 是直连取源码时、在缺省的允许名单之外另外允许访问的主机（PROTOCOL §3.23），给自建的托管平台用：
	// 每项写主机名，可以带端口（git.example.com / git.example.com:8443），逗号分隔；不收 IP 地址。取源码地址里的
	// 主机名与端口合起来必须与名单里的一项相同（不分大小写）。它只能追加——缺省的那几项写在任务层里，没有去掉它们的开关。
	SourceHosts []string

	// AllowInsecureHTTP 是对「控制面不在本机、仍然用明文 http」的明确放行：--allow-insecure-http 或环境变量
	// OHPCD_RUNNER_ALLOW_INSECURE_HTTP=1，两者都没有就是 false。不放行时这样的地址是配置错误（见 Validate）。
	// 本机（回环地址）上的 http 不出本机，不需要它。
	AllowInsecureHTTP bool

	// InsecureHTTP 由 Validate 填：这份配置的控制面地址是「非回环地址上的明文 http」，并且已经由 AllowInsecureHTTP 放行。
	// 启动时据此打一条警告日志（cmd/ohpcd-runner 的 assemble）；地址是 https、在本机上、或没有给地址时都是 false。
	InsecureHTTP bool

	Once bool // 领一个任务跑完就退出（测试 / 手工触发）

	// LogMaxBytes / LogKeep：--log-file 指定的日志文件按大小轮转——单个文件写到多大就换新文件、保留几个旧文件
	//（旧文件是 <文件名>.1、<文件名>.2 …，数字越大越旧）。0 = 取缺省值（5 MiB、3 个）。
	LogMaxBytes int64
	LogKeep     int

	// IdentityFD 是身份通道的描述符编号（--identity-fd / OHPCD_RUNNER_IDENTITY_FD）：非空表示用身份通道——
	// 工位令牌由工位应用经这条通道保管，Runner 不读写状态目录里的 worker.json。空 = 文件模式。
	IdentityFD string

	// NoSeal 是「作业步骤不装系统调用过滤」的开关：OHPCD_RUNNER_NO_SEAL=1，只认 1。没有它时，工作目录后端启动的
	// 每个作业步骤都经 `ohpcd-runner seal` 装上过滤（见 internal/seal）。
	NoSeal bool

	// Dumpable 是「Runner 进程保持可转储」的开关：OHPCD_RUNNER_DUMPABLE=1，只认 1。没有它时，run 子命令一启动就把 Runner
	// 自己的进程设成不可转储（见 internal/seal 的 Hide）——同一个用户的其他进程（包括作业进程）因此读不到 Runner 的内存。
	// 只用于排查 Runner 自身的问题。
	Dumpable bool
}

// 平台默认值（DefaultOS / DefaultCapabilities / DefaultHostnamePrefix / DefaultIsolation / DefaultBasePath）
// 由 defaults_ohos.go（-tags ohos）或 defaults_generic.go 按构建标签提供。

// EnvPrefix 是环境变量前缀：参数 xxx 对应的环境变量是 OHPCD_RUNNER_XXX，解析参数之前先读它作为缺省值。
const EnvPrefix = "OHPCD_RUNNER_"

func env(key, fallback string) string {
	if v, ok := os.LookupEnv(EnvPrefix + key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

// envSwitch：环境变量形式的放行开关——只有写成 1 才算打开（去首尾空白之后比较），没设、空、其余任何写法都是关着。
// true / yes / on 这类写法不算：这种开关放开的是本来被拒绝的明文传输，要的是明白无误的确认，写法只认一种。
func envSwitch(key string) bool {
	return strings.TrimSpace(os.Getenv(EnvPrefix+key)) == "1"
}

// FromEnv 读环境变量默认值；命令行参数由 main 合并后再 Validate。
func FromEnv() *Config {
	c := &Config{
		BaseURL:   env("URL", ""),
		Hostname:  env("HOSTNAME", ""),
		StateDir:  env("STATE_DIR", "/var/lib/ohpcd-runner"),
		WorkRoot:  env("WORK_ROOT", ""),
		Isolation: env("ISOLATION", "auto"),
		Limits: Limits{
			MemoryMax: env("MEMORY_MAX", "2G"),
			CPUQuota:  env("CPU_QUOTA", "200%"),
			TasksMax:  envInt("TASKS_MAX", 512),
		},
		Capabilities:  ParseList(env("CAPABILITIES", ""), DefaultCapabilities),
		TaskTypes:     ParseList(env("TASK_TYPES", ""), nil),
		MaxConcurrent: envInt("MAX_CONCURRENT", 1),
		LogLevel:      env("LOG_LEVEL", "info"),
		BasePath:      env("PATH", DefaultBasePath),
		TaskHome:      env("TASK_HOME", ""),
		TicketFile:    env("TICKET_FILE", ""),
		TicketEnv:     os.Getenv(EnvPrefix + "TICKET"),
		Executors:     map[string]string{},
		CABundlePath:  env("CA_BUNDLE", ""),
		SourceHosts:   ParseList(env("SOURCE_HOSTS", ""), nil),

		AllowInsecureHTTP: envSwitch("ALLOW_INSECURE_HTTP"),
		IdentityFD:        env("IDENTITY_FD", ""),
		NoSeal:            envSwitch("NO_SEAL"),
		Dumpable:          envSwitch("DUMPABLE"),
	}
	c.LogMaxBytes = int64(envInt("LOG_MAX_BYTES", int(DefaultLogMaxBytes)))
	c.LogKeep = envInt("LOG_KEEP", DefaultLogKeep)
	c.StepTimeout = envSeconds("STEP_TIMEOUT", 900*time.Second)
	c.ExternalTimeout = envSeconds("EXTERNAL_TIMEOUT", 24*time.Hour)
	c.ArtifactMaxBytes = int64(envInt("ARTIFACT_MAX_BYTES", 64<<20))
	c.JobLogMaxBytes = int64(envInt("JOB_LOG_MAX_BYTES", int(DefaultJobLogMaxBytes)))
	c.CancelGrace = time.Duration(envInt("CANCEL_GRACE_SECONDS", DefaultCancelGraceSeconds)) * time.Second
	c.TaskHeartbeat = time.Duration(envInt("TASK_HEARTBEAT_SECONDS", DefaultTaskHeartbeatSeconds)) * time.Second
	c.PollInterval = time.Duration(envInt("POLL_MS", DefaultPollMS)) * time.Millisecond
	c.ClaimWait = time.Duration(envInt("CLAIM_WAIT_MS", DefaultClaimWaitMS)) * time.Millisecond
	for _, item := range ParseList(env("EXECUTOR", ""), nil) {
		if ex, err := ParseExecutor(item); err == nil {
			c.Executors[ex.Type] = ex.Command
		}
	}
	// WorkRoot 不在这里取缺省：它的缺省值跟着 StateDir 走，而 StateDir 可能随后被命令行改掉
	//（曾经在这里算死成 /var/lib/ohpcd-runner/work，--state-dir 指到别处时仍去建 /var → 沙箱里 permission denied）
	return c
}

func envInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(EnvPrefix + key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func envSeconds(key string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(EnvPrefix + key))
	if v == "" {
		return fallback
	}
	if d, err := time.ParseDuration(v); err == nil {
		return d
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return time.Duration(n) * time.Second
}

// ParseList 解析逗号分隔的列表：去空白、去重、保序；空串回落到 fallback。
func ParseList(raw string, fallback []string) []string {
	if strings.TrimSpace(raw) == "" {
		return append([]string(nil), fallback...)
	}
	out := []string{}
	for _, item := range strings.Split(raw, ",") {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		if len(s) > 256 {
			s = s[:256]
		}
		dup := false
		for _, x := range out {
			if x == s {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, s)
		}
	}
	return out
}

var executorTypeRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)

// MaxSourceHosts 是直连取源码的允许名单最多能追加几项。
const MaxSourceHosts = 64

var (
	// sourceHostLabelRe：主机名的一段——字母数字，中间可以有连字符（不分大小写）；所以通配符、空白、下划线都收不进来
	sourceHostLabelRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
)

// ParseSourceHost 解析直连取源码的允许名单里追加的一项：主机名，后面可以跟端口（git.example.com / git.example.com:8443），
// 返回小写之后的写法。不合格返回 false——只收主机名：名单按主机名比对，工位不向 IP 字面量取源码，IP 地址写进来也不会放行，
// 所以直接算配置错误。另外不支持通配符，也不收协议、路径、用户名口令；这些写进了名单也不会按主机名去比，只会让人以为放行了。
func ParseSourceHost(item string) (string, bool) {
	item = strings.TrimSpace(item)
	if item == "" || len(item) > 300 {
		return "", false
	}
	host := item
	if i := strings.LastIndexByte(item, ':'); i >= 0 {
		port := item[i+1:]
		n, err := strconv.Atoi(port)
		// 端口只认 1..65535 的十进制写法（不带前导零、不带加号）
		if err != nil || strconv.Itoa(n) != port || n < 1 || n > 65535 {
			return "", false
		}
		host = item[:i]
	}
	if host == "" || len(host) > 253 || net.ParseIP(host) != nil {
		return "", false
	}
	for _, label := range strings.Split(host, ".") {
		if !sourceHostLabelRe.MatchString(label) {
			return "", false
		}
	}
	return strings.ToLower(item), true
}

// ParseExecutor 解析 `类型=命令行`。
func ParseExecutor(item string) (Executor, error) {
	i := strings.IndexByte(item, '=')
	if i <= 0 || i == len(item)-1 {
		return Executor{}, errf("--executor 要写成 类型=命令行，收到：%q", item)
	}
	typ, cmd := strings.TrimSpace(item[:i]), strings.TrimSpace(item[i+1:])
	if !executorTypeRe.MatchString(typ) {
		return Executor{}, errf("--executor 的任务类型非法：%q", typ)
	}
	if len(cmd) > 4096 {
		return Executor{}, errf("--executor %s 的命令行过长", typ)
	}
	return Executor{Type: typ, Command: cmd}, nil
}

// TaskTypeList 返回这个工位能跑的任务类型：内置 ci.job / ci.actions + 外部执行器的类型（顺序不定）。
func (c *Config) TaskTypeList() []string {
	out := []string{CIJob, CIActions}
	for t := range c.Executors {
		out = append(out, t)
	}
	return ParseList(strings.Join(out, ","), nil)
}

// RegisteredTaskTypes 返回实际登记 / 认领的任务类型：指定了 --task-types 就只保留其中列出的。
// 排序后输出——登记指纹与控制面那边的数组都要稳定，不能随 map 的遍历顺序变。
func (c *Config) RegisteredTaskTypes() []string {
	all := c.TaskTypeList()
	if len(c.TaskTypes) == 0 {
		sort.Strings(all)
		return all
	}
	allow := map[string]bool{}
	for _, t := range c.TaskTypes {
		allow[t] = true
	}
	out := []string{}
	for _, t := range all {
		if allow[t] {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// Validate 校验并规范化；needsURL 为真时控制面地址必填。
func (c *Config) Validate(needsURL bool) error {
	if needsURL && c.BaseURL == "" {
		return errf("控制面地址必填：--url 或 OHPCD_RUNNER_URL")
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	c.InsecureHTTP = false
	if c.BaseURL != "" {
		// 报错只说哪一部分不对，不回显地址（地址里可能写着用户名与口令）
		if problem := protocol.URLProblem(c.BaseURL); problem != "" {
			return errf("控制面地址不合法：%s", problem)
		}
		// URLProblem 查的是去掉首尾空白之后的地址，这里按同一个写法解析，下面的规则才不会因为地址前后多了空白而落空
		u, _ := url.Parse(strings.TrimSpace(c.BaseURL))
		if u.User != nil {
			// 地址里带着用户名或口令（https://用户:口令@主机）：它会原样留在进程参数、环境变量和各项输出里，发请求时
			// 标准库还会把它当作基本认证发给控制面。控制面的登记用票据、之后用工位令牌，不认这种写法。
			return errf("控制面地址里不能带用户名与口令；地址只写 http(s)://主机[:端口]")
		}
		// 控制面不在本机时必须用 https：注册票据与工位令牌都是发给控制面的，明文 http 等于把它们交给路上看得到
		// 流量的人（安全复查 R5-07）。本机（回环地址）上的 http 不出本机，照旧可以。确有需要时用
		// --allow-insecure-http 或 OHPCD_RUNNER_ALLOW_INSECURE_HTTP=1 明确放行，启动时打一条警告。
		if u.Scheme == "http" && !loopbackHost(u.Hostname()) {
			if !c.AllowInsecureHTTP {
				return errf("控制面地址不在本机，必须用 https；只在隔离的网络里确有必要时，用 --allow-insecure-http 或 %sALLOW_INSECURE_HTTP=1 明确放行", EnvPrefix)
			}
			c.InsecureHTTP = true
		}
	}
	if c.Hostname == "" || c.Hostname == "localhost" {
		id, err := secrets.StableHostID(c.StateDir)
		if err != nil {
			return errf("主机名缺省值生成失败：%v", err)
		}
		c.Hostname = DefaultHostnamePrefix + "-" + id
	}
	if len([]rune(c.Hostname)) > 253 {
		return errf("hostname 过长（上限 253）")
	}
	if c.OS == "" {
		c.OS = DefaultOS
	}
	switch c.OS {
	case "linux", "windows", "macos", "harmonyos", "arm", "container", "browser":
	default:
		return errf("os 必须是 linux/windows/macos/harmonyos/arm/container/browser 之一，收到：%q", c.OS)
	}
	if len(c.Capabilities) == 0 {
		return errf("capabilities 不能为空")
	}
	for _, s := range c.Capabilities {
		if len(s) > 64 {
			return errf("capability 过长：%q", s)
		}
	}
	for _, t := range c.TaskTypeList() {
		if !executorTypeRe.MatchString(t) {
			return errf("task type 非法：%q", t)
		}
	}
	for _, t := range c.TaskTypes {
		if t != CIJob && t != CIActions && c.Executors[t] == "" {
			return errf("--task-types 里的 %s 没有对应的 --executor（内置执行器只有 %s、%s）", t, CIJob, CIActions)
		}
	}
	if len(c.RegisteredTaskTypes()) == 0 {
		return errf("--task-types 把所有任务类型都滤掉了，工位无事可做")
	}
	if len(c.SourceHosts) > MaxSourceHosts {
		return errf("--source-hosts 最多 %d 项，收到 %d 项", MaxSourceHosts, len(c.SourceHosts))
	}
	for i, h := range c.SourceHosts {
		norm, ok := ParseSourceHost(h)
		if !ok {
			return errf("--source-hosts 里的 %q 要写成主机名，可以带端口（如 git.example.com 或 git.example.com:8443）；不收 IP 地址，也不支持通配符", h)
		}
		c.SourceHosts[i] = norm
	}
	if c.MaxConcurrent < 1 || c.MaxConcurrent > 64 {
		return errf("max-concurrent 必须在 1..64，收到：%d", c.MaxConcurrent)
	}
	if c.StateDir == "" {
		return errf("state-dir 不能为空")
	}
	if c.WorkRoot == "" {
		c.WorkRoot = c.StateDir + "/work"
	}
	if c.PollInterval < 200*time.Millisecond || c.PollInterval > time.Hour {
		return errf("poll-interval 必须在 200ms..1h，收到：%s", c.PollInterval)
	}
	if c.ClaimWait < 0 || c.ClaimWait > MaxClaimWaitMS*time.Millisecond {
		return errf("claim-wait 必须在 0..60s（0 = 关闭长轮询），收到：%s", c.ClaimWait)
	}
	switch c.Isolation {
	case "auto", "strong", "workspace", "degraded":
	default:
		return errf("isolation 只能是 auto/strong/workspace/degraded，收到：%q", c.Isolation)
	}
	c.Limits = c.Limits.WithDefaults()
	if err := ValidateLimits(c.Limits); err != nil {
		return err
	}
	if c.StepTimeout < time.Second || c.StepTimeout > 24*time.Hour {
		return errf("step-timeout 必须在 1s..24h，收到：%s", c.StepTimeout)
	}
	if c.ExternalTimeout < time.Second {
		return errf("external-timeout 至少 1s，收到：%s", c.ExternalTimeout)
	}
	if c.ArtifactMaxBytes < 1024 || c.ArtifactMaxBytes > 1<<30 {
		return errf("artifact-max-bytes 必须在 1KiB..1GiB，收到：%d", c.ArtifactMaxBytes)
	}
	if c.JobLogMaxBytes <= 0 {
		c.JobLogMaxBytes = DefaultJobLogMaxBytes
	}
	if c.JobLogMaxBytes < MinJobLogMaxBytes || c.JobLogMaxBytes > MaxJobLogMaxBytes {
		return errf("job-log-max-bytes 必须在 64KiB..64MiB，收到：%d", c.JobLogMaxBytes)
	}
	if c.CancelGrace <= 0 || c.CancelGrace > time.Duration(MaxCancelGraceSeconds)*time.Second {
		c.CancelGrace = time.Duration(DefaultCancelGraceSeconds) * time.Second
	}
	if c.TaskHeartbeat < time.Duration(MinTaskHeartbeatSeconds)*time.Second || c.TaskHeartbeat > time.Duration(MaxTaskHeartbeatSeconds)*time.Second {
		c.TaskHeartbeat = time.Duration(DefaultTaskHeartbeatSeconds) * time.Second
	}
	if _, ok := logx.ParseLevel(c.LogLevel); !ok {
		return errf("log-level 只能是 debug/info/warn/error，收到：%q", c.LogLevel)
	}
	if c.BasePath == "" {
		c.BasePath = DefaultBasePath
	}
	if c.LogMaxBytes <= 0 {
		c.LogMaxBytes = DefaultLogMaxBytes
	}
	if c.LogMaxBytes < MinLogMaxBytes || c.LogMaxBytes > MaxLogMaxBytes {
		return errf("log-max-bytes 必须在 64KiB..1GiB，收到：%d", c.LogMaxBytes)
	}
	if c.LogKeep <= 0 {
		c.LogKeep = DefaultLogKeep
	}
	if c.LogKeep < 1 || c.LogKeep > MaxLogKeep {
		return errf("log-keep 必须在 1..%d，收到：%d", MaxLogKeep, c.LogKeep)
	}
	if c.IdentityFD != "" {
		n, err := strconv.Atoi(c.IdentityFD)
		if err != nil || n < 3 {
			return errf("identity-fd 应是 3 或更大的描述符编号（0、1、2 是标准输入输出），收到：%q", c.IdentityFD)
		}
	}
	return nil
}

// loopbackHost：控制面的主机是不是本机——127.0.0.0/8、::1、localhost（不分大小写）。按地址的字面判断，不查域名：
// 写成别的主机名（哪怕它解析到本机）、0.0.0.0、带区域编号的地址，都按「不在本机」处理，要用 https。
func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
