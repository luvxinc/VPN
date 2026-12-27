#!/usr/bin/env python3
"""版本信息的唯一来源：VERSION 和 CHANGELOG.md 的第一条。

  release.py version           版本号
  release.py date              发布日期
  release.py base 目录 主程序名 压缩包里的文件夹名 压缩包名
                               给客户端底包写 release.json，之后由 vpn-server publish 打包
"""
import json, os, re, sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def release():
    version = open(os.path.join(ROOT, "VERSION"), encoding="utf-8").read().strip()
    text = open(os.path.join(ROOT, "CHANGELOG.md"), encoding="utf-8").read()
    m = re.search(r"^## (\S+) — (\d{4}-\d{2}-\d{2})\n(.*?)(?=^## |\Z)", text, re.M | re.S)
    if not m or m[1] != version:
        sys.exit(f"错误: CHANGELOG.md 第一条是 {m and m[1]}，和 VERSION（{version}）不一致。先写好这个版本的更新内容。")
    notes = [line[2:].strip() for line in m[3].splitlines() if line.startswith("- ")]
    return version, m[2], notes


def base(out, exe, folder, package):
    version, released, notes = release()
    version = os.environ.get("RELEASE_VERSION", version)  # 仅端到端测试用
    with open(os.path.join(out, "release.json"), "w", encoding="utf-8") as f:
        json.dump({"version": version, "released": released, "notes": notes,
                   "exe": exe, "folder": folder, "package": package}, f, ensure_ascii=False, indent=1)


if __name__ == "__main__":
    cmd = sys.argv[1] if len(sys.argv) > 1 else ""
    if cmd == "version":
        print(release()[0])
    elif cmd == "date":
        print(release()[1])
    elif cmd == "base" and len(sys.argv) == 6:
        base(*sys.argv[2:])
    else:
        sys.exit(__doc__)
