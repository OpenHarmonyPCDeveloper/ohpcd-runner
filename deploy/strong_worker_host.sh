#!/usr/bin/env bash
# Linux strong 工位主机前置 + 服务安装（幂等；root 执行）。
#
# 做什么（对应 ADR-004 的 strong 三件硬条件）：
#   命名空间   装 bubblewrap；Ubuntu 24.04 起 AppArmor 默认拒绝非特权 userns，给 bwrap 单独放行
#              （/etc/apparmor.d/ohpcd-bwrap，不改全局开关 kernel.apparmor_restrict_unprivileged_userns）
#   cgroup     工位用户 loginctl enable-linger → 有自己的 user manager；Runner 用 `systemd-run --user --scope`
#              给每个任务建带 MemoryMax / CPUQuota / TasksMax 的一次性 scope（不需要 polkit——
#              系统级 transient scope 的 polkit 检查不带 unit 名，按名放行做不到，别走那条路）。
#              另给整个用户的 slice 设兜底上限（工位级）。
#   出站网络   Runner 自己做（bwrap --unshare-net，沙箱无网络；外部文件只走 host 侧 fetch 白名单）
#
# 用法：bash deploy/strong_worker_host.sh            # 在工位主机上以 root 执行
#      TICKET=票据 bash deploy/strong_worker_host.sh # 顺带把一次性注册票据写给工位用户（注册成功后 Runner 会删）
#      不给 TICKET 也可以：装完后把票据写进 /var/lib/ohpcd-runner/ticket.txt（属主工位用户，权限 0600），Runner 会自动登记
#      票据不要直接写在命令行上（TICKET=票据 会留在 shell 的历史里）：从文件读入，例如 TICKET="$(cat 票据文件)" bash deploy/…
#      bash deploy/strong_worker_host.sh remove           # 停止并卸载服务；工位用户、状态目录与工位登记保留
#      PURGE=1 bash deploy/strong_worker_host.sh remove   # 连工位用户、状态目录（含工位身份）与工位级上限一起撤销
# 二进制、bubblewrap 软件包与 AppArmor 放行配置（/etc/apparmor.d/ohpcd-bwrap）是整台主机共用的，卸载时不删。
# 票据由控制面侧签发（见控制面的文档），不要经聊天 / 日志明文传递。这台机器的主机名已经有工位记录时
# （重装、令牌丢了），票据必须为这个主机名签发
# （自定义过 RUNNER_HOSTNAME 的用它）：重新登记只认限定到这个主机名的票据，不限定的票据只够登记新主机名。
#
# Runner 是静态的原生二进制（Go，零依赖），在开发机上构建后复制到工位主机（scripts/build.sh linux-amd64），
# 缺省装在 /opt/ohpcd-runner/bin/ohpcd-runner。工位身份按主机名登记（缺省 hostname -s，同主机名重注册复用
# 原 worker_id；重注册要用为这个主机名签发的票据，并且此前签发给这台工位的令牌全部作废——常驻的 Runner
# 拿到新令牌后照常）；二进制、主机名、隔离级别都没变时重启不需要票据。
set -euo pipefail

RUNNER_USER="${RUNNER_USER:-ohpcdrunner}"
STATE_DIR="${STATE_DIR:-/var/lib/ohpcd-runner}"
RUNNER_HOME="/opt/ohpcd-runner"
RUNNER_BIN="${RUNNER_BIN:-$RUNNER_HOME/bin/ohpcd-runner}"
RUNNER_HOSTNAME="${RUNNER_HOSTNAME:-$(hostname -s)}"
# 登记级别：这台机器按 strong 工位准备，钉死 strong——自评到不了就拒绝启动（退出码 4），不悄悄降成 workspace。
ISOLATION="${ISOLATION:-strong}"
SLICE_MEM="${SLICE_MEM:-6G}"
SLICE_CPU="${SLICE_CPU:-600%}"
SLICE_TASKS="${SLICE_TASKS:-4096}"
# 每个任务的上限（传给 Runner 的环境变量）
TASK_MEM="${TASK_MEM:-2G}"
TASK_CPU="${TASK_CPU:-200%}"
TASK_TASKS_MAX="${TASK_TASKS_MAX:-512}"
CONTROL_URL="${CONTROL_URL:-http://127.0.0.1:8091}"

