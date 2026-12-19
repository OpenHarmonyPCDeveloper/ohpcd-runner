# 部署与集成

[English](deployment.md) | [简体中文](deployment.zh-CN.md)

本文说明怎样把 `ohpcd-runner` 部署成常驻服务，或者由别的程序拉起：两种 Linux 安装方式、Linux `strong` 工位的隔离条件、票据与登记、直接接入 GitHub、网络自检、由宿主进程拉起或打进鸿蒙应用包的集成方式、日常运维。各参数的含义见[命令行参考](cli.zh-CN.md)与[配置参考](configuration.zh-CN.md)。

## 两种安装方式

| 方式 | 脚本 | 得到什么 |
|---|---|---|
| Linux `strong` 工位 | `deploy/strong_worker_host.sh` | 专用系统用户、bubblewrap、用户级 systemd 服务。任务在 bubblewrap 沙箱与带资源上限的 scope 里运行，沙箱没有网络 |
| 模拟鸿蒙工位 | `deploy/ohos_sim_worker_host.sh` | 另一个系统用户与系统级 systemd 服务，以 `os=harmonyos`、隔离级别 `degraded` 登记。任务实际运行在这台 Linux 主机上，用来在没有鸿蒙电脑时调试作业 |

两种方式互不影响：各自的用户、状态目录与服务单元都不同。两个脚本都要以 `root` 执行，都可以重复执行。

## 前置条件

| 条件 | 说明 |
|---|---|
| 操作系统 | 带 systemd 的 Linux；`strong` 工位另需 bubblewrap 与 `systemd-run` |
| 二进制 | 先在开发机上构建，再复制到工位主机的 `/opt/ohpcd-runner/bin/ohpcd-runner`，或用 `RUNNER_BIN` 指定路径。脚本发现二进制不存在就退出 |
| 构建环境 | Go 1.27 或更高，没有别的依赖 |
| bubblewrap | 脚本在 `/usr/bin/bwrap` 不存在时用 `apt-get` 安装；其它发行版要先自行装好，并保证 `/usr/bin/systemd-run` 存在。Runner 的 bwrap 后端在 bubblewrap 0.9.0 上验证过 |
| 票据 | 由控制面签发的一次性注册票据。首次安装，或主机名在控制面已有登记时，票据要为这个主机名签发 |
| 控制面地址 | 控制面根地址。脚本的环境变量 `CONTROL_URL` 缺省指向本机回环地址的 `8091` 端口，只连得上同一台主机上的控制面。地址只写 `http(s)://主机[:端口]`，不能带用户名与口令 |

```bash
scripts/build.sh linux-amd64     # 产物在 dist/linux-amd64/，连同 VERSION 与 SHA256SUMS
scripts/build.sh linux-arm64
```

<!-- 依据 scripts/build.sh、deploy/strong_worker_host.sh、deploy/ohos_sim_worker_host.sh、go.mod -->

## 安装

```bash
# Linux strong 工位

sudo CONTROL_URL=https://ci.example.com bash deploy/strong_worker_host.sh
sudo CONTROL_URL=https://ci.example.com TICKET="$(cat 票据文件)" bash deploy/strong_worker_host.sh

# 模拟鸿蒙工位

sudo CONTROL_URL=https://ci.example.com bash deploy/ohos_sim_worker_host.sh
sudo CONTROL_URL=https://ci.example.com TICKET="$(cat 票据文件)" bash deploy/ohos_sim_worker_host.sh
```

不给 `TICKET` 也可以：装完之后把票据写进状态目录下的 `ticket.txt`（属主是工位用户，权限 `0600`）。票据文件到位之前服务会反复重启；到位后 Runner 完成登记并删掉这个文件。票据只在 Runner 没有可用身份时才会被使用。票据不要直接写在命令行上（`TICKET=<票据>` 会留在 shell 的历史里）：像上面那样从文件读入，或者用 `ticket.txt` 的办法。

