// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package main

// GitHub 任务来源的子命令（`ohpcd-runner github …`）：Runner 不经过控制面，直接作为 GitHub Actions 的
// 自托管 runner 接入某个仓库。接口的做法、登记结果怎样保存见 internal/ghsource。
//
//	ohpcd-runner github register --repo 仓库地址 --name 名字 --token-file 登记令牌文件 [--state-dir 目录] [其它参数]
//	ohpcd-runner github run [--state-dir 目录] [--work-root 目录] [--isolation 级别] [其它参数]
//	ohpcd-runner github forget [--state-dir 目录] [--json]
//
// 登记令牌只走文件（与注册票据相同，不收裸参数），登记成功后文件即删；登记结果与长期私钥保存在状态目录的
// github.json 里（0600）。github run 按这份登记从 GitHub 取任务并执行（见 github_run.go）。

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/ghsource"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/seal"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/version"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// githubRegisterTimeout：整个登记过程的上限（登记要发四五个请求）。
const githubRegisterTimeout = 2 * time.Minute

// githubTokenFileMax：登记令牌文件的大小上限——令牌本身只有几十个字符，比这大的一定不是令牌文件。
const githubTokenFileMax = 4096

func cmdGithub(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "ohpcd-runner github: 缺少子命令（register / run / forget）")
		return exitUsage
	}
	switch args[0] {
	case "register":
		return cmdGithubRegister(args[1:], stdout, stderr)
	case "run":
		return cmdGithubRun(args[1:], stderr)
	case "forget":
		return cmdGithubForget(args[1:], stdout, stderr)
	}
	fmt.Fprintf(stderr, "未知的 github 子命令：%s\n", args[0])
	return exitUsage
}

// githubUserAgent 是访问 GitHub 时的 User-Agent：写明是哪一个程序、哪个版本。登记时报给 GitHub 的
// 版本号（协议兼容版本）另算，见 ghsource.CompatVersion。
func githubUserAgent() string {
	return "ohpcd-runner/" + version.Version + " (github; compat " + ghsource.CompatVersion + "; " + runtime.GOOS + "/" + runtime.GOARCH + ")"
}

// defaultOSLabel 与 defaultArchLabel 是缺省的系统标签与架构标签，写法与官方客户端一致。
// 鸿蒙电脑的构建（ohos 标记）登记的系统标签是 HarmonyOS，不借用 Linux 的名字。
func defaultOSLabel() string {
	if version.HarmonyOSBuild {
		return "HarmonyOS"
	}
	switch runtime.GOOS {
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	default:
		return "Linux"
	}
}

func defaultArchLabel() string {
	switch runtime.GOARCH {
	case "amd64":
		return "X64"
	case "386":
		return "X86"
	case "arm64":
		return "ARM64"
	case "arm":
		return "ARM"
	default:
		return runtime.GOARCH
	}
}

// githubRegisterParams 是 github register 解析完参数后的取值。
type githubRegisterParams struct {
	repo, name, labels, osLabel, archLabel  string
	tokenFile, stateDir, caBundle, logLevel string
	json                                    bool
}

func parseGithubRegister(args []string, stderr io.Writer) (*githubRegisterParams, error) {
	env := config.FromEnv()
	fs := flag.NewFlagSet("github register", flag.ContinueOnError)
	fs.SetOutput(stderr)
	p := &githubRegisterParams{}
	fs.StringVar(&p.repo, "repo", "", "要接入的仓库地址，如 https://github.com/{组织}/{仓库}")
	fs.StringVar(&p.name, "name", "", "runner 的名字（字母、数字、下划线、连字符；在这个仓库里不能重名）")
	fs.StringVar(&p.labels, "labels", "", "额外的标签（逗号分隔）：工作流用 runs-on 按标签选用这个 runner")
	fs.StringVar(&p.osLabel, "os-label", defaultOSLabel(), "系统标签")
	fs.StringVar(&p.archLabel, "arch-label", defaultArchLabel(), "架构标签")
	fs.StringVar(&p.tokenFile, "token-file", "", "登记令牌文件（仓库管理员在仓库的 Actions 设置里生成，一小时后失效；登记成功即删）")
	fs.StringVar(&p.stateDir, "state-dir", env.StateDir, "状态目录：登记结果保存在它下面的 github.json（0600）")
	fs.StringVar(&p.caBundle, "ca-bundle", env.CABundlePath, "根证书 PEM 文件（系统没有可读的根证书时用）")
	fs.StringVar(&p.logLevel, "log-level", env.LogLevel, "日志级别 debug|info|warn|error")
	fs.BoolVar(&p.json, "json", false, "把登记结果以 JSON 打到标准输出")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("多余的参数：%s", strings.Join(fs.Args(), " "))
	}
	return p, nil
}

