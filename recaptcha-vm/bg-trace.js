// BotGuard API 访问追踪器：注入到页面 + 所有 iframe，
// 记录引擎读取了哪些属性、拿到什么值。
(function () {
  if (window.__bgTrace) return;
  window.__bgTrace = [];
  var T = window.__bgTrace;
  function rec(api, prop, val) {
    if (T.length > 4000) return;
    var v;
    try {
      if (typeof val === 'string') v = val.length > 90 ? val.slice(0, 90) + '..' : val;
      else if (val === null) v = 'null';
      else if (val === undefined) v = 'undefined';
      else if (typeof val === 'object') {
        if (val.constructor && val.constructor.name && val.constructor.name !== 'Object') v = '[obj ' + val.constructor.name + ']';
        else if (Array.isArray(val)) v = '[array ' + val.length + ']';
        else v = '[object]';
      } else v = String(val);
    } catch (e) { v = '<?>'; }
    T.push(api + '.' + prop + ' = ' + v);
  }
  function hookProto(obj, api, names) {
    if (!obj) return;
    names.forEach(function (n) {
      var d;
      try { d = Object.getOwnPropertyDescriptor(obj, n); } catch (e) { return; }
      if (!d) return;
      if (d.get) {
        try {
          Object.defineProperty(obj, n, {
            configurable: true, enumerable: d.enumerable,
            get: function () { var v = d.get.call(this); rec(api, n, v); return v; },
            set: d.set
          });
        } catch (e) {}
      } else if ('value' in d) {
        try {
          Object.defineProperty(obj, n, {
            configurable: true, enumerable: d.enumerable, writable: true,
            value: (function (orig) {
              return function () { rec(api, n, orig); return orig; };
            })(d.value)
          });
        } catch (e) {}
      }
    });
  }
  var NAV = ['userAgent','appVersion','platform','vendor','productSub','product',
    'vendorSub','webdriver','hardwareConcurrency','deviceMemory','maxTouchPoints',
    'languages','language','onLine','cookieEnabled','doNotTrack','globalPrivacyControl',
    'pdfViewerEnabled','plugins','mimeTypes','oscpu','tainted','userAgentData',
    'javaEnabled','appName','appCodeName'];
  hookProto(Navigator.prototype, 'navigator', NAV);
  hookProto(Navigator.prototype, 'navigator', ['permissions','credentials','storage','mediaDevices','connection','serviceWorker','sendBeacon','geolocation','clipboard','bluetooth','usb','wakeLock','xr','scheduling','trustedTypes','locks','documentPictureInPicture']);

  var SCR = ['width','height','availWidth','availHeight','colorDepth','pixelDepth',
    'availLeft','availTop','availHeight','orientation','deviceXDPI','logicalXDPI','isExtended'];
  hookProto(Screen.prototype, 'screen', SCR);
  hookProto(window, 'window', ['innerWidth','innerHeight','outerWidth','outerHeight','screenX','screenY','screenLeft','screenTop','devicePixelRatio','scrollX','scrollY','pageXOffset','pageYOffset']);
  hookProto(window, 'window', ['navigator','screen','location','document','chrome','history','performance','crypto','localStorage','sessionStorage','indexedDB','caches','openDatabase','speechSynthesis','matchMedia','getSelection','visualViewport','isSecureContext','crossOriginIsolated','origin','name','customElements','trustedTypes','CSS','Intl','performance']);

  // Intl 时区/区域
  try {
    var OD = Intl.DateTimeFormat.prototype.resolvedOptions;
    Intl.DateTimeFormat.prototype.resolvedOptions = function () {
      var v = OD.apply(this, arguments);
      rec('Intl.resolvedOptions', 'value', 'tz=' + v.timeZone + ' locale=' + v.locale + ' cal=' + v.calendar + ' ns=' + v.numberingSystem + ' hour=' + v.hourCycle);
      return v;
    };
  } catch (e) {}

  // Canvas 2D 指纹
  try {
    var TDU = HTMLCanvasElement.prototype.toDataURL;
    HTMLCanvasElement.prototype.toDataURL = function () {
      var v = TDU.apply(this, arguments);
      rec('canvas', 'toDataURL', 'len=' + v.length + ' head=' + v.slice(0, 48));
      return v;
    };
  } catch (e) {}
  try {
    var GID = CanvasRenderingContext2D.prototype.getImageData;
    CanvasRenderingContext2D.prototype.getImageData = function (a, b, c, d) {
      var r = GID.apply(this, arguments);
      rec('canvas', 'getImageData', 'size=' + c + 'x' + d + ' hash=' + (function (x) {
        var h = 0; for (var i = 0; i < x.length; i++) { h = (h * 31 + x[i]) | 0; } return h;
      })(r.data));
      return r;
    };
  } catch (e) {}
  try {
    var ME = CanvasRenderingContext2D.prototype.measureText;
    CanvasRenderingContext2D.prototype.measureText = function (t) {
      var r = ME.apply(this, arguments);
      rec('canvas', 'measureText', JSON.stringify(String(t)) + ' w=' + r.width +
        ' font=' + (this.font || '') + ' actual=' + (r.actualBoundingBoxAscent || 0) + '/' + (r.actualBoundingBoxDescent || 0));
      return r;
    };
  } catch (e) {}
  // canvas 上下文属性（font / textBaseline 等）
  try {
    ['font', 'textBaseline', 'textAlign', 'globalCompositeOperation', 'filter', 'lineWidth', 'shadowBlur', 'shadowColor', 'globalAlpha']
      .forEach(function (p) {
        var d = Object.getOwnPropertyDescriptor(CanvasRenderingContext2D.prototype, p);
        if (!d || !d.get) return;
        try {
          Object.defineProperty(CanvasRenderingContext2D.prototype, p, {
            configurable: true, enumerable: d.enumerable,
            get: function () { var v = d.get.call(this); rec('canvas', p, v); return v; },
            set: d.set
          });
        } catch (e) {}
      });
  } catch (e) {}
  // fillText / strokeText 探针
  try {
    var FT2 = CanvasRenderingContext2D.prototype.fillText;
    CanvasRenderingContext2D.prototype.fillText = function (t, x, y) {
      rec('canvas', 'fillText', JSON.stringify(String(t).slice(0, 60)));
      return FT2.apply(this, arguments);
    };
  } catch (e) {}

  // WebGL
  try {
    var GP = WebGLRenderingContext.prototype.getParameter;
    WebGLRenderingContext.prototype.getParameter = function (p) {
      var v = GP.apply(this, arguments);
      rec('webgl', 'getParameter', 'p=' + p + ' = ' + (typeof v === 'string' ? v.slice(0, 70) : String(v)));
      return v;
    };
  } catch (e) {}
  try {
    var GE = WebGLRenderingContext.prototype.getExtension;
    WebGLRenderingContext.prototype.getExtension = function (n) {
      rec('webgl', 'getExtension', n);
      return GE.apply(this, arguments);
    };
  } catch (e) {}
  try {
    var GSE = WebGLRenderingContext.prototype.getSupportedExtensions;
    WebGLRenderingContext.prototype.getSupportedExtensions = function () {
      var v = GSE.apply(this, arguments);
      rec('webgl', 'getSupportedExtensions', 'n=' + v.length);
      return v;
    };
  } catch (e) {}

  // AudioContext 指纹
  try {
    var OC = (window.OfflineAudioContext || window.webkitOfflineAudioContext).prototype;
    var _octor = OC.createOscillator;
    OC.createOscillator = function () {
      var o = _octor.apply(this, arguments);
      try {
        var _setV = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(o), 'frequency');
        if (_setV && _setV.set) {
          var _fv = _setV.set;
          Object.defineProperty(o.frequency, 'set', {
            configurable: true,
            set: function (v) { rec('audio', 'osc.frequency', v); return _fv.call(this, v); }
          });
        }
        var _typeD = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(o), 'type');
        if (_typeD && _typeD.set) {
          var _tv = _typeD.set;
          Object.defineProperty(o, 'type', {
            configurable: true,
            set: function (v) { rec('audio', 'osc.type', v); return _tv.call(this, v); }
          });
        }
      } catch (e) {}
      return o;
    };
    var OR = OC.startRendering;
    OC.startRendering = function () {
      var self = this;
      return OR.apply(this, arguments).then(function (buf) {
        var ch = buf.getChannelData(0); var h = 0;
        for (var i = 0; i < ch.length; i++) h = (h * 31 + (ch[i] * 1000 | 0)) | 0;
        rec('audio', 'render', 'len=' + ch.length + ' hash=' + h +
          ' rate=' + buf.sampleRate);
        // 波形太长，走独立的全局数组，不受 rec() 的长度截断影响。
        try {
          window.__bgAudio = window.__bgAudio || [];
          window.__bgAudio.push({
            hash: h, length: ch.length, sampleRate: buf.sampleRate,
            wave: Array.prototype.slice.call(ch, 0, 2000)
          });
        } catch (e) {}
        try {
          // 完整波形另存，文件名按 hash 区分。
          window.__bgAudioFull = window.__bgAudioFull || {};
          window.__bgAudioFull[h] = {
            hash: h, length: ch.length, sampleRate: buf.sampleRate,
            wave: Array.prototype.slice.call(ch)
          };
        } catch (e) {}
        return buf;
      });
    };
  } catch (e) {}

  // Error stack 形态（BotGuard 常用它判执行环境）
  try {
    var OE = Error.prepareStackTrace;
    rec('env', 'Error.prepareStackTrace', typeof OE);
  } catch (e) {}

  // 计时
  try {
    var PN = performance.now.bind(performance);
    var n = 0;
    performance.now = function () { n++; if (n <= 3 || n % 50 === 0) rec('perf', 'now#' + n, ''); return PN(); };
  } catch (e) {}

  // iframe / worker 创建
  try {
    var WC = window.Worker;
    window.Worker = function (u) { rec('env', 'new Worker', String(u).slice(0, 90)); return new WC(u); };
    window.Worker.prototype = WC.prototype;
  } catch (e) {}
  try {
    var CE = Document.prototype.createElement;
    Document.prototype.createElement = function (t) {
      if (t === 'iframe' || t === 'canvas') rec('dom', 'createElement', t);
      return CE.apply(this, arguments);
    };
  } catch (e) {}
})();