| 可以改的环境变量 | 缺省值 | 作用 |
|---|---|---|
| `CONTROL_URL` | 本机回环地址的 `8091` 端口 | 控制面根地址，脚本把它写进服务单元 |
| `TICKET` | 无 | 给了就把票据写进状态目录 |
| `RUNNER_BIN` | `/opt/ohpcd-runner/bin/ohpcd-runner` | 二进制路径 |
| `RUNNER_USER`，模拟鸿蒙工位用 `SIM_RUNNER_USER` | `ohpcdrunner`，`ohpcdohossim` | 专用系统用户 |
| `STATE_DIR`，模拟鸿蒙工位用 `SIM_STATE_DIR` | `/var/lib/ohpcd-runner`，`/var/lib/ohpcd-runner-ohos-sim` | 状态目录 |
| `RUNNER_HOSTNAME`，模拟鸿蒙工位用 `SIM_HOSTNAME` | 主机的短主机名，`ohos-sim-01` | 登记用主机名 |
| `ISOLATION`，模拟鸿蒙工位用 `SIM_ISOLATION` | `strong`，`degraded` | 登记的隔离级别 |
| `SIM_CAPABILITIES` | `harmonyos,shell` | 模拟鸿蒙工位的能力标签 |
| `SLICE_MEM`、`SLICE_CPU`、`SLICE_TASKS` | `6G`、`600%`、`4096` | 只用于 `strong` 工位：工位用户整个 slice 的上限 |
| `TASK_MEM`、`TASK_CPU`、`TASK_TASKS_MAX` | `2G`、`200%`、`512` | 只用于 `strong` 工位：每个任务的上限 |

## 脚本创建了什么

| 步骤 | `strong` 工位 | 模拟鸿蒙工位 |
|---|---|---|
| 用户 | 系统用户 `ohpcdrunner`，家目录就是状态目录，shell 为 `nologin` | 系统用户 `ohpcdohossim`，其余相同 |
| 目录 | 状态目录与 `work/`，权限 `0700`；`.config/systemd/user/`，权限 `0755` | 状态目录与 `work/`，权限 `0700` |
| bubblewrap | 没装就用 `apt-get` 安装 | 不需要 |
| AppArmor | 系统限制非特权用户命名空间时，写入并加载 `/etc/apparmor.d/ohpcd-bwrap`，只给 bwrap 放行 | 不需要 |
| 用户管理器 | `loginctl enable-linger`，让工位用户有自己的 user manager，任务才能建 scope | 不需要 |
| 工位级上限 | 给 `user-<uid>.slice` 设内存、CPU、进程数上限 | 无 |
| 服务单元 | 用户级 `ohpcd-runner.service` | 系统级 `ohpcd-runner-ohos-sim.service` |
| 票据 | 给了 `TICKET` 就写入 `ticket.txt` | 同左 |
| 启动 | 重载用户级 systemd，启用并重启服务 | 重载 systemd，启用并重启服务 |
| 断言 | 日志里必须出现 `隔离后端已选定`，且 `"level"` 与配置的级别一致，否则以非 `0` 退出并提示回滚命令 | 同左 |

<!-- 依据 deploy/strong_worker_host.sh、deploy/ohos_sim_worker_host.sh -->

## 服务单元的关键设置

| 设置 | `strong` 工位（用户级单元） | 模拟鸿蒙工位（系统级单元） |
|---|---|---|
| 单元文件 | `<状态目录>/.config/systemd/user/ohpcd-runner.service`，权限 `0600` | `/etc/systemd/system/ohpcd-runner-ohos-sim.service`，权限 `0644` |
| 启动命令 | `ohpcd-runner run --ticket-file <状态目录>/ticket.txt` | 另带 `--os harmonyos --capabilities <能力> --isolation <级别>` |
| 重启 | `Restart=always`，`RestartSec=5` | 同左 |
| 传给 Runner 的环境变量 | `OHPCD_RUNNER_URL`、`STATE_DIR`、`WORK_ROOT`、`HOSTNAME`、`ISOLATION`、`MEMORY_MAX`、`CPU_QUOTA`、`TASKS_MAX`、`MAX_CONCURRENT=1`、`LOG_LEVEL=info` | 没有 `ISOLATION`、`MEMORY_MAX`、`CPU_QUOTA`、`TASKS_MAX`，其余相同 |
| 加固选项 | 故意不带任何沙箱选项：挂载型与 seccomp 型选项都会让 bwrap 起不了非特权命名空间 | `UMask=0077`、`NoNewPrivileges=yes`、`ProtectSystem=strict`、`ProtectHome=yes`、`PrivateTmp=yes`、`ReadWritePaths=<状态目录>`、`RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6` |
| 上一版单元 | 重写之前留作 `.prev` | 同左 |