// githubRegisterDeps 是 github register 用到的、测试里可以替换掉的部分。
type githubRegisterDeps struct {
	resolve  func(string) (ghsource.Endpoint, error)
	register func(ctx context.Context, opt ghsource.RegisterOptions) (*ghsource.Registration, error)
	newKey   func() (*ghsource.Key, error)
	hide     func() error // 可以为空：不做「进程不可转储」
	remove   func(string) error
}

func cmdGithubRegister(args []string, stdout, stderr io.Writer) int {
	p, err := parseGithubRegister(args, stderr)
	if err != nil {
		return exitUsage
	}
	ca, err := readCA(p.caBundle)
	if err != nil {
		fmt.Fprintln(stderr, "ohpcd-runner github register：", err)
		return exitConfig
	}
	client, err := ghsource.NewClient(ca)
	if err != nil {
		fmt.Fprintf(stderr, "ohpcd-runner github register：根证书包 %s 不能用—— %v\n", p.caBundle, err)
		return exitConfig
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d := githubRegisterDeps{
		resolve: ghsource.ParseRepoURL,
		register: func(ctx context.Context, opt ghsource.RegisterOptions) (*ghsource.Registration, error) {
			opt.Client = client
			return ghsource.Register(ctx, opt)
		},
		newKey: ghsource.NewKey,
		remove: os.Remove,
	}
	// 登记过程中私钥在内存里：与 run 子命令一样，把进程设成不可转储（OHPCD_RUNNER_DUMPABLE=1 保持可转储）。
	if runtime.GOOS == "linux" && !config.FromEnv().Dumpable {
		d.hide = seal.Hide
	}
	return githubRegister(ctx, *p, d, stdout, stderr)
}

// githubRegister 做登记：读令牌 → 向 GitHub 登记 → 保存登记结果 → 删除令牌文件。
// 退出码：0 成功 · 2 用法错误 · 4 输入或本地环境不对（参数、令牌文件、状态目录）· 3 GitHub 那边没有登记成功。
func githubRegister(ctx context.Context, p githubRegisterParams, d githubRegisterDeps, stdout, stderr io.Writer) int {
	const cmd = "ohpcd-runner github register："
	if p.repo == "" || p.name == "" || p.tokenFile == "" {
		fmt.Fprintln(stderr, cmd+"--repo、--name、--token-file 都要给")
		return exitUsage
	}
	level, ok := logx.ParseLevel(p.logLevel)
	if !ok {
		fmt.Fprintf(stderr, "%s--log-level 只能是 debug/info/warn/error，收到：%s\n", cmd, p.logLevel)
		return exitConfig
	}
	red := logx.NewRedactor()
	log := logx.New(stderr, level, red)
	ep, err := d.resolve(p.repo)
	if err != nil {
		fmt.Fprintln(stderr, cmd, err)
		return exitConfig
	}
	statePath := filepath.Join(p.stateDir, ghsource.CredentialFileName)
	if _, err := os.Stat(statePath); err == nil {
		fmt.Fprintf(stderr,
			"%s状态目录里已经有一份 GitHub 登记（%s）。要重新登记，先执行 ohpcd-runner github forget；GitHub 上原来那条登记不再用的话，在仓库的 Actions 设置里删除\n",
			cmd, statePath)
		return exitConfig
	}
	// 上一次保存登记时进程被强行结束留下的临时文件（里面有私钥）不再有用：重新登记时一并删掉，删不掉只提示。
	for _, err := range removeRegistrationTempFiles(statePath, d.remove) {
		fmt.Fprintln(stderr, cmd, "没有删掉保存登记时留下的临时文件：", err)
	}
	token, err := readGithubToken(p.tokenFile)
	if err != nil {
		fmt.Fprintln(stderr, cmd, err)
		return exitConfig
	}
	red.Add(token)
	if d.hide != nil {
		if err := d.hide(); err != nil {
			log.Warn("无法把 Runner 进程设成不可转储：同一个用户的其他进程（包括作业进程）可能读得到 Runner 的内存", "error", err.Error())
		}
	}
	key, err := d.newKey()
	if err != nil {
		fmt.Fprintln(stderr, cmd, "生成长期身份的私钥失败——", err)
		return exitInfra
	}
	ctx, cancel := context.WithTimeout(ctx, githubRegisterTimeout)
	defer cancel()
	reg, err := d.register(ctx, ghsource.RegisterOptions{
		Endpoint: ep, Name: p.name, Labels: config.ParseList(p.labels, nil), OSLabel: p.osLabel, ArchLabel: p.archLabel,
		UserAgent: githubUserAgent(), Token: token, Key: key, Redactor: red,
	})
	if err != nil {
		fmt.Fprintln(stderr, cmd, err)
		if errors.Is(err, ghsource.ErrInvalidInput) {
			return exitConfig
		}
		return exitInfra
	}
	if err := ghsource.SaveRegistration(statePath, reg, key); err != nil {
		fmt.Fprintln(stderr, cmd, "登记成功了，但登记结果没有保存下来——", err)
		return exitInfra
	}
	if err := d.remove(p.tokenFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Warn("登记令牌文件没有删掉，请手工删除", "path", p.tokenFile, "error", err.Error())
	}
	log.Info("已向 GitHub 登记", "repo", ep.Owner+"/"+ep.Repo, "runner", reg.Name, "flow", reg.Flow, "state_file", statePath)
	if p.json {
		b, _ := json.Marshal(map[string]any{
			"registered": true, "repo": ep.RepoURL, "runner_id": reg.RunnerID, "name": reg.Name, "flow": reg.Flow,
			"labels": reg.LabelNames(), "state_file": statePath,
		})
		fmt.Fprintln(stdout, string(b))
		return exitOK
	}
	fmt.Fprintf(stdout, "已登记到 GitHub：%s/%s\n  runner：%s（编号 %d）  流程：%s\n  标签：%s\n  登记结果保存在 %s（0600）\n",
		ep.Owner, ep.Repo, reg.Name, reg.RunnerID, reg.Flow, strings.Join(reg.LabelNames(), ", "), statePath)
	return exitOK
}

// readGithubToken 读登记令牌文件：必须是一个普通文件（符号链接不接受）、不超过 githubTokenFileMax 字节、里面只有一行令牌。
// 文件权限过宽（组或其他用户读得到）时不读——令牌在一小时内能登记 runner。
// 打开之前先看路径本身：链接指向哪里、是不是会卡住打开的设备文件都不去碰；打开之后按打开到的那个文件再判断一次类型与权限，
// 读取时限长——检查与读取之间文件被换掉也不会多读。
func readGithubToken(path string) (string, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("读不到登记令牌文件—— %w", err)
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("登记令牌文件是符号链接，不接受")
	}
	if !st.Mode().IsRegular() {
		return "", errors.New("登记令牌文件不是普通文件")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("读不到登记令牌文件—— %w", err)
	}
	defer f.Close()
	st, err = f.Stat()
	if err != nil {
		return "", fmt.Errorf("读不到登记令牌文件—— %w", err)
	}
	if !st.Mode().IsRegular() {
		return "", errors.New("登记令牌文件不是普通文件")
	}
	if runtime.GOOS != "windows" && st.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("登记令牌文件权限过宽（%o），应为 0600：%s", st.Mode().Perm()&0o777, path)
	}
	b, err := io.ReadAll(io.LimitReader(f, githubTokenFileMax+1))
	if err != nil {
		return "", fmt.Errorf("读不到登记令牌文件—— %w", err)
	}
	if len(b) > githubTokenFileMax {
		return "", errors.New("登记令牌文件太大，不像一个登记令牌")
	}
	token := strings.TrimSpace(string(b))
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", errors.New("登记令牌文件里应当只有一行登记令牌")
	}
	return token, nil
}

