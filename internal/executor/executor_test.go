// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func job(steps ...any) map[string]any {
	return map[string]any{"type": "ci.job", "job": map[string]any{"steps": steps}}
}

func TestParseJobValid(t *testing.T) {
	payload := job(map[string]any{"name": " build ", "run": "make", "timeout_sec": 30, "cwd": "sub"})
	j := payload["job"].(map[string]any)
	j["env"] = map[string]any{"B": "2", "A": "1"}
	j["secrets"] = map[string]any{"NPM_TOKEN": " npm-token "}
	j["fetch"] = []any{map[string]any{"url": "https://example.com/x.tar.gz", "to": "vendor/x.tar.gz", "sha256": strings.Repeat("A", 64), "max_bytes": 1024}}
	j["tests"] = map[string]any{"report": "reports/junit.xml", "format": "junit"}
	j["artifact"] = map[string]any{"path": "dist/out.zip"}
	j["result"] = map[string]any{"from": "result.json"}
	spec, err := ParseJob(payload, 900*time.Second)
	if err != nil {
		t.Fatalf("ParseJob：%v", err)
	}
	if len(spec.Steps) != 1 || spec.Steps[0].Name != "build" || spec.Steps[0].Timeout != 30*time.Second || spec.Steps[0].Cwd != "sub" {
		t.Errorf("steps 解析不对：%+v", spec.Steps)
	}
	if spec.Env["A"] != "1" || spec.Secrets["NPM_TOKEN"] != "npm-token" {
		t.Errorf("env / secrets 解析不对：%+v %+v", spec.Env, spec.Secrets)
	}
	if len(spec.Fetch) != 1 || spec.Fetch[0].Sha256 != strings.Repeat("a", 64) || spec.Fetch[0].MaxBytes != 1024 {
		t.Errorf("fetch 解析不对：%+v", spec.Fetch)
	}
	if spec.Tests == nil || spec.Tests.Format != "junit" || spec.Tests.Report != "reports/junit.xml" {
		t.Errorf("tests 解析不对：%+v", spec.Tests)
	}
	if spec.Artifact != "dist/out.zip" || spec.ResultFrom != "result.json" {
		t.Errorf("artifact / result 解析不对：%q %q", spec.Artifact, spec.ResultFrom)
	}
	// 步骤缺省超时 = Runner 的配置
	spec, _ = ParseJob(job(map[string]any{"run": "true"}), 7*time.Second)
	if spec.Steps[0].Timeout != 7*time.Second {
		t.Errorf("步骤缺省超时应取 Runner 配置：%s", spec.Steps[0].Timeout)
	}
}

