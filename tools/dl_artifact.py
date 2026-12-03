"""分片多线程下载 CI artifact（真机验证包）。

单连接从 Azure 拉 87MB 会被限到几 KB/s，`fetch_apk.py` 直接超时（实测 900s 无响应）。
这里按 Range 切 1MB 并行拉，通道顺序：直连 -> 20808（v2rayN）。

用法：
    python tools/dl_artifact.py                       # 最新一次运行的手机包
    python tools/dl_artifact.py --id 15677054970      # 指定 artifact id
    python tools/dl_artifact.py --out E:/6/apk78
"""
import argparse
import json
import os
import re
import ssl
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
import zipfile

OWNER, REPO = "serra006", "guoapp"
ROOT = r"E:\6\guoapp"
THREADS = 12
CHUNK = 1 << 20
CHANNELS = [("direct", None), ("20808", "http://127.0.0.1:20808")]


def token():
    url = subprocess.run(
        ["git", "remote", "get-url", "origin"], cwd=ROOT,
        capture_output=True, text=True, check=True).stdout.strip()
    match = re.match(r"https://([^:]*):([^@]*)@", url)
    if not match:
        raise SystemExit("拿不到内嵌 token，检查 git remote")
    return match.group(2)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    """跟随 302 会把 Authorization 一起带到 blob 存储，Azure 会回 403。"""
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def opener(proxy, no_redirect=False):
    handlers = [urllib.request.ProxyHandler({} if proxy is None else {"http": proxy, "https": proxy})]
    if no_redirect:
        handlers.append(NoRedirect)
    handlers.append(urllib.request.HTTPSHandler(context=ssl._create_unverified_context()))
    return urllib.request.build_opener(*handlers)


def latest_artifact(name, proxy):
    api = f"https://api.github.com/repos/{OWNER}/{REPO}/actions/runs?per_page=1"
    request = urllib.request.Request(api, headers={
        "Authorization": f"token {token()}",
        "Accept": "application/vnd.github+json",
        "User-Agent": "curl/8.5.0",
    })
    with opener(proxy).open(request, timeout=60) as response:
        run = json.load(response)["workflow_runs"][0]
    if run["status"] != "completed" or run["conclusion"] != "success":
        raise SystemExit(f'最新运行未成功：#{run["run_number"]} {run["status"]}/{run["conclusion"]}')
    api = f'https://api.github.com/repos/{OWNER}/{REPO}/actions/runs/{run["id"]}/artifacts'
    request = urllib.request.Request(api, headers={
        "Authorization": f"token {token()}",
        "Accept": "application/vnd.github+json",
        "User-Agent": "curl/8.5.0",
    })
    with opener(proxy).open(request, timeout=60) as response:
        items = json.load(response)["artifacts"]
    for item in items:
        if item["name"] == name:
            print(f'#{run["run_number"]} artifact={name} id={item["id"]} size={item["size_in_bytes"]}', flush=True)
            return item["id"], item["size_in_bytes"]
    raise SystemExit(f"运行里没有 artifact {name}（有：{[i['name'] for i in items]}）")


def resolve_sas(artifact_id, proxy):
    url = f"https://api.github.com/repos/{OWNER}/{REPO}/actions/artifacts/{artifact_id}/zip"
    request = urllib.request.Request(url, headers={
        "Authorization": f"token {token()}",
        "User-Agent": "curl/8.5.0",
    })
    try:
        with opener(proxy, no_redirect=True).open(request, timeout=60) as response:
            return response.geturl()
    except urllib.error.HTTPError as error:
        if error.code in (301, 302, 303, 307, 308):
            return error.headers["Location"]
        raise


def head_size(url, proxy):
    request = urllib.request.Request(url, method="HEAD", headers={"User-Agent": "curl/8.5.0"})
    with opener(proxy).open(request, timeout=60) as response:
        return int(response.headers.get("Content-Length") or 0)


def fetch_range(url, start, end, sink, index, proxy):
    for attempt in range(30):
        try:
            request = urllib.request.Request(url, headers={
                "Range": f"bytes={start}-{end}",
                "User-Agent": "curl/8.5.0",
            })
            with opener(proxy).open(request, timeout=120) as response:
                data = response.read()
            if len(data) != end - start + 1:
                raise IOError(f"分片 {index} 长度不符 {len(data)}")
            sink[index] = data
            return
        except Exception as error:  # noqa: BLE001
            if attempt == 29:
                raise SystemExit(f"分片 {index} 失败：{error}")
            time.sleep(1.5 * (attempt + 1))


def download(url, size, out, proxy, label):
    parts = [i for i in range(0, size, CHUNK)]
    sink = [None] * len(parts)
    print(f"通道 {label}：{size/1048576:.1f}MB / {len(parts)} 片，{THREADS} 线程", flush=True)

    queue = list(range(len(parts)))
    lock = threading.Lock()
    done = [0]

    def worker():
        while True:
            with lock:
                if not queue:
                    return
                index = queue.pop(0)
            start = index * CHUNK
            end = min(start + CHUNK, size) - 1
            fetch_range(url, start, end, sink, index, proxy)
            with lock:
                done[0] += 1
                if done[0] % 10 == 0 or done[0] == len(parts):
                    print(f"  {done[0]}/{len(parts)}", flush=True)

    started = time.time()
    threads = [threading.Thread(target=worker, daemon=True) for _ in range(THREADS)]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    with open(out, "wb") as handle:
        for part in sink:
            handle.write(part)
    print(f"完成 {os.path.getsize(out)/1048576:.1f}MB / {time.time()-started:.0f}s", flush=True)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--id", type=int, default=0)
    ap.add_argument("--name", default="zhenguojian-android")
    ap.add_argument("--out", default=r"E:\6\apk78")
    args = ap.parse_args()

    errors = []
    for label, proxy in CHANNELS:
        try:
            if args.id:
                artifact_id, size = args.id, 0
                url = resolve_sas(artifact_id, proxy)
            else:
                artifact_id, size = latest_artifact(args.name, proxy)
                url = resolve_sas(artifact_id, proxy)
            if not size:
                size = head_size(url, proxy)
            os.makedirs(args.out, exist_ok=True)
            zip_path = os.path.join(args.out, f"{args.name}.zip")
            if os.path.isfile(zip_path) and os.path.getsize(zip_path) == size:
                print("已有完整 zip，跳过下载")
            else:
                download(url, size, zip_path, proxy, label)
            with zipfile.ZipFile(zip_path) as archive:
                names = [n for n in archive.namelist() if n.lower().endswith(".apk")]
                print("zip 内容：", names)
                for name in names:
                    archive.extract(name, args.out)
                    print("解出", os.path.join(args.out, name))
            return
        except SystemExit as error:
            errors.append(f"{label}: {error}")
            print(f"通道 {label} 失败：{error}", flush=True)
        except Exception as error:  # noqa: BLE001
            errors.append(f"{label}: {type(error).__name__} {error}")
            print(f"通道 {label} 异常：{type(error).__name__} {error}", flush=True)
    raise SystemExit("全部通道失败：" + " | ".join(errors))


if __name__ == "__main__":
    main()