<!-- 依据 deploy/strong_worker_host.sh、deploy/ohos_sim_worker_host.sh -->

`strong` 工位的用户级单元不加沙箱选项的原因：

**这个用户单元不要加任何沙箱选项**（`ProtectSystem` / `ProtectHome` / `PrivateTmp` / `RestrictSUIDSGID` / `LockPersonality` / `NoNewPrivileges` /
`RestrictNamespaces`）。实测两条都会让 bwrap 起不了非特权命名空间：挂载型选项会让非特权的 user manager 先把服务放进一个 user namespace
（bwrap 在里面建不了自己的）；seccomp 型选项会隐式打开 NNP，而 `systemd-run --scope` 起的任务进程是 Runner 的子进程、继承 NNP，
NNP 拦住 bwrap 在 exec 时转到放行 userns 的 AppArmor 配置。防护来自专用系统用户 + 0700 状态目录 + bwrap + 任务 scope。

## 安装后的验证

| 检查 | 做法 | 期望 |
|---|---|---|
| 服务按配置的级别起来 | 看安装脚本的结果 | 以 `完成：<主机名> 已运行` 结尾 |
| 登记 | `journalctl _UID=<uid> _SYSTEMD_USER_UNIT=ohpcd-runner.service -f`；模拟鸿蒙工位用 `journalctl -u ohpcd-runner-ohos-sim.service -f` | 日志出现 `工位已注册`，状态目录里的 `ticket.txt` 已被删除 |
| 工位状态 | 以工位用户运行 `ohpcd-runner status` | 显示工位 id、租户与令牌到期时间。显示 `未注册` 时会附带原因 |
| 隔离自评 | `ohpcd-runner self-check` | 最后一行是 `结论：可以当工位` |
| 网络 | `ohpcd-runner netcheck --url https://ci.example.com` | 最后一行是 `ok=true` |

用户级单元的日志要用 `_UID` 与 `_SYSTEMD_USER_UNIT` 过滤，`journalctl -u` 匹配不到它。以工位用户操作服务时带上 `XDG_RUNTIME_DIR=/run/user/<uid>`，例如：

```bash
runuser -u ohpcdrunner -- env XDG_RUNTIME_DIR=/run/user/<uid> systemctl --user restart ohpcd-runner
```

## 升级与卸载

| 事项 | 做法 |
|---|---|
| 升级 | 用新构建的二进制覆盖 `/opt/ohpcd-runner/bin/ohpcd-runner`，然后重跑安装脚本，或按上一条命令重启服务 |
| 升级时的票据 | 主机名、OS、协议版本、隔离级别、任务类型、能力、并发都没有变时不需要票据。新二进制记录的协议版本与已保存的身份不同时，要带票据重新登记 |
| 回滚单元文件 | 把 `.prev` 复制回原文件，执行 `daemon-reload`，再重启服务 |
| 卸载模拟鸿蒙工位 | `sudo bash deploy/ohos_sim_worker_host.sh remove` 停止并删除服务单元。加 `PURGE=1` 时连同状态目录与系统用户一起删除；状态目录不在 `/var/lib/` 之下时脚本拒绝删除 |
| 卸载 `strong` 工位 | `sudo bash deploy/strong_worker_host.sh remove` 停止服务、停掉遗留的任务作用域并删除服务单元。工位用户、状态目录与工位登记保留，之后重跑安装脚本不需要票据。加 `PURGE=1` 时还撤销 linger 与工位级上限，并删除状态目录与系统用户；状态目录不在 `/var/lib/` 之下时脚本拒绝删除 |
| 卸载后留下的东西 | 两个安装脚本都不删二进制、bubblewrap 软件包和 `/etc/apparmor.d/ohpcd-bwrap`，它们由同一台主机上的 Runner 共用。整台主机不再运行 Runner 时手动删除 |

卸载不会删除控制面里的工位登记记录，工位在那里显示为离线。

## 控制面不在本机时的要求

