package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// cfS3TokenResult 建完 token 后从成功页读回来的三串凭据。
type cfS3TokenResult struct {
	OK        bool   `json:"ok"`
	Err       string `json:"err,omitempty"`
	Token     string `json:"token,omitempty"`     // cfat_xxx，CF API token
	AccessKey string `json:"accessKey,omitempty"` // S3 Access Key ID
	SecretKey string `json:"secretKey,omitempty"` // S3 Secret Access Key
}

// cfCreateTokenJS 在 R2 的 API Tokens 页面建一个账号级 token，
// 然后把成功页上的三串凭据读出来。
//
// 为什么必须走界面：
//   - 建 token 的接口 POST /api/v4/accounts/<id>/tokens 可以直接调，
//     但 S3 的 Access Key ID / Secret Access Key 是 dashboard 前端算出来才显示的；
//     服务端那个接口只回一句 "Added Secret"，拿不到密钥本体；
//   - 所以这里直接驱动界面创建，再从成功页把值读出来。
const cfCreateTokenJS = `
(async function (name) {
  function sleep(ms) { return new Promise(function (r) { setTimeout(r, ms); }); }
  function setNative(el, v) {
    var d = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value');
    if (d && d.set) { d.set.call(el, v); } else { el.value = v; }
    el.dispatchEvent(new Event('input', { bubbles: true }));
    el.dispatchEvent(new Event('change', { bubbles: true }));
  }
  var res = { ok: false };
  var field = null;
  // 这个页面是重 React SPA，CF 边缘偶尔会卡住渲染，
  // 24 秒不够（会出现「创建表单没出现」），放宽到 90 秒。
  for (var i = 0; i < 300; i++) {
    field = document.querySelector('input[name="name"]');
    if (field) { break; }
    // 之前已经创建成功、只是页面停在 success 页的情况：
    // 直接把页面上的凭据读出来，别再报「表单没出现」。
    var t0 = document.body ? (document.body.innerText || '') : '';
    var s0 = /Token value\s*\n\s*([A-Za-z0-9_\-]{20,})/.exec(t0);
    var a0 = /Access Key ID\s*\n\s*([0-9a-f]{32})/.exec(t0);
    var k0 = /Secret Access Key\s*\n\s*([0-9a-f]{64})/.exec(t0);
    if (s0 && a0 && k0) {
      res.ok = true;
      res.token = s0[1];
      res.accessKey = a0[1];
      res.secretKey = k0[1];
      return JSON.stringify(res);
    }
    await sleep(300);
  }
  if (!field) { res.err = '创建表单没出现'; return JSON.stringify(res); }
  setNative(field, name);
  // 权限选 Object Read & Write（R2 对象读写，够用）。
  // 优先按 input[value] 精确选；CF 现在给 radio 加了 value=object-write。
  // 之前只按文案找父节点，React 结构一变就选不中，
  // 结果权限是空的，服务端直接回 “API token could not be created”。
  var picked = false;
  var direct = document.querySelector('input[type="radio"][value="object-write"]');
  // 关键：CF 默认就是选中 Object Read & Write。
  // 无条件 click() 会把已选中的单选框「点掉」，结果权限为空，
  // 服务端就回 “API token could not be created”。
  // 所以只在没选中的时候才点，点完还要回读确认。
  if (direct) {
    if (!direct.checked) { direct.click(); }
    picked = true;
  }
  if (!picked) {
    var radios = Array.prototype.slice.call(document.querySelectorAll('input[type="radio"]'));
    for (var j = 0; j < radios.length; j++) {
      var box = radios[j].closest('div,label') || radios[j].parentElement;
      var txt = ((box && box.innerText) || '').trim();
      if (/^Object Read & Write/i.test(txt)) { radios[j].click(); picked = true; }
    }
  }
  await sleep(300);
  var permOK = false;
  var wr = document.querySelector('input[type="radio"][value="object-write"]');
  if (wr) { permOK = wr.checked; }
  res.perm = picked ? (permOK ? 'object-write' : 'unconfirmed') : 'none';
  if (!picked) { res.err = '没找到 R2 权限单选框'; return JSON.stringify(res); }
  await sleep(500);
  var btns = Array.prototype.slice.call(document.querySelectorAll('button'));
  for (var k = 0; k < btns.length; k++) {
    if ((btns[k].innerText || '').trim().toLowerCase() === 'create account api token') {
      btns[k].click();
      res.clicked = true;
      break;
    }
  }
  for (var w = 0; w < 120; w++) {
    await sleep(500);
    var text = document.body ? (document.body.innerText || '') : '';
    var m1 = /Token value\s*\n\s*([A-Za-z0-9_\-]{20,})/.exec(text);
    var m2 = /Access Key ID\s*\n\s*([0-9a-f]{32})/.exec(text);
    var m3 = /Secret Access Key\s*\n\s*([0-9a-f]{64})/.exec(text);
    if (m1 && m2 && m3) {
      res.ok = true;
      res.token = m1[1];
      res.accessKey = m2[1];
      res.secretKey = m3[1];
      return JSON.stringify(res);
    }
  }
  var errText = '';
  try {
    var t2 = document.body ? (document.body.innerText || '') : '';
    var me = /API token could not be created[^\n]*/i.exec(t2);
    if (me) { errText = me[0]; }
  } catch (e) {}
  res.err = '没等到创建成功页' + (errText ? '：' + errText : '');
  return JSON.stringify(res);
})(%q)
`

