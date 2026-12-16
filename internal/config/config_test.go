// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func base() *Config {
	return &Config{
		BaseURL: "https://control:8091", Hostname: "h1", OS: "linux", Capabilities: []string{"linux"},
		MaxConcurrent: 1, StateDir: "/var/lib/ohpcd-runner", WorkRoot: "", PollInterval: 5 * time.Second,
		Isolation: "auto", StepTimeout: 900 * time.Second, ExternalTimeout: time.Hour, ArtifactMaxBytes: 1 << 20,
		LogLevel: "info", BasePath: "/usr/bin:/bin", Executors: map[string]string{},
	}
}

func TestParseList(t *testing.T) {
	got := ParseList(" a, b ,a,,c ", []string{"fallback"})
	if !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Errorf("ParseList = %v", got)
	}
	if got := ParseList("  ", []string{"x"}); !reflect.DeepEqual(got, []string{"x"}) {
		t.Errorf("空串应回落到 fallback：%v", got)
	}
	if got := ParseList("", nil); len(got) != 0 {
		t.Errorf("空串无 fallback 应为空：%v", got)
	}
}

func TestParseExecutor(t *testing.T) {
	ex, err := ParseExecutor("agent.run=python3 /opt/agent/main.py --port 1")
	if err != nil || ex.Type != "agent.run" || !strings.HasPrefix(ex.Command, "python3") {
		t.Fatalf("ParseExecutor = %+v %v", ex, err)
	}
	for _, bad := range []string{"", "nocommand", "=cmd", "1bad=cmd", "ok", "x="} {
		if _, err := ParseExecutor(bad); !errors.Is(err, ErrConfig) {
			t.Errorf("%q 应当是配置错误：%v", bad, err)
		}
	}
}

func TestRegisteredTaskTypesSortedAndFiltered(t *testing.T) {
	c := base()
	c.Executors = map[string]string{"z.type": "x", "a.type": "y"}
	// 缺省登记两个内置类型（ci.job / ci.actions）+ 全部外部执行器的类型，排序输出
	if got := c.RegisteredTaskTypes(); !reflect.DeepEqual(got, []string{"a.type", CIActions, CIJob, "z.type"}) {
		t.Errorf("应排序输出：%v", got)
	}
	c.TaskTypes = []string{"z.type", CIJob}
	if got := c.RegisteredTaskTypes(); !reflect.DeepEqual(got, []string{CIJob, "z.type"}) {
		t.Errorf("--task-types 应收窄：%v", got)
	}
	c.TaskTypes = []string{"z.type", CIActions}
	if got := c.RegisteredTaskTypes(); !reflect.DeepEqual(got, []string{CIActions, "z.type"}) {
		t.Errorf("--task-types 只留 ci.actions + 外部类型：%v", got)
	}
	c.TaskTypes = []string{"z.type"}
	if got := c.RegisteredTaskTypes(); !reflect.DeepEqual(got, []string{"z.type"}) {
		t.Errorf("只登记外部类型时不应混入 ci.job：%v", got)
	}
	// 多次调用结果稳定（登记指纹依赖它）
	first := c.RegisteredTaskTypes()
	for i := 0; i < 20; i++ {
		if !reflect.DeepEqual(first, c.RegisteredTaskTypes()) {
			t.Fatal("RegisteredTaskTypes 不稳定")
		}
	}
}

func TestValidateRejects(t *testing.T) {
	cases := map[string]func(*Config){
		"缺地址":            func(c *Config) { c.BaseURL = "" },
		"地址协议":           func(c *Config) { c.BaseURL = "ftp://x" },
		"地址无主机":          func(c *Config) { c.BaseURL = "http://" },
		"os":             func(c *Config) { c.OS = "sunos" },
		"能力为空":           func(c *Config) { c.Capabilities = nil },
		"并发":             func(c *Config) { c.MaxConcurrent = 0 },
		"状态目录":           func(c *Config) { c.StateDir = "" },
		"轮询":             func(c *Config) { c.PollInterval = time.Millisecond },
		"隔离":             func(c *Config) { c.Isolation = "strong!" },
		"步超时":            func(c *Config) { c.StepTimeout = time.Millisecond },
		"外部超时":           func(c *Config) { c.ExternalTimeout = 0 },
		"产物上限":           func(c *Config) { c.ArtifactMaxBytes = 10 },
		"作业日志上限太小":       func(c *Config) { c.JobLogMaxBytes = 1024 },
		"作业日志上限太大":       func(c *Config) { c.JobLogMaxBytes = 128 << 20 },
		"日志级别":           func(c *Config) { c.LogLevel = "verbose" },
		"任务类型无执行器":       func(c *Config) { c.TaskTypes = []string{"agent.run"} },
		"task-types 全滤掉": func(c *Config) { c.TaskTypes = []string{"nope"}; c.Executors = map[string]string{} },
	}
	for name, mutate := range cases {
		c := base()
		mutate(c)
		if err := c.Validate(true); !errors.Is(err, ErrConfig) {
			t.Errorf("%s：应当是配置错误，实际 %v", name, err)
		}
	}
	c := base()
	if err := c.Validate(true); err != nil {
		t.Fatalf("合法配置不应报错：%v", err)
	}
	if c.WorkRoot == "" {
		t.Error("Validate 应补上 WorkRoot 缺省值")
	}
}