| 要求 | 说明 |
|---|---|
| 协议 | 控制面地址必须用 `https`，否则 Runner 以配置错误退出（退出码 `4`）。只在隔离的网络里做测试时，才用 `--allow-insecure-http` 放行明文 `http` |
| 证书 | 证书要能被工位主机的系统根证书校验，或者用 `OHPCD_RUNNER_CA_BUNDLE` 指定根证书 PEM 文件。地址写证书对应的域名，不写 IP |
| 路径转发 | Runner 自己在地址后面加 `/v1/...`，反向代理要原样转发这些路径 |
| 重定向 | Runner 不跟随重定向，地址要写最终地址 |
| 连接方向 | Runner 只主动连接控制面，工位不需要入站端口。Runner 不使用 `HTTP_PROXY`、`HTTPS_PROXY`，工位主机必须能直接连到控制面 |
| 安装前自检 | 在工位主机上、以运行 Runner 的同一个用户执行 `ohpcd-runner netcheck --url https://ci.example.com`。它只做解析、连接与握手，不发请求，所以不检查路径转发与控制面是否正常 |
| 安装脚本 | 用 `CONTROL_URL` 把地址传给脚本，脚本把它写进服务单元的 `Environment=OHPCD_RUNNER_URL=…` |

控制面用私有 CA 签发证书时，除了安装前给 `netcheck` 指定根证书文件，还要让服务单元里的 Runner 也用它。以工位用户打开单元的覆盖配置：

```bash
runuser -u ohpcdrunner -- env XDG_RUNTIME_DIR=/run/user/<uid> systemctl --user edit ohpcd-runner
```

写入下面两行后保存，再重启服务。根证书文件要放在工位用户读得到的位置。

```ini
[Service]
Environment=OHPCD_RUNNER_CA_BUNDLE=/etc/ohpcd-runner/ca.pem
```

## Linux strong 工位的隔离条件

| 硬条件 | 实现 |
|---|---|
| 命名空间 | `bwrap --unshare-user/pid/net/ipc/uts --unshare-cgroup-try --cap-drop ALL --disable-userns`；只读绑定 `/usr` 等系统目录，`/etc` 是合成的（不带主机账号），只有 `/work`（一次性目录）与 `/tmp`（tmpfs）可写 |
| cgroup 上限 | 每个任务一个 `systemd-run --user --scope`：`MemoryMax` / `MemorySwapMax=0` / `CPUQuota` / `TasksMax`。scope 内进程在进沙箱前把实际 cgroup 与上限写到证据文件，随最后一次进度上报进审计链 |
| 出站网络 | `--unshare-net`：沙箱里只有 loopback。按域名放行的出站代理做好之前，要联网的作业不由 strong 工位承接 |

沙箱里的任务目录挂在 `/work`：任务进程眼里的路径（命令参数、环境变量里的路径）只能是沙箱内的，Runner 进程眼里的宿主路径在沙箱里不存在。

Runner 靠沙箱里的启动信号区分「沙箱没搭起来」与「作业失败」：沙箱里先运行一小段 shell，往 3 号描述符写一个字节，再 `exec` 作业命令（进程号、参数、环境、工作目录、输入输出都不变）。
收到这个信号之后的失败都算作业的，标准错误里以 `bwrap: ` 开头的行不再作为依据，作业自己打印这种行冒充不了沙箱启动失败。
作业进程因此多看到一个打开的描述符（3 号），绝大多数作业不受影响。
启动自检确认收得到这个信号才这样判断；收不到时退回按标准错误里的 bwrap 报错行判断，自评说明里写明这时作业自己打印的 `bwrap: ` 行仍会被当成沙箱启动失败。
这一项已在 bubblewrap 0.9.0 上验证。

## 票据与登记

注册：控制面侧签发一枚票据到文件 → Runner 读到就注册，**注册成功即删掉文件**（票据是一次性的，不在磁盘上留）。

```bash
# 控制面一侧：签发一枚票据写到文件（签发方法见控制面的文档），文件权限 0600、属主是工位用户

# 工位主机

sudo systemctl --user -M ohpcdrunner@ restart ohpcd-runner   # 或等 Restart=always 自己来
```

