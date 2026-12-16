// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// ci.job 执行器：按作业声明依次跑 shell 步骤，产出产物 / 测试摘要 / 结果 JSON。
// payload 形状见 protocol/PROTOCOL.md 与 native/README.md「任务类型 ci.job」。
//
// 诚实原则：
//   - 任务要求测试（acceptance.tests.required）而作业没声明测试报告 → 直接失败，不伪造「测试通过」；
//   - 产物声明了就必须存在；acceptance.artifact.sha256 声明了就先在本地核对；
//   - secret 只进子进程环境变量，不写任何文件；步骤输出进日志 / 进度前过一遍密钥遮蔽。
type CIJob struct {
	StepTimeout      time.Duration
	ArtifactMaxBytes int64
	Shell            string // 解释器路径；空 = /bin/sh（Windows 上没有）
}

func (e *CIJob) Type() string { return "ci.job" }

func (e *CIJob) shell() string {
	if e.Shell != "" {
		return e.Shell
	}
	return isolation.Shell()
}

const (
	maxSteps    = 200
	maxFetch    = 50
	maxScript   = 16 * 1024
	stepTailRun = 2000
)

var (
	envKeyRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	sha256Re  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	nameLimit = 100
)

type fetchItem struct {
	URL      string
	To       string
	Sha256   string
	MaxBytes int64 // 0 = 不限（Runner 自己另有总上限）
}

type step struct {
	Name    string
	Run     string
	Cwd     string
	Timeout time.Duration
}

type testsSpec struct {
	Report string
	Format string // json | junit
}

type ciJobSpec struct {
	Fetch      []fetchItem
	Env        map[string]string
	Secrets    map[string]string
	Steps      []step
	Tests      *testsSpec
	Artifact   string // 相对路径；空 = 未声明
	ResultFrom string
}

func isObject(v any) bool {
	_, ok := v.(map[string]any)
	return ok
}

// safeRel 校验「相对工作目录的路径」：不许绝对路径、不许 ..、不许反斜杠 / NUL。
func safeRel(value any, what string) (string, error) {
	s, ok := value.(string)
	if !ok || s == "" || len(s) > 1024 {
		return "", Fail("job." + what + " 必须是 1..1024 字符的相对路径")
	}
	if strings.ContainsRune(s, 0) || strings.Contains(s, "\\") || strings.HasPrefix(s, "/") || regexp.MustCompile(`^[A-Za-z]:`).MatchString(s) {
		return "", Fail("job." + what + " 必须是相对路径：" + s)
	}
	clean := path.Clean(s)
	if clean == ".." || strings.HasPrefix(clean, "../") || clean == "." || strings.HasPrefix(clean, "/") {
		return "", Fail("job." + what + " 越界：" + s)
	}
	return clean, nil
}

