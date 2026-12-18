"""用当前远程 HEAD 的 tree 造一个空 commit 作为发版信号。

不带 [skip release]/[skip ci] 标记，触发 build.yml 的 release job 创建正式 Release。
不改任何文件内容，只产生一个 commit 让 CI 认为有新版本要发。
"""
import gh_api as api

BRANCH = "main"
MSG = "发布 0.2.97 / TV 1.0.28：红果取流迁移现行 7.4.7.32 协议并补身份恢复，修复红果点播放提示取流失败、首播后二次不可播"

ref = api.get(api.repo_path(f"/git/ref/heads/{BRANCH}"))
head_sha = ref["object"]["sha"]
head = api.get(api.repo_path(f"/git/commits/{head_sha}"))
tree_sha = head["tree"]["sha"]
print(f"HEAD={head_sha[:8]} tree={tree_sha[:8]}")

commit = api.post(
    api.repo_path("/git/commits"),
    {"message": MSG, "tree": tree_sha, "parents": [head_sha]},
)
new_sha = commit["sha"]
print(f"新 commit={new_sha[:8]}  message={MSG}")

api.patch(
    api.repo_path(f"/git/refs/heads/{BRANCH}"),
    {"sha": new_sha, "force": False},
)
print(f"分支已更新 -> {new_sha}")
print(f"REMOTE_HEAD={new_sha}")