工位令牌 24 小时有效，自动续期（协议 §3.12）；续期链有上限（控制面 `worker_token_max_lineage_days`，缺省 30 天，0 = 不封顶），从最近一次凭票据注册算起。链到期时续期得到 401，Runner 清掉身份去找票据：
`ticket.txt` 里有就用它重新注册（开新的链），没有就退出码 5——`Restart=always` 每 5 秒重试一次，票据放进去即恢复。
**票据只在 Runner 没有可用身份时才被消费**：身份有效时放进去的票据会原样留着（缺省 60 分钟后过期），重启也不会拿它注册。
想让链到期不断线：到期前签一枚有效期盖过到期时刻的票据（签发时指定有效期）放进文件，Runner 到时自己接上。
二进制没变、登记参数（主机名 / 隔离级别 / 任务类型 / 能力 / 并发）没变时，重启不需要票据。

## 模拟鸿蒙工位

没有真实鸿蒙电脑时，可以在一台 Linux 机器上再装一个 Runner，**以鸿蒙工位的身份登记**：`os = harmonyos`、能力 `harmonyos,shell`、隔离级别 `degraded`，
与真实鸿蒙电脑上的 Runner（`-tags ohos` 构建）登记的三项一致。用来跑 `runs-on: [self-hosted, harmonyos]` 的作业，开发和验证 Runner 与控制面的功能。
它不是鸿蒙设备：作业实际跑在这台 Linux 主机上，步骤里 `uname -s` 看到的是 Linux，鸿蒙专属的工具链 / hdc 一概没有。

- 缺省值：系统用户 `ohpcdohossim`、状态目录 `/var/lib/ohpcd-runner-ohos-sim`、主机名 `ohos-sim-01`、二进制 `/opt/ohpcd-runner/bin/ohpcd-runner`
  （可用 `SIM_RUNNER_USER` / `SIM_STATE_DIR` / `SIM_HOSTNAME` / `RUNNER_BIN` 等环境变量改）。与 strong 工位是另一个用户、另一个目录、另一个单元，互不影响。
- 服务单元是系统级的 `ohpcd-runner-ohos-sim.service`：它按最低隔离级别运行、不建任务 scope，所以可以带常规的加固选项（与上面的用户单元不同）。
- 票据由控制面侧签发，写法同 strong 工位，票据的属主写 `ohpcdohossim`，缺省 60 分钟有效。
- 让它领到任务还有一步在控制面：仓库的最低隔离级别缺省是 `strong`，鸿蒙工位（模拟的也好、真实的也好）自评是 `degraded`，领不到。做集成测试时，经
  `PATCH /v1/repo-access/{repo_id}` 把这一个仓库的 `min_isolation_level` 临时调到 `degraded`，跑完调回。

## 直接接入 GitHub

以 GitHub 为任务来源时，Runner 向一个 GitHub 仓库登记成自托管 runner（self-hosted runner），这个仓库的工作流的作业就在这台机器上运行，不经过控制面。这一部分是实验性的；已经核对过什么、还没有核对什么，见[架构](architecture.zh-CN.md)第 10 节与[已知限制](known-limitations.zh-CN.md)。

能改这个仓库的工作流的人，都能在这台机器上运行代码。只向自己信任的仓库登记，并给这个 runner 一个专用的标签，让仓库里的工作流只有写明这个标签时才会选中它。

| 条件 | 说明 |
|---|---|
| 二进制 | 与接入控制面用的是同一个二进制，不需要别的文件 |
| 网络 | 这台机器能经 HTTPS 连到 `github.com`、`api.github.com`、`codeload.github.com` 与 GitHub 的 Actions 各项服务。前三个可以用 `ohpcd-runner netcheck --host github.com --host api.github.com --host codeload.github.com` 检查 |
| 登记令牌 | 由仓库管理员在仓库的 *Settings → Actions → Runners → New self-hosted runner* 页面生成，一小时后失效 |
| 状态目录 | 这个 runner 专用的一个目录，运行 Runner 的用户可写。两个 Runner 不能共用一个工作目录：它们各自在启动时清理工作目录里留下的任务目录 |

```bash
# 1. 放登记令牌文件的目录，只有运行 Runner 的用户能进
install -d -m 0700 /var/lib/ohpcd-runner-github
# 用编辑器把令牌写进 /var/lib/ohpcd-runner-github/registration.token（只有一行）
chmod 0600 /var/lib/ohpcd-runner-github/registration.token

# 2. 登记。登记成功后令牌文件即被删除
ohpcd-runner github register --repo https://github.com/<所有者>/<仓库> --name <名字> --labels <标签> --token-file /var/lib/ohpcd-runner-github/registration.token --state-dir /var/lib/ohpcd-runner-github

# 3. 等待作业并逐个执行，一次一个
ohpcd-runner github run --state-dir /var/lib/ohpcd-runner-github
```

