// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

// 任务目录对作业是可写的，作业可以在里面放符号链接。任务层在宿主侧读写任务目录里的文件（产物、下载的文件、续做的准备）
// 一律经任务目录的根句柄（isolation.TaskDir.Root）：指向任务目录之外的链接跟不出去，读到的必须是普通文件；被拒绝时按作业失败
// 处理，说明里只有任务目录里的相对路径。这里的链接由测试代为放置（等价于作业在自己的步骤里执行 ln -s）。
// 建不了符号链接的机器（Windows 上没有特权或没开开发者模式）跳过。

import (
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// requireSymlinks 确认这台机器上建得了符号链接；建不了就跳过。
func requireSymlinks(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "absent"), filepath.Join(dir, "probe")); err != nil {
		t.Skipf("这台机器上建不了符号链接，跳过：%v", err)
	}
}

// outsideFile 在任务目录之外放一个文件，内容是 content，返回它的路径。
func outsideFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// assertJobFault：err 是作业的失败（*executor.Failure，不是基础设施错误），说明以 prefix 开头，且不带 hostPath。
func assertJobFault(t *testing.T, err error, prefix, hostPath string) {
	t.Helper()
	fault, ok := executor.AsFailure(err)
	if !ok || fault.IsInfra {
		t.Fatalf("应是作业的失败，不是基础设施错误：%v", err)
	}
	if !strings.HasPrefix(fault.Msg, prefix) {
		t.Errorf("说明应以 %q 开头：%q", prefix, fault.Msg)
	}
	if hostPath != "" && strings.Contains(fault.Msg, hostPath) {
		t.Errorf("说明里不该带链接目标在宿主机上的路径：%q", fault.Msg)
	}
}

// preparedRun 建一个已经备好任务目录的任务，返回它和收尾函数（先关根句柄再清理目录）。
func preparedRun(t *testing.T, f *fixture, id string) (*run, func()) {
	t.Helper()
	r, cleanup := newRun(f.deps, f.fc.HandOut(ciTask(id, nil)))
	var err error
	if r.dir, err = f.deps.Backend.Prepare(id); err != nil {
		cleanup()
		t.Fatal(err)
	}
	return r, func() {
		r.dir.CloseRoot()
		cleanup()
	}
}

// 产物路径上是指向任务目录之外的链接、或者是个目录：不读，按作业失败处理，说明里只有任务目录里的路径。
// 指向任务目录里面的链接照常读。
func TestOpenArtifactRejectsSymlinkOutsideTaskDir(t *testing.T) {
	requireSymlinks(t)
	f := newFixture(t)
	dir, err := f.deps.Backend.Prepare("t-artlink")
	if err != nil {
		t.Fatal(err)
	}
	defer dir.CloseRoot()
	secret := outsideFile(t, "worker.json", "SYMLINK-TEST-VALUE")
	link := filepath.Join(dir.Host, "artifact.bin")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	art, err := openArtifact(dir, "artifact.bin", 1<<20)
	if art != nil {
		art.Close()
		t.Error("指向任务目录之外的链接不该被当成产物打开")
	}
	assertJobFault(t, err, "声明的产物路径读不了：artifact.bin 指向了任务目录之外", filepath.Dir(secret))

	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(link, 0o755); err != nil {
		t.Fatal(err)
	}
	if art, err = openArtifact(dir, "artifact.bin", 1<<20); art != nil {
		art.Close()
		t.Error("目录不该被当成产物打开")
	}
	assertJobFault(t, err, "声明的产物路径读不了：artifact.bin 不是普通文件", "")

	// 指向任务目录里面的链接：读到的就是任务目录里的文件
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir.Host, "real.bin"), []byte("ARTIFACT-BODY"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.bin", link); err != nil {
		t.Fatal(err)
	}
	art, err = openArtifact(dir, "artifact.bin", 1<<20)
	if err != nil {
		t.Fatalf("指向任务目录里面的链接应能当产物读：%v", err)
	}
	defer art.Close()
	if b, err := io.ReadAll(art); err != nil || string(b) != "ARTIFACT-BODY" {
		t.Errorf("应读到链接指向的文件：%q %v", b, err)
	}
}

// 产物第一次打开之后，作业把它换成了指向任务目录之外的链接：上传重发时重新打开被拒，按作业失败处理。
func TestArtifactReopenRejectsSymlinkOutsideTaskDir(t *testing.T) {
	requireSymlinks(t)
	f := newFixture(t)
	dir, err := f.deps.Backend.Prepare("t-artreopen")
	if err != nil {
		t.Fatal(err)
	}
	defer dir.CloseRoot()
	path := filepath.Join(dir.Host, "out.bin")
	if err := os.WriteFile(path, []byte("ARTIFACT-BODY"), 0o600); err != nil {
		t.Fatal(err)
	}
	art, err := openArtifact(dir, "out.bin", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer art.Close()
	secret := outsideFile(t, "worker.json", "SYMLINK-TEST-VALUE")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, path); err != nil {
		t.Fatal(err)
	}
	again, err := art.reopen()
	if again != nil {
		if closer, ok := again.(io.Closer); ok {
			closer.Close()
		}
		t.Error("重新打开时不该顺着链接打开任务目录之外的文件")
	}
	assertJobFault(t, err, "声明的产物路径读不了：out.bin 指向了任务目录之外", filepath.Dir(secret))
}

