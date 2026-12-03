package core

// video_tab 形态的离线回归（不联网）。
//
// 钉住四件事，任何一条被改坏都会让红果在服务端下一次调整时静默失效：
//  1. query 必须带 7.3.9.32 版本三件套与 9 个业务参数（少一个回 100103）；
//  2. 请求是 GET，且五件套签名头齐全；
//  3. 响应形态 data.video_model_data[vid].video_model（**字符串**）能解析；
//  4. 响应里没有本次 vid 时绝不张冠李戴。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
)

const hongguoVideoTabTestVideoID = "7712785547768384537"

func hongguoVideoTabTestModelJSON() string {
	model := map[string]any{
		"status":         10,
		"video_duration": 145.729,
		"video_list": []any{
			map[string]any{
				"main_url": "https://v3-cdn.example.com/video/1080.mp4",
				"video_meta": map[string]any{
					"codec_type": "h265", "definition": "1080", "vwidth": "1080", "vheight": "1920",
				},
				"encrypt_info": map[string]any{"encrypt": false},
			},
			map[string]any{
				"main_url": "https://v3-cdn.example.com/video/720.mp4",
				"video_meta": map[string]any{
					"codec_type": "h264", "definition": "720", "vwidth": "720", "vheight": "1280",
				},
				"encrypt_info": map[string]any{"encrypt": false},
			},
		},
	}
	encoded, _ := json.Marshal(model)
	return string(encoded)
}

func TestHongguoVideoTabQueryCarriesVersionAndParams(t *testing.T) {
	state := hongguoPlaybackTestState()
	query := hongguoVideoTabQuery(state, hongguoVideoTabTestVideoID)

	expect := map[string]string{
		"version_code":              "73932",
		"version_name":              "7.3.9.32",
		"manifest_version_code":     "73932",
		"update_version_code":       "73932",
		"pv_player":                 "73932",
		"video_id":                  hongguoVideoTabTestVideoID,
		"video_id_type":             "0",
		"device_level":              "1",
		"need_all_video_definition": "1",
		"need_mp4_align":            "0",
		"use_os_player":             "0",
		"video_platform":            "1024",
		"source":                    "0",
	}
	for key, want := range expect {
		if got := query.Get(key); got != want {
			t.Errorf("query[%s] = %q, want %q", key, got, want)
		}
	}
	// from_video_id 是空串但**必须存在**（缺字段服务端回 100103）。
	if values, ok := query["from_video_id"]; !ok || len(values) != 1 || values[0] != "" {
		t.Errorf("from_video_id 必须以空串出现，实际 %v", query["from_video_id"])
	}
	// 身份三件套不能在覆盖版本时被冲掉。
	if query.Get("device_id") != state.DeviceID || query.Get("iid") != state.InstallID || query.Get("cdid") != state.CDID {
		t.Errorf("身份字段被覆盖：device_id=%q iid=%q cdid=%q", query.Get("device_id"), query.Get("iid"), query.Get("cdid"))
	}
}

func TestHongguoVideoTabRequestIsSignedGet(t *testing.T) {
	type seen struct {
		method, path, rawQuery                string
		gorgon, argus, ladon, khronos, ticket string
	}
	var got seen
	downloader, base := newHongguoPlaybackTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		got = seen{
			method: r.Method, path: r.URL.Path, rawQuery: r.URL.RawQuery,
			gorgon: r.Header.Get("X-Gorgon"), argus: r.Header.Get("X-Argus"),
			ladon: r.Header.Get("X-Ladon"), khronos: r.Header.Get("X-Khronos"),
			ticket: r.Header.Get("X-SS-Req-Ticket"),
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	})

	if _, err := downloader.hongguoVideoTabMediaAt(context.Background(), base, hongguoPlaybackTestState(), hongguoVideoTabTestVideoID); err == nil {
		t.Fatal("空的 video_model_data 不该返回成功")
	}

	if got.method != http.MethodGet {
		t.Errorf("method = %s, want GET", got.method)
	}
	if got.path != hongguoVideoTabPath {
		t.Errorf("path = %s, want %s", got.path, hongguoVideoTabPath)
	}
	for name, value := range map[string]string{
		"X-Gorgon": got.gorgon, "X-Argus": got.argus, "X-Ladon": got.ladon,
		"X-Khronos": got.khronos, "X-SS-Req-Ticket": got.ticket,
	} {
		if value == "" {
			t.Errorf("缺少签名头 %s", name)
		}
	}
	if !containsQueryKey(got.rawQuery, "video_id="+hongguoVideoTabTestVideoID) {
		t.Errorf("query 里没有 video_id: %s", got.rawQuery)
	}
}

func TestHongguoVideoTabMediaParsesVideoModelData(t *testing.T) {
	downloader, base := newHongguoPlaybackTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{
			"code":    0,
			"message": "SUCCESS",
			"data": map[string]any{
				"video_model_data": map[string]any{
					hongguoVideoTabTestVideoID: map[string]any{
						"video_model": hongguoVideoTabTestModelJSON(),
					},
				},
			},
		}
		encoded, _ := json.Marshal(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encoded)
	})

	media, err := downloader.hongguoVideoTabMediaAt(context.Background(), base, hongguoPlaybackTestState(), hongguoVideoTabTestVideoID)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if media.URL == "" {
		t.Fatal("没有取到媒体地址")
	}
	// 1080 的 h265 得分 10800，720 的 h264 得分 7201，应选中 1080。
	if media.Quality != 1080 {
		t.Errorf("Quality = %d, want 1080", media.Quality)
	}
	if media.Duration <= 0 {
		t.Errorf("Duration = %s, want > 0", media.Duration)
	}
}

func TestHongguoVideoTabMediaRejectsForeignVideo(t *testing.T) {
	downloader, base := newHongguoPlaybackTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{
			"code": 0,
			"data": map[string]any{
				"video_model_data": map[string]any{
					"7700000000000000001": map[string]any{
						"video_model": hongguoVideoTabTestModelJSON(),
					},
				},
			},
		}
		encoded, _ := json.Marshal(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encoded)
	})

	_, err := downloader.hongguoVideoTabMediaAt(context.Background(), base, hongguoPlaybackTestState(), hongguoVideoTabTestVideoID)
	if err == nil {
		t.Fatal("响应里没有本次 vid，不该返回成功（张冠李戴）")
	}
}

func TestHongguoVideoTabEmptyBodyIsSoftReject(t *testing.T) {
	downloader, base := newHongguoPlaybackTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
	})

	_, err := downloader.hongguoVideoTabMediaAt(context.Background(), base, hongguoPlaybackTestState(), hongguoVideoTabTestVideoID)
	if !errors.Is(err, errHongguoAppEmpty) {
		t.Fatalf("0 字节应归为 errHongguoAppEmpty，实际 %v", err)
	}
}

func containsQueryKey(rawQuery, needle string) bool {
	for i := 0; i+len(needle) <= len(rawQuery); i++ {
		if rawQuery[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