// ParseJob 校验并规范化 ci.job 的 payload；非法形态都是任务级失败（不进沙箱）。
func ParseJob(payload map[string]any, defaultStepTimeout time.Duration) (*ciJobSpec, error) {
	if typ, _ := payload["type"].(string); typ != "ci.job" {
		return nil, Fail("ci.job 执行器收到 " + typ + " 任务")
	}
	job, ok := payload["job"].(map[string]any)
	if !ok {
		return nil, Fail("payload.job 必须是对象")
	}
	rawSteps, _ := job["steps"].([]any)
	if len(rawSteps) == 0 || len(rawSteps) > maxSteps {
		return nil, Fail(fmt.Sprintf("job.steps 必须是 1..%d 个步骤的数组", maxSteps))
	}
	spec := &ciJobSpec{Env: map[string]string{}, Secrets: map[string]string{}}
	for i, raw := range rawSteps {
		s, ok := raw.(map[string]any)
		if !ok {
			return nil, Fail(fmt.Sprintf("job.steps[%d] 必须是对象", i))
		}
		run, _ := s["run"].(string)
		if strings.TrimSpace(run) == "" || len(run) > maxScript {
			return nil, Fail(fmt.Sprintf("job.steps[%d].run 必须是 1..%d 字符的命令", i, maxScript))
		}
		timeout := defaultStepTimeout
		if v, present := s["timeout_sec"]; present && v != nil {
			sec, ok := toInt(v)
			if !ok || sec < 1 || sec > 86400 {
				return nil, Fail(fmt.Sprintf("job.steps[%d].timeout_sec 必须是 1..86400 的整数", i))
			}
			timeout = time.Duration(sec) * time.Second
		}
		name := fmt.Sprintf("step-%d", i+1)
		if n, ok := s["name"].(string); ok && strings.TrimSpace(n) != "" {
			name = logx.Clip(strings.TrimSpace(n), nameLimit)
		}
		cwd := ""
		if v, present := s["cwd"]; present && v != nil {
			rel, err := safeRel(v, fmt.Sprintf("steps[%d].cwd", i))
			if err != nil {
				return nil, err
			}
			cwd = rel
		}
		spec.Steps = append(spec.Steps, step{Name: name, Run: run, Cwd: cwd, Timeout: timeout})
	}

	if v, present := job["env"]; present && v != nil {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, Fail("job.env 必须是对象")
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys) // 环境变量顺序稳定，测试与排障都好对照
		for _, k := range keys {
			if !envKeyRe.MatchString(k) || strings.HasPrefix(k, "OHPCD_") {
				return nil, Fail("job.env 的键非法或保留：" + k)
			}
			val, ok := m[k].(string)
			if !ok || len(val) > maxScript {
				return nil, Fail(fmt.Sprintf("job.env[%s] 必须是不超过 %d 字符的字符串", k, maxScript))
			}
			spec.Env[k] = val
		}
	}
	if v, present := job["secrets"]; present && v != nil {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, Fail("job.secrets 必须是对象")
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if !envKeyRe.MatchString(k) || strings.HasPrefix(k, "OHPCD_") {
				return nil, Fail("job.secrets 的键非法或保留：" + k)
			}
			label, ok := m[k].(string)
			if !ok || strings.TrimSpace(label) == "" {
				return nil, Fail(fmt.Sprintf("job.secrets[%s] 必须是凭证标签", k))
			}
			spec.Secrets[k] = strings.TrimSpace(label)
		}
	}
	if v, present := job["fetch"]; present && v != nil {
		items, _ := v.([]any)
		if len(items) > maxFetch {
			return nil, Fail(fmt.Sprintf("job.fetch 必须是不超过 %d 项的数组", maxFetch))
		}
		for i, raw := range items {
			f, ok := raw.(map[string]any)
			if !ok {
				return nil, Fail(fmt.Sprintf("job.fetch[%d] 必须是对象", i))
			}
			rawURL, _ := f["url"].(string)
			u, perr := url.Parse(rawURL)
			if perr != nil || u.Scheme != "https" || u.Host == "" {
				// 只放 https：http 下载的内容无法校验来源，进了隔离沙箱就是投毒入口
				return nil, Fail(fmt.Sprintf("job.fetch[%d].url 必须是 https：%s", i, rawURL))
			}
			item := fetchItem{URL: u.String()}
			if s, present := f["sha256"]; present && s != nil {
				hexs, ok := s.(string)
				if !ok || !sha256Re.MatchString(strings.ToLower(hexs)) {
					return nil, Fail(fmt.Sprintf("job.fetch[%d].sha256 必须是 64 位十六进制", i))
				}
				item.Sha256 = strings.ToLower(hexs)
			}
			if n, present := f["max_bytes"]; present && n != nil {
				b, ok := toInt(n)
				if !ok || b < 1 {
					return nil, Fail(fmt.Sprintf("job.fetch[%d].max_bytes 必须是正整数", i))
				}
				item.MaxBytes = int64(b)
			}
			to, err := safeRel(f["to"], fmt.Sprintf("fetch[%d].to", i))
			if err != nil {
				return nil, err
			}
			item.To = to
			spec.Fetch = append(spec.Fetch, item)
		}
	}
	if v, present := job["tests"]; present && v != nil {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, Fail("job.tests 必须是对象")
		}
		format := "json"
		if s, present := m["format"]; present && s != nil {
			format, _ = s.(string)
		}
		if format != "json" && format != "junit" {
			return nil, Fail("job.tests.format 只能是 json / junit")
		}
		report, err := safeRel(m["report"], "tests.report")
		if err != nil {
			return nil, err
		}
		spec.Tests = &testsSpec{Report: report, Format: format}
	}
	if v, present := job["artifact"]; present && v != nil {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, Fail("job.artifact 必须是对象")
		}
		p, err := safeRel(m["path"], "artifact.path")
		if err != nil {
			return nil, err
		}
		spec.Artifact = p
	}
	if v, present := job["result"]; present && v != nil {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, Fail("job.result 必须是对象")
		}
		p, err := safeRel(m["from"], "result.from")
		if err != nil {
			return nil, err
		}
		spec.ResultFrom = p
	}
	return spec, nil
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		if n == float64(int(n)) {
			return int(n), true
		}
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
	}
	return 0, false
}

