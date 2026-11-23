package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ===================== CF「Activate R2」支付表单 =====================
//
// 页面结构（2026-11 实测 dash.cloudflare.com）：
//
//   账单地址（CF 自己的普通 input，name 固定）：
//     first_name / last_name / country(combox 输入框) / address / address2
//     city / state / zipcode / company / account_type(combox) / vat
//
//   卡号 / 有效期 / CVC：
//     不在主文档里，而是 Braintree 的 iframe（srcdoc，同源可读）。
//     截图上 “Card number / MM / YY / Security code” 三个框都是空的，
//     原因就是主文档 querySelector 根本找不到它们。

//go:embed assets/cf_pay_probe.js
var cfPayProbeJS string

//go:embed assets/cf_pay_fill.js
var cfPayFillJS string

//go:embed assets/cf_pay_hosted.js
var cfPayHostedJS string

//go:embed assets/cf_pay_country.js
var cfPayCountryJS string

// cfPaySubmitDiagJS 抓提交后的现场：报错文案 / 提交按钮状态 / 实际网络请求。
// 注意：这里不用 fmt.Sprintf，所以 JS 里出现 % 也无所谓。
const cfPaySubmitDiagJS = `
(function () {
  var out = [];
  var body = (document.body && (document.body.innerText || document.body.textContent)) || '';
  var lines = body.split('\n').map(function (s) { return (s || '').trim(); }).filter(Boolean);
  var keep = [];
  for (var i = 0; i < lines.length; i++) {
    var t = lines[i];
    if (t.length > 220) { continue; }
    if (!/card|error|invalid|declin|incomplete|incorrect|required|unable|fail|try again|expire|not accepted|could not|wrong|missing/i.test(t)) { continue; }
    if (keep.indexOf(t) >= 0) { continue; }
    keep.push(t);
  }
  out.push('== 疑似报错文案 ==');
  out.push(keep.slice(0, 25).join(' || ') || '(无)');

  var btns = Array.prototype.slice.call(
    document.querySelectorAll('button[data-uc-component="PayButton"], button[type="submit"], button[data-uc-component="PurchaseButton"]'));
  out.push('== 提交按钮 ==');
  for (var b = 0; b < btns.length; b++) {
    var bb = btns[b];
    var r = bb.getBoundingClientRect();
    out.push('  text="' + (bb.innerText || '').trim() + '" disabled=' + !!bb.disabled +
      ' aria-disabled=' + bb.getAttribute('aria-disabled') +
      ' vis=' + (r.width > 0 || r.height > 0));
  }
  if (!btns.length) { out.push('  (页面里没有提交按钮了，可能已经跳转)'); }

  out.push('== 当前 URL ==');
  out.push('  ' + (location.href || ''));

  out.push('== 网络请求（最近 40 条）==');
  out.push(typeof window.__cfNetDump === 'function' ? window.__cfNetDump() : '(没挂上钩子)');
  return out.join('\n');
})()
`

// cfPaySubmitDiag 组装提交后的诊断信息（主文档 + Stripe iframe 里的报错）。
func cfPaySubmitDiag(ctx context.Context, b *cursorBrowser) string {
	v, err := b.evalJS(ctx, cfPaySubmitDiagJS, false)
	if err != nil {
		return "diag failed: " + err.Error()
	}
	s, _ := v.(string)
	if st, _, serr := b.cfStripeCardSession(ctx); serr == nil && st != "" {
		if tv, terr := b.evalInSession(ctx, st, "(document.body && (document.body.innerText||'')).trim().slice(0,600)"); terr == nil {
			if txt, _ := tv.(string); txt != "" {
				s += "\n== Stripe iframe 内文本 ==\n" + txt
			}
		}
	}
	return s
}

// cfRecheckTermsJS 重新勾选条款。
//
// CF 的复选框是 react-aria 的：可点的是 <span role="checkbox" aria-checked=...>，
// 旁边那个 <input type="checkbox"> 是 1x1 的隐藏镜像（aria-hidden），
// 点它虽然也能切换，但更稳的是直接点 role=checkbox 的那个。
const cfRecheckTermsJS = `
(function () {
  var boxes = Array.prototype.slice.call(document.querySelectorAll('[role="checkbox"]'));
  var n = 0;
  for (var i = 0; i < boxes.length; i++) {
    var b = boxes[i];
    var r = b.getBoundingClientRect();
    if (r.width <= 0 && r.height <= 0) { continue; }
    if (b.getAttribute('aria-checked') === 'true') { continue; }
    if (b.getAttribute('aria-disabled') === 'true') { continue; }
    try { b.click(); n++; } catch (e) {}
  }
  return n;
})()
`

