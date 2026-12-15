package core

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

var hongguoAppGenres = []struct {
	key   string
	scene string
	name  string
}{
	{key: "short_play", scene: "default", name: "真人剧"},
	{key: "comic_series", scene: "comic_series", name: "漫剧"},
	{key: "ai_series", scene: "ai_series", name: "AI剧"},
}

// hongguoAppTheme 是红果分类接口 only_panel 的 category_dim_theme 题材选项。
type hongguoAppTheme struct {
	ID   string
	Name string
}

// hongguoAppThemes 来自红果分类接口 only_panel 的 category_dim_theme 选项，顺序即
// 分类栏的展示顺序。这些题材筛选只在 select_items.genre 为 short_play（真人剧）、
// req_scene 为 default 时有数据：comic_series / ai_series 带题材一律返回 0 条。
// 魔幻 cate_9164 接口里存在但返回 0 条，不收录。
var hongguoAppThemes = []hongguoAppTheme{
	{ID: "cate_5022", Name: "都市"},
	{ID: "cate_5007", Name: "古装"},
	{ID: "cate_5008", Name: "玄幻"},
	{ID: "cate_5009", Name: "奇幻"},
	{ID: "cate_5004", Name: "悬疑"},
	{ID: "cate_5000", Name: "爱情"},
	{ID: "cate_5024", Name: "喜剧"},
	{ID: "cate_9165", Name: "动作"},
	{ID: "cate_9163", Name: "冒险"},
	{ID: "cate_5023", Name: "青春"},
	{ID: "cate_5001", Name: "家庭"},
	{ID: "cate_5021", Name: "年代"},
	{ID: "cate_5003", Name: "萌宝"},
	{ID: "cate_5030", Name: "剧情"},
	{ID: "cate_5031", Name: "反转"},
	{ID: "cate_5132", Name: "惊悚"},
	{ID: "cate_5133", Name: "恐怖"},
	{ID: "cate_5025", Name: "科幻"},
	{ID: "cate_5026", Name: "灾难"},
	{ID: "cate_5028", Name: "战争"},
	{ID: "cate_5029", Name: "综艺"},
	{ID: "cate_5011", Name: "传奇"},
	{ID: "cate_5010", Name: "成长"},
	{ID: "cate_5002", Name: "家族"},
	{ID: "cate_5006", Name: "志怪"},
}

// hongguoThemeCategoryPrefix 是题材分类在站内分类 ID 上的前缀。带前缀是为了与
// genre key（short_play 等）以及其它站源的分类 ID 彻底区分开，例如
// theme:cate_5022 表示「都市」。
const hongguoThemeCategoryPrefix = "theme:"

// hongguoThemeCategoryKey 拼出某个题材的站内分类 ID。
func hongguoThemeCategoryKey(id string) string {
	return hongguoThemeCategoryPrefix + id
}

// hongguoThemeCategory 把站内分类 ID（theme:cate_XXXX）解析回题材，找不到返回失败。
func hongguoThemeCategory(category string) (hongguoAppTheme, bool) {
	if !strings.HasPrefix(category, hongguoThemeCategoryPrefix) {
		return hongguoAppTheme{}, false
	}
	id := strings.TrimPrefix(category, hongguoThemeCategoryPrefix)
	for _, theme := range hongguoAppThemes {
		if theme.ID == id {
			return theme, true
		}
	}
	return hongguoAppTheme{}, false
}

// hongguoCatalogFeed 描述一条目录扫描流：cursor 是 state.Feeds 的键（选了单个分类时
// 由 feedKey 补上 category: 前缀），name/scene/genre/themes 决定请求 payload 与兜底分类名。
type hongguoCatalogFeed struct {
	cursor string
	scene  string
	name   string
	genre  string
	themes []string
}

// hongguoCatalogFeeds 按站内分类解析出本次要扫的流：
//   - category 为空：「全部」，三个 genre 各扫一条，与历史行为完全一致；
//   - category 是 genre key：只扫该 genre；
//   - category 是 theme:cate_XXXX：只扫该题材，固定 genre=short_play、scene=default。
//
// 其余取值一律视为分类无效。
func hongguoCatalogFeeds(category string) ([]hongguoCatalogFeed, error) {
	if category == "" {
		feeds := make([]hongguoCatalogFeed, 0, len(hongguoAppGenres))
		for _, genre := range hongguoAppGenres {
			feeds = append(feeds, hongguoCatalogFeed{cursor: genre.key, scene: genre.scene, name: genre.name, genre: genre.key})
		}
		return feeds, nil
	}
	for _, genre := range hongguoAppGenres {
		if genre.key == category {
			return []hongguoCatalogFeed{{cursor: genre.key, scene: genre.scene, name: genre.name, genre: genre.key}}, nil
		}
	}
	if theme, ok := hongguoThemeCategory(category); ok {
		return []hongguoCatalogFeed{{
			cursor: category,
			scene:  "default",
			name:   theme.Name,
			genre:  "short_play",
			themes: []string{theme.ID},
		}}, nil
	}
	return nil, errors.New("红果分类无效")
}