func TestValidateWithoutURL(t *testing.T) {
	c := base()
	c.BaseURL = ""
	if err := c.Validate(false); err != nil {
		t.Fatalf("status 类命令不要求地址：%v", err)
	}
}

// 作业日志文件的大小上限（PROTOCOL §3.14）：缺省 16 MiB，环境变量 OHPCD_RUNNER_JOB_LOG_MAX_BYTES 可改，合法范围 64 KiB–64 MiB。
// 直接构造的配置（不经 FromEnv）留 0 也按缺省值处理。
func TestJobLogMaxBytes(t *testing.T) {
	t.Setenv(EnvPrefix+"JOB_LOG_MAX_BYTES", "")
	os.Unsetenv(EnvPrefix + "JOB_LOG_MAX_BYTES")
	if c := FromEnv(); c.JobLogMaxBytes != DefaultJobLogMaxBytes || DefaultJobLogMaxBytes != 16<<20 {
		t.Errorf("缺省应是 16 MiB，实际 %d", c.JobLogMaxBytes)
	}
	t.Setenv(EnvPrefix+"JOB_LOG_MAX_BYTES", "1048576")
	if c := FromEnv(); c.JobLogMaxBytes != 1<<20 {
		t.Errorf("环境变量没有生效：%d", c.JobLogMaxBytes)
	}
	for _, n := range []int64{0, MinJobLogMaxBytes, MaxJobLogMaxBytes} {
		c := base()
		c.JobLogMaxBytes = n
		if err := c.Validate(true); err != nil {
			t.Errorf("上限 %d 应合法：%v", n, err)
		}
		want := n
		if want == 0 {
			want = DefaultJobLogMaxBytes
		}
		if c.JobLogMaxBytes != want {
			t.Errorf("Validate 之后上限应为 %d，实际 %d", want, c.JobLogMaxBytes)
		}
	}
	if MinJobLogMaxBytes != 64<<10 || MaxJobLogMaxBytes != 64<<20 {
		t.Errorf("合法范围应是 64 KiB–64 MiB：%d–%d", MinJobLogMaxBytes, MaxJobLogMaxBytes)
	}
}

// Actions 作业被请求取消之后收尾步骤的宽限期（PROTOCOL §3.4）：环境变量 OHPCD_RUNNER_CANCEL_GRACE_SECONDS，单位秒，
// 缺省 300，最长 3600；0 与不合法的值都按缺省值处理（不是配置错误）。直接构造的配置（不经 FromEnv）留 0 也按缺省值处理。
func TestCancelGrace(t *testing.T) {
	t.Setenv(EnvPrefix+"CANCEL_GRACE_SECONDS", "")
	os.Unsetenv(EnvPrefix + "CANCEL_GRACE_SECONDS")
	if c := FromEnv(); c.CancelGrace != 5*time.Minute || DefaultCancelGraceSeconds != 300 || MaxCancelGraceSeconds != 3600 {
		t.Errorf("缺省应是 300 秒，实际 %v", c.CancelGrace)
	}
	cases := map[string]time.Duration{
		"30": 30 * time.Second, "3600": time.Hour,
		"0": 5 * time.Minute, "-5": 5 * time.Minute, "abc": 5 * time.Minute, "3601": 5 * time.Minute, "1.5": 5 * time.Minute,
	}
	for value, want := range cases {
		t.Setenv(EnvPrefix+"CANCEL_GRACE_SECONDS", value)
		c := base()
		c.CancelGrace = FromEnv().CancelGrace
		if err := c.Validate(true); err != nil {
			t.Errorf("OHPCD_RUNNER_CANCEL_GRACE_SECONDS=%q 应合法：%v", value, err)
		}
		if c.CancelGrace != want {
			t.Errorf("OHPCD_RUNNER_CANCEL_GRACE_SECONDS=%q：Validate 之后应是 %s，实际 %s", value, want, c.CancelGrace)
		}
	}
	t.Setenv(EnvPrefix+"CANCEL_GRACE_SECONDS", "")
	c := base() // 没有经过 FromEnv：留 0 也取缺省值
	if err := c.Validate(true); err != nil || c.CancelGrace != 5*time.Minute {
		t.Errorf("宽限期留 0 应取缺省值：%v %v", c.CancelGrace, err)
	}
}