func TestParseJobRejects(t *testing.T) {
	long := strings.Repeat("x", maxScript+1)
	cases := map[string]map[string]any{
		"类型不对":      {"type": "x.y", "job": map[string]any{}},
		"没有 job":    {"type": "ci.job"},
		"job 不是对象":  {"type": "ci.job", "job": "x"},
		"没有步骤":      job(),
		"步骤不是对象":    job("make"),
		"步骤命令为空":    job(map[string]any{"run": "  "}),
		"步骤命令过长":    job(map[string]any{"run": long}),
		"步骤超时非法":    job(map[string]any{"run": "true", "timeout_sec": 0}),
		"步骤 cwd 越界": job(map[string]any{"run": "true", "cwd": "../x"}),
		"cwd 绝对路径":  job(map[string]any{"run": "true", "cwd": "/etc"}),
		"env 不是对象": func() map[string]any {
			p := job(map[string]any{"run": "true"})
			p["job"].(map[string]any)["env"] = "x"
			return p
		}(),
		"env 键保留": func() map[string]any {
			p := job(map[string]any{"run": "true"})
			p["job"].(map[string]any)["env"] = map[string]any{"OHPCD_TASK_ID": "x"}
			return p
		}(),
		"env 键非法": func() map[string]any {
			p := job(map[string]any{"run": "true"})
			p["job"].(map[string]any)["env"] = map[string]any{"A-B": "x"}
			return p
		}(),
		"env 值非字符串": func() map[string]any {
			p := job(map[string]any{"run": "true"})
			p["job"].(map[string]any)["env"] = map[string]any{"A": 1}
			return p
		}(),
		"secrets 标签为空": func() map[string]any {
			p := job(map[string]any{"run": "true"})
			p["job"].(map[string]any)["secrets"] = map[string]any{"T": " "}
			return p
		}(),
		"fetch 非 https": func() map[string]any {
			p := job(map[string]any{"run": "true"})
			p["job"].(map[string]any)["fetch"] = []any{map[string]any{"url": "http://example.com/x", "to": "x"}}
			return p
		}(),
		"fetch sha 非法": func() map[string]any {
			p := job(map[string]any{"run": "true"})
			p["job"].(map[string]any)["fetch"] = []any{map[string]any{"url": "https://e.com/x", "to": "x", "sha256": "zz"}}
			return p
		}(),
		"fetch 缺 to": func() map[string]any {
			p := job(map[string]any{"run": "true"})
			p["job"].(map[string]any)["fetch"] = []any{map[string]any{"url": "https://e.com/x"}}
			return p
		}(),
		"fetch 超数": func() map[string]any {
			items := make([]any, 0, maxFetch+1)
			for i := 0; i <= maxFetch; i++ {
				items = append(items, map[string]any{"url": "https://e.com/x", "to": "x"})
			}
			p := job(map[string]any{"run": "true"})
			p["job"].(map[string]any)["fetch"] = items
			return p
		}(),
		"tests 格式": func() map[string]any {
			p := job(map[string]any{"run": "true"})
			p["job"].(map[string]any)["tests"] = map[string]any{"report": "r", "format": "tap"}
			return p
		}(),
		"tests 缺报告": func() map[string]any {
			p := job(map[string]any{"run": "true"})
			p["job"].(map[string]any)["tests"] = map[string]any{"format": "json"}
			return p
		}(),
		"artifact 越界": func() map[string]any {
			p := job(map[string]any{"run": "true"})
			p["job"].(map[string]any)["artifact"] = map[string]any{"path": "../../etc/passwd"}
			return p
		}(),
	}
	for name, payload := range cases {
		_, err := ParseJob(payload, time.Minute)
		var f *Failure
		if !errors.As(err, &f) || f.IsInfra {
			t.Errorf("%s：应当是任务级失败，实际 %v", name, err)
		}
	}
}

func TestLastJSON(t *testing.T) {
	cases := []struct {
		in   string
		ok   bool
		want string
	}{
		{`{"result":{"a":1}}`, true, `{"result":{"a":1}`},
		{"step 1 ok\n{ debug }\n{\"result\":{\"b\":2},\"cost\":{}}\n", true, `{"result":{"b":2},"cost":{}`},
		{"no json here", false, ""},
		{`{"broken":}`, false, ""},
		{"trailing text", false, ""},
	}
	for _, c := range cases {
		m, ok := lastJSON(c.in)
		if ok != c.ok {
			t.Errorf("%q：ok = %v，want %v", c.in, ok, c.ok)
		}
		if ok && m["result"] == nil {
			t.Errorf("%q：解析结果不对 %v", c.in, m)
		}
	}
	// 嵌套对象 / 字符串里的括号 / 尾随噪声：都取最外层那个
	m, ok := lastJSON(`{"a":{"x":1},"result":{"k":"}"}} trailing`)
	if !ok || m["result"] == nil || m["a"] == nil {
		t.Errorf("嵌套对象解析失败：%v %v", m, ok)
	}
	m, ok = lastJSON("garbage { not json\n{}\n{\"result\":\"last\"}")
	if !ok || m["result"] != "last" {
		t.Errorf("应取最后一个顶层对象：%v %v", m, ok)
	}
	m, ok = lastJSON(`{"result":{"inner":1}}`)
	if !ok || len(m) != 1 {
		t.Errorf("不应取到内层对象：%v %v", m, ok)
	}
}

