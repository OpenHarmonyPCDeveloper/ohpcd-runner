// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

// 直连取源码的主机名允许名单（PROTOCOL §3.23）。直连用的地址来自控制面，取源码这一步却在宿主侧、有网络：
// 名单限定工位最多向哪几台主机发请求。全部不连外网——「托管平台」是本机的 https 测试服务器（见 directFixture）。

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/testutil/fakecontrol"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// hostNotListed：地址的主机名不在允许名单里时，结果上报里的原因（不带地址）。
const hostNotListed = "取源码地址的主机名不在允许名单里"

// 缺省名单只有几个代码托管平台的主机名（gitcode.com 与 atomgit.com 是同一个平台的两个域名）：名单里的每一项都能过，别的都不行——
// 回环地址、局域网地址、名单里主机名的子域名与改了后缀的写法，以及名单里的主机名带了端口的写法（比对连端口一起比）。
func TestSourceDefaultHosts(t *testing.T) {
	want := []string{"github.com", "codeload.github.com", "atomgit.com", "gitcode.com"}
	if !reflect.DeepEqual(defaultSourceHosts, want) {
		t.Fatalf("缺省名单变了：%v（应为 %v）", defaultSourceHosts, want)
	}
	for _, h := range want {
		for _, u := range []string{"https://" + h + "/o/r/tar.gz/" + directSHA, "https://" + strings.ToUpper(h) + "/o/r.git"} {
			if p := sourceURLProblem(u, false, nil); p != "" {
				t.Errorf("%s 在缺省名单里，应当通过，实际：%q", h, p)
			}
		}
	}
	for _, h := range []string{
		"127.0.0.1", "127.0.0.1:8443", "[::1]", "[::1]:8443", "localhost", "0.0.0.0",
		"192.168.50.20", "10.0.0.1:8093", "172.16.0.1", "169.254.169.254", // 局域网地址、云平台的元数据地址
		"evil.example", "forge.github.com", "github.com.evil.example", "notgithub.com", "githubcompany.com",
		"api.github.com", "api.atomgit.com", "raw.githubusercontent.com",
		"github.com:443", "codeload.github.com:8443", "atomgit.com.", "github..com", "gitcode.com:443", "api.gitcode.com",
		"codeloa\u017fd.github.com", // 非 ASCII 的写法不参与比对（长 s 不当成 s）
	} {
		if p := sourceURLProblem("https://"+h+"/o/r/tar.gz/"+directSHA, false, nil); p != hostNotListed {
			t.Errorf("%q 不在缺省名单里，应按「主机名不在允许名单里」拒绝，实际：%q", h, p)
		}
	}
	// 别的检查排在名单前面：不是 https、带用户名口令的地址各按各的原因拒绝
	if p := sourceURLProblem("http://codeload.github.com/o/r", false, nil); p != "取源码地址不是 https 地址" {
		t.Errorf("http 地址：%q", p)
	}
	if p := sourceURLProblem("https://user:PLACEHOLDER-PW@codeload.github.com/o/r", false, nil); p != "取源码地址里带了用户名或口令" {
		t.Errorf("带用户名口令的地址：%q", p)
	}
}

// 名单内的地址照常直连：地址里写的就是缺省名单里的主机名（请求由夹具接到本机的测试服务器上，不出本机），主机名不分大小写。
// 这个工位没有追加任何主机（Deps.SourceHosts 为空）。
func TestSourceDirectHostInDefaultList(t *testing.T) {
	var hits atomic.Int32
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(d.archive)
	})
	d.deps.SourceHosts = nil
	for i, tc := range []struct{ name, url string }{
		{"codeload", "https://codeload.github.com/o/r/tar.gz/" + directSHA},
		{"不分大小写", "https://CODELOAD.GitHub.COM/o/r/tar.gz/" + directSHA},
		{"github", "https://github.com/o/r/archive/" + directSHA + ".tar.gz"},
	} {
		id := "t-host-in-" + strconv.Itoa(i)
		r, cleanup := d.run(t, id, &protocol.Source{Mode: protocol.SourceModeDirect, Provider: directProvider,
			Method: protocol.SourceMethodArchive, URL: tc.url, Fallback: protocol.SourceFallbackRelay})
		got, _, err := readSource(r, id)
		cleanup()
		if err != nil || !bytes.Equal(got, d.archive) {
			t.Errorf("%s：名单里的主机名应照常直连，实际 %d 字节 %v", tc.name, len(got), err)
			continue
		}
		rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive,
			ArchiveSha256: sha256Hex(d.archive), ArchiveBytes: int64(len(d.archive))})
		if rep.Fallback || rep.Error != "" {
			t.Errorf("%s：应记下直连成功，实际 %+v", tc.name, *rep)
		}
	}
	if n := hits.Load(); n != 3 {
		t.Errorf("测试服务器应收到 3 次请求，实际 %d 次", n)
	}
	if st := d.fc.State("t-host-in-0"); st.SourceArchiveHit != 0 {
		t.Errorf("名单内的地址不应退回控制面转发：%+v", st)
	}
}

