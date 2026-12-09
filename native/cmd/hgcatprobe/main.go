// 分类全覆盖探针：对每个分类取目录 → 详情 → 取流 → 首片。
// 支持 m3u8 下钻（master → 媒体列表 → 首个分片），并按站点要求做退避重试。
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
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
		return nil, fmt.Errorf("%s: 非 JSON 响应: %.160s", tag, out)
	}
	if !env.OK {
		return nil, fmt.Errorf("%s: %s", tag, env.Error)
	}
	return env.Data, nil
}

func httpGet(headers map[string]string, address string, rng bool) (*http.Response, []byte, error) {
	req, err := http.NewRequest("GET", address, nil)
	if err != nil {
		return nil, nil, err
	}
	if rng {
		req.Header.Set("Range", "bytes=0-1048575")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: 40 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp, body, err
}

func mediaShape(body []byte) string {
	if len(body) == 0 {
		return "空体"
	}
	if len(body) >= 12 && string(body[4:8]) == "ftyp" {
		return "MP4 " + string(body[8:12])
	}
	if body[0] == 0x47 {
		return "TS"
	}
	if len(body) > 8 && strings.HasPrefix(string(body), "\x1aE\xdf\xa3") {
		return "MKV/WebM"
	}
	return fmt.Sprintf("未知(首字节 %#x)", body[0])
}

func absolute(base, ref string) string {
	u, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	if u.IsAbs() {
		return ref
	}
	b, err := url.Parse(base)
	if err != nil {
		return ref
	}
	return b.ResolveReference(u).String()
}

// nextRef 从 m3u8 里取出第一个可下钻目标：master 优先变体，媒体列表取首个分片。
func nextRef(playlist, base string) (string, string) {
	lines := strings.Split(playlist, "\n")
	var variant, segment string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.Contains(line, ".m3u8") {
			if variant == "" {
				variant = line
			}
			continue
		}
		if segment == "" {
			segment = line
		}
	}
	if variant != "" {
		return absolute(base, variant), "master"
	}
	if segment != "" {
		return absolute(base, segment), "segment"
	}
	return "", ""
}

func probeMedia(headers map[string]string, address string) string {
	current := address
	currentHeaders := headers
	for depth := 0; depth < 3; depth++ {
		resp, body, err := httpGet(currentHeaders, current, true)
		if err != nil {
			return "请求失败: " + err.Error()
		}
		if resp.StatusCode >= 400 {
			return fmt.Sprintf("HTTP %d（%s）", resp.StatusCode, strings.TrimSpace(firstLine(string(body))))
		}
		if len(body) == 0 {
			return fmt.Sprintf("HTTP %d 但空体", resp.StatusCode)
		}
		text := strings.TrimSpace(string(body))
		if strings.HasPrefix(text, "#EXTM3U") {
			next, _ := nextRef(text, current)
			if next == "" {
				return "m3u8 里没有可用的变体/分片"
			}
			current = next
			continue
		}
		return fmt.Sprintf("HTTP %d · %s · %d字节 · %s", resp.StatusCode,
			resp.Header.Get("Content-Type"), len(body), mediaShape(body))
	}
	return "m3u8 下钻超过 3 层"
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i > 0 && i < 120 {
		return s[:i]
	}
	if len(s) > 120 {
		return s[:120]
	}
	return s
}