// 任务运行期间带任务的心跳间隔（协议 1.1）：环境变量 OHPCD_RUNNER_TASK_HEARTBEAT_SECONDS，单位秒，
// 缺省 10，范围 1–300；0 与不合法的值都按缺省值处理（不是配置错误）。直接构造的配置（不经 FromEnv）留 0 也按缺省值处理。
// 空闲心跳的间隔不变，仍是控制面在注册 / 续期应答里给的 heartbeat_interval_sec。
func TestTaskHeartbeatSeconds(t *testing.T) {
	t.Setenv(EnvPrefix+"TASK_HEARTBEAT_SECONDS", "")
	os.Unsetenv(EnvPrefix + "TASK_HEARTBEAT_SECONDS")
	c := FromEnv()
	if c.TaskHeartbeat != 10*time.Second || DefaultTaskHeartbeatSeconds != 10 || MinTaskHeartbeatSeconds != 1 || MaxTaskHeartbeatSeconds != 300 {
		t.Errorf("缺省应是 10 秒，实际 %v", c.TaskHeartbeat)
	}
	// 空闲心跳的间隔不来自配置：控制面在注册 / 续期应答里给（heartbeat_interval_sec），这里没有对应的键
	cases := map[string]time.Duration{
		"5": 5 * time.Second, "1": time.Second, "300": 300 * time.Second,
		"0": 10 * time.Second, "-5": 10 * time.Second, "abc": 10 * time.Second, "301": 10 * time.Second, "2.5": 10 * time.Second,
	}
	for value, want := range cases {
		t.Setenv(EnvPrefix+"TASK_HEARTBEAT_SECONDS", value)
		c := base()
		c.TaskHeartbeat = FromEnv().TaskHeartbeat
		if err := c.Validate(true); err != nil {
			t.Errorf("OHPCD_RUNNER_TASK_HEARTBEAT_SECONDS=%q 应合法：%v", value, err)
		}
		if c.TaskHeartbeat != want {
			t.Errorf("OHPCD_RUNNER_TASK_HEARTBEAT_SECONDS=%q：Validate 之后应是 %s，实际 %s", value, want, c.TaskHeartbeat)
		}
	}
	t.Setenv(EnvPrefix+"TASK_HEARTBEAT_SECONDS", "")
	c = base() // 没有经过 FromEnv：留 0 也取缺省值
	if err := c.Validate(true); err != nil || c.TaskHeartbeat != 10*time.Second {
		t.Errorf("留 0 应取缺省值：%v %v", c.TaskHeartbeat, err)
	}
}

func TestDefaultHostnameUsesStableID(t *testing.T) {
	c := base()
	c.Hostname = "localhost"
	c.StateDir = t.TempDir()
	if err := c.Validate(false); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c.Hostname, DefaultHostnamePrefix+"-") || len(c.Hostname) != len(DefaultHostnamePrefix)+1+12 {
		t.Errorf("缺省主机名应为 <前缀>-<12 位 hex>：%q", c.Hostname)
	}
	c2 := base()
	c2.Hostname = ""
	c2.StateDir = c.StateDir
	_ = c2.Validate(false)
	if c2.Hostname != c.Hostname {
		t.Errorf("同一状态目录应得到同一主机名：%q vs %q", c2.Hostname, c.Hostname)
	}
}