// 名单外的地址不去取，按「直连取不到」处理：允许退回的改走控制面转发，不允许退回的是基础设施错误；
// 原因写「取源码地址的主机名不在允许名单里」，不带地址。测试服务器一次也不该被访问到。
func TestSourceDirectHostNotInList(t *testing.T) {
	var hits atomic.Int32
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write(d.archive)
	})
	d.deps.SourceHosts = nil // 只剩缺省名单
	cases := []struct{ name, url string }{
		{"回环地址（本机的测试服务器）", d.platform.URL + "/o/r/tar.gz/" + directSHA},
		{"局域网地址", "https://192.168.50.20:8443/o/r/tar.gz/" + directSHA},
		{"名单里主机名的子域名", "https://forge.github.com/o/r/tar.gz/" + directSHA},
		{"名单里的主机名带了别的端口", "https://codeload.github.com:8443/o/r/tar.gz/" + directSHA},
		{"IPv6 回环地址", "https://[::1]:8443/o/r/tar.gz/" + directSHA},
	}
	for i, tc := range cases {
		for _, fb := range []string{protocol.SourceFallbackRelay, protocol.SourceFallbackNone} {
			id := fmt.Sprintf("t-host-out-%d-%s", i, fb)
			r, cleanup := d.run(t, id, &protocol.Source{Mode: protocol.SourceModeDirect, Provider: directProvider,
				Method: protocol.SourceMethodArchive, URL: tc.url, Fallback: fb})
			got, _, err := readSource(r, id) // 读尽：转发回来的那份读过一遍，结果里才记得到摘要与字节数
			st := d.fc.State(id)
			if fb == protocol.SourceFallbackRelay {
				if err != nil || !bytes.Equal(got, d.relay) || st.SourceArchiveHit != 1 {
					t.Errorf("%s：允许退回时应改走控制面转发，实际 %v（转发 %d 次）", tc.name, err, st.SourceArchiveHit)
				}
				rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
					Fallback: true, ArchiveSha256: sha256Hex(d.relay), ArchiveBytes: int64(len(d.relay))}, hostNotListed)
				cleanReason(t, d, rep.Error)
			} else {
				expectFailure(t, err, true, hostNotListed)
				if st.SourceArchiveHit != 0 {
					t.Errorf("%s：不允许退回时不应碰控制面的取源码接口", tc.name)
				}
			}
			cleanup()
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("名单外的地址不该发出请求，测试服务器却收到了 %d 次", n)
	}
}

