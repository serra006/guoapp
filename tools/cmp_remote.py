"""比对工作区与远程 HEAD 的真实差异。

本地 HEAD 严重落后（远程 commit 是 Git Data API 造的，本地没有对象），
`git status` 会把几乎所有文件都报成 M。这里改用「远程 tree 的 blob sha」
vs 「本地 `git hash-object`」逐一对比，只输出真正有差异的路径，
供 `push_via_api.py <paths...>` 精确推送。

用法：
    python tools/cmp_remote.py            # 只打印差异路径
    python tools/cmp_remote.py --stat     # 附带增删行数统计
"""
import os
import subprocess
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import gh_api as api


def git(*args, binary=False):
    r = subprocess.run(["git", *args], cwd=api.ROOT, capture_output=True)
    return r.stdout if binary else r.stdout.decode("utf-8", "replace").strip()


def local_blob(path):
    """按 git 的 blob 规则算 sha（不做行尾转换，与 API 上传的字节一致）。"""
    full = os.path.join(api.ROOT, path.replace("/", os.sep))
    if not os.path.isfile(full):
        return None, 0
    raw = open(full, "rb").read()
    sha = subprocess.run(
        ["git", "hash-object", "--no-filters", "--", full],
        cwd=api.ROOT,
        capture_output=True,
        text=True,
    ).stdout.strip()
    return sha, len(raw)


def main():
    ref = api.get(api.repo_path("/git/ref/heads/main"))
    head = ref["object"]["sha"]
    tree = api.get(api.repo_path(f"/git/trees/{head}?recursive=1"))
    remote = {}
    for item in tree.get("tree") or []:
        if item["type"] == "blob":
            remote[item["path"]] = item["sha"]
    print(f"远程 HEAD = {head[:8]}  文件 {len(remote)} 个  [transport={api._state['name']}]", file=sys.stderr)

    # 工作区里所有被跟踪/未跟踪、且未被忽略的文件
    out = git("ls-files", "-z", "-c", "-o", "--exclude-standard")
    tracked = [p for p in out.split("\0") if p]

    changed, missing = [], []
    for path in tracked:
        sha, size = local_blob(path)
        if sha is None:
            continue
        if remote.get(path) != sha:
            changed.append((path, size))
    for path in remote:
        if path not in set(tracked):
            full = os.path.join(api.ROOT, path.replace("/", os.sep))
            if not os.path.isfile(full):
                missing.append(path)

    for path, size in changed:
        flag = "A" if path not in remote else "M"
        print(f"{flag} {size:>9d}B  {path}")
    for path in missing:
        print(f"D {'':>10s}  {path}")
    print(f"--- 差异 {len(changed)} 改 / {len(missing)} 删 ---", file=sys.stderr)


if __name__ == "__main__":
    main()
