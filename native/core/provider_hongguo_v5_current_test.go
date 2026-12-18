package core

// 红果现行 App 7.4.7.32 取流协议与 resolve 顺序的离线回归（全部走本地桩，
// 零外网：所有请求都被注入的 RoundTripper 截获，登记也用假响应）。
//
// 钉住五件事：
//  1. 74732 单集 POST 的形状（host / path / gzip 扁平 JSON / 20 项 query 顺序 /
//     头清单只有 okhttp UA + 四个载体头 + x-ss-stub + 三元组，没有旧五件套/Cookie）；
//  2. 74732 v5 video_tab GET 的形状（三 host 常量顺序 / 9 项业务 query + _rticket /
//     只发三元组，不带 Content-* / x-ss-stub / Cookie）；
//  3. 完整信封的 message field 10 flags 是**全零** 8 字节（旧 0x44 0x80 已作废）；
//  4. resolveHongguoAppMedia 的主链路顺序：tab b → 单集 → tab hl/lf → 旧回退，
//     以及「现行协议全空 → 换一次身份重试、30 秒冷却内不再换」；
//  5. 响应解析兼容 data.video_model 的字符串 / 对象两种形态，并能解出 CENC key。

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// 离线请求桩
// ---------------------------------------------------------------------------

type hongguoCurrentTestCall struct {
	Method   string
	Host     string
	Path     string
	Query    url.Values
	RawQuery string
	Header   http.Header
	Body     []byte
}

type hongguoCurrentTestReply struct {
	Status int
	Header http.Header
	Body   []byte
}

type hongguoCurrentTestTransport struct {
	mu     sync.Mutex
	calls  []hongguoCurrentTestCall
	handle func(call hongguoCurrentTestCall) hongguoCurrentTestReply
}

func (transport *hongguoCurrentTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	var body []byte
	if request.Body != nil {
		body, _ = io.ReadAll(request.Body)
		request.Body.Close()
	}
	query, _ := url.ParseQuery(request.URL.RawQuery)
	call := hongguoCurrentTestCall{
		Method: request.Method, Host: request.URL.Hostname(), Path: request.URL.Path,
		Query: query, RawQuery: request.URL.RawQuery, Header: request.Header.Clone(), Body: body,
	}
	transport.mu.Lock()
	transport.calls = append(transport.calls, call)
	transport.mu.Unlock()
	reply := transport.handle(call)
	if reply.Status == 0 {
		reply.Status = http.StatusOK
	}
	header := reply.Header
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{
		StatusCode: reply.Status,
		Status:     fmt.Sprintf("%d %s", reply.Status, http.StatusText(reply.Status)),
		Header:     header,
		Body:       io.NopCloser(bytes.NewReader(reply.Body)),
		Request:    request,
	}, nil
}

func (transport *hongguoCurrentTestTransport) names() []string {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	names := make([]string, 0, len(transport.calls))
	for _, call := range transport.calls {
		names = append(names, call.Method+" "+call.Host+call.Path)
	}
	return names
}

func (transport *hongguoCurrentTestTransport) lastCall(t *testing.T) hongguoCurrentTestCall {
	t.Helper()
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if len(transport.calls) == 0 {
		t.Fatal("没有发出任何请求")
	}
	return transport.calls[len(transport.calls)-1]
}

// newHongguoCurrentTestEngine 造一个所有 HTTP 都走本地桩的下载器（零外网）。
func newHongguoCurrentTestEngine(t *testing.T, handle func(call hongguoCurrentTestCall) hongguoCurrentTestReply) (*Downloader, *hongguoCurrentTestTransport) {
	t.Helper()
	engine, err := newNativeEngine(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.downloads.close)
	transport := &hongguoCurrentTestTransport{handle: handle}
	engine.downloader.client = &http.Client{Transport: transport}
	// 测试里不需要 250ms 的源限流间隔。
	engine.downloader.limiter = newRequestLimiter(8, 0)
	return engine.downloader, transport
}

func hongguoCurrentTestJSONHeader() http.Header {
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	return header
}

func hongguoCurrentTestRegisterCall(call hongguoCurrentTestCall) bool {
	return strings.HasSuffix(call.Path, "/service/2/device_register/")
}

func hongguoCurrentTestRegisterReply(deviceID, installID string) hongguoCurrentTestReply {
	body, _ := json.Marshal(map[string]any{"device_id": deviceID, "install_id": installID})
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Add("Set-Cookie", "ttreq=ttreq-test; Path=/")
	header.Add("Set-Cookie", "store-region=cn; Path=/")
	header.Add("Set-Cookie", "store-region-src=cn; Path=/")
	return hongguoCurrentTestReply{Status: http.StatusOK, Header: header, Body: body}
}

func hongguoCurrentTestEmptyReply() hongguoCurrentTestReply {
	return hongguoCurrentTestReply{Status: http.StatusOK, Header: hongguoCurrentTestJSONHeader()}
}

func hongguoCurrentTestTabReply(videoID string) hongguoCurrentTestReply {
	body, _ := json.Marshal(map[string]any{
		"code":    0,
		"message": "SUCCESS",
		"data": map[string]any{
			"video_model_data": map[string]any{
				videoID: map[string]any{"video_model": hongguoVideoTabTestModelJSON()},
			},
		},
	})
	return hongguoCurrentTestReply{Status: http.StatusOK, Header: hongguoCurrentTestJSONHeader(), Body: body}
}

func hongguoCurrentTestSingleReply() hongguoCurrentTestReply {
	body, _ := json.Marshal(map[string]any{
		"code":    0,
		"message": "SUCCESS",
		"data":    map[string]any{"video_model": hongguoVideoTabTestModelJSON()},
	})
	return hongguoCurrentTestReply{Status: http.StatusOK, Header: hongguoCurrentTestJSONHeader(), Body: body}
}

