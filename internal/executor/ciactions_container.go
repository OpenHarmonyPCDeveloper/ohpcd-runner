// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// ci.actions 的作业容器与服务容器（PROTOCOL §3.13「作业容器与服务容器」）。
//
// GitHub Actions 里作业可以整个跑在容器里（jobs.<作业>.container），也可以带几个服务容器（jobs.<作业>.services）；
// 两条规则都与这里有关：必须是 Linux Runner，自托管 Runner 必须是装有 Docker 的 Linux 机器。
//
// 这一版 Runner 还不能在容器里执行作业，但容器声明不能当作没看见——那样作业会被直接派到工位上跑，
// 没有 Docker 的工位上也照样出结果，和 GitHub 上的行为对不上。所以：认出这两个键，作业用得上容器运行时而
// 这台工位没有（或者这一版执行不了）的，在 Set up job 这一步明确失败（结论 failure，步骤一个不跑，同预检）。
// 镜像名不进错误文案——它可以是由密钥求出来的。
package executor

import (
	"fmt"
	"os/exec"
	"strings"
)

// containerRuntimes：宿主上按这个顺序找容器运行时。GitHub Actions 只认 Docker；podman 留给以后真要做容器执行的时候。
var containerRuntimes = []string{"docker", "podman"}

// jobContainer 是 payload.job.container 或 payload.job.services.<名字> 现在认的部分：只有 image。
// 服务的 image 可以是空字符串——这个服务不启动（GitHub 用它写条件服务）；作业容器的 image 必须有（预检里判）。
type jobContainer struct {
	image string
}

// parseJobContainer：没写 / null → nil；镜像名字符串或带 image 的对象 → 取 image；其余形状是控制面的 bug，任务级失败。
// 对象里的其余键（credentials、env、ports、volumes、options）这一版不读。
func parseJobContainer(v any, at string) (*jobContainer, error) {
	switch c := v.(type) {
	case nil:
		return nil, nil
	case string:
		return &jobContainer{image: strings.TrimSpace(c)}, nil
	case map[string]any:
		image := ""
		if iv, present := c["image"]; present && iv != nil {
			s, ok := iv.(string)
			if !ok {
				return nil, Fail(at + ".image 必须是字符串")
			}
			image = strings.TrimSpace(s)
		}
		return &jobContainer{image: image}, nil
	}
	return nil, Fail(at + " 必须是镜像名或带 image 的对象")
}

// parseJobServices：payload.job.services 是「服务名 → 带 image 的对象」；服务名保留原样（作业里按它当主机名访问）。
func parseJobServices(v any, at string) (map[string]*jobContainer, error) {
	if v == nil {
		return nil, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, Fail(at + " 必须是对象")
	}
	out := make(map[string]*jobContainer, len(m))
	for name, s := range m {
		sm, ok := s.(map[string]any)
		if !ok {
			return nil, Fail(fmt.Sprintf("%s.%s 必须是带 image 的对象", at, name))
		}
		iv, present := sm["image"]
		if !present {
			return nil, Fail(fmt.Sprintf("%s.%s.image 缺失", at, name))
		}
		image, ok := iv.(string)
		if !ok {
			return nil, Fail(fmt.Sprintf("%s.%s.image 必须是字符串", at, name))
		}
		out[name] = &jobContainer{image: strings.TrimSpace(image)}
	}
	return out, nil
}

// needsContainerRuntime：作业容器或至少一个服务容器要启动。
func (job *actionsJob) needsContainerRuntime() bool {
	if job.container != nil && job.container.image != "" {
		return true
	}
	for _, s := range job.services {
		if s.image != "" {
			return true
		}
	}
	return false
}

// containerDeclarations：错误文案里的位置，比如 job.container、job.services（redis、nginx）。只有名字，没有镜像名。
func (job *actionsJob) containerDeclarations() string {
	var parts []string
	if job.container != nil && job.container.image != "" {
		parts = append(parts, "job.container")
	}
	names := make([]string, 0, len(job.services))
	for _, name := range sortedKeys(job.services) {
		if job.services[name].image != "" {
			names = append(names, name)
		}
	}
	if len(names) > 0 {
		parts = append(parts, "job.services（"+strings.Join(names, "、")+"）")
	}
	return strings.Join(parts, "、")
}

// containerRuntimeProblem：作业用得上容器运行时而这台工位执行不了时，返回结果文件里的 error（"unsupported: " 开头，
// 同预检里本阶段不执行的写法）；用不上，返回空串。look 在宿主上找可执行文件（不是任务子进程的 PATH）。
func containerRuntimeProblem(job *actionsJob, look func(string) (string, bool)) string {
	if !job.needsContainerRuntime() {
		return ""
	}
	found := ""
	for _, name := range containerRuntimes {
		if _, ok := look(name); ok {
			found = name
			break
		}
	}
	if found == "" {
		return clipRunes("unsupported: "+job.containerDeclarations()+"（作业容器与服务容器需要 Docker，这台工位上没有找到 "+
			strings.Join(containerRuntimes, " 或 ")+"；GitHub Actions 的规则相同：自托管 Runner 必须是装有 Docker 的 Linux 机器）", actionsMaxError)
	}
	return clipRunes("unsupported: "+job.containerDeclarations()+"（这台工位上有 "+found+
		"，但这一版 Runner 还不能在容器里执行作业）", actionsMaxError)
}

// runtimeLookup：宿主侧找容器运行时的办法；findRuntime 为空时用 exec.LookPath（同 git、node 这些宿主侧工具）。
func (e *CIActions) runtimeLookup() func(string) (string, bool) {
	if e.findRuntime != nil {
		return e.findRuntime
	}
	return func(name string) (string, bool) {
		_, err := exec.LookPath(name) // 相对 PATH 里的可执行文件（ErrDot）也不认
		return "", err == nil
	}
}