// hostPath 把任务目录下的相对路径解析成主机路径（Runner 进程读写用）；越界是任务级失败。
// 它只是字面上的换算：Runner 在宿主侧读写任务目录里的文件不要拿它得到的路径去 open，用 openTaskFile / writeTaskFile
// （经任务目录的根句柄，作业放的符号链接跟不出去）。
func hostPath(dir *isolation.TaskDir, rel string) (string, error) {
	abs, err := dir.HostPath(rel)
	if err != nil {
		return "", Fail("路径越界：" + rel)
	}
	return abs, nil
}

// openTaskFile 经任务目录的根句柄打开作业声明的文件 rel（产物、result.from、tests.report），确认它是普通文件、
// 没有超过 max 字节；用完要关。失败一律是作业的失败（不是基础设施错误）：
//   - 路径越界、文件不在了：作业没有产出声明的文件；
//   - 路径经符号链接指向了任务目录之外、不是普通文件（目录、作业放的链接）：说明是哪个路径，不带链接目标在宿主机上的路径；
//   - 超过上限。
//
// 任务目录在任务进行中被移走或换成了符号链接（见 taskDirMovedMsg）同样按作业失败。
func openTaskFile(dir *isolation.TaskDir, rel string, max int64) (*os.File, error) {
	if _, err := hostPath(dir, rel); err != nil {
		return nil, err
	}
	f, err := dir.OpenFile(rel)
	if err != nil {
		return nil, taskReadFailure(dir, err, rel)
	}
	st, err := f.Stat()
	if err == nil && st.Size() > max {
		err = Fail(fmt.Sprintf("文件超过大小上限 %d 字节：%s", max, rel))
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// taskReadFailure：经根句柄打开作业声明的文件失败之后，决定算谁的（见 openTaskFile）。
func taskReadFailure(dir *isolation.TaskDir, err error, rel string) error {
	if taskDirMoved(dir) {
		return Fail(taskDirMovedMsg)
	}
	if f := taskDirHandleFault(err); f != err {
		return f
	}
	var pe *isolation.TaskPathError
	if errors.As(err, &pe) {
		return Fail("作业声明的文件 " + pe.Error())
	}
	return Fail("作业没有产出声明的文件：" + rel)
}

// errTaskFileTooBig：要读的文件超过调用方给的上限（见 readTaskFileLimited）。
var errTaskFileTooBig = errors.New("文件超过大小上限")

// readTaskFileLimited 经任务目录的根句柄读出 rel 的内容；超过 limit 字节的不读内容，返回 errTaskFileTooBig。
// 作业写出来的文件（文件命令的四个文件、问题匹配器文件）要先看大小再读：作业可以把它们写成任意大，
// 看了大小再读，才不会整份进 Runner 的内存。打开之后先按文件当时的大小判断，再只读到上限之外一个字节——
// 打开与读取之间文件还在变大，读进来的也不超过上限加一个字节。
// 其它失败原样返回（文件不在了、不是普通文件、路径指向任务目录之外），由调用方决定算谁的。
func readTaskFileLimited(dir *isolation.TaskDir, rel string, limit int64) ([]byte, error) {
	f, err := dir.OpenFile(rel)
	if err != nil {
		return nil, err
	}
	if st, serr := f.Stat(); serr == nil && st.Size() > limit {
		_ = f.Close()
		return nil, errTaskFileTooBig
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	cerr := f.Close()
	if err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errTaskFileTooBig
	}
	return b, nil
}

// acceptance 返回 payload.acceptance（不是对象就当空）。
func acceptance(payload map[string]any) map[string]any {
	if a, ok := payload["acceptance"].(map[string]any); ok {
		return a
	}
	return map[string]any{}
}

func requiredTrue(m map[string]any, key string) bool {
	sub, ok := m[key].(map[string]any)
	if !ok {
		return false
	}
	return sub["required"] != false
}

// stepEnv 是 ci.job 的每一步都拿到的环境：隔离后端的基础环境、任务标识，以及——有才带——回环任务接口与续做的准备。
// 作业自己声明的 env 与凭证由 Run 在这之后追加。
func stepEnv(c *Context) []string {
	env := append([]string(nil), c.Backend.BaseEnv()...)
	env = append(env, "OHPCD_TASK_ID="+c.Task.TaskID, "OHPCD_TASK_TYPE="+c.Task.Type)
	if c.TaskAPIURL != "" && c.TaskAPIToken != "" {
		// 协议 1.1：认领应答带 task.protocol.task_api 时任务层才给出接口地址与令牌（task.contextFor）。
		// 给步骤的是受限令牌：只能 ctx / report 与 task_api 里列出的种类，换不了明文（见 Context.RestrictedToken）
		env = append(env, "OHPCD_TASK_API="+c.TaskAPIURL, "OHPCD_TASK_TOKEN="+c.TaskAPIToken)
	}
	if c.ResumeFile != "" {
		// 续做（协议 1.1）：OHPCD_RESUME_FILE 是 resume.json 在任务进程眼里的路径，OHPCD_RESUME_KIND 是 children 或 answer
		env = append(env, "OHPCD_RESUME_FILE="+c.ResumeFile)
	}
	if c.ResumeKind != "" {
		env = append(env, "OHPCD_RESUME_KIND="+c.ResumeKind)
	}
	return env
}

func (e *CIJob) Run(c *Context) (*Outcome, error) {
	spec, err := ParseJob(c.Task.Payload, e.StepTimeout)
	if err != nil {
		return nil, err
	}
	acc := acceptance(c.Task.Payload)
	env := stepEnv(c)
	envKeys := make([]string, 0, len(spec.Env))
	for k := range spec.Env {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	for _, k := range envKeys {
		env = append(env, k+"="+spec.Env[k])
	}
	// 凭证：scoped token 换明文，只进子进程的环境变量（任务结束后随 grant 撤销而失效）。
	// 宿主通道要显示每一步的输出：取到的密钥值与任务接口的令牌先登记进打码器，交给通道的输出里一律换成 ***
	liveMask := &masker{}
	liveMask.Add(c.TaskAPIToken)
	secretNames := make([]string, 0, len(spec.Secrets))
	for k := range spec.Secrets {
		secretNames = append(secretNames, k)
	}
	sort.Strings(secretNames)
	for _, name := range secretNames {
		value, err := c.Secret(c.Ctx, spec.Secrets[name])
		if err != nil {
			return nil, err
		}
		liveMask.Add(value)
		env = append(env, name+"="+value)
	}
	for _, f := range spec.Fetch {
		if err := c.Fetch(c.Ctx, f.URL, f.To, FetchOptions{Sha256: f.Sha256, MaxBytes: f.MaxBytes}); err != nil {
			return nil, err
		}
	}
	shell := e.shell()
	if shell == "" {
		return nil, Infra("没有 /bin/sh：这个平台跑不了 ci.job 的 shell 步骤")
	}

	stepSummaries := make([]map[string]any, 0, len(spec.Steps))
	for i, st := range spec.Steps {
		if c.Ctx.Err() != nil {
			return nil, c.Ctx.Err()
		}
		label := fmt.Sprintf("%d/%d %s", i+1, len(spec.Steps), st.Name)
		// 宿主通道里步骤从 1 起编号（与进度上报相同）
		liveStarted(c, i+1, st.Name)
		tap := newLiveTap(c.Live, i+1, liveMask)
		if err := c.Report(c.Ctx, map[string]any{"step": i + 1, "steps_total": len(spec.Steps), "step_name": st.Name, "state": "running"}); err != nil {
			liveFinished(c, i+1, st.Name, "cancelled")
			return nil, err
		}
		r, err := c.Backend.Run(c.Ctx, c.Dir, isolation.RunSpec{Command: []string{shell, "-c", st.Run}, Cwd: st.Cwd, Env: env, Timeout: st.Timeout, Output: tap})
		tap.release()
		if err != nil {
			liveFinished(c, i+1, st.Name, "failure")
			return nil, Infra("步骤 " + label + " 执行器错误：" + err.Error())
		}
		conclusion := "success"
		switch {
		case r.Aborted:
			conclusion = "cancelled"
		case r.TimedOut:
			conclusion = "timed_out"
		case r.Code != 0:
			conclusion = "failure"
		}
		liveFinished(c, i+1, st.Name, conclusion)
		if r.Aborted {
			return nil, c.Ctx.Err()
		}
		so, se := string(r.Stdout), string(r.Stderr)
		// Runner 自己的提醒（这一步没装上系统调用过滤、以 126 结束）：ci.job 没有作业日志，失败时接在输出尾部后面
		se = ciJobNotice(c, r, label, se)
		stepSummaries = append(stepSummaries, map[string]any{
			"name": st.Name, "code": r.Code, "signal": r.Signal, "duration_ms": r.Duration.Milliseconds(), "timed_out": r.TimedOut,
		})
		if r.TimedOut {
			return nil, &Failure{Msg: fmt.Sprintf("步骤 %s 超时（上限 %s）", label, st.Timeout), Detail: map[string]any{"step": i + 1, "stderr_tail": logx.Tail(se, stepTailRun)}}
		}
		if r.Code != 0 {
			how := fmt.Sprintf("exit %d", r.Code)
			if r.Code < 0 && r.Signal != "" {
				how = "signal " + r.Signal
			}
			// 失败原因在输出的最后几行：*_tail 留尾（ClipDetail 还会再截一次，不改变尾部）
			return nil, &Failure{Msg: fmt.Sprintf("步骤 %s 失败（%s）", label, how), Detail: map[string]any{"step": i + 1, "stdout_tail": logx.Tail(so, stepTailRun), "stderr_tail": logx.Tail(se, stepTailRun)}}
		}
		if err := c.Report(c.Ctx, map[string]any{"step": i + 1, "steps_total": len(spec.Steps), "step_name": st.Name, "state": "done", "duration_ms": r.Duration.Milliseconds()}); err != nil {
			return nil, err
		}
		if HandedBack(c) {
			// 这一步里作业把工位交还了控制面（协议 1.1）：后面的步骤不再执行。测试与产物也不再看——
			// 结果不会被上报，任务层只做本地清理
			return &Outcome{
				Result: map[string]any{"handed_back": true, "steps": stepSummaries},
				Cost:   map[string]any{"token_in": 0, "token_out": 0, "money": 0},
			}, nil
		}
	}

	// 测试：任务要求了就必须有报告；没有报告不伪造「通过」
	testsRequired := requiredTrue(acc, "tests")
	out := &Outcome{Result: map[string]any{}, Cost: map[string]any{"token_in": 0, "token_out": 0, "money": 0}}
	if spec.Tests != nil {
		text, err := e.readText(c.Dir, spec.Tests.Report)
		if err != nil {
			return nil, err
		}
		if spec.Tests.Format == "junit" {
			out.Tests, err = parseJUnit(text)
		} else {
			out.Tests, err = parseJSONReport(text)
		}
		if err != nil {
			return nil, err
		}
	} else if testsRequired {
		return nil, Fail("任务要求测试（acceptance.tests.required），但作业没有声明 job.tests.report——不伪造测试通过")
	}

	// 产物：声明了就必须存在；acceptance 声明了 sha256 就先在本地核对
	artSpec, _ := acc["artifact"].(map[string]any)
	if spec.Artifact != "" {
		// 经任务目录的根句柄读：作业把产物换成了指向任务目录之外的链接时，宿主机上的文件不会被当成产物
		f, err := openTaskFile(c.Dir, spec.Artifact, e.ArtifactMaxBytes)
		if err != nil {
			return nil, err
		}
		if declared, _ := artSpec["sha256"].(string); strings.TrimSpace(declared) != "" {
			h := sha256.New()
			_, rerr := io.Copy(h, io.LimitReader(f, e.ArtifactMaxBytes+1))
			f.Close()
			if rerr != nil {
				return nil, Fail("产物读取失败：" + spec.Artifact)
			}
			actual := hex.EncodeToString(h.Sum(nil))
			if actual != strings.ToLower(strings.TrimSpace(declared)) {
				return nil, Fail(fmt.Sprintf("产物摘要不符：acceptance 声明 %s…，实际 %s…", strings.ToLower(declared)[:12], actual[:12]))
			}
		} else {
			f.Close()
		}
		out.ArtifactPath = spec.Artifact
	} else if artSpec["required"] != false {
		return nil, Fail("任务要求产物（acceptance.artifact.required 缺省为 true），但作业没有声明 job.artifact.path")
	}

	// 结果 JSON：验收器的断言作用在它上面
	if spec.ResultFrom != "" {
		text, err := e.readText(c.Dir, spec.ResultFrom)
		if err != nil {
			return nil, err
		}
		var parsed any
		if err := json.Unmarshal([]byte(text), &parsed); err != nil || !isObject(parsed) {
			return nil, Fail("job.result.from 不是 JSON 对象：" + spec.ResultFrom)
		}
		out.Result = parsed.(map[string]any)
	} else {
		out.Result = map[string]any{"steps": stepSummaries}
	}
	return out, nil
}

// readText 读出作业声明的文件 rel 的内容（result.from、tests.report）：经任务目录的根句柄，同 openTaskFile。
func (e *CIJob) readText(dir *isolation.TaskDir, rel string) (string, error) {
	f, err := openTaskFile(dir, rel, e.ArtifactMaxBytes)
	if err != nil {
		return "", err
	}
	// 打开之后只读到上限之外一个字节：打开与读取之间文件还在变大，也不整份读进内存
	b, err := io.ReadAll(io.LimitReader(f, e.ArtifactMaxBytes+1))
	cerr := f.Close()
	if err == nil {
		err = cerr
	}
	if err != nil {
		return "", Fail("文件读取失败：" + rel)
	}
	if int64(len(b)) > e.ArtifactMaxBytes {
		return "", Fail(fmt.Sprintf("文件超过大小上限 %d 字节：%s", e.ArtifactMaxBytes, rel))
	}
	return string(b), nil
}

/* ───────── 测试报告解析 ───────── */

func reportNum(v any) int {
	if f, ok := v.(float64); ok && f >= 0 {
		return int(f)
	}
	return 0
}

// parseJSONReport 兼容 pytest-json-report（tests/passed/failed/skipped/error）与最小形态（total/passed/failed/skipped/errors）。
func parseJSONReport(text string) (*TestSummary, error) {
	var data map[string]any
	if err := json.Unmarshal([]byte(text), &data); err != nil {
		return nil, Fail("测试报告不是合法 JSON")
	}
	total := reportNum(data["tests"])
	if _, present := data["tests"]; !present {
		total = reportNum(data["total"])
	}
	failed := reportNum(data["failed"])
	errCount := reportNum(data["error"])
	if _, present := data["error"]; !present {
		errCount = reportNum(data["errors"])
	}
	skipped := reportNum(data["skipped"])
	return &TestSummary{
		Passed: total > 0 && failed == 0 && errCount == 0,
		Failed: failed + errCount, Total: total, Skipped: skipped, Errors: errCount, Format: "json",
	}, nil
}

// parseJUnit 按 XML 令牌计数（不展开实体、不读外部 DTD）。
//
// 两道诚实约束：报告必须良构——截断的报告会把 <failure> 之前的 testcase 数成「通过」；
// 全部跳过不算通过。注释 / CDATA 里的标签不是 testcase。
func parseJUnit(text string) (*TestSummary, error) {
	dec := xml.NewDecoder(strings.NewReader(text))
	dec.Strict = true
	// 声明了别的编码也按原字节读：junit 报告事实上都是 UTF-8，不因为一行声明误判
	dec.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	s := &TestSummary{Format: "junit"}
	inCase, caseBad, caseSkipped := false, false, false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, Fail("junit 测试报告不是良构 XML：" + logx.Clip(err.Error(), 200))
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "testcase":
				s.Total++
				inCase, caseBad, caseSkipped = true, false, false
			case "failure":
				if inCase && !caseBad {
					s.Failed++
					caseBad = true
				}
			case "error":
				if inCase && !caseBad {
					s.Failed++
					s.Errors++
					caseBad = true
				}
			case "skipped":
				if inCase && !caseSkipped {
					s.Skipped++
					caseSkipped = true
				}
			}
		case xml.EndElement:
			if t.Name.Local == "testcase" {
				inCase = false
			}
		}
	}
	s.Passed = s.Total-s.Skipped > 0 && s.Failed == 0
	return s, nil
}

var _ Executor = (*CIJob)(nil)