// cfRecheckTerms 重新勾选没勾的条款，返回这次新勾了几个。
func cfRecheckTerms(ctx context.Context, b *cursorBrowser) int {
	v, err := b.evalJS(ctx, cfRecheckTermsJS, false)
	if err != nil {
		return 0
	}
	n, _ := v.(float64)
	return int(n)
}

// cfPaySubmitEnabledJS 判断「Activate R2」按钮现在能不能点。
const cfPaySubmitEnabledJS = `
(function () {
  var bs = Array.prototype.slice.call(
    document.querySelectorAll('button[data-uc-component="PayButton"], button[type="submit"]'));
  for (var i = 0; i < bs.length; i++) {
    var b = bs[i];
    var r = b.getBoundingClientRect();
    if (r.width <= 0 && r.height <= 0) { continue; }
    if (b.disabled || b.getAttribute('aria-disabled') === 'true') { continue; }
    return true;
  }
  return false;
})()
`

// cfPaySubmitEnabled 提交按钮是否可点。
func cfPaySubmitEnabled(ctx context.Context, b *cursorBrowser) bool {
	v, err := b.evalJS(ctx, cfPaySubmitEnabledJS, false)
	if err != nil {
		return false
	}
	ok, _ := v.(bool)
	return ok
}

// cfPayProbe 是支付表单的结构快照（调试用）。
type cfPayProbe struct {
	MainInputs []map[string]any `json:"mainInputs"`
	Frames     []map[string]any `json:"frames"`
	Hosted     []map[string]any `json:"hosted"`
	Checkboxes int              `json:"checkboxes"`
	CBState    []map[string]any `json:"cbState"`
}

// splitFullName 把 “Maurizio Clemente” 拆成名 / 姓。
func splitFullName(full string) (string, string) {
	full = strings.TrimSpace(full)
	if full == "" {
		return "", ""
	}
	parts := strings.Fields(full)
	if len(parts) == 1 {
		return parts[0], ""
	}
	return parts[0], strings.Join(parts[1:], " ")
}

// cfPayDump 把支付表单结构 dump 出来（调试用）。
func cfPayDump(ctx context.Context, b *cursorBrowser) string {
	v, err := b.evalJS(ctx, cfPayProbeJS, false)
	if err != nil {
		return "probe failed: " + err.Error()
	}
	s, _ := v.(string)
	var p cfPayProbe
	if json.Unmarshal([]byte(s), &p) != nil {
		return s
	}
	var sb strings.Builder
	sb.WriteString("== 主文档输入框 ==\n")
	for _, m := range p.MainInputs {
		val, _ := m["value"].(string)
		if len(val) > 8 {
			val = val[:3] + "***" + val[len(val)-2:]
		}
		nm, _ := m["name"].(string)
		lb, _ := m["label"].(string)
		ph, _ := m["ph"].(string)
		tp, _ := m["type"].(string)
		ro, _ := m["role"].(string)
		vi, _ := m["visible"].(bool)
		sb.WriteString(fmt.Sprintf("  name=%-12s role=%-9s type=%-8s label=%-20q ph=%-22q vis=%v val=%q\n",
			nm, ro, tp, lb, ph, vi, val))
	}
	sb.WriteString("== iframe ==\n")
	for _, fr := range p.Frames {
		src, _ := fr["src"].(string)
		w, _ := fr["w"].(float64)
		h, _ := fr["h"].(float64)
		vi, _ := fr["visible"].(bool)
		ins, _ := fr["inputs"].([]any)
		sb.WriteString(fmt.Sprintf("  [%v] src=%.80s w=%v h=%v vis=%v inputs=%v\n",
			fr["index"], src, int(w), int(h), vi, len(ins)))
		for _, in := range ins {
			im, _ := in.(map[string]any)
			kind, _ := im["kind"].(string)
			nm, _ := im["name"].(string)
			lb, _ := im["label"].(string)
			ph, _ := im["ph"].(string)
			val, _ := im["value"].(string)
			if len(val) > 6 {
				val = val[:2] + "***"
			}
			sb.WriteString(fmt.Sprintf("     kind=%-7s name=%-16s label=%-18q ph=%-16q val=%q\n",
				kind, nm, lb, ph, val))
		}
	}
	sb.WriteString("== 托管卡字段 ==\n")
	for _, h := range p.Hosted {
		k, _ := h["k"].(string)
		l, _ := h["l"].(float64)
		t, _ := h["t"].(string)
		sb.WriteString(fmt.Sprintf("  %s len=%d tail=%s\n", k, int(l), t))
	}
	sb.WriteString(fmt.Sprintf("== 复选框 %d 个 ==\n", p.Checkboxes))
	for _, cb := range p.CBState {
		ck, _ := cb["checked"].(bool)
		lb, _ := cb["label"].(string)
		vi, _ := cb["visible"].(bool)
		sb.WriteString(fmt.Sprintf("  checked=%v vis=%v %q\n", ck, vi, lb))
	}
	return sb.String()
}