// 工位可以追加主机名（给自建的托管平台用）：追加之前取不到、退回；追加之后照常直连。追加不会影响缺省名单。
// 比对连端口一起、不分大小写——追加的是不带端口的 git.example.com，带端口的 git.example.com:8443 仍然不在名单里，要另列一项。
func TestSourceDirectHostAppended(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{} // 按主机名记测试服务器收到的请求
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.Host]++
		mu.Unlock()
		_, _ = w.Write(d.archive)
	})
	const path = "/o/r/tar.gz/" + directSHA
	one := func(name, rawURL string, hosts []string, direct bool) {
		t.Helper()
		d.deps.SourceHosts = hosts
		id := "t-host-add-" + name
		r, cleanup := d.run(t, id, &protocol.Source{Mode: protocol.SourceModeDirect, Provider: directProvider,
			Method: protocol.SourceMethodArchive, URL: rawURL, Fallback: protocol.SourceFallbackRelay})
		defer cleanup()
		got, _, err := readSource(r, id)
		if direct {
			if err != nil || !bytes.Equal(got, d.archive) {
				t.Errorf("%s：应直连取到，实际 %d 字节 %v", name, len(got), err)
			}
			rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeDirect,
				Method: protocol.SourceMethodArchive, ArchiveSha256: sha256Hex(d.archive), ArchiveBytes: int64(len(d.archive))})
			if rep.Fallback || rep.Error != "" {
				t.Errorf("%s：应记下直连成功，实际 %+v", name, *rep)
			}
			return
		}
		if err != nil || !bytes.Equal(got, d.relay) {
			t.Errorf("%s：不在名单里应退回控制面转发，实际 %d 字节 %v", name, len(got), err)
		}
		rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
			Fallback: true, ArchiveSha256: sha256Hex(d.relay), ArchiveBytes: int64(len(d.relay))}, hostNotListed)
		cleanReason(t, d, rep.Error)
		mu.Lock()
		defer mu.Unlock()
		if hits[hostOf(rawURL)] != 0 {
			t.Errorf("%s：名单外的地址不该发出请求", name)
		}
	}
	one("before", "https://forge.example"+path, nil, false)
	one("after", "https://forge.example"+path, []string{"forge.example"}, true)
	one("case", "https://Forge.Example"+path, []string{"FORGE.EXAMPLE"}, true)
	one("port-not-listed", "https://git.example.com:8443"+path, []string{"git.example.com"}, false)
	one("port-listed", "https://git.example.com:8443"+path, []string{"git.example.com", "git.example.com:8443"}, true)
	one("other-port", "https://git.example.com:8444"+path, []string{"git.example.com:8443"}, false)
	// 追加之后缺省名单照样有效。追加的名单里写了 IP 字面量也不起作用：地址的主机名是 IP 字面量的一律不放行，
	// 哪怕工位设置里写了同一个地址（配置那一层会把它算作配置错误，这里核对任务层自己也不认）。
	one("default-kept", "https://codeload.github.com"+path, []string{"forge.example"}, true)
	for _, ip := range []string{"127.0.0.1", "10.0.0.5:9443", "[::1]", "[::1]:8443"} {
		one("ip-extra-"+ip, "https://"+ip+path, []string{ip}, false)
	}
	one("ip-literal", d.platform.URL+path, []string{hostOf(d.platform.URL)}, false)
}

// git 方式同样受名单约束：地址的主机名不在名单里时 git 一条命令都不跑，按退回规则处理；追加之后同一个地址才会交给 git。
func TestSourceDirectGitHostNotInList(t *testing.T) {
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		t.Errorf("不应访问归档接口：%s", r.URL.Path)
	})
	const url = "https://forge.invalid/o/r"
	for _, fb := range []string{protocol.SourceFallbackRelay, protocol.SourceFallbackNone} {
		d.deps.SourceHosts = nil
		id := "t-host-git-out-" + fb
		r, cleanup := d.run(t, id, gitSource(url, fb))
		ran := 0
		r.gitRun = func(ctx context.Context, bin, dir string, args []string, stdout io.Writer) (string, error) {
			ran++
			return "", nil
		}
		body, _, err := r.fetchSource(context.Background(), id, executor.SourceSpec{Repository: "o/r", Ref: "main", Sha: directSHA})
		if body != nil {
			_ = body.Close()
		}
		if ran != 0 {
			t.Errorf("%s：名单外的地址不该交给 git，git 跑了 %d 条命令", fb, ran)
		}
		st := d.fc.State(id)
		if fb == protocol.SourceFallbackRelay {
			if err != nil || st.SourceArchiveHit != 1 {
				t.Errorf("git 方式、允许退回时应改走控制面转发：%v", err)
			}
			rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
				Fallback: true}, hostNotListed)
			cleanReason(t, d, rep.Error)
		} else {
			expectFailure(t, err, true, hostNotListed)
			if st.SourceArchiveHit != 0 {
				t.Errorf("git 方式、不允许退回时不应碰控制面的取源码接口")
			}
		}
		cleanup()
	}

	d.deps.SourceHosts = nil
	d.allow("forge.invalid")
	r, cleanup := d.run(t, "t-host-git-allowed", gitSource(url, protocol.SourceFallbackRelay))
	defer cleanup()
	ran := 0
	r.gitRun = func(ctx context.Context, bin, dir string, args []string, stdout io.Writer) (string, error) {
		ran++
		if args[0] == "rev-parse" {
			fmt.Fprint(stdout, directSHA)
		}
		return "", nil
	}
	if _, _, err := readSource(r, "t-host-git-allowed"); err != nil || ran < 2 {
		t.Errorf("追加之后应交给 git 去取，实际 git 跑了 %d 条命令，%v", ran, err)
	}
	rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodGit})
	if rep.Fallback || rep.Error != "" {
		t.Errorf("追加之后应记下直连成功，实际 %+v", *rep)
	}
}

