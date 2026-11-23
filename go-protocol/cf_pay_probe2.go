package main

import (
	"context"
	"strings"
)

// cfPayRegionHTML 把支付区域的 DOM 抓出来（含 Stripe iframe 可读性判断），
// 用来搞清楚「卡号框到底在哪个文档里」。
func cfPayRegionHTML(ctx context.Context, b *cursorBrowser) string {
	v, err := b.evalJS(ctx, `(function(){
  var anchor = null;
  var all = document.querySelectorAll('div,section,form,label,span,p');
  for (var i=0;i<all.length;i++){
    var t = (all[i].textContent||'');
    if (t.length < 400 && /card number|card information|security code/i.test(t)) { anchor = all[i]; break; }
  }
  var region = '';
  if (anchor) {
    var node = anchor;
    for (var up=0; up<6; up++) {
      if (node.parentElement) { node = node.parentElement; }
      if (node && (node.outerHTML||'').length > 1500) { break; }
    }
    region = (node && node.outerHTML) ? node.outerHTML : '';
  }
  var frames = Array.prototype.slice.call(document.querySelectorAll('iframe')).map(function(f, idx){
    var r = f.getBoundingClientRect();
    var o = { idx: idx, src: (f.src||'').slice(0,120), title: (f.title||''), name: (f.name||''),
              w: Math.round(r.width), h: Math.round(r.height), x: Math.round(r.x), y: Math.round(r.y),
              readable: false, inputs: [] };
    try {
      var doc = f.contentDocument;
      if (doc) {
        o.readable = true;
        var ins = doc.querySelectorAll('input');
        for (var k=0;k<ins.length;k++){
          o.inputs.push({ name: ins[k].name||'', type: ins[k].type||'', id: ins[k].id||'',
                          ph: ins[k].placeholder||'', aria: ins[k].getAttribute('aria-label')||'',
                          len: (ins[k].value||'').length });
        }
      }
    } catch(e) { o.err = String(e); }
    return o;
  });
  var choices = Array.prototype.slice.call(document.querySelectorAll('button,label,div,span,a'))
    .map(function(e){
      var t = (e.innerText||e.textContent||'').trim();
      if (!t || t.length > 40) { return null; }
      if (!/^(card|credit|debit|paypal|apple pay|google pay|add a new card|new card|payment)/i.test(t)) { return null; }
      var r = e.getBoundingClientRect();
      if (r.width <= 0 || r.height <= 0) { return null; }
      return { tag: e.tagName, text: t, x: Math.round(r.x), y: Math.round(r.y),
               w: Math.round(r.width), h: Math.round(r.height),
               cls: String(e.className||'').slice(0,60) };
    }).filter(Boolean).slice(0, 20);
  return JSON.stringify({ region: region.slice(0, 9000), frames: frames, choices: choices });
})()`, false)
	if err != nil {
		return "(抓支付区域失败: " + err.Error() + ")"
	}
	s, _ := v.(string)
	return strings.TrimSpace(s)
}