登记结果保存在状态目录的 `github.json` 里，在这个 runner 被删除之前一直可用，所以 `github run` 不需要令牌。第 2 步之后，仓库的 *Runners* 页面上会列出这个 runner；第 3 步开始运行后，它在那里显示为空闲。

工作流按标签选用这个 runner。不带 `--labels` 时，runner 有 `self-hosted`、所在平台的标签（鸿蒙电脑的构建是 `HarmonyOS`，其余是 `Linux`、`macOS` 或 `Windows`，可用 `--os-label` 改）与架构标签（`X64`、`ARM64` 等）。GitHub 只认 `Linux`、`Windows`、`macOS` 三个名字是系统标签，`HarmonyOS` 按自定义标签登记。带了 `--labels harmonyos` 时，工作流里这样选用它：

```yaml
jobs:
  build:
    runs-on: [self-hosted, harmonyos]
    permissions: contents: read      # 私有仓库要写这一行，否则检出时得到 403
    steps:
      - uses: actions/checkout
      - run: |
          make test
        shell: sh                   # 鸿蒙电脑上没有 bash，步骤要写 shell: sh
```

- **守护**：`github run` 收到 `SIGINT` 或 `SIGTERM` 后，等正在运行的作业结束、结果报完，以退出码 `0` 退出。退出码 `2`、`4` 表示参数或本地环境不对，重启没有用。退出码 `3` 表示 GitHub 不再接受这个 runner，或者 Runner 在连续多次调用失败之后放弃了；运行记录里写了是哪一种。runner 在仓库里被删除之后，先执行 `github forget`，再重新登记。
- **隔离**：`github run` 缺省用工作目录后端，因为作业步骤通常要联网。这时作业进程与 Runner 是同一个系统用户，读得到 `github.json`。要求作业进程读不到它时加 `--isolation strong`；这时作业步骤不能联网。工作目录后端登记的级别是它在本地如实达到的级别，鸿蒙电脑上是 `degraded`；那里不要显式写 `--isolation workspace`，那是配置错误。`--work-root` 写成相对路径时，按启动 Runner 时的当前目录换成绝对路径。
- **状态与日志**：`--events` 与 `--log-file` 对 `github run` 的含义同 `run`：带 `--events` 时状态变化逐行 JSON 写到标准输出（事件见命令行参考），带 `--log-file` 时运行记录写进文件。把它嵌在别的程序里、由那个程序显示状态时用这两个参数。
- **移除**：先在仓库的 *Runners* 页面删除这个 runner，再执行 `ohpcd-runner github forget --state-dir <状态目录>`。`github forget` 只删除 `github.json`；在 GitHub 上删除之前，这个 runner 仍登记在那里。

把它跑成服务的单元可以这样写：

```ini
[Service]
ExecStart=/opt/ohpcd-runner/bin/ohpcd-runner github run --state-dir /var/lib/ohpcd-runner-github
Restart=on-failure
RestartSec=5
RestartPreventExitStatus=2 4
```

<!-- 依据 cmd/ohpcd-runner/github.go、cmd/ohpcd-runner/github_run.go、internal/ghsource/register.go、internal/ghsource/store.go、internal/ghjob/ghjob.go -->

## 网络自检

工位连不上控制面时，先用它在**工位本机、以运行 Runner 的同一个用户**跑一遍，把输出交给运维：

```bash
ohpcd-runner netcheck --url https://control.example.com           # 检查控制面地址：域名解析、TCP 连接、TLS 握手（只握手，不发请求）
ohpcd-runner netcheck --host git.example.com --host mirrors.example.com:8443   # 直连取源码要访问的主机（缺省端口 443）
ohpcd-runner netcheck --ca-bundle /path/to/ca.pem                 # 与 Runner 用同一个根证书文件；缺省取 OHPCD_RUNNER_CA_BUNDLE
ohpcd-runner netcheck                                               # 不带参数：只看根证书这一部分
```

