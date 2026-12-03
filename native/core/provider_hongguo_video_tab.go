package core

// 红果取流的 video_tab 形态（2026-12-03 起的主入口）。
//
// 背景：2026-12-03 实测 `POST /novel/player/multi_video_model/player/v1`（v5 信封）
// 与 v1 形态、三条老入口全部 HTTP 200 + 0 字节，而
//
//	GET /reading/bookapi/video_tab/multi_video_model/v1/
//
// 同一身份、同一 vid 立刻返回 21.5KB 的 video_model（code=0）。
// 上游 N3urda/hongguoTV 0.16.28 也把这条 GET 当作首选接口（见其
// ContentRepository.tabVideoModel，注释记录了 11 月以来两次开合）。
//
// 签名沿用播放那套五件套（X-Gorgon / X-Khronos / X-Argus / X-Ladon +
// X-SS-Req-Ticket），见 provider_hongguo_playback_sign.go，不另写一套。
//
// 实测矩阵（2026-12-03 09:59，同一身份同一 vid）：
//
//	GET  video_tab 73932 a 集群 → 21500 字节 code=0
//	GET  video_tab 73932 b 集群 → 21480 字节 code=0
//	GET  video_tab 74532 a 集群 → 21471 字节 code=0
//	POST /novel/player/multi_video_model/v1 → 200 / 0 字节
//
// 也就是说 version_code 在这条路径上不是判据，但保持与上游一致的 7.3.9.32
// 是最省事的做法（上游 playbackRequest 就把 profile 固定成 73932）。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	// hongguoVideoTabPath 是官方 App 现行的播放模型接口。
	hongguoVideoTabPath = "/reading/bookapi/video_tab/multi_video_model/v1/"

	// video_tab 形态的客户端档案。上游在 playbackRequest 里固定成这一组。
	hongguoVideoTabVersion   = "73932"
	hongguoVideoTabVersionNa = "7.3.9.32"
)

// hongguoVideoTabQuery 构造 video_tab 的 query。
//
// 在既有取流 query（登记身份 + 登记机型）的基础上覆盖版本三件套，再补上
// GetVideoModelRequest 的 9 个业务参数 —— 少任一个服务端回 100103 PARAM_INVALID
// （上游注释里的结论，实测也一致）。
func hongguoVideoTabQuery(state hongguoIdentityState, videoID string) url.Values {
	values := hongguoPlaybackQuery(state)
	for _, key := range []string{"version_code", "manifest_version_code", "update_version_code", "pv_player"} {
		values.Set(key, hongguoVideoTabVersion)
	}
	values.Set("version_name", hongguoVideoTabVersionNa)
	values.Set("video_id", videoID)
	values.Set("video_id_type", "0")
	values.Set("device_level", "1")
	values.Set("need_all_video_definition", "1")
	values.Set("need_mp4_align", "0")
	values.Set("use_os_player", "0")
	values.Set("video_platform", "1024")
	values.Set("source", "0")
	values.Set("from_video_id", "")
	return values
}

// hongguoVideoTabMedia 走 GET video_tab 取一集的播放模型。
//
// 返回语义与其它入口保持一致：空体 = errHongguoAppEmpty（服务端软拒绝），
// 响应正常但没有本次 vid = errHongguoAppNoMedia，调用方据此决定是否继续下一条。
func (downloader *Downloader) hongguoVideoTabMedia(ctx context.Context, state hongguoIdentityState, videoID string) (providerMedia, error) {
	return downloader.hongguoVideoTabMediaAt(ctx, hongguoPlaybackBaseURL, state, videoID)
}

// hongguoVideoTabMediaAt 是带 base 的版本，供离线测试指向本地桩。
func (downloader *Downloader) hongguoVideoTabMediaAt(ctx context.Context, base string, state hongguoIdentityState, videoID string) (providerMedia, error) {
	result, err := downloader.hongguoVideoTabRequest(ctx, base, state, videoID)
	if err != nil {
		return providerMedia{}, err
	}
	return hongguoAppMediaFromVideoTab(result, videoID)
}

// hongguoVideoTabRequest 发一次 GET video_tab 并返回解析后的 JSON。
func (downloader *Downloader) hongguoVideoTabRequest(ctx context.Context, base string, state hongguoIdentityState, videoID string) (map[string]any, error) {
	device := state.device()
	query := hongguoVideoTabQuery(state, videoID)

	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		base+hongguoVideoTabPath, nil)
	if err != nil {
		return nil, errors.New("无法准备红果取流请求")
	}
	// UA 与登记机型必须同源：UA 里的机型与服务端登记记录不一致会直接空体。
	request.Header.Set("User-Agent", device.userAgent())
	request.Header.Set("Accept", "application/json; charset=utf-8,application/x-protobuf")
	request.Header.Set("X-XS-From-Web", "0")
	request.Header.Set("Sdk-Version", "2")

	response, err := downloader.doPreparedCatalogRequest(request, 20*time.Second, func(prepared *http.Request) {
		now := time.Now()
		query.Set("_rticket", strconv.FormatInt(now.UnixMilli(), 10))
		prepared.URL.RawQuery = query.Encode()
		signHongguoPlaybackRequest(prepared, nil, now, state.DeviceID, state.InstallID, hongguoVideoTabVersionNa)
	})
	if err != nil {
		return nil, err
	}
	content, readErr := io.ReadAll(io.LimitReader(response.Body, providerMaxBodyBytes+1))
	response.Body.Close()
	if readErr != nil {
		return nil, errors.New("红果取流响应读取中断")
	}
	if response.StatusCode != http.StatusOK {
		return nil, errors.New("红果取流接口 HTTP " + strconv.Itoa(response.StatusCode))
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
		return nil, errors.New("红果取流接口暂不可用（" + truncate(code, 20) + "）")
	}
	return result, nil
}

// hongguoAppMediaFromVideoTab 解析 video_tab 的响应。
//
// 标准形态是 data.video_model_data[vid].video_model（video_model 是 JSON **字符串**，
// 不是对象），取不到再退回 data[vid].video_model 等三种老形态。
// 只认本次请求的 vid —— 批量响应里混着别的集，张冠李戴比报错糟。
func hongguoAppMediaFromVideoTab(result map[string]any, videoID string) (providerMedia, error) {
	data := nestedMap(result, "data")
	rows := nestedMap(data, "video_model_data")
	if len(rows) == 0 {
		rows = data
	}
	if entry, ok := rows[videoID].(map[string]any); ok {
		wrapped := map[string]any{"data": map[string]any{videoID: entry}}
		if media, err := hongguoAppMediaFromBatch(wrapped, videoID); err == nil {
			return media, nil
		} else if !errors.Is(err, errHongguoAppNoMedia) {
			return providerMedia{}, err
		}
	}
	return hongguoAppMediaFromAny(result, videoID)
}