// hongguoCurrentTestCloseRotateGate 关掉换身份闸门（并保证测试结束后清零），
// 用于隔离「不想触发换身份」的用例。
func hongguoCurrentTestCloseRotateGate(t *testing.T) {
	t.Helper()
	hongguoPlaybackRotateGate.mu.Lock()
	hongguoPlaybackRotateGate.until = time.Now().Add(time.Minute)
	hongguoPlaybackRotateGate.mu.Unlock()
	t.Cleanup(func() {
		hongguoPlaybackRotateGate.mu.Lock()
		hongguoPlaybackRotateGate.until = time.Time{}
		hongguoPlaybackRotateGate.mu.Unlock()
	})
}

// ---------------------------------------------------------------------------
// 夹具：可被 hongguoContentKey 解出的 CENC key 编码（spade_a）
// ---------------------------------------------------------------------------

const (
	hongguoCurrentTestKeyHex = "000102030405060708090a0b0c0d0e0f"
	// 测试库里 v3 的 1080P 变体是加密的，720P 不加密。
	hongguoCurrentTestModel1080 = "https://v3-cdn.example.com/video/1080.mp4"
	hongguoCurrentTestModel720  = "https://v3-cdn.example.com/video/720.mp4"
)

// hongguoCurrentTestSpadeA 按 hongguoContentKey 的反向算法造一个合法 spade_a：
// decoded = 1 位 base36 填充数（'1'）+ 32 位 hex key + 1 字节填充。
func hongguoCurrentTestSpadeA(t *testing.T, keyHex string) string {
	t.Helper()
	decoded := make([]byte, 34)
	decoded[0] = '1'
	copy(decoded[1:33], keyHex)
	decoded[33] = 0
	previousEven, previousOdd := byte(250), byte(85)
	content := make([]byte, len(decoded))
	for index, want := range decoded {
		previous := previousEven
		if index%2 == 0 {
			current := previous ^ byte(int(want)+21+bits.OnesCount(uint(index)))
			previousEven = current
			content[index] = current
		} else {
			previous = previousOdd
			current := previous ^ byte(int(want)+21+bits.OnesCount(uint(index)))
			previousOdd = current
			content[index] = current
		}
	}
	// raw = [placeholder] + content(34) + [tag byte]；tagLength=1 由
	// raw[0]^raw[1]^raw[2] == 49 决定，tag 用任意非 app_v2/web_v2 的字节。
	raw := make([]byte, 0, len(content)+2)
	raw = append(raw, 0)
	raw = append(raw, content...)
	seed := raw[len(content)-1] ^ raw[len(content)]
	raw = append(raw, seed^'x')
	raw[0] = byte(49 ^ raw[1] ^ raw[2])
	return base64.StdEncoding.EncodeToString(raw)
}

func hongguoCurrentTestEncryptedModelJSON(t *testing.T) string {
	t.Helper()
	spade := hongguoCurrentTestSpadeA(t, hongguoCurrentTestKeyHex)
	model := map[string]any{
		"status":         10,
		"video_duration": 145.729,
		"video_list": []any{
			map[string]any{
				"main_url": hongguoCurrentTestModel1080,
				"video_meta": map[string]any{
					"codec_type": "h265", "definition": "1080", "vwidth": "1080", "vheight": "1920",
				},
				"encrypt_info": map[string]any{
					"encrypt": true, "spade_a": spade, "encryption_method": "cenc-aes-ctr",
				},
			},
			map[string]any{
				"main_url": hongguoCurrentTestModel720,
				"video_meta": map[string]any{
					"codec_type": "h264", "definition": "720", "vwidth": "720", "vheight": "1280",
				},
				"encrypt_info": map[string]any{"encrypt": false},
			},
		},
	}
	encoded, err := json.Marshal(model)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func hongguoCurrentTestGunzip(t *testing.T, body []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("请求体不是 gzip: %v", err)
	}
	defer reader.Close()
	plain, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("请求体解压失败: %v", err)
	}
	return plain
}

// ---------------------------------------------------------------------------
// 常量与画像
// ---------------------------------------------------------------------------

