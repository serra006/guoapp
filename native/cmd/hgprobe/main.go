// 红果链路探针：走本地核心的公开入口 NativeRequest，验证
// 目录 -> 详情 -> 取流 -> Range 首片 全链路是否仍然可用。
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"time"

	"duanjuapp/native/core"
)

var seq int64

type envelope struct {
	OK    bool            `json:"ok"`
	Error string          `json:"error"`
	Data  json.RawMessage `json:"data"`
}

func call(tag string, payload map[string]any) (json.RawMessage, error) {
	raw, _ := json.Marshal(payload)
	out := core.NativeRequest(string(raw))
	var env envelope
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		return nil, fmt.Errorf("%s: 响应不是 JSON: %s", tag, truncate(out))
	}
	if !env.OK {
		return nil, fmt.Errorf("%s: %s", tag, env.Error)
	}
	return env.Data, nil
}

func truncate(s string) string {
	if len(s) > 400 {
		return s[:400] + "..."
	}
	return s
}

func main() {
	dir := os.Args[1]
	if dir == "" {
		fmt.Println("用法: hgprobe <数据目录>")
		os.Exit(1)
	}

	if _, err := call("initialize", map[string]any{"action": "initialize", "directory": dir}); err != nil {
		fmt.Println("FAIL", err)
		os.Exit(1)
	}
	fmt.Println("[1] initialize OK")

	start := time.Now()
	data, err := call("catalog", map[string]any{"action": "catalog", "source": "hongguo", "page": 1, "force": true})
	if err != nil {
		fmt.Println("[2] catalog FAIL:", err)
		os.Exit(1)
	}
	var cat struct {
		Items   []map[string]any `json:"items"`
		Warning string           `json:"warning"`
	}
	_ = json.Unmarshal(data, &cat)
	fmt.Printf("[2] catalog OK: %d 条, 耗时 %s, warning=%q\n", len(cat.Items), time.Since(start).Round(time.Millisecond), cat.Warning)
	if len(cat.Items) == 0 {
		os.Exit(1)
	}

	for i := 0; i < len(cat.Items) && i < 3; i++ {
		item := cat.Items[i]
		id, _ := item["id"].(string)
		title, _ := item["title"].(string)
		if id == "" {
			continue
		}
		fmt.Printf("\n=== [%d] %s (%s) ===\n", i, title, id)
		probeOne(id, title)
	}
}

func probeOne(id, title string) {
	drama := map[string]any{"id": id, "title": title, "source": "hongguo"}

	data, err := call("detail", map[string]any{"action": "detail", "source": "hongguo", "drama": drama, "force": true})
	if err != nil {
		fmt.Println("  详情 FAIL:", err)
		return
	}
	var det map[string]any
	_ = json.Unmarshal(data, &det)
	rawChapters, _ := det["chapters"].([]any)
	fmt.Printf("  详情 OK: %d 集\n", len(rawChapters))
	if len(rawChapters) == 0 {
		keys := make([]string, 0, len(det))
		for k := range det {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Println("  详情字段:", keys)
		return
	}

	for _, pick := range []int{0, 5} {
		if pick >= len(rawChapters) {
			continue
		}
		ch := rawChapters[pick]
		start := time.Now()
		seq++
		planData, err := call("resolve", map[string]any{
			"action": "resolve", "source": "hongguo",
			"drama": drama, "chapter": ch, "index": pick, "force": true, "quality": 1080,
			"sequence": seq,
		})
		if err != nil {
			fmt.Printf("  [第%d集] 取流 FAIL: %v\n", pick+1, err)
			continue
		}
		var plan struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
			Local   bool              `json:"local"`
		}
		_ = json.Unmarshal(planData, &plan)
		fmt.Printf("  [第%d集] 取流 OK: %s\n", pick+1, time.Since(start).Round(time.Millisecond))
		if plan.URL == "" {
			continue
		}

		req, _ := http.NewRequest("GET", plan.URL, nil)
		req.Header.Set("Range", "bytes=0-1048575")
		for k, v := range plan.Headers {
			req.Header.Set(k, v)
		}
		client := &http.Client{Timeout: 30 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			fmt.Println("    Range FAIL:", err)
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		head := body
		if len(head) > 32 {
			head = head[:32]
		}
		fmt.Printf("    Range: HTTP %d, %s, %d 字节, 头=%q\n", resp.StatusCode, resp.Header.Get("Content-Type"), len(body), head)
	}
}
