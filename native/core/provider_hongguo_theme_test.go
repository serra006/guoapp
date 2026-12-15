package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"
)

// nativeHongguoThemeRequest 是题材分类请求里测试关心的字段。
type nativeHongguoThemeRequest struct {
	Offset    int    `json:"offset"`
	Session   string `json:"session_id"`
	Scene     string `json:"req_scene"`
	Limit     int    `json:"limit"`
	Selection struct {
		Genre  []string `json:"genre"`
		Themes []string `json:"category_dim_theme"`
		Sort   []string `json:"sort"`
	} `json:"select_items"`
}

func nativeHongguoThemeRequestForTest(t *testing.T, request *http.Request) nativeHongguoThemeRequest {
	t.Helper()
	var payload nativeHongguoThemeRequest
	if request.URL.Path != "/reading/distribution/category/landpage/v/" || json.NewDecoder(request.Body).Decode(&payload) != nil {
		t.Errorf("unexpected request, only synthetic catalog text is allowed: %s", request.URL.Path)
	}
	return payload
}

func forbiddenTransport(t *testing.T) sourceFixtureTransport {
	t.Helper()
	return sourceFixtureTransport(func(request *http.Request) (*http.Response, error) {
		return nil, errors.New("network forbidden")
	})
}

func TestNativeHongguoThemeCategoriesListed(t *testing.T) {
	engine := sourceFixtureEngine(t, forbiddenTransport(t))
	categories, err := engine.nativeCategories(context.Background(), sourceHongguo, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(categories) != 29 {
		t.Fatal("hongguo categories should be 全部 + 3 genre + 25 theme", len(categories), categories)
	}
	want := []nativeCategory{
		{ID: "", Name: "全部"},
		{ID: "short_play", Name: "真人剧"},
		{ID: "comic_series", Name: "漫剧"},
		{ID: "ai_series", Name: "AI剧"},
		{ID: "theme:cate_5022", Name: "都市"},
	}
	for index, entry := range want {
		if categories[index] != entry {
			t.Fatal("category order or name changed", index, categories[index], entry)
		}
	}
	if categories[len(categories)-1] != (nativeCategory{ID: "theme:cate_5006", Name: "志怪"}) {
		t.Fatal("theme list was truncated or reordered", categories[len(categories)-1])
	}
	seen := map[string]bool{}
	for _, entry := range categories {
		if seen[entry.ID] {
			t.Fatal("duplicated category id", entry.ID)
		}
		seen[entry.ID] = true
		if entry.Name == "" && entry.ID != "" {
			t.Fatal("category without a name", entry)
		}
		if entry.ID == "theme:cate_9164" || entry.Name == "魔幻" {
			t.Fatal("empty theme 魔幻 must not be listed", entry)
		}
	}
}

func TestNativeHongguoThemeCategoryValidation(t *testing.T) {
	for _, category := range []string{"", "short_play", "comic_series", "ai_series", "theme:cate_5022", "theme:cate_5006"} {
		if !validNativeCategory(sourceHongguo, category) {
			t.Fatal("valid hongguo category was rejected", category)
		}
	}
	for _, category := range []string{
		"theme:cate_9999", "theme:cate_9164", "theme:", "theme:cate_", "cate_5022",
		"theme:cate_5022|source", "theme:cate_5022/../other", "THEME:CATE_5022", "unknown",
	} {
		if validNativeCategory(sourceHongguo, category) {
			t.Fatal("invalid hongguo category was accepted", category)
		}
	}
	// 题材分类不得泄漏到其它站源的分类命名空间。
	if validNativeCategory(sourceHuangguoAI, "theme:cate_5022") || validNativeCategory(sourceHuangdou, "theme:cate_5022") {
		t.Fatal("theme category entered another source namespace")
	}
	if len(hongguoAppThemes) != 25 {
		t.Fatal("theme table should hold 25 entries", len(hongguoAppThemes))
	}
}

func TestNativeHongguoThemeCatalogRequests(t *testing.T) {
	var calls []nativeHongguoThemeRequest
	transport := sourceFixtureTransport(func(request *http.Request) (*http.Response, error) {
		payload := nativeHongguoThemeRequestForTest(t, request)
		calls = append(calls, payload)
		// 每页返回不同的剧集 ID：重复的页签名会被当成「分页未前进」。
		first := strconv.Itoa(810000 + payload.Offset)
		return nativeHongguoResponse(request, payload.Offset+18, true, "theme-session", first, first+"1"), nil
	})
	engine := sourceFixtureEngine(t, transport)
	// 固定每页只扫一页，断言才好写死。
	engine.downloader.cfg.MaxPagesPerSort = 1
	input := nativeInput{Source: sourceHongguo, Category: "theme:cate_5022", Page: 1}
	result, err := engine.nativeCatalog(context.Background(), input)
	if err != nil || result.Warning != "" {
		t.Fatal(err, result.Warning, calls)
	}
	if len(calls) != 1 {
		t.Fatal("first page of a theme category should be a single feed request", len(calls))
	}
	first := calls[0]
	if first.Offset != 0 || first.Scene != "default" || first.Limit != 18 {
		t.Fatal("theme request used the wrong scene, offset or limit", first)
	}
	if len(first.Selection.Genre) != 1 || first.Selection.Genre[0] != "short_play" {
		t.Fatal("theme filtering is only valid for short_play", first.Selection.Genre)
	}
	if len(first.Selection.Themes) != 1 || first.Selection.Themes[0] != "cate_5022" {
		t.Fatal("theme filter was not sent", first.Selection.Themes)
	}
	if len(first.Selection.Sort) != 1 || first.Selection.Sort[0] != "online_time" {
		t.Fatal("theme filter changed the sort order", first.Selection.Sort)
	}
	if !result.HasMore {
		t.Fatal("a page with has_more must stay pageable")
	}
	if cursor := engine.downloader.hongguoCatalogSnapshot().Feeds["category:theme:cate_5022"]; cursor.Offset != 18 || cursor.SessionID != "theme-session" {
		t.Fatal("theme cursor was not saved under category:theme:<id>", cursor)
	}
	calls = nil
	input.Page = 2
	if _, err := engine.nativeCatalog(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].Offset != 18 || calls[0].Scene != "default" || calls[0].Session != "theme-session" {
		t.Fatal("second page did not continue the theme cursor", calls)
	}
	if len(calls[0].Selection.Themes) != 1 || calls[0].Selection.Themes[0] != "cate_5022" {
		t.Fatal("second page lost the theme filter", calls[0].Selection.Themes)
	}
	if cursor := engine.downloader.hongguoCatalogSnapshot().Feeds["category:theme:cate_5022"]; cursor.Offset != 36 || cursor.Exhausted {
		t.Fatal("theme cursor did not advance", cursor)
	}
	// 无效题材必须直接失败，不能发出请求。
	if _, err := engine.nativeCatalog(context.Background(), nativeInput{Source: sourceHongguo, Category: "theme:cate_9999", Page: 1}); err == nil {
		t.Fatal("unknown theme category was accepted")
	}
}

func TestNativeHongguoGenreRequestsKeepEmptyThemeFilter(t *testing.T) {
	var calls []nativeHongguoThemeRequest
	transport := sourceFixtureTransport(func(request *http.Request) (*http.Response, error) {
		payload := nativeHongguoThemeRequestForTest(t, request)
		calls = append(calls, payload)
		base := map[string]int{"default": 821000, "comic_series": 822000, "ai_series": 823000}[payload.Scene]
		return nativeHongguoResponse(request, payload.Offset+18, true, "genre-session", strconv.Itoa(base+payload.Offset)), nil
	})
	engine := sourceFixtureEngine(t, transport)
	engine.downloader.cfg.MaxPagesPerSort = 1
	for _, input := range []nativeInput{
		{Source: sourceHongguo, Page: 1},
		{Source: sourceHongguo, Category: "comic_series", Page: 1},
	} {
		if result, err := engine.nativeCatalog(context.Background(), input); err != nil || result.Warning != "" {
			t.Fatal(err, result.Warning, calls)
		}
	}
	if len(calls) != 4 {
		t.Fatal("全部 should scan the three genre feeds and comic_series only one", len(calls))
	}
	scenes := map[string]bool{}
	for _, call := range calls {
		scenes[call.Scene] = true
		if call.Selection.Themes == nil || len(call.Selection.Themes) != 0 {
			t.Fatal("genre feeds must send an empty theme array", call.Selection.Themes)
		}
		if len(call.Selection.Genre) != 1 {
			t.Fatal("genre feed lost its genre filter", call.Selection.Genre)
		}
	}
	if !scenes["default"] || !scenes["comic_series"] || !scenes["ai_series"] {
		t.Fatal("全部 category no longer covers all three scenes", scenes)
	}
	if feeds := engine.downloader.hongguoCatalogSnapshot().Feeds; feeds["short_play"].Offset != 18 || feeds["comic_series"].Offset != 18 {
		t.Fatal("genre cursors changed key or did not advance", feeds)
	}
}

func TestNativeHongguoCatalogRestoreKeepsThemeCursor(t *testing.T) {
	downloader := sourceFixtureDownloader(t, forbiddenTransport(t))
	now := time.Now()
	state := &hongguoCatalogState{
		Version: 1, DeviceID: "7340000000000001", InstallID: "7340000000000002",
		Feeds: map[string]hongguoCatalogCursor{
			"category:theme:cate_5022": {Offset: 36, SessionID: "theme-session", Initialized: true, UpdatedAt: now},
			"theme:cate_5007":          {Offset: 18, SessionID: "plain-theme", Initialized: true, UpdatedAt: now},
			"category:theme:cate_9164": {Offset: 18, SessionID: "empty-theme", Initialized: true, UpdatedAt: now},
			"category:short_play":      {Offset: 18, SessionID: "genre-session", Initialized: true, UpdatedAt: now},
			"comic_series":             {Offset: 18, SessionID: "total-session", Initialized: true, UpdatedAt: now},
			"unrelated_feed":           {Offset: 18, SessionID: "stale", Initialized: true, UpdatedAt: now},
		},
	}
	downloader.restoreHongguoCatalog(state)
	feeds := downloader.hongguoCatalogSnapshot().Feeds
	cursor, ok := feeds["category:theme:cate_5022"]
	if !ok || cursor.Offset != 36 || cursor.SessionID != "theme-session" {
		t.Fatal("theme cursor was dropped on restore", feeds)
	}
	if kept, ok := feeds["theme:cate_5007"]; !ok || kept.Offset != 18 {
		t.Fatal("unprefixed theme cursor was dropped on restore", feeds)
	}
	if _, ok := feeds["category:short_play"]; !ok {
		t.Fatal("genre cursor was dropped on restore", feeds)
	}
	if _, ok := feeds["comic_series"]; !ok {
		t.Fatal("total catalog cursor was dropped on restore", feeds)
	}
	for _, name := range []string{"category:theme:cate_9164", "unrelated_feed"} {
		if _, ok := feeds[name]; ok {
			t.Fatal("unknown feed cursor was restored", name)
		}
	}
}
