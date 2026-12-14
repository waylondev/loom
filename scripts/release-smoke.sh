#!/usr/bin/env bash
# 解包验收一个发布产物 —— release.yml（打 tag 时）与 ci.yml 的 release-dryrun（每次 push）共用同一份断言。
#
# 为什么单独成脚本：这几条断言原本只写在 release.yml 的 YAML 里，于是"打包对不对"
# 只有在打 tag 那一天才会被执行一次；写错一个正则，代价是重打一个 tag。抽出来后，
# 同一条路径在合并前就跑过，tag 只剩"重复一次已经绿过的动作"。
#
# 断言（失败即退出，退出码非 0）：
#   1) 文件名能解析出 <version>/<goos>/<goarch>，且包内宿主 `loom version` 的版本与之相等
#   2) 宿主 stdout 是**单行**信封（I1）
#   3) 体积只记录（ADR-085）
#   4) 插件个数 == 仓库 plugins/*/ 目录数（不用魔法数字：少打一个必须失败）
#   5) 每个插件文件名都是 loom-plugin-*，且包内有 INSTALL.txt
#   5) 同目录 `.sha256` 与产物逐字相符（哈希自身也要核，否则"清单对不上产物"没人发现）
#
# 用法：bash scripts/release-smoke.sh dist/release/loom-0.5.0-linux-amd64.tar.gz
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1

tar_file="${1:-}"
[ -n "$tar_file" ] || { echo "用法：bash scripts/release-smoke.sh <tarball>" >&2; exit 2; }
# 与 release-package.sh 同一口径：Git-bash 下传 Windows 盘符（D:\… 或 D:/…）时归一成
# POSIX 路径，否则 GNU tar 会把 `D:` 当成远程主机（实测 "Cannot connect to D: "）。
case "$tar_file" in
  [A-Za-z]:[\\/]*)
    drive="$(printf '%s' "${tar_file%%:*}" | tr 'A-Z' 'a-z')"
    tar_file="/$drive$(printf '%s' "${tar_file#??}" | tr '\\' '/')"
    ;;
esac
[ -f "$tar_file" ] || { echo "找不到产物：$tar_file" >&2; exit 2; }

die() { echo "release-smoke: $*" >&2; exit 1; }

# 从右往左剥，避免版本号里带点/横线时被正则贪婪吞掉。
asset="$(basename "$tar_file")"
rest="${asset%.tar.gz}"
[ "$rest" != "$asset" ] || die "不是 .tar.gz：$asset"
goarch="${rest##*-}"; rest="${rest%-*}"
goos="${rest##*-}";   rest="${rest%-*}"
VERSION="${rest#loom-}"
[ -n "$VERSION" ] && [ "$VERSION" != "$rest" ] && [ -n "$goos" ] && [ -n "$goarch" ] \
  || die "文件名不符合 loom-<version>-<goos>-<goarch>.tar.gz：$asset"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
tar -xzf "$tar_file" -C "$tmp" || die "解包失败：$tar_file"

host="$tmp/loom"
[ -f "$host.exe" ] && host="$host.exe"
[ -f "$host" ] || die "包内没有宿主二进制（$goos 期望 loom 或 loom.exe）"
[ -f "$tmp/INSTALL.txt" ] || die "包内没有 INSTALL.txt"

# 1)+2) 版本注入 + 信封单行
out="$("$host" version 2>/dev/null)"
code=$?
[ "$code" = "0" ] || die "宿主跑不起来（exit=$code）：$out"
lines="$(printf '%s\n' "$out" | wc -l | tr -d ' ')"
[ "$lines" = "1" ] || die "stdout 不是单行信封（$lines 行）：$out"
case "$out" in
  *"\"ok\":true"*) ;;
  *) die "version 信封不是 ok:true：$out" ;;
esac
case "$out" in
  *"\"version\":\"$VERSION\""*) ;;
  *) die "版本注入失败：期望 $VERSION，实际 $out" ;;
esac

# 3) 体积：只记录（ADR-085 撤销了体积门禁；"薄"由仓库侧的依赖方向门禁守）
size="$(wc -c < "$host" | tr -d ' ')"
echo "   host size: $size B"

# 4) 插件齐不齐：按仓库真实目录数对账，再逐个核文件名
want="$(ls -d plugins/*/ | wc -l | tr -d ' ')"
got="$(ls "$tmp/plugins" 2>/dev/null | wc -l | tr -d ' ')"
[ "$got" = "$want" ] || die "插件不齐：产物 $got 个，仓库 $want 个"
for f in "$tmp"/plugins/*; do
  case "$(basename "$f")" in
    loom-plugin-*) ;;
    *) die "插件文件名不合约定（应为 loom-plugin-<kind>-<driver>）：$(basename "$f")" ;;
  esac
done

# 5) .sha256 与产物相符
sumfile="$tar_file.sha256"
if [ -f "$sumfile" ]; then
  if command -v sha256sum >/dev/null 2>&1; then
    want_hash="$(sha256sum "$tar_file" | cut -d' ' -f1)"
  else
    want_hash="$(shasum -a 256 "$tar_file" | cut -d' ' -f1)"
  fi
  got_hash="$(cut -d' ' -f1 "$sumfile")"
  [ "$want_hash" = "$got_hash" ] || die "sha256 不符：清单 $got_hash，实测 $want_hash"
else
  echo "release-smoke: 未找到 $sumfile，跳过哈希核对" >&2
fi

printf 'release-smoke ok: %s（%s/%s, 版本 %s, 宿主 %s B, 插件 %s 个）\n' \
  "$asset" "$goos" "$goarch" "$VERSION" "$size" "$got"