// fetchServer 起一个只回固定内容的 https 服务（本机回环地址），把夹具的客户端换成信任它的那一个，返回基地址。
func fetchServer(t *testing.T, f *fixture, content string) string {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(content))
	}))
	t.Cleanup(srv.Close)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	client, err := protocol.New(f.fc.URL, protocol.Options{CABundle: pemBytes})
	if err != nil {
		t.Fatal(err)
	}
	f.deps.Client = client
	return srv.URL
}

// 下载：目标所在的目录、目标文件、临时的 .part 上是指向任务目录之外的链接时，不写出去；文件位置上的链接被换成新建的文件，
// 链接指向的外面文件原样不动。
func TestFetchRefusesSymlinksOutsideTaskDir(t *testing.T) {
	requireSymlinks(t)
	f := newFixture(t)
	base := fetchServer(t, f, "FETCHED-BODY")
	r, done := preparedRun(t, f, "t-fetchlink")
	defer done()
	ctx := context.Background()
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(keep, []byte("IMPORTANT-DATA"), 0o600); err != nil {
		t.Fatal(err)
	}
	untouched := func() {
		t.Helper()
		if b, err := os.ReadFile(keep); err != nil || string(b) != "IMPORTANT-DATA" {
			t.Errorf("链接指向的外面文件不该被动：%q %v", b, err)
		}
		if ents, _ := os.ReadDir(outside); len(ents) != 1 {
			t.Errorf("任务目录之外不该多出东西：outside 里有 %d 项", len(ents))
		}
	}

	if err := os.Symlink(outside, filepath.Join(r.dir.Host, "sub")); err != nil {
		t.Fatal(err)
	}
	err := r.fetch(ctx, base+"/a.txt", "sub/a.txt", executor.FetchOptions{})
	assertJobFault(t, err, "创建下载目标目录失败：sub 指向了任务目录之外", outside)
	untouched()

	if err := os.Symlink(keep, filepath.Join(r.dir.Host, "b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := r.fetch(ctx, base+"/b.txt", "b.txt", executor.FetchOptions{}); err != nil {
		t.Fatalf("目标文件的位置上是指向外面的链接时应删掉链接后新建：%v", err)
	}
	if st, err := os.Lstat(filepath.Join(r.dir.Host, "b.txt")); err != nil || !st.Mode().IsRegular() {
		t.Errorf("这个位置上现在应是新建的普通文件：%v %v", st, err)
	}
	if b, err := os.ReadFile(filepath.Join(r.dir.Host, "b.txt")); err != nil || string(b) != "FETCHED-BODY" {
		t.Errorf("新建文件的内容：%q %v", b, err)
	}
	untouched()

	if err := os.Symlink(keep, filepath.Join(r.dir.Host, "c.txt.part")); err != nil {
		t.Fatal(err)
	}
	if err := r.fetch(ctx, base+"/c.txt", "c.txt", executor.FetchOptions{}); err != nil {
		t.Fatalf(".part 的位置上是指向外面的链接时应删掉链接后新建：%v", err)
	}
	untouched()
	if b, err := os.ReadFile(filepath.Join(r.dir.Host, "c.txt")); err != nil || string(b) != "FETCHED-BODY" {
		t.Errorf("下载内容不对：%q %v", b, err)
	}
	if left, _ := filepath.Glob(filepath.Join(r.dir.Host, "*.part")); len(left) != 0 {
		t.Errorf("不该留下 .part 临时文件：%v", left)
	}
}

// 续做的准备文件（resume.json 之类）：目标、.part 上是指向任务目录之外的链接时同样不写出去。
func TestPutTaskFileReplacesSymlinkOutsideTaskDir(t *testing.T) {
	requireSymlinks(t)
	f := newFixture(t)
	r, done := preparedRun(t, f, "t-resumelink")
	defer done()
	keep := outsideFile(t, "keep.txt", "IMPORTANT-DATA")
	path := filepath.Join(r.dir.Host, ".ohpcd-ci", "resume.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(keep, path); err != nil {
		t.Fatal(err)
	}
	if err := r.putTaskFile(".ohpcd-ci/resume.json", "resume.json", []byte("{}")); err != nil {
		t.Fatalf("目标的位置上是指向外面的链接时应删掉链接后新建：%v", err)
	}
	if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() {
		t.Errorf("这个位置上现在应是新建的普通文件：%v %v", st, err)
	}
	if b, err := os.ReadFile(keep); err != nil || string(b) != "IMPORTANT-DATA" {
		t.Errorf("链接指向的外面文件不该被动：%q %v", b, err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(keep), path+".part"); err != nil {
		t.Fatal(err)
	}
	if err := r.putTaskFile(".ohpcd-ci/resume.json", "resume.json", []byte("{}")); err != nil {
		t.Fatalf(".part 的位置上是指向外面的链接时应删掉链接后新建：%v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "{}" {
		t.Errorf("写入的内容不对：%q %v", b, err)
	}
}

// countingBackend 记下后端的 Prepare 被调过几次。
type countingBackend struct {
	isolation.Backend
	prepared int
}

func (b *countingBackend) Prepare(id string) (*isolation.TaskDir, error) {
	b.prepared++
	return b.Backend.Prepare(id)
}

// 认领应答里的任务号写法不对（带空格、带斜杠和 .. 之类）：任务不开始——不建任务目录，按基础设施错误上报，说明里不回显任务号原文。
// 控制面按任务号对不上号的时候（带斜杠的任务号），上报送不到，结果记成没有上报，原因相同。
func TestInvalidTaskIDDoesNotStartTask(t *testing.T) {
	for _, c := range []struct {
		id       string
		reported bool // 控制面能不能收下这份上报
	}{{"bad id", true}, {"../outside", false}} {
		t.Run(c.id, func(t *testing.T) {
			bad := c.id
			f := newFixture(t)
			backend := &countingBackend{Backend: f.deps.Backend}
			f.deps.Backend = backend
			claim := f.fc.HandOut(&protocol.ClaimedTask{TaskID: bad, Type: config.CIJob,
				Payload: payloadOf(map[string]any{"type": "ci.job"})})
			res := Run(f.deps, claim)
			if backend.prepared != 0 {
				t.Errorf("任务号不合规时不该去建任务目录：Prepare 被调了 %d 次", backend.prepared)
			}
			if !res.IsInfra || (res.Outcome != Failed && res.Outcome != Unreported) || (c.reported && res.Outcome != Failed) {
				t.Errorf("应按基础设施错误上报：%+v", res)
			}
			if !strings.Contains(res.Err, "任务号不合规") || strings.Contains(res.Err, bad) {
				t.Errorf("说明应写明原因、不回显任务号原文：%q", res.Err)
			}
			if res.Outcome == Failed {
				if st := f.fc.State(bad); st == nil || st.Failed == nil || !st.Failed.IsInfraError || strings.Contains(st.Failed.Error, bad) {
					t.Errorf("控制面收到的应是基础设施错误、且不带任务号原文：%+v", st)
				}
			}
			if ents, _ := os.ReadDir(f.workRoot); len(ents) != 0 {
				t.Errorf("工作根目录下不该建出任何东西：%v", ents)
			}
		})
	}
}

// 作业日志只能来自任务目录之外：日志文件是指向任务目录里某个文件的链接，或者辅助目录整个被换成指向任务目录的链接，
// 都不上传。
func TestJobLogPointingIntoTaskDirNotUploaded(t *testing.T) {
	requireSymlinks(t)
	f := newFixture(t)
	r, done := preparedRun(t, f, "t-loglink")
	defer done()
	if err := os.WriteFile(filepath.Join(r.dir.Host, "forged.ndjson"), []byte("{\"v\":1,\"kind\":\"forged\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	aux := r.dir.AuxDir()
	if err := os.MkdirAll(aux, 0o700); err != nil {
		t.Fatal(err)
	}
	after := func() {
		t.Helper()
		if n := count(f.fc.Ops(), "logs"); n != 0 {
			t.Errorf("不该发出上传请求，实际 %d 次", n)
		}
	}
	link := filepath.Join(aux, "job-log.ndjson")
	if err := os.Symlink(filepath.Join(r.dir.Host, "forged.ndjson"), link); err != nil {
		t.Fatal(err)
	}
	rep, early := r.uploadJobLog(&executor.JobLog{Path: link})
	if early != nil || rep == nil || rep.Uploaded || rep.Bytes != 0 || !strings.Contains(rep.Error, "任务目录里") {
		t.Errorf("指向任务目录里的日志文件不该上传：%+v %v", rep, early)
	}
	after()

	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(aux); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(r.dir.Host, aux); err != nil {
		t.Fatal(err)
	}
	rep, early = r.uploadJobLog(&executor.JobLog{Path: filepath.Join(aux, "forged.ndjson")})
	if early != nil || rep == nil || rep.Uploaded || rep.Bytes != 0 || !strings.Contains(rep.Error, "任务目录里") {
		t.Errorf("辅助目录被换成指向任务目录的链接后不该上传：%+v %v", rep, early)
	}
	after()
}