// cfTokenFocusNameJS 把 R2 token 名字输入框聚焦并清空。
//
// 为什么不用 JS 直接赋值：
// CF 的创建表单是 React 受控组件，用 el.value=... + dispatchEvent(input)
// 只会改 DOM，不会更新 React 内部 state，
// 结果点提交时后端收到的是空名字，回 “API token could not be created”。
// 之前脚本用 JS 填名字、手动用 CDP 输入都能成功，就是这个差别。
const cfTokenFocusNameJS = `
(function () {
  var el = document.querySelector('input[name="name"]');
  if (!el) { return 'no-input'; }
  var r = el.getBoundingClientRect();
  if (r.width <= 0 || r.height <= 0) { return 'not-visible'; }
  try { el.focus(); } catch (e) {}
  try { el.select(); } catch (e) {}
  return JSON.stringify({ x: Math.round(r.x + r.width / 2), y: Math.round(r.y + r.height / 2) });
})()
`

// cfTokenReadCredsJS 从成功页把三串凭据读出来。
const cfTokenReadCredsJS = `
(function () {
  var t = document.body ? (document.body.innerText || '') : '';
  var m1 = /Token value\s*\n\s*([A-Za-z0-9_\-]{20,})/.exec(t);
  var m2 = /Access Key ID\s*\n\s*([0-9a-f]{32})/.exec(t);
  var m3 = /Secret Access Key\s*\n\s*([0-9a-f]{64})/.exec(t);
  return JSON.stringify({ token: m1 ? m1[1] : '', accessKey: m2 ? m2[1] : '', secretKey: m3 ? m3[1] : '' });
})()
`

// cfClickRealButtonExact 精确匹配按钮文案后用真实鼠标点击。
//
// 不能直接用 cfClickRealButton：它会跳过含 “create account” 的按钮
// （那是为了避开注册页的 “Create account”），
// 而 CF 建 token 的按钮恰恰就叫 “Create Account API Token”，会被一起过滤掉。
func cfClickRealButtonExact(ctx context.Context, b *cursorBrowser, want string) string {
	expr := fmt.Sprintf(`(function(want){
  var all = Array.prototype.slice.call(document.querySelectorAll('button, input[type="submit"], [role="button"]'));
  for (var i=0;i<all.length;i++){
    var el = all[i];
    var t = ((el.innerText||el.value||el.textContent||'')).trim();
    if (!t) continue;
    if (t.toLowerCase() !== want.toLowerCase()) continue;
    var r = el.getBoundingClientRect();
    if (r.width<=0||r.height<=0) continue;
    try { el.scrollIntoView({block:'center'}); } catch(e) {}
    var r2 = el.getBoundingClientRect();
    return JSON.stringify({x: Math.round(r2.x+r2.width/2), y: Math.round(r2.y+r2.height/2), t: t});
  }
  return '';
})(%q)`, want)
	v, err := b.evalJS(ctx, expr, false)
	if err != nil {
		return ""
	}
	s, _ := v.(string)
	if s == "" {
		return ""
	}
	var pos struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
		T string  `json:"t"`
	}
	if json.Unmarshal([]byte(s), &pos) != nil {
		return ""
	}
	_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mousePressed", "x": pos.X, "y": pos.Y,
		"button": "left", "clickCount": 1, "buttons": 1, "pointerType": "mouse",
	})
	time.Sleep(80 * time.Millisecond)
	_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseReleased", "x": pos.X, "y": pos.Y,
		"button": "left", "clickCount": 1, "buttons": 0, "pointerType": "mouse",
	})
	return pos.T
}

