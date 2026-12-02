package core

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// 2026-12 麒麟上游把 index.m3u8 换成了「master playlist + 一条 1080p 变体」，
// 同时把连载剧的每一集做成 60 分钟的整剧打包流。这两件事各打坏一条链路：
//
//	1. 时长探测拿到 0 个分片 → 详情页显示「正片（时长未知，可下拉刷新重试）」，
//	   整剧永远切不开；
//	2. 详情把「第01集/第02集」当真分集 → 用户点第 1 集就连看 63 分钟、无法跳集。
//
// 这组用例把两处修复钉死，全部离线（不联网、不依赖上游现状）。

// master playlist 必须能取到第一个变体地址；媒体列表不能被误当 master。
func TestBofengMasterVariant(t *testing.T) {
	master := "#EXTM3U\n" +
		"#EXT-X-STREAM-INF:PROGRAM-ID=1,BANDWIDTH=128,RESOLUTION=1920x1080\n" +
		"2000k_1080/hls/index.m3u8\n"
	got := bofengMasterVariant(master, "https://v15.example.test/202611/25/abc/video/index.m3u8")
	want := "https://v15.example.test/202611/25/abc/video/2000k_1080/hls/index.m3u8"
	if got != want {
		t.Fatalf("master variant = %q, want %q", got, want)
	}

	// 普通媒体列表（无 STREAM-INF）不能被当成 master，否则会把第一条分片当变体去抓。
	if got := bofengMasterVariant(bofengPlaylistFixture(3, 2), "https://x.test/a.m3u8"); got != "" {
		t.Fatalf("a media playlist must not yield a variant, got %q", got)
	}

	// 只有 STREAM-INF 却没有变体地址时也不能凭空返回。
	if got := bofengMasterVariant("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=128\n", "https://x.test/a.m3u8"); got != "" {
		t.Fatalf("a master without a variant must yield nothing, got %q", got)
	}

	// 绝对地址原样返回，不能被 base 改写。
	absolute := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nhttps://cdn.test/x/index.m3u8\n"
	if got := bofengMasterVariant(absolute, "https://x.test/a.m3u8"); got != "https://cdn.test/x/index.m3u8" {
		t.Fatalf("absolute variant was rewritten: %q", got)
	}
}

// 「全集 / 完整版 / 正片」这类标题是整剧语义；集号与线路名不是。
func TestBofengWholeTitle(t *testing.T) {
	for _, title := range []string{"全集", "完整版", "正片", "全剧", "合集", "全集(HD)"} {
		if !bofengWholeTitle(title) {
			t.Fatalf("%q should be a whole-drama title", title)
		}
	}
	for _, title := range []string{"第01集", "百度云", "HD国语", "更新至12集", ""} {
		if bofengWholeTitle(title) {
			t.Fatalf("%q must not be a whole-drama title", title)
		}
	}
}

// 探测必须在 master playlist 上下钻一层，否则只得到「1 个 0 秒分片」→ probed=false。
func TestMaccmsProbeDescendsMasterPlaylist(t *testing.T) {
	const (
		masterURL = "https://v15.example.test/202611/25/abc/video/index.m3u8"
		subPath   = "/202611/25/abc/video/2000k_1080/hls/index.m3u8"
	)
	master := "#EXTM3U\n" +
		"#EXT-X-STREAM-INF:PROGRAM-ID=1,BANDWIDTH=128,RESOLUTION=1920x1080\n" +
		"2000k_1080/hls/index.m3u8\n"
	media := bofengPlaylistFixture(1895, 2) // 3790s ≈ 63.2 分钟

	requests := 0
	d := sourceFixtureDownloader(t, func(request *http.Request) (*http.Response, error) {
		requests++
		if request.URL.Host != "v15.example.test" {
			t.Fatalf("playlist probe must keep its media host: %s", request.URL.String())
		}
		if request.URL.Path == subPath {
			return sourceFixtureResponse(request, http.StatusOK, media), nil
		}
		return sourceFixtureResponse(request, http.StatusOK, master), nil
	})

	manifest, total, ok := d.maccmsProbe(context.Background(), masterURL)
	if !ok {
		t.Fatal("probe must succeed after descending the master playlist")
	}
	if requests != 2 {
		t.Fatalf("master + variant should cost exactly 2 requests, got %d", requests)
	}
	if len(manifest.segments) != 1895 {
		t.Fatalf("segments = %d, want 1895", len(manifest.segments))
	}
	if total < 63*time.Minute || total > 64*time.Minute {
		t.Fatalf("total = %v, want ~63m", total)
	}
}