func TestHongguoV5CurrentProfilePinned(t *testing.T) {
	if hongguoV5CurrentSingleBase != "https://reading.snssdk.com" {
		t.Fatalf("单集入口 base = %q", hongguoV5CurrentSingleBase)
	}
	wantBases := []string{
		"https://api5-normal-sinfonlineb.fqnovel.com",
		"https://api5-normal-hl.fqnovel.com",
		"https://api5-normal-lf.fqnovel.com",
	}
	if len(hongguoV5CurrentTabBases) != len(wantBases) {
		t.Fatalf("video_tab host 数 %d，应为 3: %v", len(hongguoV5CurrentTabBases), hongguoV5CurrentTabBases)
	}
	for index, want := range wantBases {
		if hongguoV5CurrentTabBases[index] != want {
			t.Fatalf("video_tab host[%d] = %q，应为 %q", index, hongguoV5CurrentTabBases[index], want)
		}
	}
	if hongguoV5CurrentSinglePath != "/novel/player/video_model/v1/" {
		t.Fatalf("单集 path = %q", hongguoV5CurrentSinglePath)
	}
	if hongguoV5CurrentTabPath != "/reading/bookapi/video_tab/multi_video_model/v1/" {
		t.Fatalf("video_tab path = %q", hongguoV5CurrentTabPath)
	}
	if hongguoV5CurrentVersionCode != "74732" || hongguoV5CurrentVersionName != "7.4.7.32" {
		t.Fatalf("版本画像 %s / %s", hongguoV5CurrentVersionCode, hongguoV5CurrentVersionName)
	}
	if hongguoV5CurrentField21 != 369 {
		t.Fatalf("现行 field21 = %d，应为 369（312 会被 200+0 字节拒掉）", hongguoV5CurrentField21)
	}
	if hongguoV5CurrentSingleUserAgent != "okhttp/4.12.0" {
		t.Fatalf("单集 UA = %q", hongguoV5CurrentSingleUserAgent)
	}
	const wantTabUA = "com.phoenix.read/73932 (Linux; U; Android 16; zh_CN; 25053RT47C; Build/BP2A.250605.031.A3; Cronet/TTNetVersion:04657795 2026-01-23 QuicVersion:c67e9834 2025-09-08)"
	if hongguoV5CurrentVideoTabUserAgent != wantTabUA {
		t.Fatalf("video_tab UA = %q", hongguoV5CurrentVideoTabUserAgent)
	}

	state := hongguoV5TestState()
	profile := hongguoV5CurrentProfile(state)
	for field, want := range map[string]string{
		"VersionCode": hongguoV5CurrentVersionCode, "VersionName": hongguoV5CurrentVersionName,
		"Channel": hongguoV5CurrentChannel, "Model": "25053RT47C", "Brand": "Redmi",
		"OSVersion": "16", "OSAPI": "36", "Resolution": "1280*2772", "DPI": "520",
		"Build": "BP2A.250605.031.A3",
	} {
		got := map[string]string{
			"VersionCode": profile.VersionCode, "VersionName": profile.VersionName,
			"Channel": profile.Channel, "Model": profile.Model, "Brand": profile.Brand,
			"OSVersion": profile.OSVersion, "OSAPI": profile.OSAPI,
			"Resolution": profile.Resolution, "DPI": profile.DPI, "Build": profile.Build,
		}[field]
		if got != want {
			t.Errorf("profile.%s = %q，应为 %q", field, got, want)
		}
	}
	if profile.DeviceID != state.DeviceID || profile.InstallID != state.InstallID || profile.CDID != state.CDID {
		t.Fatalf("身份三件套没有取自身份状态: %+v", profile)
	}

	// 基础 20 项：顺序参与 SM3 签名，逐项写死。
	wantKeys := []string{
		"aid", "app_name", "version_code", "version_name", "update_version_code",
		"manifest_version_code", "os", "ssmix", "channel", "device_platform",
		"device_type", "device_brand", "os_version", "os_api", "ac", "language",
		"host_abi", "iid", "cdid", "device_id",
	}
	pairs := hongguoV5CurrentBasePairs(state)
	if len(pairs) != len(wantKeys) {
		t.Fatalf("基础 pair 数 %d，应为 20", len(pairs))
	}
	for index, want := range wantKeys {
		if pairs[index][0] != want {
			t.Fatalf("基础 pair[%d] = %q，应为 %q", index, pairs[index][0], want)
		}
	}
	values := map[string]string{}
	for _, pair := range pairs {
		values[pair[0]] = pair[1]
	}
	for key, want := range map[string]string{
		"aid": "8662", "app_name": "novelread", "version_code": "74732",
		"version_name": "7.4.7.32", "update_version_code": "74732",
		"manifest_version_code": "74732", "os": "android", "ssmix": "a",
		"channel": "update_64", "device_platform": "android",
		"device_type": "25053RT47C", "device_brand": "Redmi", "os_version": "16",
		"os_api": "36", "ac": "wifi", "language": "zh", "host_abi": "arm64-v8a",
		"iid": state.InstallID, "cdid": state.CDID, "device_id": state.DeviceID,
	} {
		if values[key] != want {
			t.Errorf("基础 pair %s = %q，应为 %q", key, values[key], want)
		}
	}
}

// TestHongguoV5CurrentEnvelopeFlagsZero 钉住完整信封的 message field 10 flags 是全零：
// 生产签名必须等于显式零 flags 的产物，且与旧的 {0x44,0x80,...} 产出不同。
func TestHongguoV5CurrentEnvelopeFlagsZero(t *testing.T) {
	flags := hongguoV5EnvelopeFlags()
	if len(flags) != 8 {
		t.Fatalf("信封 flags 长度 %d，应为 8", len(flags))
	}
	for index, value := range flags {
		if value != 0 {
			t.Fatalf("信封 flags[%d] = 0x%02x，现行客户端是全零 8 字节", index, value)
		}
	}

	originalClock := hongguoV5EnvelopeNowMillis
	hongguoV5EnvelopeNowMillis = func() int64 { return 1764550000123 }
	defer func() { hongguoV5EnvelopeNowMillis = originalClock }()

	profile := hongguoV5CurrentProfile(hongguoV5TestState())
	const query = "aid=8662&app_name=novelread&version_code=74732&_rticket=1764550000123"
	body := []byte{0x1f, 0x8b, 0x08, 0x00, 0xd3, 0x2a, 0x1c, 0x67, 0x00, 0x03}
	const stamp uint32 = 1764550000
	const nonce = "abcdefghijklmnopqrstuvwx"
	const started int64 = 1764550000000
	fixed := func() (uint32, error) { return 0x12345678, nil }

	current, err := hongguoV5EnvelopeMedusaWithTag(profile, query, body, stamp, hongguoV5CurrentField21, nonce, started, fixed)
	if err != nil {
		t.Fatalf("现行签名失败: %v", err)
	}
	zero, err := hongguoV5EnvelopeMedusaWithFlags(profile, query, body, stamp, hongguoV5CurrentField21, flags, nonce, started, fixed)
	if err != nil {
		t.Fatalf("零 flags 签名失败: %v", err)
	}
	if current != zero {
		t.Fatal("生产签名与零 flags 的产物不一致，现行信封可能还在用旧 flags")
	}
	legacy, err := hongguoV5EnvelopeMedusaWithFlags(profile, query, body, stamp, hongguoV5CurrentField21,
		[]byte{0x44, 0x80, 0, 0, 0, 0, 0, 0}, nonce, started, fixed)
	if err != nil {
		t.Fatalf("旧 flags 签名失败: %v", err)
	}
	if legacy == current {
		t.Fatal("旧 0x44 0x80 flags 与零 flags 产出相同，说明 flags 没进信封")
	}
}