func playOne(source string, item map[string]any, picks []int) {
	id, _ := item["id"].(string)
	title, _ := item["title"].(string)
	if id == "" {
		fmt.Println("    (条目无 id，跳过)")
		return
	}
	drama := map[string]any{"id": id, "title": title, "source": source}
	data, err := call("detail", map[string]any{"action": "detail", "source": source, "drama": drama, "force": true})
	if err != nil {
		fmt.Printf("    《%s》详情 FAIL: %v\n", title, err)
		return
	}
	var det map[string]any
	_ = json.Unmarshal(data, &det)
	chapters, _ := det["chapters"].([]any)
	fmt.Printf("    《%s》详情 OK: %d 集\n", title, len(chapters))
	if len(chapters) == 0 {
		return
	}
	for _, pick := range picks {
		if pick >= len(chapters) {
			continue
		}
		var plan struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		}
		var lastErr error
		for attempt := 0; attempt < 3; attempt++ {
			seq++
			start := time.Now()
			planData, err := call("resolve", map[string]any{
				"action": "resolve", "source": source,
				"drama": drama, "chapter": chapters[pick], "index": pick,
				"force": true, "quality": 1080, "sequence": seq,
			})
			if err != nil {
				lastErr = err
				msg := err.Error()
				if strings.Contains(msg, "重试") || strings.Contains(msg, "403") {
					time.Sleep(6 * time.Second)
					continue
				}
				break
			}
			used := time.Since(start).Round(time.Millisecond)
			if plan.URL == "" {
				_ = json.Unmarshal(planData, &plan)
			} else {
				_ = json.Unmarshal(planData, &plan)
			}
			if plan.URL == "" {
				lastErr = fmt.Errorf("取流返回空 url")
				break
			}
			fmt.Printf("      第%d集 取流 %s → %s\n", pick+1, used, probeMedia(plan.Headers, plan.URL))
			lastErr = nil
			break
		}
		if lastErr != nil {
			fmt.Printf("      第%d集 全部分支失败: %v\n", pick+1, lastErr)
		}
	}
}

func main() {
	if len(os.Args) < 2 {
		fmt.Println("用法: hgcatprobe <数据目录>")
		os.Exit(1)
	}
	onlyOther := len(os.Args) > 2 && os.Args[2] == "others"
	if _, err := call("initialize", map[string]any{"action": "initialize", "directory": os.Args[1]}); err != nil {
		fmt.Println("FAIL initialize:", err)
		os.Exit(1)
	}

	if !onlyOther {
		categories := []struct{ key, name string }{
			{"", "全部/推荐"},
			{"short_play", "真人剧"},
			{"comic_series", "漫剧"},
			{"ai_series", "AI剧"},
		}
		fmt.Println("================ 红果 · 分类全覆盖 ================")
		for _, category := range categories {
			fmt.Printf("\n--- %s (category=%q) ---\n", category.name, category.key)
			start := time.Now()
			data, err := call("catalog", map[string]any{
				"action": "catalog", "source": "hongguo",
				"page": 1, "force": true, "category": category.key,
			})
			if err != nil {
				fmt.Println("  目录 FAIL:", err)
				continue
			}
			var cat struct {
				Items   []map[string]any `json:"items"`
				Warning string           `json:"warning"`
			}
			_ = json.Unmarshal(data, &cat)
			fmt.Printf("  目录 OK: %d 条 · %s · warning=%q\n",
				len(cat.Items), time.Since(start).Round(time.Millisecond), cat.Warning)
			if len(cat.Items) == 0 {
				continue
			}
			for i := 0; i < len(cat.Items) && i < 2; i++ {
				playOne("hongguo", cat.Items[i], []int{0, 5})
			}
		}
	}

	others := []struct{ key, name string }{
		{"qimao", "七猫"},
		{"bofeng", "暴风"},
		{"qilin", "麒麟"},
		{"hanxiaoquan", "韩小圈"},
		{"guipian", "鬼片"},
	}
	fmt.Println("\n================ 其余站源 · 前三条播放 ================")
	for _, other := range others {
		fmt.Printf("\n--- %s ---\n", other.name)
		start := time.Now()
		data, err := call("catalog", map[string]any{
			"action": "catalog", "source": other.key, "page": 1, "force": true,
		})
		if err != nil {
			fmt.Println("  目录 FAIL:", err)
			continue
		}
		var cat struct {
			Items   []map[string]any `json:"items"`
			Warning string           `json:"warning"`
		}
		_ = json.Unmarshal(data, &cat)
		fmt.Printf("  目录 OK: %d 条 · %s · warning=%q\n",
			len(cat.Items), time.Since(start).Round(time.Millisecond), cat.Warning)
		for i := 0; i < len(cat.Items) && i < 3; i++ {
			playOne(other.key, cat.Items[i], []int{0})
		}
	}
}
