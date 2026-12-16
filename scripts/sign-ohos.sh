#!/usr/bin/env bash
# 用 DevEco Studio 自带的 binary-sign-tool 给 ELF 自签（调试期）并写入 .permission 节——
# hap bin 方案（API ≥ 24）要求 libs/ 下的可执行文件带代码签名，装机后系统才放行执行。
#
# 用法：scripts/sign-ohos.sh <输入 ELF> <输出 ELF>
# 权限节内容在 ohos-perm.json：只能声明宿主 HAP 已申请的权限（超出则整个 HAP 安装失败）。
# 上架要换成 AGC 的二进制证书签名（不是自签）。
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
in="${1:?输入 ELF}"
out="${2:?输出 ELF}"
for d in "${DEVECO_HOME:-}" "/c/Program Files/Huawei/DevEco Studio" "/c/DevEco Studio"; do
  [ -n "$d" ] || continue
  jar="$d/sdk/default/openharmony/toolchains/lib/binary-sign-tool.jar"
  java="$d/jbr/bin/java.exe"; [ -x "$java" ] || java="$d/jbr/bin/java"
  if [ -f "$jar" ] && [ -x "$java" ]; then break; fi
  jar=""; java=""
done
if [ -z "${jar:-}" ]; then
  echo "找不到 DevEco Studio（binary-sign-tool.jar / jbr java）；设 DEVECO_HOME 指到安装目录" >&2
  exit 4
fi
to_path() { if command -v cygpath >/dev/null 2>&1; then cygpath -w "$1"; else echo "$1"; fi; }
rm -f "$out"
echo "==> 自签 $(basename "$in") → $(basename "$out")"
log="$("$java" -jar "$(to_path "$jar")" sign -inFile "$(to_path "$in")" -outFile "$(to_path "$out")" -selfSign 1 -moduleFile "$(to_path "$here/ohos-perm.json")" 2>&1 || true)"
echo "$log" | tail -3
if [ ! -s "$out" ] || ! echo "$log" | grep -qi "success"; then
  echo "binary-sign-tool 失败：" >&2; echo "$log" >&2; exit 1
fi