// validHongguoCatalogFeedKey 判断持久化的游标键是否属于当前支持的目录流。
// 只认 genre 流（short_play / category:short_play）与题材流
// （theme:cate_XXXX / category:theme:cate_XXXX），避免未知键一直留在状态文件里。
func validHongguoCatalogFeedKey(name string) bool {
	trimmed := strings.TrimPrefix(name, "category:")
	for _, genre := range hongguoAppGenres {
		if trimmed == genre.key {
			return true
		}
	}
	_, ok := hongguoThemeCategory(trimmed)
	return ok
}

type libraryMoreKey struct{}

type libraryUpdateKey struct{}

type libraryKnownKey struct{}

func (downloader *Downloader) fetchHongguoAppCatalog(ctx context.Context) ([]Drama, error) {
	return downloader.fetchHongguoAppCatalogCategory(ctx, "")
}

func (downloader *Downloader) fetchHongguoAppCatalogCategory(ctx context.Context, category string) ([]Drama, error) {
	feeds, err := hongguoCatalogFeeds(category)
	if err != nil {
		return nil, err
	}
	feedKey := func(key string) string {
		if category != "" {
			return "category:" + key
		}
		return key
	}
	client := downloader.hongguoClient()
	client.catalogMu.Lock()
	defer client.catalogMu.Unlock()
	more, _ := ctx.Value(libraryMoreKey{}).(bool)
	update, _ := ctx.Value(libraryUpdateKey{}).(bool)
	known, _ := ctx.Value(libraryKnownKey{}).(map[string]bool)
	state := downloader.hongguoCatalogSnapshot()
	pageLimit := downloader.cfg.MaxPagesPerSort
	if pageLimit < 1 {
		pageLimit = defaultConfig().MaxPagesPerSort
	}
	if pageLimit > 200 {
		pageLimit = 200
	}
	headLimit := min(pageLimit, 3)
	roundLimit := pageLimit
	if update {
		roundLimit += headLimit
	}
	type feedScan struct {
		cursor hongguoCatalogCursor
		tail   hongguoCatalogCursor
		head   bool
		done   bool
		pages  int
	}
	scans := make([]feedScan, len(feeds))
	// 每个扫描流的最大页数：首次构建与常规头部增量都只拉前几页，
	// 保证首页秒开；后续翻页（more）与更新（update）再继续补全。
	scanLimits := make([]int, len(feeds))
	for index, feed := range feeds {
		cursor := state.Feeds[feedKey(feed.cursor)]
		if !more && cursor.Initialized {
			scans[index].head = true
			scans[index].tail = cursor
			scanLimits[index] = headLimit
		} else {
			scans[index].cursor = cursor
			scans[index].done = cursor.Exhausted
			scanLimits[index] = headLimit
		}
	}
	seen := map[string]int{}
	var dramas []Drama
	var failures []error
	for round := 0; round < roundLimit; round++ {
		active := false
		for index, feed := range feeds {
			scan := &scans[index]
			if scan.done || !scan.head && scan.pages >= scanLimits[index] {
				continue
			}
			if err := ctx.Err(); err != nil {
				return dramas, err
			}
			active = true
			cursor := scan.cursor
			if age := time.Since(cursor.UpdatedAt); age < 0 || age > 30*time.Minute {
				cursor.SessionID = ""
			}
			// 题材筛选只对真人剧有效，未指定题材时保持空数组而不是 null。
			themes := feed.themes
			if len(themes) == 0 {
				themes = []string{}
			}
			payload := map[string]any{
				"req_scene": feed.scene, "offset": cursor.Offset, "limit": 18,
				"req_type": "only_content", "need_selector_panel": false, "client_req_type": 3,
				"session_id": cursor.SessionID, "filter_ids": "",
				"select_items": map[string]any{
					"genre": []string{feed.genre}, "sort": []string{"online_time"}, "gender": []string{},
					"category_dim_theme": themes, "category_dim_role": []string{}, "category_dim_epoch": []string{},
					"online_time": []string{}, "creation_status": []string{},
				},
			}
			if cursor.Offset > 0 {
				payload["client_req_type"] = 2
			}
			var items []Drama
			var nextCursor hongguoCatalogCursor
			var pageErr error
			newItems := 0
			for attempt := 0; attempt < 2; attempt++ {
				result, err := downloader.hongguoAppRequest(ctx, http.MethodPost, "/reading/distribution/category/landpage/v/", nil, payload)
				retryable := err == nil || cursor.SessionID != ""
				items = nil
				if err == nil {
					items, nextCursor, err = parseHongguoCatalogPage(result, cursor, feed.name)
				}
				newItems = 0
				for _, drama := range items {
					if !known[drama.ID] {
						newItems++
					}
					if position, exists := seen[drama.ID]; exists {
						dramas[position] = mergeDramaMetadata(drama, dramas[position])
					} else {
						seen[drama.ID] = len(dramas)
						dramas = append(dramas, drama)
					}
				}
				pageErr = err
				if err == nil {
					break
				}
				reportLibraryProgress(ctx, sourceHongguo, items, nil, false)
				var backoff *requestBackoff
				if attempt > 0 || !retryable || errors.As(err, &backoff) || ctx.Err() != nil {
					break
				}
				payload["session_id"] = ""
			}
			if err := ctx.Err(); err != nil {
				return dramas, err
			}
			if pageErr != nil {
				failures = append(failures, fmt.Errorf("%s: %w", feed.name, pageErr))
				scan.done = true
				continue
			}
			cursor = nextCursor
			scan.pages++
			scan.cursor = cursor
			scan.done = cursor.Exhausted
			checkpoint := cursor
			if scan.head && newItems == 0 && !cursor.Exhausted {
				scan.done = true
				if scan.tail.Exhausted || scan.tail.Offset >= cursor.Offset {
					checkpoint = scan.tail
				}
			}
			if scan.head && (scan.done || scan.pages >= headLimit) {
				scan.done = true
				if update && !checkpoint.Exhausted {

					scan.cursor = checkpoint
					scan.head, scan.done, scan.pages = false, false, 0
					scanLimits[index] = pageLimit
				}
			}
			client.mu.Lock()
			client.state.Feeds[feedKey(feed.cursor)] = checkpoint
			client.mu.Unlock()
			reportLibraryProgress(ctx, sourceHongguo, items, nil, false)
		}
		if !active {
			break
		}
	}
	sort.SliceStable(dramas, func(left, right int) bool { return dramas[left].DisplayTitle() < dramas[right].DisplayTitle() })
	return dramas, errors.Join(failures...)
}

