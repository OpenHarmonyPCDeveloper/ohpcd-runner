#!/usr/bin/env bash
# 用 DevEco Studio 自带的 binary-sign-tool 给 ELF 做代码签名，并写入 .permission 节——
# hap bin 方案（API ≥ 24）要求 libs/ 下的可执行文件带代码签名，装机后系统才放行执行。
#
# 用法：scripts/sign-ohos.sh <输入 ELF> <输出 ELF>   签名，模式见下
#       scripts/sign-ohos.sh --check <ELF>            只查看签名，输出一行 signature: self-sign | certificate | none
#
# 两种模式：
#   自签（缺省，开发期）：不带证书参数时用 -selfSign 1。可调试的开发构建用。
#   证书签名（正式包）：同时给出下面三个环境变量时启用，用的是与应用包同一份签名材料——
#     OHPCD_SIGN_CERTFILE    证书链文件（.cer，实体证书在前，其后是中间 CA 与根证书）
#     OHPCD_SIGN_KEYSTORE    密钥库文件（.p12）
#     OHPCD_SIGN_KEYALIAS    密钥别名
#     OHPCD_SIGN_KEYPWD、OHPCD_SIGN_KEYSTOREPWD    口令（可省）
#   口令只经环境变量交给签名工具，不写进日志。三个变量缺任何一个都直接报错，不退回自签：
#   正式包里混进自签的程序，装到电脑上以后应用不能执行它。
#
# 权限节内容在 ohos-perm.json：只能声明宿主 HAP 已申请的权限（超出则整个 HAP 安装失败）。
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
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

# 输出一行 signature: self-sign | certificate | none
signature_of() {
  local info
  info="$("$java" -jar "$(to_path "$jar")" display-sign -inFile "$(to_path "$1")" 2>&1 || true)"
  if echo "$info" | grep -q -F "code signature is not found"; then echo none
  elif echo "$info" | grep -q -F "self-sign"; then echo self-sign
  else echo certificate; fi
}

if [ "${1:-}" = "--check" ]; then
  [ -n "${2:-}" ] && [ -f "$2" ] || { echo "用法：$0 --check <ELF>" >&2; exit 2; }
  mode="$(signature_of "$2")"
  echo "signature: $mode"
  [ "$mode" != none ] || exit 3
  exit 0
fi

in="${1:?输入 ELF}"
out="${2:?输出 ELF}"
cert="${OHPCD_SIGN_CERTFILE:-}"; store="${OHPCD_SIGN_KEYSTORE:-}"; alias_name="${OHPCD_SIGN_KEYALIAS:-}"
key_pwd="${OHPCD_SIGN_KEYPWD:-}"; store_pwd="${OHPCD_SIGN_KEYSTOREPWD:-}"

mode=self-sign
if [ -n "$cert" ] || [ -n "$store" ] || [ -n "$alias_name" ]; then
  [ -n "$cert" ] && [ -n "$store" ] && [ -n "$alias_name" ] || {
    echo "证书签名要同时给出 OHPCD_SIGN_CERTFILE、OHPCD_SIGN_KEYSTORE、OHPCD_SIGN_KEYALIAS；不退回自签" >&2; exit 5; }
  [ -f "$cert" ] || { echo "证书链文件不存在：OHPCD_SIGN_CERTFILE" >&2; exit 5; }
  [ -f "$store" ] || { echo "密钥库文件不存在：OHPCD_SIGN_KEYSTORE" >&2; exit 5; }
  mode=certificate
fi

args=(sign -inFile "$(to_path "$in")" -outFile "$(to_path "$out")" -moduleFile "$(to_path "$here/ohos-perm.json")")
if [ "$mode" = certificate ]; then
  echo "==> 证书签名 $(basename "$in") → $(basename "$out")"
  args+=(-keyAlias "$alias_name" -signAlg SHA256withECDSA -appCertFile "$(to_path "$cert")" -keystoreFile "$(to_path "$store")")
  [ -z "$key_pwd" ] || args+=(-keyPwd "$key_pwd")
  [ -z "$store_pwd" ] || args+=(-keystorePwd "$store_pwd")
else
  echo "==> 自签 $(basename "$in") → $(basename "$out")"
  args+=(-selfSign 1)
fi
rm -f "$out"
rc=0
log="$("$java" -jar "$(to_path "$jar")" "${args[@]}" 2>&1)" || rc=$?
# 口令可能出现在工具的报错里：输出前换成星号。用参数展开做替换，不经 sed 的模式：口令里带 | 或 \ 时 sed 的模式会出错。
# 二进制签名工具只接受命令行参数形式的口令，没有经文件或标准输入传口令的选项——签名那一小段时间里，同一台电脑上
# 同一用户的别的进程在进程列表里看得到它。签名要在自己的开发机上做，不要在多人共用的机器上做。
shown="$log"
[ -z "$key_pwd" ] || shown="${shown//"$key_pwd"/***}"
[ -z "$store_pwd" ] || shown="${shown//"$store_pwd"/***}"
echo "$shown" | tail -3
if [ "$rc" != 0 ] || [ ! -s "$out" ] || ! echo "$log" | grep -qi "success"; then
  echo "binary-sign-tool 失败（退出码 $rc）：" >&2; echo "$shown" >&2; exit 1
fi
got="$(signature_of "$out")"
if [ "$got" != "$mode" ]; then
  echo "签名结果与预期不符：预期 $mode，实际 $got" >&2; exit 1
fi
echo "    签名已核对：$got"