输出是一行一个「键=值」，没通过的项以 `_error` 结尾并带原因。退出码：`0` 全部通过，`1` 有没通过的项，`2` 用法错误。

| 键 | 含义 |
|---|---|
| `system_roots` | 标准库读到的系统根证书个数；`unknown` 表示根证书在系统密钥库里、数量读不到（Windows、macOS），此时另有一行 `system_roots_note` |
| `ssl_cert_file` / `ssl_cert_dir` | 环境变量 `SSL_CERT_FILE` / `SSL_CERT_DIR` 的取值；`unset` 表示没有设置（设置了会把根证书的来源改到别处） |
| `cert_sources` | 一共有几个位置提供了证书 |
| `cert_source_N_path` / `_dir` / `_files` / `_certs` | 第 N 个来源：路径；是目录时列出文件数；里面有多少个证书 |
| `cert_source_N_error` | 这个位置读不了及原因 |
| `trust` | 之后握手信任的是谁：`system`（系统根证书）或 `ca-bundle`（`--ca-bundle` 指定的文件） |
| `ca_bundle` / `ca_bundle_certs` / `ca_bundle_error` | 根证书文件的路径、里面有多少个证书；读不了或里面没有证书时是 `ca_bundle_error` |
| `roots_ok` | 握手要信任的根证书是否可用。`false`（一行 `roots_ok=没有读到系统根证书…`）表示到控制面的 `https` 连接会握手失败，按提示用 `--ca-bundle` 指定根证书文件；`skipped` 表示数量读不到、无法判断 |
| `checks` | 一共检查了几个地址 |
| `check_N_kind` / `check_N_target` | 第 N 个地址的种类（`url` / `host`）与规范化后的写法（只有协议、主机、端口） |
| `check_N_error` | 地址写法不合法及原因（只说哪一部分不对，不回显地址本身） |
| `check_N_dns` / `check_N_addresses` | 域名解析的结果与解析到的地址个数；地址本身写的就是 IP 时 `dns` 为 `skipped` |
| `check_N_connect` | TCP 连接是否建立；前面一项没通过时为 `skipped` |
| `check_N_tls` | TLS 握手结果（`ok TLS 1.3` 这样，带协商出的版本）；`http` 地址为 `skipped` 并有一行 `check_N_tls_note` |
| `check_N_*_error` | 这一步没通过的原因（超时的会写明「超时」）；前面一项没通过时后面的项不再检查 |
| `failed` / `ok` | 没通过的项数与总结论 |

自检不做的事：不发 HTTP 请求（不检查路径、反向代理转发、控制面是否正常），不验证注册票据与令牌。握手校验用的是地址里的主机名，
所以控制面地址写 IP 而证书是发给域名的时候，自检与 Runner 都会握手失败——地址应当写证书对应的域名。

## 由宿主进程拉起

把二进制当子进程拉起来即可——Linux 服务、容器、桌面应用都一样：

1. **票据**：在控制面一侧签发一枚一次性票据（签发方法见控制面的文档），放进宿主给的文件（普通文件、权限 0600、不超过 4 KiB；不是这样的文件 Runner 不读，按需要新票据处理，退出码 `5`）。
2. **拉起**：`ohpcd-runner run --url <控制面> --state-dir <dir> --work-root <dir>/work --ticket-file <dir>/ticket --log-file <dir>/logs/runner.log --events`
   环境变量从零给（Runner 只需要 PATH；`OHPCD_RUNNER_*` 一个都不要透传）。票据 / 令牌不收命令行裸参数（argv 在 ps 里人人可见）。
   `--url` 的协议：控制面在本机（`127.0.0.0/8`、`::1`、`localhost`）时 `http` 即可；不在本机时必须是 `https`，否则 Runner 以配置错误
   （退出码 `4`）退出，不会往外连。隔离网络里的测试环境确有需要时加 `--allow-insecure-http` 明确放行（启动时打一条警告日志）。
3. **看护**：退出码 `5` = 要票据（别重启，换票据文件再拉）；其它退出按 5s 起步退避重启；`SIGTERM` 会排空在跑的任务
   （以基础设施错误退回队列，不计次）后再退出，最多等 `--drain`（缺省 30s）。