// ---------------------------------------------------------------------------
// 单集 POST 形状
// ---------------------------------------------------------------------------

func TestHongguoV5CurrentSingleRequestShape(t *testing.T) {
	state := hongguoPlaybackTestState()
	model := hongguoCurrentTestEncryptedModelJSON(t)
	encoded, err := json.Marshal(map[string]any{
		"code":    0,
		"message": "SUCCESS",
		"data":    map[string]any{"video_model": model},
	})
	if err != nil {
		t.Fatal(err)
	}
	downloader, transport := newHongguoCurrentTestEngine(t, func(call hongguoCurrentTestCall) hongguoCurrentTestReply {
		return hongguoCurrentTestReply{Status: http.StatusOK, Header: hongguoCurrentTestJSONHeader(), Body: encoded}
	})

	result, err := downloader.hongguoV5CurrentSingleRequest(context.Background(), state, hongguoVideoTabTestVideoID, hongguoV5CurrentField21)
	if err != nil {
		t.Fatalf("单集请求失败: %v", err)
	}
	if len(transport.calls) != 1 {
		t.Fatalf("应恰好发出 1 次请求，实际 %d: %v", len(transport.calls), transport.names())
	}
	call := transport.lastCall(t)
	if call.Method != http.MethodPost {
		t.Errorf("method = %s，应为 POST", call.Method)
	}
	if call.Host != "reading.snssdk.com" {
		t.Errorf("host = %s，应为 reading.snssdk.com", call.Host)
	}
	if call.Path != "/novel/player/video_model/v1/" {
		t.Errorf("path = %s，应为 %s", call.Path, hongguoV5CurrentSinglePath)
	}

	for key, want := range map[string]string{
		"aid": "8662", "app_name": "novelread", "version_code": "74732",
		"version_name": "7.4.7.32", "manifest_version_code": "74732",
		"update_version_code": "74732", "os": "android", "ssmix": "a",
		"channel": "update_64", "device_platform": "android",
		"device_type": "25053RT47C", "device_brand": "Redmi", "os_version": "16",
		"os_api": "36", "ac": "wifi", "language": "zh", "host_abi": "arm64-v8a",
		"iid": state.InstallID, "cdid": state.CDID, "device_id": state.DeviceID,
	} {
		if got := call.Query.Get(key); got != want {
			t.Errorf("query[%s] = %q，应为 %q", key, got, want)
		}
	}
	if call.Query.Get("_rticket") == "" {
		t.Error("query 里没有 _rticket")
	}
	// 顺序：基础 20 项在最后补 _rticket（共 21 项）。
	keys := hongguoV5QueryKeys(call.RawQuery)
	if len(keys) != 21 || keys[0] != "aid" || keys[len(keys)-1] != "_rticket" {
		t.Errorf("单集 query 顺序不符（应为 20 项 + _rticket）: %v", keys)
	}

	// body 必须是 gzip 后的扁平 JSON，字段集合与现行客户端逐项一致。
	plain := hongguoCurrentTestGunzip(t, call.Body)
	var payload map[string]any
	decoder := json.NewDecoder(bytes.NewReader(plain))
	decoder.UseNumber()
	if err := decoder.Decode(&payload); err != nil {
		t.Fatalf("请求体不是合法 JSON: %v (%s)", err, plain)
	}
	wantPayload := map[string]string{
		"video_id": hongguoVideoTabTestVideoID, "video_id_type": "0", "device_level": "4",
		"need_all_video_definition": "true", "need_mp4_align": "false", "use_os_player": "false",
		"video_platform": "1024", "source": "4", "from_video_id": "",
	}
	if len(payload) != len(wantPayload) {
		t.Errorf("请求体字段数 %d，应为 9: %v", len(payload), payload)
	}
	for key, want := range wantPayload {
		value, ok := payload[key]
		if !ok {
			t.Errorf("请求体缺少字段 %s", key)
			continue
		}
		if got := fmt.Sprint(value); got != want {
			t.Errorf("请求体 %s = %v，应为 %s", key, value, want)
		}
	}

	// 头清单：只有 okhttp UA + 四个载体头 + x-ss-stub + 三元组。
	bodySum := md5.Sum(call.Body)
	for key, want := range map[string]string{
		"User-Agent":       hongguoV5CurrentSingleUserAgent,
		"Accept":           "application/json",
		"Content-Type":     "application/json; charset=utf-8",
		"Content-Encoding": "gzip",
		"X-Ss-Stub":        strings.ToUpper(fmt.Sprintf("%x", bodySum)),
	} {
		if got := call.Header.Get(key); got != want {
			t.Errorf("header %s = %q，应为 %q", key, got, want)
		}
	}
	for _, key := range []string{"X-Khronos", "X-Helios", "X-Medusa"} {
		if call.Header.Get(key) == "" {
			t.Errorf("缺少 v5 签名头 %s", key)
		}
	}
	for _, banned := range []string{
		"X-Gorgon", "X-Argus", "X-Ladon", "X-SS-Req-Ticket", "X-SS-DP", "lc",
		"X-Xs-From-Web", "x-reading-request", "X-Reading-Request", "Sdk-Version", "Cookie",
	} {
		if got := call.Header.Get(banned); got != "" {
			t.Errorf("现行协议不该带旧头 %s=%q", banned, got)
		}
	}
	allowed := map[string]bool{
		"User-Agent": true, "Accept": true, "Content-Type": true, "Content-Encoding": true,
		"X-Ss-Stub": true, "X-Khronos": true, "X-Helios": true, "X-Medusa": true,
		"Accept-Encoding": true,
	}
	for key := range call.Header {
		if !allowed[key] {
			t.Errorf("出现了清单外的头 %s=%q", key, call.Header.Get(key))
		}
	}

	// 签名扫出的 query 必须真命中分支 12（与信封签名同一份 comp 输入）。
	stamp, err := parseHongguoTestStamp(call.Header.Get("X-Khronos"))
	if err != nil {
		t.Fatalf("X-Khronos 不是秒级时间戳: %v", err)
	}
	if branch := hongguoV5BranchOf(call.RawQuery, call.Body, stamp); branch != hongguoV5Branch {
		t.Errorf("单集 query 没命中 v5 分支 12: %d", branch)
	}

	// 解析：data.video_model 是 JSON 字符串形态。
	media, err := hongguoAppMediaFromResult(result)
	if err != nil {
		t.Fatalf("解析 video_model 字符串失败: %v", err)
	}
	assertHongguoCurrentTestMedia(t, media)
}

