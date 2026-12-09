package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type huangguoPreviewSession struct {
	mu      sync.Mutex
	token   string
	expires time.Time
	pending chan struct{}
}

func mediaRequestHeaders(request *http.Request, referer string) {
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("Referer", referer)
	request.Header.Set("Accept", "*/*")
	request.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	request.Header.Set("Sec-Fetch-Mode", "cors")
	request.Header.Set("Sec-Fetch-Dest", "empty")
	if origin, err := url.Parse(referer); err == nil && origin.Host != "" {
		request.Header.Set("Origin", origin.Scheme+"://"+origin.Host)
	}
	// Range 请求必须拿未压缩响应：CDN 若对区间请求做 gzip，Content-Length 与
	// Range 语义错乱，播放器 seek 后会解析错位。
	if strings.HasPrefix(strings.ToLower(request.Header.Get("Range")), "bytes=") {
		request.Header.Set("Accept-Encoding", "identity")
	}
}

func (d *Downloader) isHuangguoVideoURL(address *url.URL) bool {
	configured, err := url.Parse(d.providerBaseURL(sourceHuangguoVideo))
	return address != nil && (strings.EqualFold(address.Hostname(), "huangguo.video") || err == nil && strings.EqualFold(address.Host, configured.Host))
}

func (d *Downloader) previewSession(origin string) *huangguoPreviewSession {
	d.previewMu.Lock()
	defer d.previewMu.Unlock()
	if d.previewSessions == nil {
		d.previewSessions = map[string]*huangguoPreviewSession{}
	}
	if d.previewSessions[origin] == nil {
		d.previewSessions[origin] = &huangguoPreviewSession{}
	}
	return d.previewSessions[origin]
}

func (d *Downloader) huangguoPreviewToken(ctx context.Context, origin, referer string) (string, error) {
	session := d.previewSession(origin)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		session.mu.Lock()
		if session.token != "" && time.Now().Add(15*time.Second).Before(session.expires) {
			token := session.token
			session.mu.Unlock()
			return token, nil
		}
		if pending := session.pending; pending != nil {
			session.mu.Unlock()
			select {
			case <-pending:
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		pending := make(chan struct{})
		session.pending = pending
		session.mu.Unlock()
		token, expiry, err := d.fetchHuangguoPreviewToken(ctx, origin, referer)
		session.mu.Lock()
		if err == nil {
			session.token, session.expires = token, expiry
		}
		session.pending = nil
		close(pending)
		session.mu.Unlock()
		return token, err
	}
}

func (d *Downloader) fetchHuangguoPreviewToken(ctx context.Context, origin, referer string) (string, time.Time, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/api/preview-token", nil)
	if err != nil {
		return "", time.Time{}, err
	}
	mediaRequestHeaders(request, referer)
	request.Header.Set("Accept", "application/json")
	response, err := d.doCatalogRequestWithTimeout(request, providerTimeout)
	if err != nil {
		return "", time.Time{}, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 16<<10))
	if err != nil {
		return "", time.Time{}, err
	}
	if response.StatusCode != http.StatusOK || catalogResponseBlockReason(response, body) != "" {
		return "", time.Time{}, d.catalogResponseError(request, response, body)
	}
	var result struct {
		OK        bool   `json:"ok"`
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
		ExpiresIn int64  `json:"expires_in"`
	}
	if json.Unmarshal(body, &result) != nil || !result.OK || result.Token == "" || !validLegacyToken(result.Token) {
		return "", time.Time{}, errors.New("黄果视频未返回有效播放凭证，请稍后重试")
	}
	expiry := time.Now().Add(time.Duration(max(30, min(result.ExpiresIn, 1800))) * time.Second)
	if result.ExpiresAt > 0 {
		expiry = time.Unix(result.ExpiresAt, 0)
	}
	if !expiry.After(time.Now()) {
		return "", time.Time{}, errors.New("黄果视频播放凭证已过期，请检查设备时间")
	}
	return result.Token, expiry, nil
}

