package core

// 红果取流的「现行 App 7.4.7.32」协议（2026-12-19 起的主入口）。
//
// 背景：2026-12-15 起用户反馈红果「首次能播、第二次就取流失败」，手机端报
// 「红果 App 接口未返回有效数据」（HTTP 200 + 0 字节）。核对上游
// N3urda/hongguoTV 0.16.30（2026-12-03，issue #179）与 HongGuo-PC 6.42（12-03）
// 的结论：站方已把准入切到 7.4.7.32 客户端的请求形状——
//   - 设备档案 25053RT47C / Redmi / Android 16 / API 36 / 1280*2772 / 520 /
//     Build BP2A.250605.031.A3 / 渠道 update_64；
//   - query 是「当前 App 基础 20 项」（顺序参与 SM3 签名），单集入口再多一个 _rticket；
//   - Medusa 信封补齐到字段 38（device 36 tag）且 **message field 10 的 flags 全零**
//     （旧信封沿用 0x44 0x80），message field 21 = 369（zigzag 738，312 会 200 + 0B）；
//   - 两个入口：POST reading.snssdk.com/novel/player/video_model/v1/（gzip 后的扁平
//     JSON，单集），以及 GET video_tab（v5 签名，b / hl / lf 三个 host 备用）。
//
// 旧的 7.3.9.32 老签名 video_tab、7.4.5.32 信封 player/v1 与三条老入口全部保留为回退，
// 但 12-15 之后对陈旧 / 旧画像请求已统一回 200 + 0 字节，不能当主入口。
// 身份侧：上游已不在进程间复用身份；我们每个进程首次取流重新登记一个匿名身份，
// 新协议全空时再换一次身份重试（见 resolveHongguoAppMedia）。
//
// 12-19 本机实测（临时探测脚本，已删除）：用新登记身份走上表两个入口，单集 POST
// 返回 ~6.3KB、code=0，解析出 720P / 2 变体 / 16B CENC key；三 host 的 video_tab
// 全部 200 / ~21KB、code=0，解析出 1080P / 10 变体；同一身份连续多次（同 vid、
// 换 vid、换身份后）全部成功。

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// hongguoV5CurrentVersionCode / Name 是 7.4.7.32 画像的 App 版本。
	// query、信封、UA 必须成套使用，改一个就会退回 200 + 0 字节。
	hongguoV5CurrentVersionCode = "74732"
	hongguoV5CurrentVersionName = "7.4.7.32"

	// 7.4.7.32 画像的固定设备档案（只有 DeviceID / InstallID / CDID 取自身份状态）。
	hongguoV5CurrentDeviceModel = "25053RT47C"
	hongguoV5CurrentDeviceBrand = "Redmi"
	hongguoV5CurrentOSVersion   = "16"
	hongguoV5CurrentOSAPI       = "36"
	hongguoV5CurrentResolution  = "1280*2772"
	hongguoV5CurrentDPI         = "520"
	hongguoV5CurrentBuild       = "BP2A.250605.031.A3"
	hongguoV5CurrentChannel     = "update_64"

	// hongguoV5CurrentField21 是 7.4.7.32 画像的 medusa message field 21。
	// 上游 0.16.30 实测：现行 App 发 369（zigzag 738），312 会被 200 + 0 字节拒掉。
	hongguoV5CurrentField21 = 369

	// hongguoV5CurrentSinglePath 是单集取流入口（挂在 reading.snssdk.com 上）。
	hongguoV5CurrentSinglePath = "/novel/player/video_model/v1/"
	// hongguoV5CurrentTabPath 是现行 App 的 video_tab 入口（v5 签名，GET）。
	hongguoV5CurrentTabPath = "/reading/bookapi/video_tab/multi_video_model/v1/"

	// hongguoV5CurrentSingleUserAgent 是单集 POST 用的 UA（okhttp 形态）。
	hongguoV5CurrentSingleUserAgent = "okhttp/4.12.0"
	// hongguoV5CurrentVideoTabUserAgent 是 video_tab GET 用的 UA 原文：
	// 装的是 7.4.7.32，但 TTNet 的 UA 尾巴仍停在 73932 / 7.3.9.32（与旧 video_tab 同源）。
	hongguoV5CurrentVideoTabUserAgent = "com.phoenix.read/73932 (Linux; U; Android 16; zh_CN; 25053RT47C; Build/BP2A.250605.031.A3; Cronet/TTNetVersion:04657795 2026-01-23 QuicVersion:c67e9834 2025-09-08)"
)