// 真实的 git 经 https 取一次源码，带着的就是真实运行时的那一套加固配置（gitHardening，另加本机测试服务器的根证书）：
// 地址写的是缺省名单里的主机名 atomgit.com（公开仓库用 git 方式取源码的平台），这个工位没有追加任何主机；
// 测试里用 url.insteadOf 把它改写到本机的测试服务器上，那台服务器用 git 自带的 http-backend 提供一个裸仓库。
//
// 配置项的写法以 git 的文档为准，写错了 git 不认、这一项就不起作用，而直连取不到时会悄悄退回控制面转发——
// 所以要用真实的 git 取到一次来证明这套配置确实放行 https 传输。作为对照，把放行 https 的那一项换成早先写错的
// protocol.https（应当是 protocol.https.allow）：同一条命令就被 git 拒绝了。
func TestSourceDirectGitOverHTTPS(t *testing.T) {
	bare, sha := makeBareRepo(t)
	srv := gitSmartHTTP(t, bare)
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		t.Errorf("不应访问归档接口：%s", r.URL.Path)
	})
	d.deps.SourceHosts = nil
	const url = "https://atomgit.com/o/r.git"
	// 根证书用测试服务器的：Windows 上的 git 缺省用系统证书库，测试里改成读证书文件的后端（见 testSSLBackend）
	pre := append(append(append([]string{}, gitHardening...), testSSLBackend()...), "-c", "http.sslCAInfo="+platformCAPEM(t),
		"-c", "url."+srv.URL+"/repo.git.insteadOf="+url)
	if wrong := withoutConfig(pre, "protocol.https.allow"); len(wrong) != len(pre)-2 {
		t.Fatalf("gitHardening 里应当有 protocol.https.allow： %v", gitHardening)
	}
	if wrong := withoutConfig(pre, "http.followRedirects"); len(wrong) != len(pre)-2 {
		t.Fatalf("gitHardening 里应当有 http.followRedirects： %v", gitHardening)
	}
	attempt := func(id string, cfg []string) ([]byte, *protocol.ResultSource, string) {
		t.Helper()
		r, cleanup := d.run(t, id, gitSource(url, protocol.SourceFallbackRelay))
		defer cleanup()
		tail := ""
		r.gitRun = func(ctx context.Context, bin, dir string, args []string, stdout io.Writer) (string, error) {
			out, err := runGit(ctx, bin, dir, "", cfg, args, stdout)
			tail = out
			return out, err
		}
		body, _, err := r.fetchSource(context.Background(), id, executor.SourceSpec{Repository: "o/r", Ref: "main", Sha: sha})
		if err != nil {
			return nil, r.src.report(), tail
		}
		got, readErr := io.ReadAll(body)
		_ = body.Close()
		if readErr != nil {
			t.Fatalf("%s：读 git 导出的归档：%v", id, readErr)
		}
		return got, r.src.report(), tail
	}

	got, rep, tail := attempt("t-git-https", pre)
	if files := untarOf(t, got); files["hello.txt"] != "hello from repo\n" || len(files) != 1 {
		t.Errorf("应经 https 取到那个提交里的文件，实际：%v", files)
	}
	rep = expectResultSource(t, rep, protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodGit})
	if rep.Fallback || rep.Error != "" {
		t.Errorf("应记下直连成功，实际 %+v", *rep)
	}
	if st := d.fc.State("t-git-https"); st.SourceArchiveHit != 0 || st.SourceTickets != 0 {
		t.Errorf("不应碰控制面的取源码接口：%+v", st)
	}

	// 对照：放行 https 的配置项写错时，git 拒绝这种传输，直连取不到、退回控制面转发
	lost := append(withoutConfig(pre, "protocol.https.allow"), "-c", "protocol.https=always")
	got, rep, tail = attempt("t-git-https-control", lost)
	if rep == nil || rep.Mode != protocol.SourceModeRelay || !rep.Fallback {
		t.Errorf("写错的配置项放行不了 https 传输，应取不到并退回，实际 %+v", rep)
	}
	if !bytes.Equal(got, d.relay) {
		t.Errorf("对照组应改走控制面转发，实际取到 %d 字节", len(got))
	}
	if !strings.Contains(tail, "not allowed") {
		t.Errorf("对照组里 git 应当报传输不被允许，实际：%q", tail)
	}
}

