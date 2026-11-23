package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// cfStripeStateJS 探针：看 Stripe 支付组件有没有真的渲染出来。
//
// 判据：
//   - 出现 elements-inner-card（卡号/有效期/CVC 真正所在的 frame）→ 就绪
//   - 或任意 js.stripe.com 的 frame 高度 > 20px → 就绪
//
// 同时把 stripe 相关的资源耗时也带回来，判断是「网络慢」还是「压根没加载」。
const cfStripeStateJS = `
(function () {
  var frames = Array.prototype.slice.call(document.querySelectorAll('iframe')).map(function (f) {
    var r = f.getBoundingClientRect();
    return { src: (f.src || '').slice(0, 110), title: (f.title || ''),
             w: Math.round(r.width), h: Math.round(r.height) };
  });
  var res = [];
  try {
    var entries = performance.getEntriesByType('resource');
    for (var i = 0; i < entries.length; i++) {
      var e = entries[i];
      if (e.name.indexOf('stripe.com') < 0) { continue; }
      res.push({ name: e.name.slice(0, 110), dur: Math.round(e.duration),
                 size: e.transferSize, type: e.initiatorType,
                 status: (e.responseStatus === undefined ? '?' : e.responseStatus) });
    }
  } catch (e) {}
  var card = frames.filter(function (f) { return f.src.indexOf('elements-inner-card') >= 0; });
  var big = frames.filter(function (f) { return f.src.indexOf('js.stripe.com') >= 0 && f.h > 20; });
  var skeleton = 0;
  try {
    skeleton = document.querySelectorAll('[class*="skeleton"], [class*="Skeleton"], [class*="placeholder"]').length;
  } catch (e) {}
  return JSON.stringify({
    ready: card.length > 0 || big.length > 0,
    cardFrames: card.length,
    bigFrames: big.length,
    frames: frames,
    res: res.slice(-12),
    skeleton: skeleton
  });
})()
`

// cfStripeState 解析 Stripe 探针结果。
type cfStripeState struct {
	Ready      bool             `json:"ready"`
	CardFrames int              `json:"cardFrames"`
	BigFrames  int              `json:"bigFrames"`
	Frames     []map[string]any `json:"frames"`
	Res        []map[string]any `json:"res"`
	Skeleton   int              `json:"skeleton"`
}

// cfStripeWait 等 Stripe 支付组件渲染完成，最多等 maxWait。
func cfStripeWait(ctx context.Context, b *cursorBrowser, maxWait time.Duration) (cfStripeState, string) {
	deadline := time.Now().Add(maxWait)
	var st cfStripeState
	var last string
	for {
		v, err := b.evalJS(ctx, cfStripeStateJS, false)
		if err == nil {
			if s, ok := v.(string); ok {
				last = s
				st = cfStripeState{}
				if json.Unmarshal([]byte(s), &st) == nil && st.Ready {
					return st, last
				}
			}
		}
		if !time.Now().Before(deadline) {
			return st, last
		}
		// 支付区可能在视口外，滚一下能触发懒加载
		_, _ = b.evalJS(ctx, `(function(){
  var sc = document.querySelector('iframe[src*="js.stripe.com"]');
  if (sc) { try { sc.scrollIntoView({block:'center'}); } catch(e){} }
  else { window.scrollBy(0, 400); }
  return true;
})()`, false)
		time.Sleep(2 * time.Second)
	}
}

// cfStripeReport 把 Stripe 探针结果整理成人能看的文字。
func cfStripeReport(st cfStripeState, raw string) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("就绪=%v 卡号frame=%d 大frame=%d 骨架=%d\n",
		st.Ready, st.CardFrames, st.BigFrames, st.Skeleton))
	for _, r := range st.Res {
		sb.WriteString(fmt.Sprintf("  RES %vms size=%v status=%v %v\n",
			r["dur"], r["size"], r["status"], r["name"]))
	}
	if len(st.Res) == 0 {
		sb.WriteString("  (没有任何 stripe.com 资源记录)\n")
	}
	if raw != "" && len(raw) > 1500 {
		raw = raw[:1500]
	}
	sb.WriteString("  raw=" + raw)
	return sb.String()
}
