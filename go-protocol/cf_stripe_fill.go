package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// cfStripeInputsJS 在 Stripe 卡号 iframe 内部列出所有输入框。
const cfStripeInputsJS = `
(function () {
  var ins = Array.prototype.slice.call(document.querySelectorAll('input'));
  return JSON.stringify({
    title: document.title || '',
    url: (location.href || '').slice(0, 120),
    inputs: ins.map(function (i) {
      var r = i.getBoundingClientRect();
      return {
        name: i.name || '', id: i.id || '', type: i.type || '',
        ph: i.placeholder || '', aria: i.getAttribute('aria-label') || '',
        autocomplete: i.getAttribute('autocomplete') || '',
        inputmode: i.getAttribute('inputmode') || '',
        maxlength: i.maxLength || 0,
        value: i.value || '',
        w: Math.round(r.width), h: Math.round(r.height),
        focused: (document.activeElement === i)
      };
    })
  });
})()
`

// cfStripeFocusJS 在 Stripe iframe 内部聚焦第 n 个输入框。
const cfStripeFocusJS = `
(function (n) {
  var ins = Array.prototype.slice.call(document.querySelectorAll('input'));
  if (!ins[n]) { return false; }
  try { ins[n].focus(); } catch (e) {}
  return document.activeElement === ins[n];
})(%d)
`

// cfStripeReadJS 读 Stripe iframe 内所有输入框的当前值（回读确认用）。
const cfStripeReadJS = `
(function () {
  var ins = Array.prototype.slice.call(document.querySelectorAll('input'));
  return JSON.stringify(ins.map(function (i) {
    return { name: i.name || '', ph: i.placeholder || '', aria: i.getAttribute('aria-label') || '',
             len: (i.value || '').length, value: i.value || '' };
  }));
})()
`

// cfStripeField 是 Stripe 卡号框里的一个输入框。
type cfStripeField struct {
	Name         string `json:"name"`
	ID           string `json:"id"`
	Type         string `json:"type"`
	Ph           string `json:"ph"`
	Aria         string `json:"aria"`
	Autocomplete string `json:"autocomplete"`
	Inputmode    string `json:"inputmode"`
	MaxLength    int    `json:"maxlength"`
	Value        string `json:"value"`
	Len          int    `json:"len"`

	W int `json:"w"`
	H int `json:"h"`
}

// cfStripeFrameInfo 是 Stripe iframe 内部结构。
type cfStripeFrameInfo struct {
	Title  string          `json:"title"`
	URL    string          `json:"url"`
	Inputs []cfStripeField `json:"inputs"`
}

// evalInSession 在指定的 CDP 会话（某个 iframe 的执行上下文）里跑 JS。
func (b *cursorBrowser) evalInSession(ctx context.Context, sessionID, expr string) (any, error) {
	res, err := b.browserSend(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
	}, sessionID)
	if err != nil {
		return nil, err
	}
	result, _ := res["result"].(map[string]any)
	if result == nil {
		return nil, fmt.Errorf("frame 会话无返回")
	}
	if ex, ok := result["exceptionDetails"]; ok {
		return nil, fmt.Errorf("frame 内 JS 异常: %v", ex)
	}
	inner, _ := result["result"].(map[string]any)
	if inner == nil {
		return nil, fmt.Errorf("frame 内无结果")
	}
	return inner["value"], nil
}

// cfStripeCardSession 找到承载卡号输入框的 Stripe iframe 会话。
//
// Stripe 的 iframe 是跨域的（js.stripe.com），主文档里读不到里面的 input；
// 但它是独立 target，用 CDP attach 进去之后就能像操作普通页面一样读写它。
func (b *cursorBrowser) cfStripeCardSession(ctx context.Context) (string, cfStripeFrameInfo, error) {
	res, err := b.browserSend(ctx, "Target.getTargets", map[string]any{}, "")
	if err != nil {
		return "", cfStripeFrameInfo{}, err
	}
	type cand struct {
		targetID string
		url      string
	}
	var cands []cand
	if lst, ok := res["result"].(map[string]any); ok {
		infos, _ := lst["targetInfos"].([]any)
		for _, t := range infos {
			tm, _ := t.(map[string]any)
			if tm == nil {
				continue
			}
			if ty, _ := tm["type"].(string); ty != "iframe" {
				continue
			}
			u, _ := tm["url"].(string)
			if !strings.Contains(u, "js.stripe.com") {
				continue
			}
			id, _ := tm["targetId"].(string)
			if id == "" {
				continue
			}
			cands = append(cands, cand{targetID: id, url: u})
		}
	}
	best := cfStripeFrameInfo{}
	bestSession := ""
	for _, c := range cands {
		sid := b.attachTargetID(ctx, c.targetID)
		if sid == "" {
			continue
		}
		v, verr := b.evalInSession(ctx, sid, cfStripeInputsJS)
		if verr != nil {
			continue
		}
		s, _ := v.(string)
		if s == "" {
			continue
		}
		var info cfStripeFrameInfo
		if json.Unmarshal([]byte(s), &info) != nil {
			continue
		}
		// 卡号那个 frame 里有 3 个输入框（卡号 / 有效期 / CVC），字段最多
		if len(info.Inputs) > len(best.Inputs) {
			best = info
			bestSession = sid
		}
	}
	if bestSession == "" {
		return "", best, fmt.Errorf("没找到带输入框的 Stripe iframe")
	}
	return bestSession, best, nil
}

