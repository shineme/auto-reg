# MiniMax reCAPTCHA Enterprise 协议分析（2026-11-24）

## 结论（2026-11-24 实测更新）

**纯 HTTP（无浏览器）出票可行，但出的票一定被拒（1200063）。**

实测链路（`mm_pure.py`，纯 Python + requests，零浏览器）：

```
GET  https://account.minimax.io/unified-login?login_redirect=...
     -> 拿到 Akamai cookie（_abck / bm_sz）
GET  https://www.google.com/recaptcha/enterprise.js?render=<SITEKEY>
     -> 解析出当前 release 版本（★ 不能硬编码，会随官方更新变化）
GET  https://www.google.com/recaptcha/enterprise/anchor?ar=1&k=<SITEKEY>&co=<b64(origin)>&hl=en&size=invisible&v=<release>
     -> HTML 隐藏域 recaptcha-token = BotGuard 载荷（2041~2062 字节，03AFcWeA6... 前缀）
POST https://www.google.com/recaptcha/enterprise/reload?k=<SITEKEY>
     Content-Type: application/x-protobuffer
     body = protobuf { 1: release版本, 2: BotGuard载荷, 6: "q", 8: "send_code", 14: sitekey }
     -> 200，响应 = ["rresp", "<ticket 0cAFcWeA... 2190字节>", ..., 0]
        ★ 正确 endpoint 是 /enterprise/reload，不是 /enterprise/clr
POST /v1/api/user/device/register   -> deviceIDStr
POST /v1/api/user/login/sms/send    -> 带上 ticket
     -> 1200063「人机验证未通过」
```

**为什么必然被拒**：anchor 页给出的 `recaptcha-token` 是 BotGuard 的**种子**载荷。
真实浏览器会在 anchor iframe 里跑 BotGuard，把指纹（WebGL / 屏幕 / 行为 /
硬件特征）**重新编码**进载荷 —— 实测浏览器发的 field2 是 2146 字节且与种子
**无公共前后缀**（是完全不同的编码结果，不是追加）。
种子没指纹 -> Google 端分数为 0 -> MiniMax 判 1200063。

**对照实验（决定性）**：

| ticket 来源 | 长度 | MiniMax 发码结果 |
|---|---|---|
| 纯 HTTP reload（种子载荷） | 2190 | 1200063 被拒 |
| 真实 Chrome execute() | 2468 | **成功（code=0）** |

所以「先出票再走协议」的思路本身是对的，只是**出票那一步必须是真浏览器**，
协议部分（预热、注册设备、发码、登录、绑定面板）全部可以纯协议完成。

## 关键修正
- 出票 endpoint：`/enterprise/reload`（返回 rresp 里的 ticket），
  `/enterprise/clr` 是浏览器的 BotGuard 通道，body 里 field1=sitekey、
  field2=**富化后**的载荷。
- release 版本必须每次从 `enterprise.js` 动态解析，不能硬编码
  （旧版本 `4i3aN5wAweL7i3ADI7BSX4B-` -> 新版本 `DqDoLJqJmjhqr0vRwNZ2MCHA`）。

## 已破解的协议（实测抓包）

### 1. 取票页面
GET https://www.google.com/recaptcha/enterprise.js?render=<SITEKEY>
    -> 拿到 JS release 版本 v（如 4i3aN5wAweL7i3ADI7BSX4B-）
GET https://www.google.com/recaptcha/enterprise/anchor?ar=1&k=<SITEKEY>&co=<b64(origin)>&hl=en&v=<v>
    -> anchor HTML 里的隐藏域 recaptcha-token = BotGuard 载荷（2146 字节）
    -> anchor HTML 里有 recaptcha.anchor.Main.init("<payload>")，payload 是 BotGuard 字节码

### 2. 提交载荷
POST https://www.google.com/recaptcha/enterprise/clr?k=<SITEKEY>
Content-Type: application/x-protobuffer
body = protobuf {
  1: sitekey  (string, 40 字节)
  2: BotGuard 载荷 (string, 2146 字节)
}
-> 响应 200 + 空 body（application/binary, 0 字节）
   ★ 服务端不回数据：最终 ticket 是 BotGuard 在本地生成的