func (d *Downloader) doMediaRequest(request *http.Request) (*http.Response, error) {
	return d.doMediaRequestOnChannel(request, d.client, true)
}

// mediaProxyFallback 判断这次媒体请求要不要摘掉代理重放一次。
//
// 背景：站源的视频挂在 <前缀>.<随机域>.cn 这类云 CDN 上，走海外出口的代理时这些
// CDN 会直接回 403/404（2026-12-10 实测：同一条 m3u8 直连 200、走 v2rayN 代理 404）。
// 用户开着代理时，除红果外的站源会整体表现为「全挂了」，而接口本身是好的。
//
// 触发条件必须同时成立：配了代理且本次请求会走它；失败形态是「代理侧拒绝」
// （403 / 404 / 429 / 451）或传输层直接失败。站源自己的 5xx 与超时不重放——
// 那多半是站点真的挂了，重放只是多打一次。
func (d *Downloader) mediaProxyFallback(request *http.Request, response *http.Response, err error) bool {
	if d.directClient == nil || d.proxyRouter == nil || request == nil || request.URL == nil {
		return false
	}
	if proxy, proxyErr := d.proxyRouter.proxy(request); proxyErr != nil || proxy == nil {
		return false
	}
	if err != nil || response == nil {
		return true
	}
	switch response.StatusCode {
	case http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests, http.StatusUnavailableForLegalReasons:
		return true
	}
	return false
}

// mediaRetryRequest 复制一条可重放的请求：没有 body 才允许重放。
// 有 body 的请求字节已经发出去，重放只会拿到半截流。
func mediaRetryRequest(request *http.Request) *http.Request {
	if request == nil || (request.Body != nil && request.Body != http.NoBody) {
		return nil
	}
	retry := request.Clone(request.Context())
	retry.Body = nil
	retry.ContentLength = 0
	return retry
}

// doMediaRequestWithClient 供调用方自带 client（流代理与下载器都会传一份 client 浅拷贝）。
// 这些拷贝在逻辑上仍是「主通道」，所以同样享受代理回退；递归进直连通道时由
// doMediaRequestOnChannel 显式传 false，不会自我循环。
//
// 这里**不能**用 client.Transport == d.client.Transport 判断身份：Transport 是接口，
// 测试桩可能是带函数字段的结构体，比较会 panic（uncomparable type）。
func (d *Downloader) doMediaRequestWithClient(request *http.Request, client *http.Client) (*http.Response, error) {
	return d.doMediaRequestOnChannel(request, client, true)
}

func (d *Downloader) doMediaRequestOnChannel(request *http.Request, client *http.Client, allowFallback bool) (*http.Response, error) {
	mediaRequestHeaders(request, request.Header.Get("Referer"))
	if credentials, _ := request.Context().Value(providerMediaCredentialsKey{}).(*providerMediaCredentials); credentials != nil {
		if err := credentials.apply(request); err != nil {
			return nil, err
		}
		client = credentials.client(client)
	}
	keyRequest := d.isHuangguoVideoURL(request.URL) && strings.HasPrefix(request.URL.Path, "/api/hls_key/")
	origin := request.URL.Scheme + "://" + request.URL.Host
	for attempt := 0; attempt < 2; attempt++ {
		if keyRequest {
			token, err := d.huangguoPreviewToken(request.Context(), origin, request.Header.Get("Referer"))
			if err != nil {
				return nil, fmt.Errorf("获取播放凭证失败: %w", err)
			}
			request.Header.Set("X-Preview-Token", token)
		}
		response, err := client.Do(request)
		if err != nil {
			if allowFallback && d.mediaProxyFallback(request, nil, err) {
				if retry := mediaRetryRequest(request); retry != nil {
					if direct, directErr := d.doMediaRequestOnChannel(retry, d.directClient, false); directErr == nil {
						return direct, nil
					}
				}
			}
			return nil, err
		}
		if keyRequest && attempt == 0 && (response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden) {
			body, readErr := io.ReadAll(io.LimitReader(response.Body, 64<<10))
			response.Body.Close()
			if readErr == nil && catalogResponseBlockReason(response, body) == "" {
				session := d.previewSession(origin)
				session.mu.Lock()
				if session.token == request.Header.Get("X-Preview-Token") {
					session.token = ""
				}
				session.mu.Unlock()
				continue
			}
			response.Body = io.NopCloser(bytes.NewReader(body))
		}
		// 回退必须在 limiter.observe 之前：observe 会把 403 记成该 host 的冷却，
		// 之后的直连重放会被 acquire 直接挡回来，等于白改。
		if allowFallback && d.mediaProxyFallback(request, response, nil) {
			io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
			response.Body.Close()
			retry := mediaRetryRequest(request)
			if retry == nil {
				return response, nil
			}
			direct, directErr := d.doMediaRequestOnChannel(retry, d.directClient, false)
			if directErr != nil {
				return nil, directErr
			}
			response = direct
		}
		if d.limiter != nil {
			d.limiter.observe(request, response)
		}
		observeSourceResponse(request.Context(), response)
		return response, nil
	}
	return nil, errors.New("播放凭证刷新失败")
}

