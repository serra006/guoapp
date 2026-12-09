package core

// 媒体资产「代理失败 → 直连重放一次」的离线回归。
//
// 背景（2026-12-10 实测）：站源视频挂在 <前缀>.<随机域>.cn 这类云 CDN 上，走海外出口
// 的代理时 CDN 直接回 403/404；同一条 URL 直连是 200。用户开着代理时，除红果外的
// 站源会整体表现为「全挂了」。这里断言回退只在该触发时触发，且只重放一次。

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

type mediaStubTransport struct {
	status int
	body   string
	err    error
	hits   int32
}

func (stub *mediaStubTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	atomic.AddInt32(&stub.hits, 1)
	if stub.err != nil {
		return nil, stub.err
	}
	return &http.Response{
		StatusCode: stub.status,
		Status:     http.StatusText(stub.status),
		Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
		Body:       io.NopCloser(strings.NewReader(stub.body)),
		Request:    request,
	}, nil
}

func proxyFallbackDownloader(proxyStatus int, directStatus int, proxyErr error) (*Downloader, *mediaStubTransport, *mediaStubTransport) {
	proxyStub := &mediaStubTransport{status: proxyStatus, body: "#EXTM3U\nproxy", err: proxyErr}
	directStub := &mediaStubTransport{status: directStatus, body: "#EXTM3U\ndirect"}
	manual, _ := url.Parse("http://127.0.0.1:20808")
	return &Downloader{
		client:       &http.Client{Transport: proxyStub},
		directClient: &http.Client{Transport: directStub},
		proxyRouter:  &proxyRouter{mode: "manual", manual: manual},
	}, proxyStub, directStub
}

func newMediaProbeRequest(t *testing.T) *http.Request {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, "https://v13.example.com/ep/index.m3u8", nil)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	return request
}

func TestMediaRequestFallsBackToDirectOnProxyRejection(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests} {
		downloader, proxyStub, directStub := proxyFallbackDownloader(status, http.StatusOK, nil)
		response, err := downloader.doMediaRequest(newMediaProbeRequest(t))
		if err != nil {
			t.Fatalf("状态 %d：回退后仍失败: %v", status, err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("状态 %d：回退后拿到 %d，应为 200", status, response.StatusCode)
		}
		if proxyStub.hits != 1 || directStub.hits != 1 {
			t.Fatalf("状态 %d：请求次数 代理=%d 直连=%d，应各 1 次",
				status, proxyStub.hits, directStub.hits)
		}
	}
}

func TestMediaRequestFallsBackToDirectOnProxyTransportError(t *testing.T) {
	downloader, proxyStub, directStub := proxyFallbackDownloader(0, http.StatusOK,
		errors.New("代理链路被重置"))
	response, err := downloader.doMediaRequest(newMediaProbeRequest(t))
	if err != nil {
		t.Fatalf("代理链路失败后没有回退成功: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("回退后拿到 %d，应为 200", response.StatusCode)
	}
	if proxyStub.hits != 1 || directStub.hits != 1 {
		t.Fatalf("请求次数 代理=%d 直连=%d，应各 1 次", proxyStub.hits, directStub.hits)
	}
}

func TestMediaRequestKeepsProxyResultWhenHealthy(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusPartialContent, http.StatusInternalServerError} {
		downloader, proxyStub, directStub := proxyFallbackDownloader(status, http.StatusOK, nil)
		response, err := downloader.doMediaRequest(newMediaProbeRequest(t))
		if err != nil {
			t.Fatalf("状态 %d：请求失败: %v", status, err)
		}
		response.Body.Close()
		if response.StatusCode != status {
			t.Fatalf("状态 %d：拿到了 %d，代理结果不应被替换", status, response.StatusCode)
		}
		if proxyStub.hits != 1 || directStub.hits != 0 {
			t.Fatalf("状态 %d：请求次数 代理=%d 直连=%d，直连应为 0", status, proxyStub.hits, directStub.hits)
		}
	}
}

func TestMediaRequestSkipsFallbackWithoutProxy(t *testing.T) {
	proxyStub := &mediaStubTransport{status: http.StatusForbidden, body: ""}
	directStub := &mediaStubTransport{status: http.StatusOK, body: "#EXTM3U"}
	downloader := &Downloader{
		client:       &http.Client{Transport: proxyStub},
		directClient: &http.Client{Transport: directStub},
		proxyRouter:  &proxyRouter{mode: "direct"},
	}
	response, err := downloader.doMediaRequest(newMediaProbeRequest(t))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("没配代理时不应回退，却拿到了 %d", response.StatusCode)
	}
	if directStub.hits != 0 {
		t.Fatalf("没配代理时直连通道被调用 %d 次，应为 0", directStub.hits)
	}
}

func TestMediaRequestSkipsFallbackWithoutDirectClient(t *testing.T) {
	proxyStub := &mediaStubTransport{status: http.StatusForbidden, body: ""}
	manual, _ := url.Parse("http://127.0.0.1:20808")
	downloader := &Downloader{
		client:      &http.Client{Transport: proxyStub},
		proxyRouter: &proxyRouter{mode: "manual", manual: manual},
	}
	response, err := downloader.doMediaRequest(newMediaProbeRequest(t))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("没有直连通道时不应回退，却拿到了 %d", response.StatusCode)
	}
}