// 两个入口的 base 做成变量而不是常量：离线单测用它们指向本地桩，
// 生产值就是线上真实地址（不可改动）。
var (
	// hongguoV5CurrentSingleBase 是单集 POST 的入口域名。
	hongguoV5CurrentSingleBase = "https://reading.snssdk.com"
	// hongguoV5CurrentTabBases 是 video_tab GET 的三个备用 host，顺序即尝试顺序：
	// 先 b 主机（与目录/详情同一集群），失败再 hl、lf。
	hongguoV5CurrentTabBases = []string{
		"https://api5-normal-sinfonlineb.fqnovel.com",
		"https://api5-normal-hl.fqnovel.com",
		"https://api5-normal-lf.fqnovel.com",
	}
)

// hongguoV5CurrentProfile 还原 7.4.7.32 画像的设备描述。
// 设备档案全部取常量，只有身份三件套取自身份状态（每次登记独有）。
func hongguoV5CurrentProfile(state hongguoIdentityState) hongguoV5Profile {
	return hongguoV5Profile{
		DeviceID:    state.DeviceID,
		InstallID:   state.InstallID,
		CDID:        state.CDID,
		VersionCode: hongguoV5CurrentVersionCode,
		VersionName: hongguoV5CurrentVersionName,
		Channel:     hongguoV5CurrentChannel,
		Model:       hongguoV5CurrentDeviceModel,
		Brand:       hongguoV5CurrentDeviceBrand,
		OSVersion:   hongguoV5CurrentOSVersion,
		OSAPI:       hongguoV5CurrentOSAPI,
		Resolution:  hongguoV5CurrentResolution,
		DPI:         hongguoV5CurrentDPI,
		Build:       hongguoV5CurrentBuild,
		UserAgent:   hongguoV5CurrentVideoTabUserAgent,
		State:       state,
	}
}

// hongguoV5CurrentBasePairs 按现行客户端实际发送的顺序给出「基础 20 项」。
//
// 顺序参与 SM3 摘要，不能换成 map/字母序；`_rticket` 不在这 20 项里，
// 由单集入口 / video_tab 各自追加在自己的尾段（见下面的 pair 组装处）。
func hongguoV5CurrentBasePairs(state hongguoIdentityState) [][2]string {
	return [][2]string{
		{"aid", hongguoPlaybackAID},
		{"app_name", "novelread"},
		{"version_code", hongguoV5CurrentVersionCode},
		{"version_name", hongguoV5CurrentVersionName},
		{"update_version_code", hongguoV5CurrentVersionCode},
		{"manifest_version_code", hongguoV5CurrentVersionCode},
		{"os", "android"},
		{"ssmix", "a"},
		{"channel", hongguoV5CurrentChannel},
		{"device_platform", "android"},
		{"device_type", hongguoV5CurrentDeviceModel},
		{"device_brand", hongguoV5CurrentDeviceBrand},
		{"os_version", hongguoV5CurrentOSVersion},
		{"os_api", hongguoV5CurrentOSAPI},
		{"ac", "wifi"},
		{"language", "zh"},
		{"host_abi", "arm64-v8a"},
		{"iid", state.InstallID},
		{"cdid", state.CDID},
		{"device_id", state.DeviceID},
	}
}

// hongguoV5CurrentVideoTabPairs 是 video_tab 入口追加的 9 个业务参数（顺序固定）。
func hongguoV5CurrentVideoTabPairs(videoID string) [][2]string {
	return [][2]string{
		{"video_id", videoID},
		{"video_id_type", "0"},
		{"device_level", "1"},
		{"need_all_video_definition", "1"},
		{"need_mp4_align", "0"},
		{"use_os_player", "0"},
		{"video_platform", "1024"},
		{"source", "0"},
		{"from_video_id", ""},
	}
}