// git 方式不跟随平台的跳转：git 缺省会跟着第一跳跳转走，跳到哪里不受工位控制，而允许名单只核对过最初那个地址。
// 这里让「平台」对每个请求都回 302、指到另一台服务器——那一台一次也不该被访问到；直连取不到，按规则退回控制面转发。
// 作为对照，去掉「不跟随跳转」这一项配置再跑一遍：git 就会访问到另一台服务器（说明这一项配置确实在起作用）。
func TestSourceDirectGitIgnoresRedirects(t *testing.T) {
	var elsewhere, hops atomic.Int32
	target := newPlatformServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		_, _ = w.Write([]byte("unexpected"))
	}))
	forge := newPlatformServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hops.Add(1)
		http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		t.Errorf("不应访问归档接口：%s", r.URL.Path)
	})
	d.deps.SourceHosts = nil
	d.allow("forge.example")
	const url = "https://forge.example/o/r.git"
	// 工位看到的是 https 地址；测试里用 url.insteadOf 把它改写到本机那台会跳转的「平台」上，根证书用测试服务器的
	pre := append(append(append([]string{}, gitHardening...), testSSLBackend()...), "-c", "http.sslCAInfo="+platformCAPEM(t),
		"-c", "url."+forge.URL+"/x.insteadOf="+url)
	attempt := func(id string, cfg []string) *protocol.ResultSource {
		t.Helper()
		r, cleanup := d.run(t, id, gitSource(url, protocol.SourceFallbackRelay))
		defer cleanup()
		r.gitRun = func(ctx context.Context, bin, dir string, args []string, stdout io.Writer) (string, error) {
			tail, err := runGit(ctx, bin, dir, "", cfg, args, stdout)
			if err != nil {
				t.Logf("git %v 没跑成：%v\n%s", args, err, tail) // 只在用例失败时才有用
			}
			return tail, err
		}
		got, _, err := readSource(r, id)
		if err != nil || !bytes.Equal(got, d.relay) {
			t.Errorf("%s：取不到时应退回控制面转发，实际 %d 字节 %v", id, len(got), err)
		}
		return r.src.report()
	}
	rep := attempt("t-git-redirect", pre)
	rep = expectResultSource(t, rep, protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
		Fallback: true, ArchiveSha256: sha256Hex(d.relay), ArchiveBytes: int64(len(d.relay))})
	cleanReason(t, d, rep.Error)
	if hops.Load() == 0 {
		t.Fatalf("git 没有访问「平台」，这个用例什么也没证明：%+v", *rep)
	}
	if n := elsewhere.Load(); n != 0 {
		t.Errorf("git 不该跟随跳转，另一台服务器却被访问了 %d 次", n)
	}

	// 对照组：把 http.followRedirects=false 去掉（git 缺省会跟随第一跳跳转），其余不变
	loose := withoutConfig(pre, "http.followRedirects")
	if len(loose) != len(pre)-2 {
		t.Fatalf("配置里应当有 http.followRedirects： %v", pre)
	}
	before := elsewhere.Load()
	rep = attempt("t-git-redirect-control", loose)
	_ = expectResultSource(t, rep, protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
		Fallback: true, ArchiveSha256: sha256Hex(d.relay), ArchiveBytes: int64(len(d.relay))})
	if got := elsewhere.Load() - before; got == 0 {
		t.Errorf("对照组里 git 缺省会跟随跳转，却没有访问到另一台服务器——这个对照没有说服力")
	}
}

// 换来的限时下载地址同样要过名单：私有仓库的地址到这一步才由控制面给出，主机名不在名单里时一样不去取，原因里也不带地址。
func TestSourceDirectTicketHostNotInList(t *testing.T) {
	var hits atomic.Int32
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write(d.archive)
	})
	d.deps.SourceHosts = nil // 只剩缺省名单
	// 占位的限时凭据（不是真实值）。换来的地址同样受名单约束：写 IP 字面量的、主机名不在名单里的都不去取。
	for i, base := range []string{d.platform.URL, "https://forge.example"} {
		id := "t-host-ticket-" + strconv.Itoa(i)
		ticketURL := base + "/private/o/r/tar.gz/" + directSHA + "?token=" + placeholderTicket
		d.fc.Configure(func(s *fakecontrol.Server) {
			s.SourceTicketReply = &protocol.SourceTicket{Method: protocol.SourceMethodArchive, URL: ticketURL,
				ExpiresAt: "2099-01-01T00:03:00Z", Fallback: protocol.SourceFallbackRelay}
		})
		r, cleanup := d.run(t, id, &protocol.Source{Mode: protocol.SourceModeDirect, Provider: directProvider,
			Method: protocol.SourceMethodArchive, Fallback: protocol.SourceFallbackRelay})
		got, _, err := readSource(r, id)
		if err != nil || !bytes.Equal(got, d.relay) {
			t.Errorf("换来的地址不在名单里应退回控制面转发：%s，实际 %d 字节 %v", base, len(got), err)
		}
		if st := d.fc.State(id); st.SourceTickets != 1 || st.SourceArchiveHit != 1 {
			t.Errorf("%s：应先换一次地址、再退回控制面转发：%+v", base, st)
		}
		rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
			Fallback: true, ArchiveSha256: sha256Hex(d.relay), ArchiveBytes: int64(len(d.relay))}, hostNotListed)
		cleanReason(t, d, rep.Error)
		cleanup()
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("名单外的地址不该发出请求，测试服务器却收到了 %d 次", n)
	}
}