// errMediaPlaylistRead 表示「连接铺好了、内容读到一半断了」。
// 这类失败跟链接失效无关，单纯是网络抖动（实测同一地址重试一次就能成功），
// 所以上面会重试；其余错误（状态码、非 m3u8、超过体积上限）重试没有意义。
var errMediaPlaylistRead = errors.New("播放列表读取中断")

// errMediaPlaylistTooLarge 是体积上限，重试也不会变小，直接上报。
var errMediaPlaylistTooLarge = errors.New("播放列表超过 4MB 上限")

func (d *Downloader) fetchMediaPlaylist(ctx context.Context, address, referer string) (string, string, error) {
	if !isProviderHTTPMediaURL(address) {
		return "", "", errors.New("播放列表地址无效")
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * 300 * time.Millisecond):
			case <-ctx.Done():
				return "", "", ctx.Err()
			}
		}
		text, finalURL, err := d.fetchMediaPlaylistOnce(ctx, address, referer)
		if err == nil {
			return text, finalURL, nil
		}
		if !errors.Is(err, errMediaPlaylistRead) {
			return "", "", err
		}
		lastErr = err
	}
	return "", "", lastErr
}

func (d *Downloader) fetchMediaPlaylistOnce(ctx context.Context, address, referer string) (string, string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return "", "", err
	}
	request.Header.Set("Referer", referer)
	response, err := d.doMediaRequest(request)
	if err != nil {
		return "", "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, (4<<20)+1))
	if err != nil {
		// 把底层原因带上，否则线上只能看到一句「读取失败」，分不清是超时、被重置还是真的太大。
		return "", "", fmt.Errorf("%w: %v", errMediaPlaylistRead, err)
	}
	if len(body) > 4<<20 {
		return "", "", errMediaPlaylistTooLarge
	}
	if response.StatusCode != http.StatusOK || catalogResponseBlockReason(response, body) != "" {
		return "", "", d.catalogResponseError(request, response, body)
	}
	text := strings.TrimSpace(strings.TrimPrefix(string(body), "\ufeff"))
	if !strings.HasPrefix(text, "#EXTM3U") {
		var envelope apiEnvelope
		if json.Unmarshal(body, &envelope) == nil && strings.Trim(string(envelope.Code), `"`) == "5005" {
			return "", "", &legacyAPIError{code: "5005", message: "播放会话已失效"}
		}
		return "", "", errors.New("站源未返回有效的播放列表，链接可能已失效")
	}
	finalURL := address
	if response.Request != nil && response.Request.URL != nil {
		finalURL = response.Request.URL.String()
	}
	return text, finalURL, nil
}
