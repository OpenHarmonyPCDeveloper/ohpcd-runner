// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

const defaultFetchMax = 64 << 20

// fetch：host 侧下载到任务目录——沙箱里没有网络时，外部文件只能这样进来。
//
// 只收 https；大小上限（先看 Content-Length，再按字节截）；可选 sha256 校验；先写 .part 再改名，
// 半截文件不会冒充成品。日志与错误信息里只留地址的 scheme/host/path——签名 URL 的查询串是凭证。
//
// 写任务目录一律经它的根句柄（isolation.TaskDir.Create / Rename）：目标、.part 上留下的符号链接不会被跟随到任务目录之外。
func (r *run) fetch(ctx context.Context, rawURL, to string, opts executor.FetchOptions) error {
	if ctx == nil {
		ctx = r.abort
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return executor.Fail("只允许下载 https 地址：" + safeURL(rawURL))
	}
	if _, err := resolveInside(r.dir, to); err != nil {
		return executor.Fail(err.Error())
	}
	max := opts.MaxBytes
	if max <= 0 {
		max = r.deps.FetchMaxBytes
	}
	if max <= 0 {
		max = defaultFetchMax
	}
	rel := path.Clean(to)
	if err := r.dir.MkdirAll(path.Dir(rel), 0o755); err != nil {
		return taskDirFault(err, "创建下载目标目录失败")
	}
	part := rel + ".part"
	f, err := r.dir.Create(part, 0o600)
	if err != nil {
		return taskDirFault(err, "创建下载临时文件失败")
	}
	defer func() {
		f.Close()
		_ = r.dir.Remove(part) // 成功路径上已改名，这里删不到东西
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return executor.Fail("下载地址非法：" + safeURL(rawURL))
	}
	resp, err := r.deps.Client.HTTPClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return executor.Infra("下载失败：" + safeURL(rawURL) + "：" + logx.Clip(err.Error(), 300))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return executor.Fail(fmt.Sprintf("下载返回 HTTP %d：%s", resp.StatusCode, safeURL(rawURL)))
	}
	if resp.ContentLength > max {
		return executor.Fail(fmt.Sprintf("文件超过大小上限 %d 字节：%s", max, safeURL(rawURL)))
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, max+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return executor.Infra("下载中断：" + safeURL(rawURL) + "：" + logx.Clip(err.Error(), 300))
	}
	if n > max {
		return executor.Fail(fmt.Sprintf("文件超过大小上限 %d 字节：%s", max, safeURL(rawURL)))
	}
	if opts.Sha256 != "" && !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), opts.Sha256) {
		return executor.Fail("下载文件 sha256 不符：" + safeURL(rawURL))
	}
	if err := f.Close(); err != nil {
		return executor.Infra("写入下载文件失败：" + err.Error())
	}
	if err := r.dir.Rename(part, rel); err != nil {
		return taskDirFault(err, "下载文件落位失败")
	}
	r.log.Info("task 下载完成", r.kv("bytes", n, "to", logx.Clip(to, 200))...)
	return nil
}

// taskDirFault：经任务目录的根句柄建目录、写文件失败之后，决定算谁的。
// 任务目录里的路径经符号链接指向了任务目录之外、不是普通文件、上级不是目录、没有访问权限，或者任务目录已被移走、换成了
// 符号链接：作业的失败（记成基础设施错误的话，控制面会把这个任务反复重排到期限为止）；其余（磁盘满）是基础设施错误。
func taskDirFault(err error, what string) error {
	var pe *isolation.TaskPathError
	if errors.As(err, &pe) {
		return executor.Fail(what + "：" + pe.Error())
	}
	switch {
	case errors.Is(err, isolation.ErrTaskDirMoved):
		return executor.Fail(what + "：任务目录在任务进行中被移走或替换成了符号链接，Runner 不再经它读写")
	case errors.Is(err, isolation.ErrTaskDirClosed):
		return executor.Fail(what + "：任务目录的根句柄已经关掉（任务在收尾），Runner 不再经它读写")
	}
	return executor.Infra(what + "：" + err.Error())
}

// putTaskFile 把 data 写成任务目录里的 rel：所在的目录没有就建；先写 rel 加 .part，写完再改名，半截的内容不留成
// 正式的文件。失败的原因按 taskDirFault 归类，what 写明是哪一份文件（如「resume.json」）。
func (r *run) putTaskFile(rel, what string, data []byte) error {
	if err := r.dir.MkdirAll(path.Dir(rel), 0o755); err != nil {
		return taskDirFault(err, "创建 "+what+" 所在的目录失败")
	}
	part := rel + ".part"
	f, err := r.dir.Create(part, 0o600)
	if err != nil {
		return taskDirFault(err, "写入 "+what+" 失败")
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr != nil {
		return taskDirFault(werr, "写入 "+what+" 失败")
	}
	if err := r.dir.Rename(part, rel); err != nil {
		_ = r.dir.Remove(part)
		return taskDirFault(err, what+" 落位失败")
	}
	return nil
}

// safeURL 只留 scheme://host/path：查询串可能是签名，不进日志也不进审计链。
func safeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "（地址非法）"
	}
	u.RawQuery, u.ForceQuery, u.Fragment, u.User = "", false, "", nil
	return logx.Clip(u.String(), 300)
}

// resolveInside 把「任务目录下的相对路径」解析成宿主路径；绝对路径 / 越界一律拒绝。
func resolveInside(dir *isolation.TaskDir, rel string) (string, error) {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") {
		return "", fmt.Errorf("路径必须是任务目录下的相对路径：%q", logx.Clip(rel, 200))
	}
	clean := path.Clean(rel)
	if clean == "." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("路径必须是任务目录下的相对路径：%q", logx.Clip(rel, 200))
	}
	abs := filepath.Join(dir.Host, filepath.FromSlash(clean))
	if !strings.HasPrefix(abs, dir.Host+string(os.PathSeparator)) {
		return "", fmt.Errorf("路径越界：%q", logx.Clip(rel, 200))
	}
	return abs, nil
}