// cfFillStripeCard 用 CDP 挂进 Stripe iframe，把卡号 / 有效期 / CVC 填进去并回读确认。
func (f *CloudflareFlow) cfFillStripeCard(ctx context.Context, b *cursorBrowser) (string, bool) {
	card := f.Card
	if card.Number == "" {
		return "卡号没配置", false
	}
	session, info, err := b.cfStripeCardSession(ctx)
	if err != nil {
		return "找不到卡号 iframe: " + err.Error(), false
	}
	var desc []string
	for _, in := range info.Inputs {
		desc = append(desc, fmt.Sprintf("%s/ph=%s/aria=%s", in.Name, in.Ph, in.Aria))
	}
	summary := "frame输入框[" + strings.Join(desc, " ") + "]"

	// 找出卡号 / 有效期 / CVC 三个框的下标
	numIdx, expIdx, cvcIdx := -1, -1, -1
	for i, in := range info.Inputs {
		hay := strings.ToLower(in.Name + " " + in.Ph + " " + in.Aria + " " + in.Autocomplete)
		switch {
		case numIdx < 0 && strings.Contains(hay, "card number"):
			numIdx = i
		case expIdx < 0 && (strings.Contains(hay, "expiry") || strings.Contains(hay, "expiration") ||
			(strings.Contains(hay, "mm") && strings.Contains(hay, "yy"))):
			expIdx = i
		case cvcIdx < 0 && (strings.Contains(hay, "cvc") || strings.Contains(hay, "csc") ||
			strings.Contains(hay, "security code")):
			cvcIdx = i
		}
	}
	// Stripe 现在的卡片框顺序固定：卡号 → 有效期 → CVC
	if numIdx < 0 && len(info.Inputs) > 0 {
		numIdx = 0
	}
	if expIdx < 0 && len(info.Inputs) > 1 {
		expIdx = 1
	}
	if cvcIdx < 0 && len(info.Inputs) > 2 {
		cvcIdx = 2
	}
	if numIdx < 0 {
		return summary + " 卡号框没找到", false
	}

	fill := func(idx int, text string) bool {
		if idx < 0 {
			return false
		}
		v, err := b.evalInSession(ctx, session, fmt.Sprintf(cfStripeFocusJS, idx))
		if err != nil {
			return false
		}
		if ok, _ := v.(bool); !ok {
			return false
		}
		time.Sleep(150 * time.Millisecond)
		// insertText 走真实输入通道，Stripe 的校验能收到
		if _, err := b.sendWait(ctx, "Input.insertText", map[string]any{"text": text}); err != nil {
			return false
		}
		time.Sleep(200 * time.Millisecond)
		return true
	}

	numOK := fill(numIdx, card.Number)
	expText := strings.ReplaceAll(strings.TrimSpace(card.Expiry), "/", "")
	expOK := fill(expIdx, expText)
	cvcOK := fill(cvcIdx, card.CVC)

	// 回读确认
	readback := ""
	if v, err := b.evalInSession(ctx, session, cfStripeReadJS); err == nil {
		if s, _ := v.(string); s != "" {
			var list []cfStripeField
			if json.Unmarshal([]byte(s), &list) == nil {
				var parts []string
				for _, it := range list {
					val := it.Value
					if len(val) > 4 {
						val = val[:2] + "***" + val[len(val)-2:]
					}
					parts = append(parts, fmt.Sprintf("%s(len=%d,%s)", it.Ph, it.Len, val))
				}
				readback = " 回读[" + strings.Join(parts, " ") + "]"
			}
		}
	}
	summary += fmt.Sprintf(" 卡号=%v 有效期=%v CVC=%v%s", numOK, expOK, cvcOK, readback)
	return summary, numOK && expOK && cvcOK
}