// hongguoV5CurrentSinglePayload 是单集 POST 的请求体（gzip 之前的扁平 JSON）。
// 字段集合与取值逐项对应上游现行客户端，多一个少一个都会被判成另一台客户端。
func hongguoV5CurrentSinglePayload(videoID string) map[string]any {
	return map[string]any{
		"video_id":                  videoID,
		"video_id_type":             0,
		"device_level":              4,
		"need_all_video_definition": true,
		"need_mp4_align":            false,
		"use_os_player":             false,
		"video_platform":            1024,
		"source":                    4,
		"from_video_id":             "",
	}
}

// hongguoV5CurrentSign 用 7.4.7.32 画像的封装签名算出「最终 query + 三元组头」。
//
// query 由 hongguoV5TunePairs 扫出能让分支号命中 12 的 `_rticket`，返回值必须原样发出；
// 头里只有 `x-khronos` / `x-helios` / `x-medusa`（无 Gorgon / Argus / Ladon），
// 与旧五件套完全不同。body 传 nil/空切片时按空字节签名（video_tab GET 就是这种）。
func hongguoV5CurrentSign(profile hongguoV5Profile, pairs [][2]string, body []byte, now time.Time, tag int) (string, http.Header, error) {
	if tag == 0 {
		tag = hongguoV5CurrentField21
	}
	query, err := hongguoV5TunePairs(pairs, body, now)
	if err != nil {
		return "", nil, err
	}
	stamp := uint32(now.Unix())
	medusa, err := hongguoV5EnvelopeMedusaWithTag(profile, query, body, stamp, tag,
		hongguoV5ProcessNonce, hongguoV5ProcessStarted, hongguoV5Random)
	if err != nil {
		return "", nil, err
	}
	heliosRandom, err := hongguoV5Random()
	if err != nil {
		return "", nil, err
	}
	header := make(http.Header)
	header.Set("x-khronos", strconv.FormatUint(uint64(stamp), 10))
	header.Set("x-helios", hongguoV5Helios(stamp, heliosRandom))
	header.Set("x-medusa", medusa)
	return query, header, nil
}

// hongguoV5CurrentSingleRequest 发一次 74732 单集 POST 并返回解析后的 JSON。
//
// 请求形状：POST https://reading.snssdk.com/novel/player/video_model/v1/?<query>
// header 只有 UA(okhttp/4.12.0) / Accept / Content-Type / Content-Encoding(gzip) /
// x-ss-stub（压缩体的 MD5 大写）与三元组签名头；不带 Cookie / lc / x-reading-request。
// tag 为 0 时用现行档位 369。
func (downloader *Downloader) hongguoV5CurrentSingleRequest(ctx context.Context, state hongguoIdentityState, videoID string, tag int) (map[string]any, error) {
	if tag == 0 {
		tag = hongguoV5CurrentField21
	}
	raw, err := json.Marshal(hongguoV5CurrentSinglePayload(videoID))
	if err != nil {
		return nil, errors.New("无法准备红果取流请求")
	}
	body, err := hongguoV5Gzip(raw)
	if err != nil {
		return nil, errors.New("无法压缩红果取流请求")
	}
	profile := hongguoV5CurrentProfile(state)
	pairs := append(hongguoV5CurrentBasePairs(state), [2]string{"_rticket", ""})
	query, header, err := hongguoV5CurrentSign(profile, pairs, body, time.Now(), tag)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		hongguoV5CurrentSingleBase+hongguoV5CurrentSinglePath+"?"+query, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("无法准备红果取流请求")
	}
	request.Header.Set("User-Agent", hongguoV5CurrentSingleUserAgent)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	request.Header.Set("Content-Encoding", "gzip")
	bodySum := md5.Sum(body)
	request.Header.Set("x-ss-stub", strings.ToUpper(hex.EncodeToString(bodySum[:])))
	for key, values := range header {
		for _, value := range values {
			request.Header.Set(key, value)
		}
	}
	return downloader.hongguoV5CurrentDo(ctx, request)
}