// testSSLBackend 是测试里对 git 的加密后端的安排，只用于 Windows：那里的 git 缺省用系统证书库，不按 http.sslCAInfo
// 读文件，所以改成 openssl 后端。别的系统上不加这一项——后端随发行版不同（Ubuntu 的 git 只有 gnutls），指定了没有的
// 后端 git 会直接报错，而缺省的后端本来就按 http.sslCAInfo 读证书文件。运行时用的 gitHardening 里没有这一项。
func testSSLBackend() []string {
	if runtime.GOOS == "windows" {
		return []string{"-c", "http.sslBackend=openssl"}
	}
	return nil
}

// withoutConfig 从 git 的配置项列表里去掉某一顶（按名字），其余原样保留；只给对照用的配置用。
func withoutConfig(pre []string, name string) []string {
	out := make([]string, 0, len(pre))
	for i := 0; i < len(pre); i++ {
		if pre[i] == "-c" && i+1 < len(pre) && strings.HasPrefix(pre[i+1], name+"=") {
			i++
			continue
		}
		out = append(out, pre[i])
	}
	return out
}

// gitSmartHTTP 起一台按 git 的智能 HTTP 协议提供裸仓库的 https 测试服务器：把请求按 CGI 的约定转给 git 自带的
// http-backend，仓库在服务器上的地址是 <服务器地址>/repo.git。本机的 git 缺 http-backend 时跳过。
func gitSmartHTTP(t *testing.T, bare string) *httptest.Server {
	t.Helper()
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("本机没有 git，跳过：%v", err)
	}
	out, err := exec.Command(bin, "--exec-path").Output()
	if err != nil {
		t.Skipf("查不到 git 的执行目录，跳过：%v", err)
	}
	backend := filepath.Join(strings.TrimSpace(string(out)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		// Windows 上的可执行文件带 .exe
		if _, err := os.Stat(backend + ".exe"); err != nil {
			t.Skipf("本机的 git 没有 http-backend，跳过：%v", err)
		}
		backend += ".exe"
	}
	return newPlatformServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cmd := exec.Command(backend)
		cmd.Env = append(os.Environ(),
			"GIT_PROJECT_ROOT="+filepath.Dir(bare), "GIT_HTTP_EXPORT_ALL=1",
			"REQUEST_METHOD="+r.Method, "PATH_INFO="+r.URL.Path, "QUERY_STRING="+r.URL.RawQuery,
			"REMOTE_ADDR=127.0.0.1", "REMOTE_USER=PLACEHOLDER-USER", "SERVER_PROTOCOL=HTTP/1.1", "GATEWAY_INTERFACE=CGI/1.1")
		if v := r.Header.Get("Content-Type"); v != "" {
			cmd.Env = append(cmd.Env, "CONTENT_TYPE="+v)
		}
		if v := r.Header.Get("Content-Length"); v != "" {
			cmd.Env = append(cmd.Env, "CONTENT_LENGTH="+v)
		}
		cmd.Stdin = r.Body
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := cmd.Start(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer cmd.Wait()
		// CGI 的输出：先是一段响应头，空行之后是正文
		br := bufio.NewReader(stdout)
		status := http.StatusOK
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if line = strings.TrimRight(line, "\r\n"); line == "" {
				break
			}
			k, v, _ := strings.Cut(line, ":")
			if k, v = strings.TrimSpace(k), strings.TrimSpace(v); strings.EqualFold(k, "Status") {
				if code, err := strconv.Atoi(strings.Fields(v)[0]); err == nil {
					status = code
				}
			} else if k != "" {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(status)
		_, _ = io.Copy(w, br)
	}))
}