func TestFromEnv(t *testing.T) {
	for _, k := range []string{"URL", "HOSTNAME", "STATE_DIR", "MAX_CONCURRENT", "POLL_MS", "EXECUTOR", "TASK_TYPES", "STEP_TIMEOUT"} {
		t.Setenv(EnvPrefix+k, "")
		os.Unsetenv(EnvPrefix + k)
	}
	t.Setenv(EnvPrefix+"URL", "https://env-control:1/")
	t.Setenv(EnvPrefix+"STATE_DIR", filepath.Join(t.TempDir(), "st"))
	t.Setenv(EnvPrefix+"MAX_CONCURRENT", "3")
	t.Setenv(EnvPrefix+"POLL_MS", "250")
	t.Setenv(EnvPrefix+"EXECUTOR", "agent.run=python3 a.py, build.x=make")
	t.Setenv(EnvPrefix+"TASK_TYPES", "agent.run, ci.job")
	t.Setenv(EnvPrefix+"STEP_TIMEOUT", "30s")
	c := FromEnv()
	if c.BaseURL != "https://env-control:1/" || c.MaxConcurrent != 3 || c.PollInterval != 250*time.Millisecond || c.StepTimeout != 30*time.Second {
		t.Errorf("环境变量没有生效：%+v", c)
	}
	if c.Executors["agent.run"] != "python3 a.py" || c.Executors["build.x"] != "make" {
		t.Errorf("EXECUTOR 解析不对：%v", c.Executors)
	}
	if !reflect.DeepEqual(c.TaskTypes, []string{"agent.run", CIJob}) {
		t.Errorf("TASK_TYPES 不对：%v", c.TaskTypes)
	}
	if c.WorkRoot != "" {
		t.Errorf("WorkRoot 的缺省值要等命令行合并后（Validate）再按 StateDir 推导：%q", c.WorkRoot)
	}
	if err := c.Validate(true); err != nil {
		t.Errorf("合法配置不应报错：%v", err)
	}
	if c.WorkRoot != filepath.Join(c.StateDir, "work") && c.WorkRoot != c.StateDir+"/work" {
		t.Errorf("Validate 后 WorkRoot 缺省应在状态目录下：%q", c.WorkRoot)
	}
	// 命令行只改 StateDir：WorkRoot 缺省必须跟着走（不能是 /var/lib/ohpcd-runner/work）
	c2 := FromEnv()
	c2.StateDir = filepath.Join(t.TempDir(), "elsewhere")
	_ = c2.Validate(false)
	if !strings.HasPrefix(c2.WorkRoot, c2.StateDir) {
		t.Errorf("--state-dir 改了，WorkRoot 缺省也应跟着变：%q vs %q", c2.WorkRoot, c2.StateDir)
	}
}

// 认领节拍的缺省值：轮询间隔 2 秒、长轮询等待 10 秒；都能用环境变量改，等待时长 0 = 关闭长轮询。
func TestClaimCadenceDefaults(t *testing.T) {
	for _, k := range []string{"POLL_MS", "CLAIM_WAIT_MS"} {
		os.Unsetenv(EnvPrefix + k)
	}
	c := FromEnv()
	if c.PollInterval != 2*time.Second || c.ClaimWait != 10*time.Second {
		t.Fatalf("认领节拍缺省值不对：poll=%s wait=%s", c.PollInterval, c.ClaimWait)
	}
	t.Setenv(EnvPrefix+"CLAIM_WAIT_MS", "0")
	t.Setenv(EnvPrefix+"POLL_MS", "500")
	if c := FromEnv(); c.ClaimWait != 0 || c.PollInterval != 500*time.Millisecond {
		t.Errorf("环境变量没有生效：poll=%s wait=%s", c.PollInterval, c.ClaimWait)
	}
	c.StateDir = filepath.Join(t.TempDir(), "st")
	if err := c.Validate(false); err != nil {
		t.Errorf("长轮询关闭是合法配置：%v", err)
	}
	t.Setenv(EnvPrefix+"CLAIM_WAIT_MS", strconv.Itoa(MaxClaimWaitMS+1))
	bad := FromEnv()
	bad.StateDir = filepath.Join(t.TempDir(), "st")
	if err := bad.Validate(false); err == nil || !strings.Contains(err.Error(), "claim-wait") {
		t.Errorf("等待时长超上限应报配置错误：%v", err)
	}
}