// hongguoV5CurrentSingleMedia 走 74732 单集入口取一集的播放模型并解析。
func (downloader *Downloader) hongguoV5CurrentSingleMedia(ctx context.Context, state hongguoIdentityState, videoID string) (providerMedia, error) {
	result, err := downloader.hongguoV5CurrentSingleRequest(ctx, state, videoID, hongguoV5CurrentField21)
	if err != nil {
		return providerMedia{}, err
	}
	return hongguoAppMediaFromResult(result)
}

// hongguoV5CurrentVideoTabRequest 发一次 74732 的 GET video_tab 并返回解析后的 JSON。
//
// 与单集入口的差别：GET、无 body（签名对空字节）、只有 UA / Accept / Accept-Language
// 与三元组签名头——**不带** Content-Type / Content-Encoding / x-ss-stub / Cookie。
func (downloader *Downloader) hongguoV5CurrentVideoTabRequest(ctx context.Context, base string, state hongguoIdentityState, videoID string) (map[string]any, error) {
	profile := hongguoV5CurrentProfile(state)
	pairs := append(hongguoV5CurrentBasePairs(state), hongguoV5CurrentVideoTabPairs(videoID)...)
	pairs = append(pairs, [2]string{"_rticket", ""})
	query, header, err := hongguoV5CurrentSign(profile, pairs, nil, time.Now(), hongguoV5CurrentField21)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(base, "/")+hongguoV5CurrentTabPath+"?"+query, nil)
	if err != nil {
		return nil, errors.New("无法准备红果取流请求")
	}
	request.Header.Set("User-Agent", hongguoV5CurrentVideoTabUserAgent)
	request.Header.Set("Accept", "application/json; charset=utf-8")
	request.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	for key, values := range header {
		for _, value := range values {
			request.Header.Set(key, value)
		}
	}
	return downloader.hongguoV5CurrentDo(ctx, request)
}

// hongguoV5CurrentVideoTabMediaAt 走指定 base 的 74732 video_tab 取一集的播放模型。
// 解析沿用 hongguoAppMediaFromVideoTab（data.video_model_data[vid].video_model）。
func (downloader *Downloader) hongguoV5CurrentVideoTabMediaAt(ctx context.Context, base string, state hongguoIdentityState, videoID string) (providerMedia, error) {
	result, err := downloader.hongguoV5CurrentVideoTabRequest(ctx, base, state, videoID)
	if err != nil {
		return providerMedia{}, err
	}
	return hongguoAppMediaFromVideoTab(result, videoID)
}

// hongguoV5CurrentDo 发送已按 7.4.7.32 形状准备好的请求并做统一响应校验。
//
// 语义与旧链路保持一致：非 200 报错；空体 / 超限归 errHongguoAppEmpty；
// JSON 用 UseNumber 解析；业务 code 非 0 报「红果取流接口暂不可用（code）」。
func (downloader *Downloader) hongguoV5CurrentDo(ctx context.Context, request *http.Request) (map[string]any, error) {
	response, err := downloader.doPreparedCatalogRequest(request, 20*time.Second, nil)
	if err != nil {
		return nil, fmt.Errorf("红果取流请求失败: %w", publicError(err))
	}
	content, readErr := io.ReadAll(io.LimitReader(response.Body, providerMaxBodyBytes+1))
	response.Body.Close()
	if readErr != nil {
		return nil, errors.New("红果取流响应读取中断")
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("红果取流接口 HTTP %d", response.StatusCode)
	}
	if len(content) == 0 || len(content) > providerMaxBodyBytes {
		return nil, errHongguoAppEmpty
	}
	var result map[string]any
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.UseNumber()
	if err := decoder.Decode(&result); err != nil || result == nil {
		return nil, errors.New("红果取流接口返回格式异常")
	}
	code := firstNonEmpty(mapString(result, "code", "Code", "status_code"), mapString(nestedMap(result, "BaseResp"), "StatusCode"))
	if code != "" && code != "0" {
		return nil, fmt.Errorf("红果取流接口暂不可用（%s）", truncate(code, 20))
	}
	return result, nil
}