func cmdGithubForget(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("github forget", flag.ContinueOnError)
	fs.SetOutput(stderr)
	stateDir := fs.String("state-dir", config.FromEnv().StateDir, "状态目录")
	asJSON := fs.Bool("json", false, "把结果以 JSON 打到标准输出")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "ohpcd-runner github forget: 多余的参数：", strings.Join(fs.Args(), " "))
		return exitUsage
	}
	return githubForget(filepath.Join(*stateDir, ghsource.CredentialFileName), *asJSON, os.Remove, stdout, stderr)
}

// removeRegistrationTempFiles 删掉保存登记时进程被强行结束留下的临时文件（登记文件名加后缀，里面有私钥，见
// ghsource.SaveRegistration）。删不掉只提示：登记本身不受影响。返回没有删掉的那些的错误。
func removeRegistrationTempFiles(path string, remove func(string) error) []error {
	left, _ := filepath.Glob(path + ".*.tmp")
	var failed []error
	for _, p := range left {
		if err := remove(p); err != nil {
			failed = append(failed, err)
		}
	}
	return failed
}

// githubForget 删除本机保存的 GitHub 登记。它不通知 GitHub：要彻底移除这个 runner，还要在仓库的 Actions 设置里删除。
// 退出码：0 成功（本来就没有登记也算）· 3 删除失败 · 4 状态目录里的登记文件读不出来。
func githubForget(path string, asJSON bool, remove func(string) error, stdout, stderr io.Writer) int {
	const cmd = "ohpcd-runner github forget："
	reg, _, err := ghsource.LoadRegistration(path)
	if err != nil {
		fmt.Fprintln(stderr, cmd, err)
		if errors.Is(err, ghsource.ErrUnusableCredential) {
			// 读不出来的文件不删（里面可能是一份被改坏了的登记）。只说「先执行 github forget」的话，
			// github register 那边的提示会指回这里，两条提示互相指向：这里写明出路。
			fmt.Fprintf(stderr, "  只是权限过宽时，把它改成 0600 后再执行一次；不再用这份登记时，手工删除这个文件之后就能重新登记：%s\n", path)
		}
		return exitConfig
	}
	if reg != nil {
		if err := remove(path); err != nil {
			fmt.Fprintln(stderr, cmd, err)
			return exitInfra
		}
	}
	for _, err := range removeRegistrationTempFiles(path, remove) {
		fmt.Fprintln(stderr, cmd, "没有删掉保存登记时留下的临时文件：", err)
	}
	if reg == nil {
		if asJSON {
			b, _ := json.Marshal(map[string]any{"registered": false})
			fmt.Fprintln(stdout, string(b))
		} else {
			fmt.Fprintln(stdout, "状态目录里没有 GitHub 登记：", path)
		}
		return exitOK
	}
	if asJSON {
		b, _ := json.Marshal(map[string]any{"registered": false, "removed": reg.Name})
		fmt.Fprintln(stdout, string(b))
	} else {
		fmt.Fprintf(stdout, "已删除本机保存的 GitHub 登记：%s（%s）。GitHub 上这条登记还在，不再用的话在仓库的 Actions 设置里删除\n", reg.Name, path)
	}
	return exitOK
}