// 控制面地址的协议规则（安全复查 R5-07）：本机（回环地址）上的 http 与 https 都可以；不在本机的控制面必须用 https——
// 注册票据与工位令牌都是发给它的，明文传输等于把它们交给路上看得到流量的人。明文 http 只有在明确放行
// （AllowInsecureHTTP：--allow-insecure-http 或 OHPCD_RUNNER_ALLOW_INSECURE_HTTP=1）时才通过，这时 Validate 记下
// InsecureHTTP（启动时据此打警告）。放行开关对 https 与本机地址没有影响。
func TestControlURLScheme(t *testing.T) {
	cases := []struct {
		name  string
		url   string
		allow bool
		bad   bool // 应当是配置错误
		plain bool // Validate 之后 InsecureHTTP 的值
	}{
		{name: "回环 http", url: "http://127.0.0.1:8091"},
		{name: "回环 http 的另一个地址（127.0.0.0/8）", url: "http://127.8.8.8:8091/"},
		{name: "IPv6 回环 http", url: "http://[::1]:8091"},
		{name: "localhost http", url: "http://localhost:8091"},
		{name: "localhost 不分大小写", url: "http://LOCALHOST:8091"},
		{name: "回环 https", url: "https://127.0.0.1:8443"},
		{name: "局域网 http 被拒", url: "http://10.20.30.40:3100", bad: true},
		{name: "主机名的 http 被拒", url: "http://control:8091", bad: true},
		{name: "局域网 http + 放行", url: "http://10.20.30.40:3100", allow: true, plain: true},
		{name: "局域网 https", url: "https://10.20.30.40:3100"},
		{name: "局域网 https，放行开关不影响", url: "https://control.example", allow: true},
		{name: "0.0.0.0 不算本机", url: "http://0.0.0.0:8091", bad: true},
		{name: "IPv4 映射的 IPv6 回环算本机", url: "http://[::ffff:127.0.0.1]:8091"},
		{name: "非法 URL：协议", url: "ftp://x", bad: true},
		{name: "非法 URL：没有主机", url: "http://", bad: true},
		{name: "非法 URL：带控制字符", url: "http://a" + string(rune(10)) + "b", bad: true}, // 地址里带换行符
		{name: "非法 URL：带了放行开关也不行", url: "ftp://x", allow: true, bad: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := base()
			cfg.BaseURL, cfg.AllowInsecureHTTP = c.url, c.allow
			err := cfg.Validate(true)
			if c.bad {
				if !errors.Is(err, ErrConfig) {
					t.Fatalf("应当是配置错误，实际 %v", err)
				}
				if cfg.InsecureHTTP {
					t.Errorf("被拒的配置不该记成「已放行的明文 http」")
				}
				return
			}
			if err != nil {
				t.Fatalf("合法配置不应报错：%v", err)
			}
			if cfg.InsecureHTTP != c.plain {
				t.Errorf("InsecureHTTP = %v（要 %v）", cfg.InsecureHTTP, c.plain)
			}
		})
	}
	// 被拒时的报错要说清楚怎么办，并且不回显地址
	cfg := base()
	cfg.BaseURL = "http://control.internal:3100"
	err := cfg.Validate(true)
	if !errors.Is(err, ErrConfig) || !strings.Contains(err.Error(), "https") || !strings.Contains(err.Error(), "--allow-insecure-http") {
		t.Errorf("局域网 http 的报错不对：%v", err)
	}
	if strings.Contains(err.Error(), "control.internal") {
		t.Errorf("报错不该回显控制面地址：%v", err)
	}
	// Validate 可以重复调用：先放过、再关掉放行开关，InsecureHTTP 要跟着变回 false
	cfg.AllowInsecureHTTP = true
	if err := cfg.Validate(true); err != nil || !cfg.InsecureHTTP {
		t.Fatalf("放行之后应当通过并记下警告：%v %v", cfg.InsecureHTTP, err)
	}
	cfg.AllowInsecureHTTP = false
	if err := cfg.Validate(true); err == nil {
		t.Fatalf("关掉放行之后应当又是配置错误")
	}
	cfg.BaseURL = "https://control.internal:3100"
	if err := cfg.Validate(true); err != nil || cfg.InsecureHTTP {
		t.Errorf("换成 https 之后不该再有警告：%v %v", cfg.InsecureHTTP, err)
	}
	// 没给地址（status / self-check）时不查协议，也不留警告
	cfg = base()
	cfg.BaseURL, cfg.AllowInsecureHTTP = "", true
	if err := cfg.Validate(false); err != nil || cfg.InsecureHTTP {
		t.Errorf("没有地址时不该报错，也不该有警告：%v %v", cfg.InsecureHTTP, err)
	}
}