### 3. 最终 ticket
grecaptcha.enterprise.execute(sitekey, {action:"send_code"})
-> 返回 "0cAFcWeA..." 开头，长度 2681-2724（浏览器）/ 2062（VM）
-> 这个 ticket 发给 MiniMax 的 /v1/api/user/login/sms/send

### 4. MiniMax 站点自身的初始化消息（关键！）
account.minimax.io/unified-login 页面会发 4 条 window.postMessage：
  1) {"type":"Init","config":{aaid,external_id,idfa,integration:"reddit",
      partner,partner_version,opt_out:0,sh:3440,sw:1440,v:"rdt_xxx",
      dpm,dpcc,dprc},"args":["init","<clientId>"]}
  2) {"sdkversion":"1.26.8"}
  3) "recaptcha-setup"
  4) {"type":"EventData","eventData":{ts,id,event:"PageVisit",uuid,
      integration:"reddit",opt_out:0,sh,sw,v,esurl,db:"tsc-0.iframe-0...",
      mthd:"POST",pm:{meta:{title,description,keywords},og:{},ld:[]}},
      "args":["track","PageVisit"]}
之后才是 port 上的加密串握手 ["BbXUl7Q","x","..."] 等。

★ jsdom VM 里这 4 条完全缺失 —— 因为 VM 只加载了 Google 的引擎，
  没加载 MiniMax 登录页自己的 JS。引擎因此拿不到站点上下文，
  不发 /clr 请求，最终 "reCAPTCHA null"。

## 为什么纯 HTTP 最小实现不行
- 只 POST protobuf（不跑 BotGuard）：/clr 返回 200 空，MiniMax 判 1200063。
- 跑 BotGuard（Recaptcha-VM 的 jsdom 方案）：能生成载荷且 Google 接受，
  但缺 MiniMax 站点初始化消息，仍拿不到最终 ticket。
- 作者结论：VM 分数上限 0.2-0.3（新鲜无痕浏览器同档），
  而 MiniMax 阈值 >= 0.5（实测真实 Chrome + 美国住宅 IP 都被判 1200063，
  只有真实 Chrome + 日本住宅 IP 才能过）。

## 可落地方案
A. 协议优先（推荐）：把 MiniMax 登录页的真实 JS 在 jsdom 里跑起来，
   补上那 4 条 Init/EventData 消息，再让 BotGuard 生成 ticket。
   完整度要求高，接近复刻站点运行时。
B. 付费打码（2captcha / capsolver）：本质是外包浏览器，最省事。
C. 保留本地 Chrome 只做取票（现状）：单账号 ~100 秒，
   其中取票 60 秒。优化方向是并发 + 复用，
   但用户明确不要常驻 Chrome。

## 协议侧指纹补全（2026-11-24 已落地）

出票必须用真实浏览器（VM/纯 HTTP 出的票没有指纹富化，0 分）。
但**协议请求也必须长得和出票的那个浏览器一模一样**，
否则服务端一比对就是"票据是浏览器的、请求是脚本发的"。

做法：取票时用 CDP 把出票浏览器的真实特征全部抓出来，协议侧整套复用。

### 抓什么（`fingerprint.go`）
| 来源 | 内容 | 用途 |
|---|---|---|
| CDP `Network.requestWillBeSent(ExtraInfo)` | 真实请求头（UA / sec-ch-ua / sec-fetch-* / accept / priority） | 协议请求逐条照抄 |
| 页面 `navigator.*` / `screen.*` | 语言、平台、屏幕、dpr、核数、内存、WebGL renderer | query 参数与头一致性 |
| 页面自己发的 `/v1/api/user/device/register` 请求 | `version_code` / `screen_width` / `device_memory` / `cpu_core_num` / `browser_name` / `uuid` … | 整套 query 参数照抄 |
| `postMessage` 钩子 | 登录页发出来的 `Init` 配置（sh/sw/dpm/dpcc/dprc） | 站点采信的屏幕参数 |
| `localStorage` | `mmx_account_*` | 核对设备标识是否同源 |