[ "$(id -u)" = 0 ] || { echo "请以 root 执行" >&2; exit 1; }

if [ "${1:-}" = "remove" ]; then
  # 只动这个工位自己的东西：用户级服务、遗留的任务 scope，带 PURGE 时再加上 linger、工位用户、状态目录与工位级上限。
  if [ "${PURGE:-0}" = 1 ]; then
    # 先核对要删的目标，再停服务：环境变量写错时不留下停了一半的状态。
    # 只删 /var/lib/ 之下的状态目录（先规范化路径），工位用户不能是 root。
    STATE_REAL="$(realpath -m -- "$STATE_DIR")"
    case "$STATE_REAL" in
      /var/lib/*) ;;
      *) echo "拒绝删除：状态目录 $STATE_DIR 不在 /var/lib/ 之下" >&2; exit 1 ;;
    esac
    [ "$RUNNER_USER" != root ] || { echo "拒绝：工位用户不能是 root" >&2; exit 1; }
  fi
  U="$(id -u "$RUNNER_USER" 2>/dev/null || true)"
  as_runner() { runuser -u "$RUNNER_USER" -- env XDG_RUNTIME_DIR="/run/user/$U" "$@"; }
  echo "== 停止并卸载用户级服务 ohpcd-runner.service"
  if [ -n "$U" ]; then
    as_runner systemctl --user disable --now ohpcd-runner.service >/dev/null 2>&1 || true
    # 服务停了以后还留着运行的任务作用域（ohpcd-task-<任务号>.scope）一并停掉
    for unit in $(as_runner systemctl --user list-units 'ohpcd-task-*.scope' --no-legend --plain 2>/dev/null | awk '{print $1}' || true); do
      as_runner systemctl --user stop "$unit" >/dev/null 2>&1 || true
    done
    rm -f "$STATE_DIR/.config/systemd/user/ohpcd-runner.service" "$STATE_DIR/.config/systemd/user/ohpcd-runner.service.prev"
    as_runner systemctl --user daemon-reload >/dev/null 2>&1 || true
  else
    echo "工位用户 $RUNNER_USER 不存在，没有已安装的服务"
    if [ "${PURGE:-0}" != 1 ]; then
      exit 0
    fi
  fi
  if [ "${PURGE:-0}" != 1 ]; then
    echo "已停止并卸载服务。工位用户、状态目录与工位登记都保留，重新安装后不用票据就能接着用。"
    echo "连工位用户与状态目录（含工位身份）一起删除：PURGE=1 bash $0 remove"
    exit 0
  fi
  echo "将删除 $STATE_REAL 与系统用户 $RUNNER_USER"
  if [ -n "$U" ]; then
    loginctl disable-linger "$RUNNER_USER" >/dev/null 2>&1 || true
    # 工位级上限按用户编号挂在 user-<编号>.slice 上：撤销，免得这个编号以后分给别的用户时还带着上限
    systemctl set-property "user-$U.slice" MemoryMax= CPUQuota= TasksMax= >/dev/null 2>&1 || true
    systemctl stop "user@$U.service" >/dev/null 2>&1 || true
  fi
  rm -rf "$STATE_REAL"
  [ -z "$U" ] || userdel "$RUNNER_USER"
  echo "已删除 $STATE_REAL 与系统用户 $RUNNER_USER（控制面里的工位登记记录保留，状态为离线）"
  echo "没有动：二进制 $RUNNER_BIN、bubblewrap 软件包、/etc/apparmor.d/ohpcd-bwrap。整台主机不再运行 Runner 时可以手动删除。"
  exit 0
fi

echo "== 1/6 用户与目录"
if ! id "$RUNNER_USER" >/dev/null 2>&1; then
  useradd --system --home-dir "$STATE_DIR" --create-home --shell /usr/sbin/nologin --user-group "$RUNNER_USER"
fi
install -d -m 0700 -o "$RUNNER_USER" -g "$RUNNER_USER" "$STATE_DIR" "$STATE_DIR/work"
install -d -m 0755 -o "$RUNNER_USER" -g "$RUNNER_USER" "$STATE_DIR/.config/systemd/user"
[ -x "$RUNNER_BIN" ] || { echo "缺 $RUNNER_BIN：先用 scripts/build.sh linux-amd64 构建，再把二进制复制到这个路径（或用 RUNNER_BIN= 指定位置）" >&2; exit 1; }
chmod 0755 "$RUNNER_BIN"
chmod -R a+rX "$RUNNER_HOME"
# 版本自检以工位用户的身份运行，不以 root 运行：二进制所在的路径别人写得进去时，以 root 运行它等于让别的用户以 root 执行程序
runuser -u "$RUNNER_USER" -- "$RUNNER_BIN" version

echo "== 2/6 bubblewrap"
if [ ! -x /usr/bin/bwrap ]; then
  # 只支持用 apt 的发行版（Debian / Ubuntu）。软件源索引是空的时候装不上，要先 apt-get update
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq bubblewrap >/dev/null || {
    echo "装 bubblewrap 失败：Debian / Ubuntu 上先执行 apt-get update 再重试；别的发行版请自行安装 bubblewrap" >&2
    exit 1
  }
fi
bwrap --version

echo "== 3/6 AppArmor：放行 bwrap 的非特权 userns"
if [ -d /etc/apparmor.d ] && [ "$(sysctl -n kernel.apparmor_restrict_unprivileged_userns 2>/dev/null || echo 0)" = "1" ]; then
  cat > /etc/apparmor.d/ohpcd-bwrap <<'AA'
# OHPCD Runner · Linux strong 工位前置：放行 bubblewrap 使用非特权 user namespaces。
# Ubuntu 24.04 起 kernel.apparmor_restrict_unprivileged_userns=1，非 root 的 bwrap 会被
# 「unprivileged_userns」profile 拒绝 setpcap/net_admin（loopback 起不来）。按发行版推荐的
# 做法给这一个二进制放行 userns，不改全局开关。
abi <abi/4.0>,
include <tunables/global>

profile bwrap /usr/bin/bwrap flags=(unconfined) {
  userns,
}
AA
  apparmor_parser -r /etc/apparmor.d/ohpcd-bwrap
  echo "apparmor profile loaded"
else
  echo "apparmor userns 限制未启用，跳过"
fi

echo "== 4/6 linger（工位用户要有自己的 user manager，才能建任务 scope）"
loginctl enable-linger "$RUNNER_USER"
U=$(id -u "$RUNNER_USER")
for i in $(seq 1 20); do systemctl is-active "user@$U.service" >/dev/null 2>&1 && break; sleep 0.5; done
systemctl is-active "user@$U.service"
# 工位级兜底：整个用户 slice 的上限
systemctl set-property "user-$U.slice" "MemoryMax=$SLICE_MEM" "CPUQuota=$SLICE_CPU" "TasksMax=$SLICE_TASKS" >/dev/null

echo "== 5/6 用户级 systemd 服务"
UNIT_FILE="$STATE_DIR/.config/systemd/user/ohpcd-runner.service"
[ ! -f "$UNIT_FILE" ] || cp -p "$UNIT_FILE" "$UNIT_FILE.prev"   # 回滚用：改回上一版 + restart
cat > "$UNIT_FILE" <<UNIT
[Unit]
Description=OHPCD Runner (Linux strong worker)
After=network-online.target
Wants=network-online.target

[Service]
WorkingDirectory=$STATE_DIR
ExecStart="$RUNNER_BIN" run --ticket-file "$STATE_DIR/ticket.txt"
Restart=always
RestartSec=5
Environment=OHPCD_RUNNER_URL=$CONTROL_URL
Environment=OHPCD_RUNNER_STATE_DIR=$STATE_DIR
Environment=OHPCD_RUNNER_WORK_ROOT=$STATE_DIR/work
Environment=OHPCD_RUNNER_HOSTNAME=$RUNNER_HOSTNAME
Environment=OHPCD_RUNNER_ISOLATION=$ISOLATION
Environment=OHPCD_RUNNER_MEMORY_MAX=$TASK_MEM
Environment=OHPCD_RUNNER_CPU_QUOTA=$TASK_CPU
Environment=OHPCD_RUNNER_TASKS_MAX=$TASK_TASKS_MAX
Environment=OHPCD_RUNNER_MAX_CONCURRENT=1
Environment=OHPCD_RUNNER_LOG_LEVEL=info
# 这个单元故意不带任何沙箱选项（ProtectSystem / ProtectHome / PrivateTmp / RestrictSUIDSGID /
# LockPersonality / NoNewPrivileges / RestrictNamespaces 都不要加）——实测（2026-12-01）：
#   · 用户级单元里，非特权的 user manager 实现挂载型选项（ProtectSystem 等）要先把服务放进一个
#     user namespace，bwrap 在里面就建不了自己的（Runner 进程的 AppArmor 标签是 unprivileged_userns）；
#   · seccomp 型选项（RestrictSUIDSGID / LockPersonality / RestrictNamespaces）会隐式打开 NNP，
#     而 systemd-run --scope 起的任务进程是 Runner 的子进程、继承 NNP，NNP 拦住 bwrap 在 exec 时
#     转到放行 userns 的 AppArmor 配置。
# 防护来自：专用系统用户 + 0700 状态目录 + bwrap（--cap-drop ALL）+ 任务 scope 的 cgroup 上限。

UNIT
chown -R "$RUNNER_USER:$RUNNER_USER" "$STATE_DIR/.config"
chmod 0600 "$UNIT_FILE"

echo "== 6/6 启动 / 重启"
runuser -u "$RUNNER_USER" -- env XDG_RUNTIME_DIR="/run/user/$U" systemctl --user daemon-reload
if [ -n "${TICKET:-}" ]; then
  printf '%s' "$TICKET" > "$STATE_DIR/ticket.txt"
  chown "$RUNNER_USER:$RUNNER_USER" "$STATE_DIR/ticket.txt"
  chmod 0600 "$STATE_DIR/ticket.txt"
  echo "票据已写入 $STATE_DIR/ticket.txt（注册成功后 Runner 删除）"
else
  echo "没有给 TICKET：需要登记（首次安装，或主机名 / 隔离级别变了）时，把票据写进 $STATE_DIR/ticket.txt（属主 $RUNNER_USER，权限 0600），Runner 会自动登记"
fi
SINCE="$(date '+%Y-%m-%d %H:%M:%S')"
runuser -u "$RUNNER_USER" -- env XDG_RUNTIME_DIR="/run/user/$U" systemctl --user enable --now ohpcd-runner.service >/dev/null 2>&1 || true
runuser -u "$RUNNER_USER" -- env XDG_RUNTIME_DIR="/run/user/$U" systemctl --user restart ohpcd-runner.service
# 内容级断言：进程活着不算数，日志里要看到「隔离后端已选定 … "level":"<ISOLATION>"」（auto 时级别取自评结果）。
# 用户级单元的日志按 _SYSTEMD_USER_UNIT 过滤：journalctl -u 在这台机器上匹配不到用户单元（2026-12-03 实测）。
journal() { journalctl _UID="$U" _SYSTEMD_USER_UNIT=ohpcd-runner.service --since "$SINCE" --no-pager -o cat 2>/dev/null; }
state=activating
for i in $(seq 1 30); do
  state=$(runuser -u "$RUNNER_USER" -- env XDG_RUNTIME_DIR="/run/user/$U" systemctl --user is-active ohpcd-runner.service || true)
  if journal | grep -q '隔离后端已选定'; then break; fi
  [ "$state" = failed ] && break
  sleep 0.5
done
journal | grep -aE '隔离后端|工位身份|工位已注册|票据|续期|error|配置|失败' | tail -6 | cut -c1-240
# 日志行的键值是 JSON（{"backend":"bwrap","level":"strong","max_level":"strong"}）；auto 时级别取自评结果，只要求这一行出现
line=$(journal | grep -a '隔离后端已选定' | tail -1)
if [ -z "$line" ] || { [ "$ISOLATION" != auto ] && ! printf '%s' "$line" | grep -Fq "\"level\":\"$ISOLATION\""; }; then
  echo "!! Runner 没有按 level=$ISOLATION 起来（状态：$state）。完整日志：journalctl _UID=$U --since \"$SINCE\" --no-pager" >&2
  echo "   回滚：cp $UNIT_FILE.prev $UNIT_FILE && systemctl --user daemon-reload && systemctl --user restart ohpcd-runner（以 $RUNNER_USER 身份）" >&2
  exit 1
fi
echo "完成：$RUNNER_HOSTNAME 已运行 ${line#* }"
echo "日志（root）：journalctl _UID=$U _SYSTEMD_USER_UNIT=ohpcd-runner.service -f     或以 $RUNNER_USER 身份：XDG_RUNTIME_DIR=/run/user/$U journalctl --user -u ohpcd-runner -f"