// 控制面地址里不能带用户名与口令（安全审计 R-06）：带着就是配置错误，status / self-check（不要求填地址）带了同样拒绝；
// 放行明文 http 的开关管不到它，地址前后多几个空白也绕不过去。报错里说清楚地址该怎么写，不回显地址。
func TestControlURLRejectsUserInfo(t *testing.T) {
	const (
		user = "placeholder-user"
		pass = "placeholder-password"
	)
	cases := []struct {
		name string
		url  string
		bad  bool // 应当是配置错误
	}{
		{name: "带用户名与口令", url: "https://" + user + ":" + pass + "@control.example.com", bad: true},
		{name: "本机地址", url: "http://" + user + ":" + pass + "@127.0.0.1:8091", bad: true},
		{name: "只有用户名", url: "https://" + user + "@control.example.com", bad: true},
		{name: "地址前面有空白", url: "  https://" + user + ":" + pass + "@control.example.com", bad: true},
		{name: "带路径", url: "https://" + user + ":" + pass + "@control.example.com/api/v1", bad: true},
		{name: "查询串里的等号与冒号不算", url: "https://control.example.com/?a=b:c"},
		{name: "路径里的 @ 不算", url: "https://control.example.com/u@example"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := base()
			cfg.BaseURL, cfg.AllowInsecureHTTP = c.url, true
			err := cfg.Validate(true)
			if !c.bad {
				if err != nil {
					t.Fatalf("合法地址不应报错：%v", err)
				}
				return
			}
			if !errors.Is(err, ErrConfig) {
				t.Fatalf("应当是配置错误，实际 %v", err)
			}
			text := err.Error()
			for _, word := range []string{"用户名与口令", "http(s)://主机[:端口]"} {
				if !strings.Contains(text, word) {
					t.Errorf("报错里没说清楚怎么办（缺 %q）：%s", word, text)
				}
			}
			if strings.Contains(text, user) || strings.Contains(text, pass) || strings.Contains(text, "control.example.com") {
				t.Errorf("报错不该回显地址：%s", text)
			}
			// 不要求填地址的子命令（status / self-check）给了这样的地址，同样是配置错误
			cfg = base()
			cfg.BaseURL = c.url
			if err := cfg.Validate(false); !errors.Is(err, ErrConfig) {
				t.Errorf("Validate(false) 也应当是配置错误，实际 %v", err)
			}
		})
	}
}

// 环境变量 OHPCD_RUNNER_ALLOW_INSECURE_HTTP 只有写成 1 才是放行；其余写法都按没放行处理。
func TestAllowInsecureHTTPEnvOnlyWhenSetToOne(t *testing.T) {
	for _, value := range []string{"", "0", "true", "yes", "on", "2", "1 "} {
		t.Setenv(EnvPrefix+"ALLOW_INSECURE_HTTP", value)
		want := value == "1 "
		if got := FromEnv().AllowInsecureHTTP; got != want {
			t.Errorf("OHPCD_RUNNER_ALLOW_INSECURE_HTTP=%q：AllowInsecureHTTP = %v（要 %v）", value, got, want)
		}
	}
	t.Setenv(EnvPrefix+"ALLOW_INSECURE_HTTP", " 1 ")
	if !FromEnv().AllowInsecureHTTP {
		t.Errorf("OHPCD_RUNNER_ALLOW_INSECURE_HTTP=%q 应当算放行（去首尾空白之后是 1）", " 1 ")
	}
	// 经环境变量配一个不在本机的明文地址：配了放行开关才能通过校验，并且记下警告
	t.Setenv(EnvPrefix+"URL", "http://env-control:3100")
	t.Setenv(EnvPrefix+"ALLOW_INSECURE_HTTP", "0")
	cfg := FromEnv()
	cfg.StateDir = filepath.Join(t.TempDir(), "st")
	if err := cfg.Validate(true); err == nil {
		t.Errorf("没放行时不在本机的明文地址应当是配置错误")
	}
	t.Setenv(EnvPrefix+"ALLOW_INSECURE_HTTP", "1")
	cfg = FromEnv()
	cfg.StateDir = filepath.Join(t.TempDir(), "st")
	if err := cfg.Validate(true); err != nil || !cfg.InsecureHTTP {
		t.Errorf("放行之后应当通过并记下警告：%v %v", cfg.InsecureHTTP, err)
	}
}

