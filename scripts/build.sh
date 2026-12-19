#!/usr/bin/env bash
# 交叉编译 ohpcd-runner（静态、零第三方依赖，只用标准库）。
#
# 用法：scripts/build.sh [目标] [--sign]
#   目标：ohos（缺省）| linux-arm64 | linux-amd64 | all
#     ohos         GOOS=linux GOARCH=arm64 -tags ohos：平台默认 = harmonyos / degraded / 沙箱 PATH
#     linux-*      通用 Linux：平台默认 = linux / workspace
#   --sign        ohos 目标再用 DevEco 的 binary-sign-tool 做代码签名（hap bin 方案要求，API ≥ 24），
#                 顺带写入 .permission 节（scripts/ohos-perm.json）；产物多一份 ohpcd-runner.signed
#                 缺省自签（开发期）；给出 OHPCD_SIGN_CERTFILE / OHPCD_SIGN_KEYSTORE / OHPCD_SIGN_KEYALIAS
#                 三个环境变量时改用证书签名（正式包），说明见 scripts/sign-ohos.sh
#
# 产物：dist/<目标>/ohpcd-runner（+ ohpcd-runner.signed）、SHA256SUMS、VERSION
# 版本信息经 -ldflags 注入。版本号缺省为 0.0.4（VERSION 环境变量可覆盖）；
# 构建提交号与构建时间另行注入，用来区分一次构建（工作区有改动时提交号后面加 .dirty）。
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "$here/.." && pwd)"
GO="${GO:-go}"
[ -z "${GOROOT:-}" ] || export PATH="$GOROOT/bin:$PATH"
# 模块只用标准库，构建不改动 go.mod / go.sum：缺了依赖项时直接报错，不替它补（-mod=readonly）
export CGO_ENABLED=0 GOFLAGS="${GOFLAGS:--mod=readonly}" GOTOOLCHAIN=local

target="${1:-ohos}"
case "$target" in ohos|linux-arm64|linux-amd64|all) ;; *) echo "未知目标：$target" >&2; exit 2 ;; esac
do_sign=0
for a in "$@"; do [ "$a" = "--sign" ] && do_sign=1; done

cd "$root"
commit="$(git rev-parse --short HEAD 2>/dev/null || echo unknown)"
dirty="$(git status --porcelain -- . 2>/dev/null | grep -q . && echo .dirty || true)"
version="${VERSION:-0.0.4}"
date_utc="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
ldflags="-s -w -X github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/version.Version=${version} -X github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/version.Commit=${commit}${dirty} -X github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/version.Date=${date_utc}"

build_one() {
  local name="$1" os="$2" arch="$3" tags="${4:-}"
  local out="$root/dist/$name"
  rm -rf "$out" && mkdir -p "$out"
  echo "==> 编译 $name（$os/$arch ${tags:+tags=$tags}）version=$version"
  GOOS="$os" GOARCH="$arch" $GO build -trimpath ${tags:+-tags "$tags"} -ldflags "$ldflags" -o "$out/ohpcd-runner" ./cmd/ohpcd-runner
  printf '%s\n' "$version" > "$out/VERSION"
  (cd "$out" && sha256sum ohpcd-runner > SHA256SUMS && cat SHA256SUMS)
  ls -la "$out/ohpcd-runner" | awk '{print "    大小", $5, "字节"}'
  if [ "$name" = "ohos" ] && [ "$do_sign" = 1 ]; then
    "$here/sign-ohos.sh" "$out/ohpcd-runner" "$out/ohpcd-runner.signed"
    (cd "$out" && sha256sum ohpcd-runner ohpcd-runner.signed > SHA256SUMS && cat SHA256SUMS)
  elif [ "$name" = "ohos" ]; then
    echo "    （未签名：要打进 HAP 需 --sign）"
  fi
}

case "$target" in
  ohos)        build_one ohos linux arm64 ohos ;;
  linux-arm64) build_one linux-arm64 linux arm64 ;;
  linux-amd64) build_one linux-amd64 linux amd64 ;;
  all)         build_one ohos linux arm64 ohos; build_one linux-arm64 linux arm64; build_one linux-amd64 linux amd64 ;;
esac
