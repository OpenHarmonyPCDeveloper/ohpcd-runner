#!/usr/bin/env bash
# 「模拟鸿蒙工位」安装 / 卸载（幂等；root 执行）。
#
# 在一台 Linux 机器上再装一个 OHPCD Runner，以鸿蒙工位的身份登记：
#   os = harmonyos、能力 = harmonyos,shell、隔离级别 = degraded——与真实鸿蒙电脑上的 Runner
#   （-tags ohos 构建）登记的三项完全一致。用来在没有真实鸿蒙电脑时跑需要鸿蒙工位的作业
#   （runs-on: [self-hosted, harmonyos]），开发和验证 Runner 与控制面的功能。
#   这不是鸿蒙设备：作业实际跑在这台 Linux 主机上，步骤里 uname -s 看到的是 Linux。
#
# 与 strong 工位（deploy/strong_worker_host.sh）互不影响：另一个系统用户、另一个状态目录、另一个服务单元；
# 已有的 strong 工位不需要重启。
#
# 用法：bash deploy/ohos_sim_worker_host.sh                 # 安装并启动（已注册过的不需要票据）
#      TICKET=票据 bash deploy/ohos_sim_worker_host.sh      # 顺带写入一次性注册票据（注册成功后 Runner 会删）
#      票据不要直接写在命令行上（会留在 shell 的历史里）：从文件读入，例如 TICKET="$(cat 票据文件)" bash deploy/…
#      bash deploy/ohos_sim_worker_host.sh remove           # 停止并卸载服务单元
#      PURGE=1 bash deploy/ohos_sim_worker_host.sh remove   # 连系统用户与状态目录一起删
# 票据由控制面侧签发（见控制面的文档；票据的属主写 <RUNNER_USER>），不要经聊天 / 日志明文传递。
#   主机名（缺省 ohos-sim-01）已经有工位记录时（重装），票据要为它签发：再加 --hostname <RUNNER_HOSTNAME>
#   （重新登记只认限定到这个主机名的票据；不限定的票据只够登记新主机名）。
#
# 可改的环境变量：SIM_RUNNER_USER（缺省 ohpcdohossim）SIM_STATE_DIR（/var/lib/ohpcd-runner-ohos-sim）
#   SIM_HOSTNAME（ohos-sim-01）SIM_CAPABILITIES（harmonyos,shell）SIM_ISOLATION（degraded）
#   CONTROL_URL（http://127.0.0.1:8091）RUNNER_BIN（/opt/ohpcd-runner/bin/ohpcd-runner）
set -euo pipefail

RUNNER_USER="${SIM_RUNNER_USER:-ohpcdohossim}"
STATE_DIR="${SIM_STATE_DIR:-/var/lib/ohpcd-runner-ohos-sim}"
RUNNER_HOSTNAME="${SIM_HOSTNAME:-ohos-sim-01}"
CAPABILITIES="${SIM_CAPABILITIES:-harmonyos,shell}"
ISOLATION="${SIM_ISOLATION:-degraded}"
CONTROL_URL="${CONTROL_URL:-http://127.0.0.1:8091}"
RUNNER_BIN="${RUNNER_BIN:-/opt/ohpcd-runner/bin/ohpcd-runner}"
UNIT="ohpcd-runner-ohos-sim.service"
UNIT_FILE="/etc/systemd/system/$UNIT"

[ "$(id -u)" = 0 ] || { echo "请以 root 执行" >&2; exit 1; }