### 已修正的破绽
1. **UA 覆盖导致 Client-Hints 消失**
   Chrome 一旦 UA 被 `Emulation.setUserAgentOverride` 改写又没给
   `userAgentMetadata`，就不再发 `sec-ch-ua*`（真实 Chrome 每个请求都发）。
   → Windows 上不覆盖 UA（用真 UA + 真 Client-Hints）；
   Linux 上覆盖时补齐 metadata。
2. **时区自相矛盾**
   浏览器跑在 America/Chicago、协议侧配置是 Asia/Shanghai。
   → 浏览器时区改为跟随配置 `timezoneId`。
3. **`timezone_offset` 单位错**
   站点发的是"UTC 偏移秒数（东正西负）"，旧代码发的是分钟数，差 60 倍。
   → 修正为秒。
4. **设备参数全是硬编码**
   旧代码固定 `screen 3440x1440 / memory 8 / cores 8 / browser_name=Chrome`，
   浏览器实际是 `32 / 20 / chrome`。
   → 整套改用浏览器自己的值。
5. **uuid / device_id 不是同一个**
   浏览器页面用 uuid=X 注册设备，协议侧却用另一个 uuid 注册。
   → 复用浏览器的 uuid 去注册设备，device_id 自然对齐。
6. **协议版本不一样**
   Go 自定义 Transport 会关掉 HTTP/2，真实浏览器走 h2。
   → `ForceAttemptHTTP2: true`。
7. **出口 IP 漂移**
   取票 IP 与发码 IP 不一致必被 1200063。
   → 发码前比对，不一致就先换出口重取票据（省掉一次白白发码）。

### 实测
| 版本 | 样本 | 成功 | 失败 |
|---|---|---|---|
| 补指纹前 | 30 | 31（含 1 次重试救回） | 1（1200063） |
| 补指纹后 v1 | 15 | 16 | **0** |
| 补指纹后 v2（含真 UA/Client-Hints/时区/h2） | 15 | 见下 | 见下 |

## 关键事实
- 出口 IP 必须与取票时一致（同 sticky session）。
- action 必须是 "send_code"。
- 预热页必须是 unified-login?login_redirect=<encoded /oauth-authorize?user_code=CODE>。
- MiniMax 判 1200063 = 单次发码被拒，不代表邮箱域名被封。

## 2026-11-24 补充：1200063 的真正根因 = 出口 IP 地区（不是指纹）

### 实测对照

| 出口 | 取票 IP | MiniMax 发码 |
|---|---|---|
| zooproxy `region-Rand`（实际落到德国） | 177.52.82.240 / 187.103.198.156 / 186.85.240.138 | **1200063 全拒** |
| zooproxy `region-JP`（东京 KDDI / NTT） | 180.9.163.38 / 202.216.147.2 / 154.83.135.45 | **code=0 成功** |

切到 `region-JP` 后连续多次尝试 **0 次 1200063**，注册 + 落库 + 签到全部走通。
=> 之前「指纹不够真」的判断是错的：**指纹已经对齐**（UA / Client-Hints / 时区 / h2 /
屏幕 / 硬件 / uuid），真正被拒的是**出口 IP 的信誉与地区**。

配置：`proxyUrl` 改成
`socks5://5v8rrjwzio51283-region-JP-sid-xxx-t-15:jjxqd63c@us-eu.zooproxy.com:5000`

### 出口漂移

zooproxy 同一个 sid 也会给不同 IP（例：41.242.160.5 vs 41.242.161.5），
票据 IP 与发码 IP 不一致必被拒。代码已有「换出口重取票据」重试（3 次），
更稳的做法是取票后立刻用同一 sid 发码，把中间设备注册的耗时压到最短。

## BotGuard 到底读了哪些东西（真实浏览器实测，`recaptcha-vm/bg-trace.js`）