func parseHongguoTestStamp(value string) (uint32, error) {
	var stamp uint64
	if _, err := fmt.Sscan(value, &stamp); err != nil {
		return 0, err
	}
	return uint32(stamp), nil
}

func assertHongguoCurrentTestMedia(t *testing.T, media providerMedia) {
	t.Helper()
	if media.URL != hongguoCurrentTestModel1080 {
		t.Errorf("URL = %q，应为 %q", media.URL, hongguoCurrentTestModel1080)
	}
	if media.Quality != 1080 {
		t.Errorf("Quality = %d，应为 1080", media.Quality)
	}
	if want := hongguoV5Unhex(hongguoCurrentTestKeyHex); !bytes.Equal(media.CENCKey, want) {
		t.Errorf("CENCKey = %x，应为 %x", media.CENCKey, want)
	}
	if len(media.Variants) != 2 {
		t.Errorf("Variants = %d，应为 2", len(media.Variants))
	}
	if media.Duration <= 0 {
		t.Errorf("Duration = %s，应为正", media.Duration)
	}
}

// TestHongguoV5CurrentSingleResultAcceptsObjectModel 兼容 data.video_model 是对象形态。
func TestHongguoV5CurrentSingleResultAcceptsObjectModel(t *testing.T) {
	var model map[string]any
	if err := json.Unmarshal([]byte(hongguoCurrentTestEncryptedModelJSON(t)), &model); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(map[string]any{
		"code": "0",
		"data": map[string]any{"video_model": model},
	})
	if err != nil {
		t.Fatal(err)
	}
	downloader, _ := newHongguoCurrentTestEngine(t, func(call hongguoCurrentTestCall) hongguoCurrentTestReply {
		return hongguoCurrentTestReply{Status: http.StatusOK, Header: hongguoCurrentTestJSONHeader(), Body: encoded}
	})
	result, err := downloader.hongguoV5CurrentSingleRequest(context.Background(), hongguoPlaybackTestState(), hongguoVideoTabTestVideoID, 0)
	if err != nil {
		t.Fatalf("单集请求失败: %v", err)
	}
	media, err := hongguoAppMediaFromResult(result)
	if err != nil {
		t.Fatalf("解析 video_model 对象失败: %v", err)
	}
	assertHongguoCurrentTestMedia(t, media)
}