func parseHongguoCatalogPage(result map[string]any, cursor hongguoCatalogCursor, category string) ([]Drama, hongguoCatalogCursor, error) {
	data := nestedMap(result, "data")
	rows, valid := data["video_data"].([]any)
	if !valid {
		return nil, cursor, errors.New("App 分类数据格式异常")
	}
	items := make([]Drama, 0, len(rows))
	ids := make([]string, 0, len(rows))
	seen := map[string]bool{}
	for _, row := range rows {
		drama := hongguoDramaFromAny(row, category)
		if drama.ID != "" {
			items = append(items, drama)
			if !seen[drama.ID] {
				seen[drama.ID] = true
				ids = append(ids, drama.ID)
			}
		}
	}
	if len(rows) > 0 && len(items) == 0 {
		return items, cursor, errors.New("App 分类未返回可识别的剧集")
	}
	next, parseErr := strconv.Atoi(mapString(data, "next_offset"))
	hasMore, paginationOK := data["has_more"].(bool)
	if !paginationOK || hasMore && parseErr != nil {
		return items, cursor, errors.New("App 分页标记无效，已保留上次位置")
	}
	if parseErr != nil {
		next = cursor.Offset + len(rows)
	}
	lastID, signature := "", ""
	if len(items) > 0 {
		lastID = items[len(items)-1].ID
		sort.Strings(ids)
		signature = fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(ids, "\n"))))
	}
	if hasMore && (len(items) == 0 || next <= cursor.Offset || next > 1_000_000 || signature == cursor.PageSignature) {
		return items, cursor, errors.New("App 分页未前进，已保留上次位置")
	}
	if !hasMore && (next < cursor.Offset || next > 1_000_000) {
		next = cursor.Offset
	}
	session := mapString(data, "session_id")
	if len(session) > 4096 || strings.ContainsAny(session, "\r\n\x00") {
		return items, cursor, errors.New("App 分页会话无效，已保留上次位置")
	}
	cursor.Exhausted = !hasMore
	cursor.Initialized = true
	cursor.Offset = next
	cursor.SessionID = session
	cursor.LastID = lastID
	cursor.PageSignature = signature
	cursor.UpdatedAt = time.Now()
	return items, cursor, nil
}