// cfCreateS3Token 在 R2 的 API Tokens 页面建一个账号级 token，
// 返回 CF API token / S3 Access Key ID / S3 Secret Access Key。
//
// 建完 S3 token 之后，还要再补一个「用量查询 token」：
// R2 面板要用它查精确存储量和 Class A/B 操作次数，
// 那个 token 必须带 Account Analytics: Read 权限，
// 而 S3 token 只有对象读写权限，两者不能互换。
func (f *CloudflareFlow) cfCreateUsageToken(ctx context.Context, b *cursorBrowser, accountID string) (string, error) {
	groups, err := cfPermissionGroups(ctx, b, accountID)
	if err != nil {
		return "", err
	}
	analyticsID, _ := cfFindPermissionGroup(groups, "Account Analytics Read")
	if analyticsID == "" {
		return "", fmt.Errorf("没找到 Account Analytics Read 权限组")
	}
	r2ID, _ := cfFindPermissionGroup(groups, "Workers R2 Storage Read")
	permIDs := []string{analyticsID}
	if r2ID != "" {
		permIDs = append(permIDs, r2ID)
	}
	tok, tokID, err := cfCreateAccountTokenWithPermID(ctx, b, accountID, "r2-usage", permIDs)
	if err != nil {
		return "", err
	}
	// 建完必须核对权限真的挂上去了。
	// CF 接受不属于该账号的权限组 id 时不会报错，
	// 但建出来的 token 只有一部分甚至没有权限，
	// 面板查用量时会返回 “Token 缺少 Account Analytics 读取权限”。
	// 这里主动读一次 token 详情确认，缺权限就把 id 报出来。
	names, pErr := cfTokenPermNames(ctx, b, accountID, tokID)
	if pErr != nil {
		// 读不到详情不阻断（有些账号 token 详情是禁读的），
		// 但要让日志里有痕迹。
		fmt.Printf("[cf] 用量 token 已建（读不到权限详情核对: %v）\n", pErr)
		return tok, nil
	}
	ok := false
	for _, n := range names {
		if cfPermCore(n) == "account analytics" {
			ok = true
			break
		}
	}
	if !ok {
		return "", fmt.Errorf("新建的 token 没有 Account Analytics Read 权限（实际权限: %v）", names)
	}
	return tok, nil
}