// TestHongguoV5CurrentResponseSemantics 空体 / 非 200 / 业务码非 0 的语义与旧链路一致。
func TestHongguoV5CurrentResponseSemantics(t *testing.T) {
	state := hongguoPlaybackTestState()

	t.Run("空体归 errHongguoAppEmpty", func(t *testing.T) {
		downloader, _ := newHongguoCurrentTestEngine(t, func(call hongguoCurrentTestCall) hongguoCurrentTestReply {
			return hongguoCurrentTestReply{Status: http.StatusOK, Header: hongguoCurrentTestJSONHeader()}
		})
		_, err := downloader.hongguoV5CurrentSingleRequest(context.Background(), state, hongguoVideoTabTestVideoID, hongguoV5CurrentField21)
		if !errors.Is(err, errHongguoAppEmpty) {
			t.Fatalf("0 字节应归 errHongguoAppEmpty，实际 %v", err)
		}
	})

	t.Run("非 200 报 HTTP 状态", func(t *testing.T) {
		downloader, _ := newHongguoCurrentTestEngine(t, func(call hongguoCurrentTestCall) hongguoCurrentTestReply {
			return hongguoCurrentTestReply{Status: http.StatusInternalServerError, Header: hongguoCurrentTestJSONHeader(), Body: []byte("boom")}
		})
		_, err := downloader.hongguoV5CurrentSingleRequest(context.Background(), state, hongguoVideoTabTestVideoID, hongguoV5CurrentField21)
		if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("非 200 应报 HTTP 500，实际 %v", err)
		}
	})

	t.Run("业务码非 0 带出 code", func(t *testing.T) {
		downloader, _ := newHongguoCurrentTestEngine(t, func(call hongguoCurrentTestCall) hongguoCurrentTestReply {
			return hongguoCurrentTestReply{Status: http.StatusOK, Header: hongguoCurrentTestJSONHeader(), Body: []byte(`{"code":101113,"message":"CHAPTER_INFO_GET_ERROR"}`)}
		})
		_, err := downloader.hongguoV5CurrentSingleRequest(context.Background(), state, hongguoVideoTabTestVideoID, hongguoV5CurrentField21)
		if err == nil || !strings.Contains(err.Error(), "101113") {
			t.Fatalf("业务码非 0 应报含 code 的错误，实际 %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// video_tab GET 形状
// ---------------------------------------------------------------------------

func TestHongguoV5CurrentVideoTabRequestShape(t *testing.T) {
	state := hongguoPlaybackTestState()
	encoded, err := json.Marshal(map[string]any{
		"code":    0,
		"message": "SUCCESS",
		"data": map[string]any{
			"video_model_data": map[string]any{
				hongguoVideoTabTestVideoID: map[string]any{
					"video_model": hongguoCurrentTestEncryptedModelJSON(t),
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	downloader, transport := newHongguoCurrentTestEngine(t, func(call hongguoCurrentTestCall) hongguoCurrentTestReply {
		return hongguoCurrentTestReply{Status: http.StatusOK, Header: hongguoCurrentTestJSONHeader(), Body: encoded}
	})

	base := hongguoV5CurrentTabBases[0]
	result, err := downloader.hongguoV5CurrentVideoTabRequest(context.Background(), base, state, hongguoVideoTabTestVideoID)
	if err != nil {
		t.Fatalf("video_tab 请求失败: %v", err)
	}
	call := transport.lastCall(t)
	if call.Method != http.MethodGet {
		t.Errorf("method = %s，应为 GET", call.Method)
	}
	if call.Host != "api5-normal-sinfonlineb.fqnovel.com" {
		t.Errorf("host = %s，应为 b 主机", call.Host)
	}
	if call.Path != "/reading/bookapi/video_tab/multi_video_model/v1/" {
		t.Errorf("path = %s，应为 %s", call.Path, hongguoV5CurrentTabPath)
	}
	if len(call.Body) != 0 {
		t.Errorf("GET 不应带 body，实际 %d 字节", len(call.Body))
	}

	wantKeys := []string{
		"aid", "app_name", "version_code", "version_name", "update_version_code",
		"manifest_version_code", "os", "ssmix", "channel", "device_platform",
		"device_type", "device_brand", "os_version", "os_api", "ac", "language",
		"host_abi", "iid", "cdid", "device_id",
		"video_id", "video_id_type", "device_level", "need_all_video_definition",
		"need_mp4_align", "use_os_player", "video_platform", "source", "from_video_id",
		"_rticket",
	}
	keys := hongguoV5QueryKeys(call.RawQuery)
	if len(keys) != len(wantKeys) {
		t.Fatalf("video_tab query 有 %d 项，应为 %d 项: %v", len(keys), len(wantKeys), keys)
	}
	for index, want := range wantKeys {
		if keys[index] != want {
			t.Errorf("video_tab query[%d] = %q，应为 %q", index, keys[index], want)
		}
	}

	for key, want := range map[string]string{
		"version_code": "74732", "version_name": "7.4.7.32",
		"manifest_version_code": "74732", "update_version_code": "74732",
		"device_type": "25053RT47C", "device_brand": "Redmi", "os_version": "16",
		"os_api": "36", "channel": "update_64", "iid": state.InstallID,
		"cdid": state.CDID, "device_id": state.DeviceID,
		"video_id": hongguoVideoTabTestVideoID, "video_id_type": "0", "device_level": "1",
		"need_all_video_definition": "1", "need_mp4_align": "0", "use_os_player": "0",
		"video_platform": "1024", "source": "0",
	} {
		if got := call.Query.Get(key); got != want {
			t.Errorf("query[%s] = %q，应为 %q", key, got, want)
		}
	}
	if values, ok := call.Query["from_video_id"]; !ok || len(values) != 1 || values[0] != "" {
		t.Errorf("from_video_id 必须以空串出现，实际 %v", call.Query["from_video_id"])
	}
	if call.Query.Get("_rticket") == "" {
		t.Error("query 里没有 _rticket")
	}

	for key, want := range map[string]string{
		"User-Agent":      hongguoV5CurrentVideoTabUserAgent,
		"Accept":          "application/json; charset=utf-8",
		"Accept-Language": "zh-CN,zh;q=0.9",
	} {
		if got := call.Header.Get(key); got != want {
			t.Errorf("header %s = %q，应为 %q", key, got, want)
		}
	}
	for _, key := range []string{"X-Khronos", "X-Helios", "X-Medusa"} {
		if call.Header.Get(key) == "" {
			t.Errorf("缺少 v5 签名头 %s", key)
		}
	}
	for _, banned := range []string{
		"Content-Type", "Content-Encoding", "X-Ss-Stub", "Cookie", "X-Gorgon", "X-Argus",
		"X-Ladon", "X-SS-Req-Ticket", "X-SS-DP", "lc", "X-Xs-From-Web",
		"x-reading-request", "X-Reading-Request", "Sdk-Version",
	} {
		if got := call.Header.Get(banned); got != "" {
			t.Errorf("video_tab 不该带 %s=%q", banned, got)
		}
	}
	allowed := map[string]bool{
		"User-Agent": true, "Accept": true, "Accept-Language": true,
		"X-Khronos": true, "X-Helios": true, "X-Medusa": true, "Accept-Encoding": true,
	}
	for key := range call.Header {
		if !allowed[key] {
			t.Errorf("video_tab 出现了清单外的头 %s=%q", key, call.Header.Get(key))
		}
	}

	// 签名对空字节算：分支 12 必须命中。
	stamp, err := parseHongguoTestStamp(call.Header.Get("X-Khronos"))
	if err != nil {
		t.Fatalf("X-Khronos 不是秒级时间戳: %v", err)
	}
	if branch := hongguoV5BranchOf(call.RawQuery, nil, stamp); branch != hongguoV5Branch {
		t.Errorf("video_tab query 没命中 v5 分支 12: %d", branch)
	}

	media, err := hongguoAppMediaFromVideoTab(result, hongguoVideoTabTestVideoID)
	if err != nil {
		t.Fatalf("解析 video_tab 响应失败: %v", err)
	}
	assertHongguoCurrentTestMedia(t, media)
}

// ---------------------------------------------------------------------------
// resolveHongguoAppMedia 的顺序、回退与身份恢复
// ---------------------------------------------------------------------------

func TestHongguoResolveCurrentVideoTabFirst(t *testing.T) {
	downloader, transport := newHongguoCurrentTestEngine(t, func(call hongguoCurrentTestCall) hongguoCurrentTestReply {
		switch {
		case hongguoCurrentTestRegisterCall(call):
			return hongguoCurrentTestRegisterReply("7000000000000000001", "7000000000000000002")
		case call.Method == http.MethodGet && call.Path == hongguoV5CurrentTabPath && call.Host == "api5-normal-sinfonlineb.fqnovel.com":
			return hongguoCurrentTestTabReply(hongguoVideoTabTestVideoID)
		default:
			return hongguoCurrentTestReply{Status: http.StatusInternalServerError, Body: []byte("unexpected")}
		}
	})

	media, err := downloader.resolveHongguoAppMedia(context.Background(), hongguoVideoTabTestVideoID)
	if err != nil {
		t.Fatalf("resolve 失败: %v", err)
	}
	if media.URL == "" || media.Quality != 1080 {
		t.Fatalf("取流结果不符: url=%q quality=%d", media.URL, media.Quality)
	}
	names := transport.names()
	want := []string{
		"POST log.snssdk.com/service/2/device_register/",
		"GET api5-normal-sinfonlineb.fqnovel.com/reading/bookapi/video_tab/multi_video_model/v1/",
	}
	if strings.Join(names, "|") != strings.Join(want, "|") {
		t.Fatalf("请求顺序不符\n got  %v\n want %v", names, want)
	}
}

func TestHongguoResolveCurrentSingleFallback(t *testing.T) {
	downloader, transport := newHongguoCurrentTestEngine(t, func(call hongguoCurrentTestCall) hongguoCurrentTestReply {
		switch {
		case hongguoCurrentTestRegisterCall(call):
			return hongguoCurrentTestRegisterReply("7000000000000000001", "7000000000000000002")
		case call.Method == http.MethodGet && call.Path == hongguoV5CurrentTabPath && call.Host == "api5-normal-sinfonlineb.fqnovel.com":
			return hongguoCurrentTestEmptyReply()
		case call.Method == http.MethodPost && call.Path == hongguoV5CurrentSinglePath && call.Host == "reading.snssdk.com":
			return hongguoCurrentTestSingleReply()
		default:
			return hongguoCurrentTestReply{Status: http.StatusInternalServerError, Body: []byte("unexpected")}
		}
	})

	media, err := downloader.resolveHongguoAppMedia(context.Background(), hongguoVideoTabTestVideoID)
	if err != nil {
		t.Fatalf("resolve 失败: %v", err)
	}
	if media.URL == "" {
		t.Fatal("没有取到媒体地址")
	}
	names := transport.names()
	want := []string{
		"POST log.snssdk.com/service/2/device_register/",
		"GET api5-normal-sinfonlineb.fqnovel.com/reading/bookapi/video_tab/multi_video_model/v1/",
		"POST reading.snssdk.com/novel/player/video_model/v1/",
	}
	if strings.Join(names, "|") != strings.Join(want, "|") {
		t.Fatalf("请求顺序不符（b 空后应走单集并立刻返回）\n got  %v\n want %v", names, want)
	}
}

func TestHongguoResolveCurrentHostsThenLegacyVideoTab(t *testing.T) {
	hongguoCurrentTestCloseRotateGate(t)
	t.Cleanup(hongguoV5ClearEmptyCooldown)

	downloader, transport := newHongguoCurrentTestEngine(t, func(call hongguoCurrentTestCall) hongguoCurrentTestReply {
		switch {
		case hongguoCurrentTestRegisterCall(call):
			return hongguoCurrentTestRegisterReply("7000000000000000001", "7000000000000000002")
		case call.Path == hongguoV5CurrentSinglePath && call.Host == "reading.snssdk.com":
			// 单集 200 + 0 字节。
			return hongguoCurrentTestEmptyReply()
		case call.Path == hongguoV5CurrentTabPath && (call.Host == "api5-normal-sinfonlineb.fqnovel.com" ||
			call.Host == "api5-normal-hl.fqnovel.com" || call.Host == "api5-normal-lf.fqnovel.com"):
			// 现行协议三个 host 全部 200 + 0 字节。
			return hongguoCurrentTestEmptyReply()
		case call.Method == http.MethodGet && call.Path == hongguoVideoTabPath && call.Host == "api5-normal-sinfonlinea.fqnovel.com":
			return hongguoCurrentTestTabReply(hongguoVideoTabTestVideoID)
		default:
			return hongguoCurrentTestReply{Status: http.StatusInternalServerError, Body: []byte("unexpected")}
		}
	})

	media, err := downloader.resolveHongguoAppMedia(context.Background(), hongguoVideoTabTestVideoID)
	if err != nil {
		t.Fatalf("resolve 失败: %v", err)
	}
	if media.URL == "" {
		t.Fatal("没有取到媒体地址")
	}
	names := transport.names()
	want := []string{
		"POST log.snssdk.com/service/2/device_register/",
		"GET api5-normal-sinfonlineb.fqnovel.com/reading/bookapi/video_tab/multi_video_model/v1/",
		"POST reading.snssdk.com/novel/player/video_model/v1/",
		"GET api5-normal-hl.fqnovel.com/reading/bookapi/video_tab/multi_video_model/v1/",
		"GET api5-normal-lf.fqnovel.com/reading/bookapi/video_tab/multi_video_model/v1/",
		"GET api5-normal-sinfonlinea.fqnovel.com/reading/bookapi/video_tab/multi_video_model/v1/",
	}
	if strings.Join(names, "|") != strings.Join(want, "|") {
		t.Fatalf("请求顺序不符\n got  %v\n want %v", names, want)
	}
}

func TestHongguoResolveRotatesIdentityOnceOnEmpty(t *testing.T) {
	t.Cleanup(hongguoV5ClearEmptyCooldown)
	t.Cleanup(func() {
		hongguoPlaybackRotateGate.mu.Lock()
		hongguoPlaybackRotateGate.until = time.Time{}
		hongguoPlaybackRotateGate.mu.Unlock()
	})
	hongguoPlaybackRotateGate.mu.Lock()
	hongguoPlaybackRotateGate.until = time.Time{}
	hongguoPlaybackRotateGate.mu.Unlock()

	var registers int32
	const (
		firstDevice  = "7000000000000000001"
		firstInstall = "7000000000000000002"
		nextDevice   = "8000000000000000001"
		nextInstall  = "8000000000000000002"
	)
	downloader, transport := newHongguoCurrentTestEngine(t, func(call hongguoCurrentTestCall) hongguoCurrentTestReply {
		if hongguoCurrentTestRegisterCall(call) {
			if atomic.AddInt32(&registers, 1) == 1 {
				return hongguoCurrentTestRegisterReply(firstDevice, firstInstall)
			}
			return hongguoCurrentTestRegisterReply(nextDevice, nextInstall)
		}
		if call.Method == http.MethodGet && call.Path == hongguoV5CurrentTabPath && call.Host == "api5-normal-sinfonlineb.fqnovel.com" {
			if call.Query.Get("iid") == nextInstall {
				return hongguoCurrentTestTabReply(hongguoVideoTabTestVideoID)
			}
			return hongguoCurrentTestEmptyReply()
		}
		return hongguoCurrentTestEmptyReply()
	})

	media, err := downloader.resolveHongguoAppMedia(context.Background(), hongguoVideoTabTestVideoID)
	if err != nil {
		t.Fatalf("换身份后应能取流: %v", err)
	}
	if media.URL == "" {
		t.Fatal("没有取到媒体地址")
	}
	if got := atomic.LoadInt32(&registers); got != 2 {
		t.Fatalf("登记次数 %d，应为 2（进程首播一次 + 全空换身份一次）", got)
	}
	names := transport.names()
	want := []string{
		"POST log.snssdk.com/service/2/device_register/",
		"GET api5-normal-sinfonlineb.fqnovel.com/reading/bookapi/video_tab/multi_video_model/v1/",
		"POST reading.snssdk.com/novel/player/video_model/v1/",
		"GET api5-normal-hl.fqnovel.com/reading/bookapi/video_tab/multi_video_model/v1/",
		"GET api5-normal-lf.fqnovel.com/reading/bookapi/video_tab/multi_video_model/v1/",
		"POST log.snssdk.com/service/2/device_register/",
		"GET api5-normal-sinfonlineb.fqnovel.com/reading/bookapi/video_tab/multi_video_model/v1/",
	}
	if strings.Join(names, "|") != strings.Join(want, "|") {
		t.Fatalf("请求顺序不符（应只换一次身份重跑现行协议）\n got  %v\n want %v", names, want)
	}
	if allowed := hongguoPlaybackRotateAllowed(time.Now()); allowed {
		t.Fatal("换身份成功后 30 秒冷却内不应允许再次换身份")
	}
}

func TestHongguoResolveRotationRespectsCooldown(t *testing.T) {
	hongguoCurrentTestCloseRotateGate(t)
	t.Cleanup(hongguoV5ClearEmptyCooldown)
	hongguoV5ClearEmptyCooldown()

	var registers int32
	downloader, _ := newHongguoCurrentTestEngine(t, func(call hongguoCurrentTestCall) hongguoCurrentTestReply {
		if hongguoCurrentTestRegisterCall(call) {
			atomic.AddInt32(&registers, 1)
			return hongguoCurrentTestRegisterReply("7000000000000000001", "7000000000000000002")
		}
		return hongguoCurrentTestEmptyReply()
	})

	_, err := downloader.resolveHongguoAppMedia(context.Background(), hongguoVideoTabTestVideoID)
	if err == nil {
		t.Fatal("全部空响应不该返回成功")
	}
	if !errors.Is(err, errHongguoAppEmpty) && !errors.Is(err, errHongguoAppNoMedia) {
		t.Fatalf("应上报空响应 / NoMedia，实际 %v", err)
	}
	if got := atomic.LoadInt32(&registers); got != 1 {
		t.Fatalf("冷却期内登记次数 %d，应为 1（只做进程首播绑定，不换身份）", got)
	}
	if hongguoPlaybackRotateAllowed(time.Now()) {
		t.Fatal("冷却闸门应保持关闭")
	}
}

// TestHongguoPlaybackSessionIdentityBindsOnce 并发首播共用同一次「进程内首次登记」。
func TestHongguoPlaybackSessionIdentityBindsOnce(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() {
		once.Do(func() { close(release) })
	})
	var registers int32
	downloader, transport := newHongguoCurrentTestEngine(t, func(call hongguoCurrentTestCall) hongguoCurrentTestReply {
		if hongguoCurrentTestRegisterCall(call) {
			if atomic.AddInt32(&registers, 1) == 1 {
				close(started)
				<-release
			}
			return hongguoCurrentTestRegisterReply("7000000000000000001", "7000000000000000002")
		}
		return hongguoCurrentTestEmptyReply()
	})

	results := make(chan hongguoIdentityState, 2)
	go func() { results <- downloader.hongguoPlaybackSessionIdentity(context.Background()) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("首次登记没有开始")
	}
	go func() { results <- downloader.hongguoPlaybackSessionIdentity(context.Background()) }()
	time.Sleep(50 * time.Millisecond)
	once.Do(func() { close(release) })

	var first, second hongguoIdentityState
	for index := 0; index < 2; index++ {
		select {
		case state := <-results:
			if index == 0 {
				first = state
			} else {
				second = state
			}
		case <-time.After(3 * time.Second):
			t.Fatal("会话身份返回超时")
		}
	}
	if got := atomic.LoadInt32(&registers); got != 1 {
		t.Fatalf("并发首播登记次数 %d，应为 1", got)
	}
	if !hongguoIdentityValid(first) || first != second {
		t.Fatalf("并发首播身份不一致: first=%+v second=%+v", first, second)
	}
	if len(transport.names()) < 1 {
		t.Fatal("没有发出登记请求")
	}
}