// 播放阶段同样要下钻：章节里存的 address 是原始 master URL。
func TestMaccmsSlicePlaylistDescendsMasterPlaylist(t *testing.T) {
	const (
		masterURL = "https://v15.example.test/abc/video/index.m3u8"
		subPath   = "/abc/video/2000k_1080/hls/index.m3u8"
	)
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=128\n2000k_1080/hls/index.m3u8\n"
	media := bofengPlaylistFixture(10, 2)

	d := sourceFixtureDownloader(t, func(request *http.Request) (*http.Response, error) {
		if request.URL.Path == subPath {
			return sourceFixtureResponse(request, http.StatusOK, media), nil
		}
		return sourceFixtureResponse(request, http.StatusOK, master), nil
	})

	sliced, finalURL, err := d.maccmsSlicePlaylist(context.Background(), qilinSite, masterURL, 0, 5)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(finalURL, subPath) {
		t.Fatalf("finalURL must point at the media playlist, got %s", finalURL)
	}
	if strings.Contains(sliced, "#EXT-X-STREAM-INF") {
		t.Fatalf("sliced playlist must not contain master tags:\n%s", sliced)
	}
	if got := strings.Count(sliced, ".ts"); got != 5 {
		t.Fatalf("sliced playlist should contain 5 segments, got %d", got)
	}
}

// 麒麟《朝九晚六》的真实形态：remarks「更新至第02集」，播放串里是
// 「全集 93.6 分钟 / 第01集 63.2 分钟 / 第02集 60.7 分钟」三条整剧级长流。
// 必须切成合成分集，不能只显示 2 集。
func TestQilinDetailSlicesPackedMultiEpisodeStream(t *testing.T) {
	const (
		wholeURL = "https://v13.example.test/whole/index.m3u8"
		ep1URL   = "https://v15.example.test/ep1/index.m3u8"
		ep2URL   = "https://v15.example.test/ep2/index.m3u8"
	)
	whole := bofengPlaylistFixture(2809, 2)   // 5618s ≈ 93.6 分钟
	episode := bofengPlaylistFixture(1895, 2) // 3790s ≈ 63.2 分钟

	detail := `{"code":1,"msg":"数据列表","page":1,"pagecount":1,"limit":1,"total":1,"list":[` +
		`{"vod_id":124059,"vod_name":"朝九晚六","vod_pic":"https://shandianpic.vip/upload/a.jpg",` +
		`"vod_remarks":"更新至第02集","type_id":3,"type_id_1":3,"type_name":"短剧",` +
		`"vod_play_from":"wsym3u8$$$sdm3u8",` +
		`"vod_play_url":"全集$` + wholeURL + `#第01集$` + ep1URL + `#第02集$` + ep2URL +
		`$$$第02集$` + ep2URL + `"}]}`

	d := sourceFixtureDownloader(t, func(request *http.Request) (*http.Response, error) {
		if strings.HasPrefix(request.URL.Path, "/api.php/provide/vod") {
			return sourceFixtureResponse(request, http.StatusOK, detail), nil
		}
		switch request.URL.Host {
		case "v13.example.test":
			return sourceFixtureResponse(request, http.StatusOK, whole), nil
		default:
			return sourceFixtureResponse(request, http.StatusOK, episode), nil
		}
	})

	drama, chapters, err := d.fetchQilinDetail(context.Background(), "124059")
	if err != nil {
		t.Fatal(err)
	}
	if len(chapters) < 40 || len(chapters) > 60 {
		t.Fatalf("packed stream should be sliced into ~47 chapters, got %d", len(chapters))
	}
	if drama.TotalEpisode != len(chapters) || drama.EpisodeCount != len(chapters) {
		t.Fatalf("drama episode counts not synced: %+v", drama)
	}
	// 切片流优先用「全集」条目（覆盖整部剧），章节 VideoURL 应指向它。
	if chapters[0].VideoURL != wholeURL {
		t.Fatalf("chapters should slice the 全集 route, got %s", chapters[0].VideoURL)
	}
	tagged := false
	for _, tag := range drama.Tags {
		if tag == "整剧打包流·按 2 分钟合成分集" {
			tagged = true
		}
	}
	if !tagged {
		t.Fatalf("missing the packed-stream tag: %v", drama.Tags)
	}
	// 章节 ID 必须带区间，播放阶段才知道要裁哪一段。
	if !strings.HasPrefix(chapters[1].ID, providerChapterID(sourceQilin, "124059", "s")) {
		t.Fatalf("chapter id lost its slice range: %s", chapters[1].ID)
	}
}