4. **令牌自动续期，票据只在续期链到期时才要**：工位令牌 24h 有效，剩余不足服务端的 `renew_before_sec`（6 小时）时 Runner 自己续
   （`token_renewed` 事件），不需要票据。只有三种情况才要人：令牌已过期（工位停机超过 24h）、被吊销、续期链到期（上限由控制面配置，
   缺省 30 天）——
   此时 Runner 清掉身份：票据文件在就用它重新注册，不在就以退出码 `5` 退出，换一张新票据再拉。身份有效时放的票据不会被消费。
5. **登记参数变了要重新注册**：主机名 / OS / 协议版本 / 隔离级别 / 任务类型 / 能力 / 并发任一变化，`status` 会报 `needs_register` 并给出原因——
   控制面那边存的还是旧登记，必须带票据重新注册（`register` 或直接 `run`）。

宿主要做的事：配置经命令行参数或配置给出（不要把自己的环境变量透传给 Runner）、监听票据文件、退避重启、退出前排空。注册成功后 Runner 会删掉票据文件。

## 打进鸿蒙应用包

鸿蒙电脑上的 Runner 作为应用的内嵌可执行文件，由宿主应用作为子进程拉起：用 `scripts/build.sh ohos --sign` 构建并签名（开发期自签；正式包用证书签名，见[开发指南](development.zh-CN.md)），这个构建的平台默认值是 `os=harmonyos`、能力 `harmonyos,shell`、隔离级别 `degraded`。票据由宿主经文件交给 Runner，工位令牌可以由宿主应用经身份通道（`--identity-fd`）保管。

把二进制放进应用模块（API 24 及以上）：

1. **放置**：已签名的 ELF 放模块的 `libs/arm64-v8a/ohpcd-runner/ohpcd-runner`。
2. **声明**：`module.json5`
   ```json5
   "compressNativeLibs": false,
   "executableBinaryPaths": [{ "path": "libs/arm64-v8a/ohpcd-runner/ohpcd-runner" }],
   "requestPermissions": [
     { "name": "ohos.permission.INTERNET" },                 // 与 bin 的 .permission 节一致
     { "name": "ohos.permission.ALLOW_EXTERNAL_NATIVE_CODE" } // 运行内嵌可执行文件的前提
   ]
   ```
3. **打包**：模块级 `build-profile.json5` **顶层** `buildOption.nativeLib.collectAllLibs: true`
   （写进 `buildOptionSet` 会被默认构建静默跳过：.so 照常进包、bin 全部丢失而构建照样成功）。
4. **拉起**：安装后在 `/data/storage/el1/bundle/libs/arm64/ohpcd-runner/ohpcd-runner`（abi 归一化，无 `-v8a`；
   两个候选路径都探测最稳），由应用的主进程直接启动。bundle 目录只读——状态、日志、任务目录全放应用沙箱。

构建脚本里这一步要**幂等 + 硬停 + 出包后断言**：源码指纹变了才重编（签名每次产出的字节都不同，重编意味着清缓存、全量重打包）；
嵌入失败就中止；出包后断言 HAP 里有 runner ELF、`module.json` 已声明，不满足不装机。

## 日常运维

```bash
ohpcd-runner self-check                       # 隔离自评，最后一行是结论；`--json` 打印 JSON，`--url` 另探测控制面
ohpcd-runner status                           # 身份与配置（不打印令牌）
journalctl _UID=<uid> _SYSTEMD_USER_UNIT=ohpcd-runner.service -f   # root 看工位用户服务的日志（用户单元没有系统单元名，-u 匹配不上）
XDG_RUNTIME_DIR=/run/user/<uid> journalctl --user -u ohpcd-runner -f  # 以 ohpcdrunner 身份
runuser -u ohpcdrunner -- env XDG_RUNTIME_DIR=/run/user/<uid> systemctl --user restart ohpcd-runner
```

日志：一行一条 `时间 级别 消息 {字段}`；敏感值全部遮蔽为 `***`。

## 相关文档

[命令行参考](cli.zh-CN.md) · [配置参考](configuration.zh-CN.md) · [作业运行约定](job-runtime.zh-CN.md) · [排障](troubleshooting.zh-CN.md) · [协议](../protocol/PROTOCOL.md)（[英文](../protocol/PROTOCOL.en.md)） · [架构](architecture.zh-CN.md) · [设计记录](adr/README.md)（[英文](adr/README.en.md)）