func TestPlatformDefaultsConsistent(t *testing.T) {
	if Rank := map[string]int{"strong": 2, "workspace": 1, "degraded": 0}[DefaultIsolation]; Rank > 1 {
		t.Errorf("没有内核边界时如实登记的级别不应高于 workspace（strong 只来自 bwrap 自评）：%s", DefaultIsolation)
	}
	if DefaultHostnamePrefix == "" || DefaultOS == "" || DefaultBasePath == "" {
		t.Error("平台默认值不完整")
	}
}

// 直连取源码的允许名单里追加的主机（--source-hosts / OHPCD_RUNNER_SOURCE_HOSTS，PROTOCOL §3.23）：环境变量给缺省值，
// 逗号分隔；Validate 时改成小写，并逐项核对写法——只收主机名，可以带端口；IP 地址、通配符都不收。
// 名单本身只能追加：缺省的那几项在任务层里，这里不提供去掉它们的办法。
func TestSourceHostsSetting(t *testing.T) {
	os.Unsetenv(EnvPrefix + "SOURCE_HOSTS")
	t.Setenv(EnvPrefix+"SOURCE_HOSTS", " Git.Example.com, git.example.com:8443 ,Forge.Example:9443,git.example.com:8443 ")
	c := FromEnv()
	if !reflect.DeepEqual(c.SourceHosts, []string{"Git.Example.com", "git.example.com:8443", "Forge.Example:9443"}) {
		t.Errorf("环境变量没有生效：%v", c.SourceHosts)
	}
	b := base()
	b.SourceHosts = c.SourceHosts
	if err := b.Validate(true); err != nil {
		t.Fatalf("合法配置不应报错：%v", err)
	}
	if !reflect.DeepEqual(b.SourceHosts, []string{"git.example.com", "git.example.com:8443", "forge.example:9443"}) {
		t.Errorf("Validate 应改成小写：%v", b.SourceHosts)
	}
	t.Setenv(EnvPrefix+"SOURCE_HOSTS", "")
	if c := FromEnv(); len(c.SourceHosts) != 0 {
		t.Errorf("没有设环境变量时不该有追加项：%v", c.SourceHosts)
	}
	for _, bad := range []string{"", "  ", "https://git.example.com", "git.example.com/", "git.example.com/x", "user@git.example.com",
		"*.example.com", "git.*.example.com", "git.example.com:*", "git.example.com:0", "git.example.com:65536", "git.example.com:abc",
		"git.example.com:08443", "git.example.com:+8443", "git.example.com: 8443",
		"git example.com", "git_example.com", "-git.example.com", ".git.example.com", "git..example.com", "[forge.example]",
		"git.example.com:]", "git.example.com.",
		// IP 地址不收：名单按主机名比对，工位不向 IP 字面量取源码
		"127.0.0.1", "127.0.0.1:1", "10.0.0.5", "10.0.0.5:9443", "169.254.169.254", "::1", "[::1]", "[::1]:8443"} {
		c := base()
		c.SourceHosts = []string{bad}
		if err := c.Validate(true); !errors.Is(err, ErrConfig) {
			t.Errorf("%q 应当是配置错误，实际 %v", bad, err)
		}
	}
	c = base()
	for i := 0; i <= MaxSourceHosts; i++ {
		c.SourceHosts = append(c.SourceHosts, "h"+strconv.Itoa(i)+".example.com")
	}
	if err := c.Validate(true); !errors.Is(err, ErrConfig) {
		t.Errorf("超过 %d 项应当是配置错误，实际 %v", MaxSourceHosts, err)
	}
}

// ParseSourceHost：允许名单里追加的一项怎么写才算数（返回小写之后的写法）。
func TestParseSourceHost(t *testing.T) {
	ok := map[string]string{
		"git.example.com": "git.example.com", " Git.Example.COM ": "git.example.com",
		"git.example.com:8443": "git.example.com:8443", "forge": "forge",
		"xn--bcher-kva.example": "xn--bcher-kva.example", "Git.Example.COM:443": "git.example.com:443",
	}
	for in, want := range ok {
		if got, valid := ParseSourceHost(in); !valid || got != want {
			t.Errorf("ParseSourceHost(%q) = %q, %t（应为 %q）", in, got, valid, want)
		}
	}
}