if [ "${1:-}" = "remove" ]; then
  systemctl disable --now "$UNIT" >/dev/null 2>&1 || true
  rm -f "$UNIT_FILE"
  systemctl daemon-reload
  echo "已停止并卸载 $UNIT"
  if [ "${PURGE:-0}" = 1 ]; then
    # 只删 /var/lib/ 之下的状态目录（先规范化路径），工位用户不能是 root：环境变量写错时不动别的东西
    STATE_REAL="$(realpath -m -- "$STATE_DIR")"
    case "$STATE_REAL" in
      /var/lib/*) ;;
      *) echo "拒绝删除：状态目录 $STATE_DIR 不在 /var/lib/ 之下" >&2; exit 1 ;;
    esac
    [ "$RUNNER_USER" != root ] || { echo "拒绝删除系统用户 root" >&2; exit 1; }
    echo "将删除 $STATE_REAL 与系统用户 $RUNNER_USER"
    rm -rf "$STATE_REAL"
    id "$RUNNER_USER" >/dev/null 2>&1 && userdel "$RUNNER_USER"
    echo "已删除 $STATE_DIR 与系统用户 $RUNNER_USER（控制面里的工位登记记录保留，状态为离线）"
  fi
  exit 0
fi

echo "== 1/3 用户与目录"
if ! id "$RUNNER_USER" >/dev/null 2>&1; then
  useradd --system --home-dir "$STATE_DIR" --create-home --shell /usr/sbin/nologin --user-group "$RUNNER_USER"
fi
install -d -m 0700 -o "$RUNNER_USER" -g "$RUNNER_USER" "$STATE_DIR" "$STATE_DIR/work"
[ -x "$RUNNER_BIN" ] || { echo "缺 $RUNNER_BIN：先用 scripts/build.sh linux-amd64 构建，再把二进制复制到这个路径（或用 RUNNER_BIN= 指定位置）" >&2; exit 1; }
# 版本自检以工位用户的身份运行，不以 root 运行：二进制所在的路径别人写得进去时，以 root 运行它等于让别的用户以 root 执行程序
runuser -u "$RUNNER_USER" -- "$RUNNER_BIN" version

echo "== 2/3 系统级服务单元（按最低隔离级别运行，不建任务 scope，所以可以带常规加固选项）"
[ ! -f "$UNIT_FILE" ] || cp -p "$UNIT_FILE" "$UNIT_FILE.prev"   # 回滚用：改回上一版 + restart
cat > "$UNIT_FILE" <<UNIT
[Unit]
Description=OHPCD Runner (simulated HarmonyOS worker on Linux)
After=network-online.target
Wants=network-online.target

[Service]
User=$RUNNER_USER
Group=$RUNNER_USER
WorkingDirectory=$STATE_DIR
ExecStart="$RUNNER_BIN" run --os harmonyos --capabilities $CAPABILITIES --isolation $ISOLATION --ticket-file "$STATE_DIR/ticket.txt"
Restart=always
RestartSec=5
UMask=0077
Environment=OHPCD_RUNNER_URL=$CONTROL_URL
Environment=OHPCD_RUNNER_STATE_DIR=$STATE_DIR
Environment=OHPCD_RUNNER_WORK_ROOT=$STATE_DIR/work
Environment=OHPCD_RUNNER_HOSTNAME=$RUNNER_HOSTNAME
Environment=OHPCD_RUNNER_MAX_CONCURRENT=1
Environment=OHPCD_RUNNER_LOG_LEVEL=info
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
ReadWritePaths=$STATE_DIR
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6

[Install]
WantedBy=multi-user.target

UNIT
chmod 0644 "$UNIT_FILE"

echo "== 3/3 启动"
systemctl daemon-reload
if [ -n "${TICKET:-}" ]; then
  printf '%s' "$TICKET" > "$STATE_DIR/ticket.txt"
  chown "$RUNNER_USER:$RUNNER_USER" "$STATE_DIR/ticket.txt"
  chmod 0600 "$STATE_DIR/ticket.txt"
  echo "票据已写入 $STATE_DIR/ticket.txt（注册成功后 Runner 删除）"
fi
systemctl enable "$UNIT" >/dev/null 2>&1 || true
SINCE="$(date '+%Y-%m-%d %H:%M:%S')"
systemctl restart "$UNIT"
# 内容级断言：进程活着不算数，日志里要看到「隔离后端已选定 … "level":"<ISOLATION>"」。
journal() { journalctl -u "$UNIT" --since "$SINCE" --no-pager -o cat 2>/dev/null; }
state=activating
for i in $(seq 1 30); do
  state=$(systemctl is-active "$UNIT" || true)
  if journal | grep -q '隔离后端已选定'; then break; fi
  [ "$state" = failed ] && break
  sleep 0.5
done
journal | grep -aE '隔离后端|工位身份|工位已注册|票据|续期|error|配置|失败' | tail -6 | cut -c1-240
line=$(journal | grep -a '隔离后端已选定' | tail -1)
if [ -z "$line" ] || ! printf '%s' "$line" | grep -Fq "\"level\":\"$ISOLATION\""; then
  echo "!! Runner 没有按 level=$ISOLATION 起来（状态：$state）。完整日志：journalctl -u $UNIT --since \"$SINCE\" --no-pager" >&2
  echo "   首次安装 / 主机名 / 隔离级别变了要票据：控制面侧签发后 TICKET=票据 重跑本脚本（主机名已有工位记录时，签发票据要带 --hostname）" >&2
  echo "   回滚：cp $UNIT_FILE.prev $UNIT_FILE && systemctl daemon-reload && systemctl restart $UNIT" >&2
  exit 1
fi
echo "完成：$RUNNER_HOSTNAME 已按模拟鸿蒙工位运行 ${line#* }"
echo "日志：journalctl -u $UNIT -f"