// 反向用例：真正每集 2 分钟的短剧必须原样保留，不能被误切片。
func TestQilinDetailKeepsRealEpisodes(t *testing.T) {
	episode := bofengPlaylistFixture(60, 2) // 120s = 一集
	const host = "https://v15.example.test"
	detail := `{"code":1,"msg":"数据列表","page":1,"pagecount":1,"limit":1,"total":1,"list":[` +
		`{"vod_id":124000,"vod_name":"真分集短剧","vod_pic":"https://shandianpic.vip/upload/b.jpg",` +
		`"vod_remarks":"更新至第03集","type_id":3,"type_id_1":3,"type_name":"短剧",` +
		`"vod_play_from":"wsym3u8",` +
		`"vod_play_url":"第01集$` + host + `/e1/index.m3u8#第02集$` + host + `/e2/index.m3u8#第03集$` + host + `/e3/index.m3u8"}]}`

	d := sourceFixtureDownloader(t, func(request *http.Request) (*http.Response, error) {
		if strings.HasPrefix(request.URL.Path, "/api.php/provide/vod") {
			return sourceFixtureResponse(request, http.StatusOK, detail), nil
		}
		return sourceFixtureResponse(request, http.StatusOK, episode), nil
	})

	_, chapters, err := d.fetchQilinDetail(context.Background(), "124000")
	if err != nil {
		t.Fatal(err)
	}
	if len(chapters) != 3 {
		t.Fatalf("real episodes must stay 3, got %d", len(chapters))
	}
	// 真分集走原 maccmsChapters：标题保留上游集号，VideoURL 是各自那条流。
	if chapters[0].Title != "第01集" || chapters[0].VideoURL != host+"/e1/index.m3u8" {
		t.Fatalf("real episodes were rewritten: %+v", chapters[0])
	}
}

// 非短剧（电影）分类下即使流很长也不能切，避免把 90 分钟正片切成假集。
func TestMaccmsPackedRouteSkipsNonShortDrama(t *testing.T) {
	long := bofengPlaylistFixture(2715, 2) // 90.5 分钟
	items := []bofengPlayItem{
		{title: "第01集", url: "https://v15.example.test/a/index.m3u8"},
		{title: "第02集", url: "https://v15.example.test/b/index.m3u8"},
	}
	episodes := bofengEpisodeItems(items)
	d := sourceFixtureDownloader(t, func(request *http.Request) (*http.Response, error) {
		return sourceFixtureResponse(request, http.StatusOK, long), nil
	})
	row := map[string]any{"type_id": "1", "type_id_1": "1", "type_name": "电影"}
	if packed, _, _ := d.maccmsPackedRoute(context.Background(), qilinSite, row, items, episodes); packed {
		t.Fatal("a movie category must never be treated as a packed short-drama stream")
	}
}
