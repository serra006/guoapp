package core

// 红果 v5 档位阶梯（medusa message field 21）的离线回归。
//
// 钉住三件事：
//  1. 默认档位仍是长期验证的 312，候选表里第二档是上游 0.16.30 实测的 369；
//  2. 真正出过数据的档位会被记住，下一轮排在最前，但另一档仍保留在候选表里；
//  3. 只有「空响应 / 没有本次 vid」才换档，其他失败不换。

import (
	"errors"
	"testing"
)

func TestHongguoV5Field21LadderDefaults(t *testing.T) {
	original := hongguoV5Field21Chosen.Load()
	hongguoV5Field21Chosen.Store(0)
	defer hongguoV5Field21Chosen.Store(original)

	if got := hongguoV5Field21Tag(); got != hongguoV5MessageField21 {
		t.Fatalf("默认档位 %d，应为 %d", got, hongguoV5MessageField21)
	}
	order := hongguoV5Field21Order()
	if len(order) != 2 || order[0] != 312 || order[1] != 369 {
		t.Fatalf("默认尝试顺序 %v，应为 [312 369]", order)
	}

	// 一旦 369 出过数据，下一轮就要先试它，但 312 必须仍留在候选表里。
	hongguoV5PreferField21(369)
	if got := hongguoV5Field21Tag(); got != 369 {
		t.Fatalf("记住成功后档位 %d，应为 369", got)
	}
	order = hongguoV5Field21Order()
	if len(order) != 2 || order[0] != 369 || order[1] != 312 {
		t.Fatalf("记住成功后的尝试顺序 %v，应为 [369 312]", order)
	}

	// 0 是「未定」，不能被当成有效档位记住。
	hongguoV5PreferField21(0)
	if got := hongguoV5Field21Tag(); got != 369 {
		t.Fatalf("传入 0 不应改写档位，当前 %d", got)
	}
}

func TestHongguoV5EnvelopeMedusaTagChangesSignature(t *testing.T) {
	originalClock := hongguoV5EnvelopeNowMillis
	hongguoV5EnvelopeNowMillis = func() int64 { return 1764550000123 }
	defer func() { hongguoV5EnvelopeNowMillis = originalClock }()

	profile := hongguoV5EnvelopeProfile(hongguoV5TestState())
	const query = "device_platform=android&os=android&ssmix=a&_rticket=1764550000123"
	body := []byte{0x1f, 0x8b, 0x08, 0x00, 0xd3, 0x2a, 0x1c, 0x67, 0x00, 0x03}
	const stamp uint32 = 1764550000
	const nonce = "abcdefghijklmnopqrstuvwx"
	const started int64 = 1764550000000
	fixed := func() (uint32, error) { return 0x12345678, nil }

	withTag := func(tag int) string {
		signature, err := hongguoV5EnvelopeMedusaWithTag(profile, query, body, stamp, tag, nonce, started, fixed)
		if err != nil {
			t.Fatalf("档位 %d 签名失败: %v", tag, err)
		}
		if signature == "" {
			t.Fatalf("档位 %d 签名结果为空", tag)
		}
		again, err := hongguoV5EnvelopeMedusaWithTag(profile, query, body, stamp, tag, nonce, started, fixed)
		if err != nil || again != signature {
			t.Fatalf("档位 %d 同输入两次签名不一致", tag)
		}
		return signature
	}

	base := withTag(312)
	alternative := withTag(369)
	if base == alternative {
		t.Fatal("312 与 369 生成的签名相同，说明档位没有真正进入信封")
	}
}

func TestHongguoV5Field21Fallbackable(t *testing.T) {
	if !hongguoV5Field21Fallbackable(errHongguoAppEmpty) {
		t.Fatal("空响应应允许换档重试")
	}
	if !hongguoV5Field21Fallbackable(errHongguoAppNoMedia) {
		t.Fatal("没有本次 vid 应允许换档重试")
	}
	if hongguoV5Field21Fallbackable(errors.New("红果取流接口 HTTP 500")) {
		t.Fatal("HTTP 异常不应换档重试")
	}
	if hongguoV5Field21Fallbackable(nil) {
		t.Fatal("nil 不应被判为可换档")
	}
}