用 `MINIMAX_BG_TRACE_JS` 在页面脚本执行前挂钩 getter，实测 86 个属性：

| 类别 | 关键项 |
|---|---|
| navigator (456 次) | userAgent / webdriver=false / hardwareConcurrency=20 / deviceMemory=32 / maxTouchPoints=0 / platform=Win32 / vendor=Google Inc. / productSub=20030107 / appCodeName=Mozilla / javaEnabled / doNotTrack=null / cookieEnabled / onLine / language=zh-CN / languages=[zh-CN,zh] / **plugins.length=5** / **mimeTypes.length=2** / userAgentData / permissions / connection(effectiveType=3g,rtt=450,downlink=1.4) / storage / credentials / mediaDevices / serviceWorker / bluetooth / scheduling / sendBeacon |
| screen (72) | 3440x1440 / availHeight=1440 / colorDepth=24 |
| window (1499) | innerWidth=1920 / innerHeight=1080 / outerWidth=1920 / outerHeight=1080 / dpr=1 / scrollX/Y / crossOriginIsolated=false / origin / performance(418) / localStorage(112) / sessionStorage(108) / history(70) / crypto(48) |
| **canvas 字体指纹** | 依次设 10 个字体后 `measureText('mmmmmmmmmllllliii')`：`72px serif` 等 9 个字体 → w=823.1038208007812, ascent=58；`72px "Lucida Console", serif` → w=737.5078125, ascent=56 |
| WebGL | `WEBGL_debug_renderer_info` → 37445=`Google Inc. (Intel)`、37446=`ANGLE (Intel, Intel(R) Arc(TM) A770 Graphics ... D3D11)`、扩展数=35 |
| AudioContext | OfflineAudioContext 44100 点波形 → 自算 hash = **-1321315212** |
| dom / env / perf | createElement('iframe')x2、createElement('canvas')x4、Error.prepareStackTrace=undefined、performance.now() 1000+ 次（时序检测） |

=> 打分主要看：**canvas 字体宽度 + WebGL renderer + AudioContext 哈希 + 屏幕/硬件参数 + 时序**。

## 纯协议（jsdom VM）出票实验：结论是不通

`recaptcha-vm/live-v3-ent.mjs`（本次修好的版本）：

已修好的环境问题：

1. **anchor iframe realm 之前完全没打补丁** —— 引擎自建的 iframe 是全新 realm，
   `TextEncoder is not defined` 让引擎直接死掉，只能产出 2062B 种子。
   现在 `prepRealm()` 会给 anchor realm 补齐 TextEncoder / MessageChannel / 指纹 / Worker / fetch。
2. **canvas 拿不到上下文** —— jsdom 与 js-env-patcher 各有一套 HTMLCanvasElement 原型，
   只 patch prototype 会漏。改成直接拦截 `document.createElement('canvas')`，
   给元素挂 own-property `getContext` / `toDataURL`。
   修完后 measureText = **823.1038208007812/58**，与真实 Chrome 完全一致。
3. **worker realm 指纹与页面不一致** —— worker 里是 12 核 / 16GB / en-US，
   页面是 20 核 / 32GB / zh-CN，BotGuard 一比对就是伪造环境。
   现在 worker 的 navigator（含 plugins 5 / mimeTypes 2 / userAgentData / connection）
   与页面完全对齐。

但端到端仍然是 **1200063**（ticket 长度 2446，真实 Chrome 是 2468~2532）。
原因：BotGuard 的 worker 侧还有一个 jsdom 无法复现的信号（真实浏览器的执行时序 /
渲染痕迹），正好对应 Recaptcha-VM README 的结论：
**VM 分数上限 0.2~0.3（等于新鲜无痕浏览器档），MiniMax 阈值 >= 0.5**。

=> **出票这一步目前只能真浏览器**；其余（预热 / 注册设备 / 发码 / 登录 / 授权 / 落库 / 签到）
已全部纯协议。想再快只能从「复用 Chrome 会话 + 并发」下手，而不是继续补 jsdom 环境。