// cfFillPaymentForm fills the CF payment form.
// Returns (summary, whether all card fields were filled).
func (f *CloudflareFlow) cfFillPaymentForm(ctx context.Context, b *cursorBrowser) (string, bool) {
	card := f.Card
	first, last := splitFullName(card.Name)
	var parts []string

	// 顺序很重要：先选国家，再填账单地址。
	// 反过来的话，改国家会把 state 之类的字段清空（实测 state 会被清掉）。
	time.Sleep(300 * time.Millisecond)
	countryHit := ""
	if hit, herr := b.evalJS(ctx, fmt.Sprintf(cfPayCountryJS, "United States"), true); herr == nil {
		countryHit, _ = hit.(string)
	} else if herr != nil {
		parts = append(parts, "country-ERR:"+herr.Error())
	}
	if countryHit != "" {
		parts = append(parts, "country="+countryHit)
	} else {
		parts = append(parts, "country=FAIL")
	}
	time.Sleep(800 * time.Millisecond)

	payload, _ := json.Marshal(map[string]string{
		"first": first, "last": last, "addr": card.Address1,
		"city": card.City, "state": card.State, "zip": card.Zip, "country": "United States",
	})
	v, err := b.evalJS(ctx, fmt.Sprintf(cfPayFillJS, string(payload)), true)
	if err != nil {
		parts = append(parts, "fill-ERR:"+err.Error())
	}
	if err == nil {
		s, _ := v.(string)
		if strings.TrimSpace(s) == "" {
			parts = append(parts, "fill-EMPTY")
		}
		var res struct {
			Filled  map[string]bool `json:"filled"`
			Missing []string        `json:"missing"`
			Checked int             `json:"checked"`
		}
		if json.Unmarshal([]byte(s), &res) == nil {
			var ok, bad []string
			for _, k := range []string{"first_name", "last_name", "address", "city", "state", "zipcode"} {
				if res.Filled[k] {
					ok = append(ok, k)
				} else {
					bad = append(bad, k)
				}
			}
			parts = append(parts, "bill["+strings.Join(ok, "/")+"]")
			if len(bad) > 0 {
				parts = append(parts, "missing:"+strings.Join(bad, "/"))
			}
			if res.Checked > 0 {
				parts = append(parts, fmt.Sprintf("terms x%d", res.Checked))
			}
		}
	}

	_, _ = b.evalJS(ctx, `(function(){document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));return true;})()`, false)
	time.Sleep(300 * time.Millisecond)

	// 卡号 / 有效期 / CVC 在跨域的 Stripe iframe 里，
	// 主文档读不到，必须用 CDP attach 到那个 iframe 的执行上下文里填。
	cardSum, cardOK := f.cfFillStripeCard(ctx, b)
	parts = append(parts, "card["+cardSum+"]")

	return strings.Join(parts, " "), cardOK
}

// cfPayVerify reads back the payment form to confirm each field really holds a value.
func cfPayVerify(ctx context.Context, b *cursorBrowser) string {
	v, err := b.evalJS(ctx, cfPayProbeJS, false)
	if err != nil {
		return "verify failed: " + err.Error()
	}
	s, _ := v.(string)
	var p cfPayProbe
	if json.Unmarshal([]byte(s), &p) != nil {
		return s
	}
	var sb strings.Builder
	sb.WriteString("main doc:\n")
	for _, m := range p.MainInputs {
		nm, _ := m["name"].(string)
		if nm == "" {
			continue
		}
		val, _ := m["value"].(string)
		if len(val) > 10 {
			val = val[:3] + "***" + val[len(val)-2:]
		}
		sb.WriteString(fmt.Sprintf("  %-14s = %q\n", nm, val))
	}
	sb.WriteString("hosted card fields in iframes:\n")
	for _, fr := range p.Frames {
		ins, _ := fr["inputs"].([]any)
		for _, in := range ins {
			im, _ := in.(map[string]any)
			kind, _ := im["kind"].(string)
			if kind == "" {
				continue
			}
			val, _ := im["value"].(string)
			sb.WriteString(fmt.Sprintf("  %-8s len=%d\n", kind, len(val)))
		}
	}
	return sb.String()
}