func TestSafeArtifactPath(t *testing.T) {
	for _, bad := range []string{"", "/abs", "a/../b", "..\\x", "a\\b"} {
		if got := safeArtifactPath(bad); got != "" {
			t.Errorf("%q 应当作没有产物，得到 %q", bad, got)
		}
	}
	if got := safeArtifactPath("dist/out.zip"); got != "dist/out.zip" {
		t.Errorf("相对路径应放行：%q", got)
	}
}

func TestParseReports(t *testing.T) {
	s, err := parseJSONReport(`{"tests": 10, "passed": 8, "failed": 1, "errors": 1, "skipped": 0}`)
	if err != nil || !(!s.Passed && s.Total == 10 && s.Failed == 2 && s.Errors == 1) {
		t.Errorf("json 报告解析不对：%+v %v", s, err)
	}
	s, err = parseJSONReport(`{"tests": 3, "failures": 0}`)
	if err != nil || !s.Passed {
		t.Errorf("全过的 json 报告应为 passed：%+v %v", s, err)
	}
	s, err = parseJSONReport(`[]`)
	if err == nil {
		t.Error("非对象报告应报错")
	}
	junit := `<testsuite tests="3" failures="1" errors="0" skipped="1">
	  <testcase name="a"/><testcase name="b"><failure message="x"/></testcase><testcase name="c"><skipped/></testcase>
	</testsuite>`
	s, err = parseJUnit(junit)
	if err != nil || s.Total != 3 || s.Failed != 1 || s.Skipped != 1 || s.Passed {
		t.Errorf("junit 解析不对：%+v %v", s, err)
	}
	// 截断 / 坏 XML：拒绝，而不是把 <failure> 之前的 testcase 数成通过
	var tf *Failure
	if _, err := parseJUnit(`<testsuite><testcase name="a"><failure`); !errors.As(err, &tf) {
		t.Errorf("截断的 junit 报告应当按任务级失败报错：%v", err)
	}
	// 全部跳过不算通过
	if s, err := parseJUnit(`<testsuite><testcase name="a"><skipped/></testcase></testsuite>`); err != nil || s.Passed || s.Total != 1 || s.Skipped != 1 {
		t.Errorf("全部跳过不应判通过：%+v %v", s, err)
	}
	// 注释里的标签不算
	if s, err := parseJUnit(`<testsuite><!-- <testcase name="x"><failure/></testcase> --><testcase name="a"/></testsuite>`); err != nil || s.Total != 1 || s.Failed != 0 || !s.Passed {
		t.Errorf("注释里的标签不应计数：%+v %v", s, err)
	}
	// 一个 testcase 里 failure + error 并存只算一次
	if s, err := parseJUnit(`<testsuite><testcase name="a"><failure/><error/></testcase></testsuite>`); err != nil || s.Failed != 1 || s.Total != 1 {
		t.Errorf("并存的 failure / error 不应重复计数：%+v %v", s, err)
	}
	// 声明了非 UTF-8 编码也按原字节读
	if s, err := parseJUnit(`<?xml version="1.0" encoding="windows-1252"?><testsuite><testcase name="a"/></testsuite>`); err != nil || !s.Passed {
		t.Errorf("编码声明不应导致误判：%+v %v", s, err)
	}
}

func TestFailureHelpers(t *testing.T) {
	f := Fail("x")
	if f.IsInfra || f.Error() != "x" {
		t.Errorf("Fail 不对：%+v", f)
	}
	if !Infra("y").IsInfra {
		t.Error("Infra 应标记基础设施错误")
	}
	if _, ok := AsFailure(errors.New("plain")); ok {
		t.Error("普通错误不是 Failure")
	}
	if _, ok := AsFailure(f); !ok {
		t.Error("Failure 应被识别")
	}
	d := ClipDetail(map[string]any{"a": strings.Repeat("长", 2000), "n": 1, "x": []int{1}})
	if len(d["a"].(string)) > 2010 {
		t.Errorf("长字符串应截短：%d", len(d["a"].(string)))
	}
	if d["n"] != 1 || d["x"] != "[1]" {
		t.Errorf("其它类型处理不对：%v", d)
	}
}