func (f *CloudflareFlow) cfCreateS3Token(ctx context.Context, b *cursorBrowser, accountID, bucket string) (string, string, string, error) {
	name := "auto-s3"
	if f.S3TokenName != "" {
		name = f.S3TokenName
	}
	url := fmt.Sprintf("https://%s/%s/r2/api-tokens/create?type=account", cfDashboardHost, accountID)
	var lastErr error
	// 最多试 2 次：第一次如果撞上页面还没渲染好 / 权限没选中，就重来。
	for attempt := 0; attempt < 2; attempt++ {
		// 每次重试都要换名字：CF 不允许同名 token，
		// 用同一个名字重试一定还是失败。
		tryName := fmt.Sprintf("%s-%s", name, randomAlnum(8))
		if _, err := b.sendWait(ctx, "Page.navigate", map[string]any{"url": url}); err != nil {
			return "", "", "", fmt.Errorf("打开 R2 API Tokens 页失败: %w", err)
		}
		time.Sleep(4 * time.Second)
		_ = b.cfEnsureHelper(ctx)
		// 名字必须走真实输入通道：JS 赋值改不到 React 的 state，
		// 后端会收到空名字然后报 “API token could not be created”。
		filled := false
		for w := 0; w < 30; w++ {
			v, err := b.evalJS(ctx, cfTokenFocusNameJS, true)
			if err == nil {
				if s, _ := v.(string); s != "" && s != "no-input" && s != "not-visible" {
					var pos struct {
						X float64 `json:"x"`
						Y float64 `json:"y"`
					}
					if json.Unmarshal([]byte(s), &pos) == nil {
						// 真实鼠标点一下输入框获得焦点，再真实打字。
						_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{
							"type": "mousePressed", "x": pos.X, "y": pos.Y,
							"button": "left", "clickCount": 1, "buttons": 1,
						})
						_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{
							"type": "mouseReleased", "x": pos.X, "y": pos.Y,
							"button": "left", "clickCount": 1, "buttons": 0,
						})
						time.Sleep(150 * time.Millisecond)
						// 清掉输入框里已有的内容
						_, _ = b.sendWait(ctx, "Input.dispatchKeyEvent", map[string]any{
							"type": "keyDown", "key": "a", "code": "KeyA",
							"text": "a", "windowsVirtualKeyCode": 65, "nativeVirtualKeyCode": 65,
							"modifiers": 2,
						})
						_, _ = b.sendWait(ctx, "Input.dispatchKeyEvent", map[string]any{
							"type": "keyUp", "key": "a", "code": "KeyA",
							"windowsVirtualKeyCode": 65, "nativeVirtualKeyCode": 65,
							"modifiers": 2,
						})
						time.Sleep(100 * time.Millisecond)
						if _, err := b.sendWait(ctx, "Input.insertText", map[string]any{"text": tryName}); err == nil {
							time.Sleep(300 * time.Millisecond)
							filled = true
							break
						}
					}
				}
			}
			time.Sleep(500 * time.Millisecond)
		}
		if !filled {
			lastErr = fmt.Errorf("创建 R2 token 失败: 名字输入框没准备好")
			continue
		}
		// 权限：CF 默认已经选中 Object Read & Write。
		// 之前无条件 click() 会把已选中的单选框点掉，导致权限为空。
		// 这里只在没选中时点，并且点完回读确认。
		_, _ = b.evalJS(ctx, `(function(){
  var direct = document.querySelector('input[type="radio"][value="object-write"]');
  if (!direct) { return 'none'; }
  if (!direct.checked) { direct.click(); }
  var wr = document.querySelector('input[type="radio"][value="object-write"]');
  return wr && wr.checked ? 'ok' : 'unconfirmed';
})()`, true)
		time.Sleep(500 * time.Millisecond)
		// 提交按钮也用真实鼠标点（CF 挂着 hCaptcha，JS click 不算 isTrusted）。
		if hit := cfClickRealButtonExact(ctx, b, "create account api token"); hit != "" {
			f.cfStep("已点击 “%s”", hit)
		} else {
			lastErr = fmt.Errorf("创建 R2 token 失败: 没找到提交按钮")
			continue
		}
		// 等成功页
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			time.Sleep(1 * time.Second)
			v, err := b.evalJS(ctx, cfTokenReadCredsJS, true)
			if err != nil {
				continue
			}
			s, _ := v.(string)
			var r struct {
				Token     string `json:"token"`
				AccessKey string `json:"accessKey"`
				SecretKey string `json:"secretKey"`
			}
			if json.Unmarshal([]byte(s), &r) != nil {
				continue
			}
			if r.Token != "" && r.AccessKey != "" && r.SecretKey != "" {
				return r.Token, r.AccessKey, r.SecretKey, nil
			}
		}
		// 失败原因抓出来，方便定位
		errTxt := ""
		if v, err := b.evalJS(ctx, `(function(){var t=document.body?document.body.innerText:'';var m=/API token could not be created[^\n]*/i.exec(t);return m?m[0]:''})()`, true); err == nil {
			errTxt, _ = v.(string)
		}
		lastErr = fmt.Errorf("创建 R2 token 失败: 没等到创建成功页%s", errTxt)
		time.Sleep(2 * time.Second)
	}
	return "", "", "", lastErr
}
