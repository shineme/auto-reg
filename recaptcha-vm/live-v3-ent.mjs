// v3 token minter: single jsdom realm. node live-v3-single.mjs
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
const __dirname = path.dirname(fileURLToPath(import.meta.url));
import vm from 'node:vm';
import { JSDOM, VirtualConsole } from 'jsdom';

const DIR = process.env.V3_DIR || 'live/v3';
const ACTION = process.env.V3_ACTION || 'submit';
const meta = JSON.parse(fs.readFileSync(`${DIR}/meta.json`, 'utf8'));
const IS_ENT = (meta.family || 'api2') === 'enterprise';
const SITEKEY = meta.sitekey, ORIGIN = meta.origin, VER = meta.version, ANCHOR_URL = meta.anchorUrl;
const FP = JSON.parse(fs.readFileSync('dump/real-fp.json', 'utf8'));
// 字体指纹表：从真实 Chrome 的 canvas 采集结果提取。
let FONT_FP = {};
try { FONT_FP = JSON.parse(fs.readFileSync('dump/font-fp.json', 'utf8')); } catch (e) {}
// 浏览器全局补全：jsdom 不带 canvas 包，
// CanvasRenderingContext2D / WebGLRenderingContext / ImageData / Path2D /
// OffscreenCanvas / AudioContext / OfflineAudioContext / matchMedia 等
// 在 VM 里全是 undefined，BotGuard 一看就知道这不是真浏览器。
let AUDIO_FP = null;
let GLOBALS_SHIM = '';
try { GLOBALS_SHIM = fs.readFileSync('globals-shim.js', 'utf8'); } catch (e) {}
// UA / 请求头必须和「页面内看到的 navigator.userAgent」完全一致。
// 之前这里写死 Chrome/148 + en-US，而 navigator.userAgent 是真实浏览器的
// Chrome/157 + zh-CN —— Google 一比对就是「脚本伪造的浏览器」，直接 0 分。
const UA = FP.userAgent;
const FULL_VER = FP.fullVersion || '157.0.8103.51';
const BRAND_LIST = (FP.uaData && FP.uaData.brands) || [
  { brand: 'Chromium', version: '157' },
  { brand: 'Google Chrome', version: '157' },
  { brand: 'Not/A)Brand', version: '99' },
];
const secChUA = BRAND_LIST.map((b) => `"${b.brand}";v="${b.version}"`).join(', ');
const secChUAFull = BRAND_LIST.map((b) => `"${b.brand}";v="${b.version}.0.0.0"`).join(', ');
const CHROME_HEADERS = {
  'sec-ch-ua': secChUA,
  'sec-ch-ua-mobile': '?0', 'sec-ch-ua-platform': '"Windows"', 'sec-ch-ua-arch': '"x86"',
  'sec-ch-ua-bitness': '"64"', 'sec-ch-ua-full-version': `"${FULL_VER}"`,
  'sec-ch-ua-full-version-list': secChUAFull,
  'sec-ch-ua-model': '""', 'sec-ch-ua-platform-version': '"19.0.0"', 'sec-ch-ua-wow64': '?0',
  'accept-language': FP.acceptLanguage || 'zh-CN,zh;q=0.9',
  'x-client-data': 'COqGywE=', 'x-browser-channel': 'stable', 'x-browser-year': '2026',
};
const rawEngine = fs.readFileSync(`${DIR}/recap-live.js`, 'utf8').trim();
// AudioContext 指纹：真实 Chrome 的 OfflineAudioContext 渲染波形（44100 点）。
// BotGuard 用它算哈希；真实值 hash=${''}（见 dump/audio-meta.json）。
// jsdom 没有 WebAudio，这里用采到的真实波形回放，保证哈希一致。
try {
  const meta = JSON.parse(fs.readFileSync('dump/audio-meta.json', 'utf8'));
  const buf = fs.readFileSync('dump/audio-wave.bin');
  const f32 = new Float32Array(buf.buffer, buf.byteOffset, Math.floor(buf.byteLength / 4));
  AUDIO_FP = { hash: meta.hash, length: meta.length, sampleRate: meta.sampleRate, wave: Array.from(f32) };
} catch (e) {}
const webworkerSrc = fs.readFileSync(`${DIR}/webworker.js`, 'utf8');
let anchorHtml = fs.readFileSync(`${DIR}/anchor.html`, 'utf8')
  .replace(/<script[^>]*src="https:\/\/www\.gstatic\.com\/recaptcha\/releases\/[^"]*recaptcha__[a-z]+\.js"[^>]*>\s*<\/script>/, '<!--eng-->')
  .replace(/recaptcha\.anchor\.Main\.init/g, 'window.__capturedInit');

const FIDELITY_SHIM = `(function(){try{
var def=function(o,k,v){try{Object.defineProperty(o,k,{value:v,configurable:true})}catch(e){}};
var FULLVER=${JSON.stringify(FULL_VER)};
var FULLVL=${JSON.stringify(BRAND_LIST.map((b) => ({ brand: b.brand, version: b.version === '99' ? '99.0.0.0' : FULL_VER })))};
// 字体指纹：BotGuard 会依次把 10 个字体设进 canvas.font，
// 再 measureText('mmmmmmmmmllllliii') 比宽度 + actualBoundingBoxAscent。
// 真实 Chrome 的值来自 dump/font-fp.json（见 artifacts/bg-trace-2.json）。
// VM 原来一律返回 width:0，那是「一眼假」的信号。
var FONTFP=${JSON.stringify(FONT_FP)};
var _fontKey=function(f){return String(f||'');};
var _measure=function(txt){
  var s=String(txt==null?'':txt);
  var k=_fontKey((this&&(this._font||this.font))||'');
  var hit=null;
  for(var kk in FONTFP){ if(FONTFP.hasOwnProperty(kk)&&kk===k){hit=FONTFP[kk];break;} }
  if(!hit){ for(var kk2 in FONTFP){ if(FONTFP.hasOwnProperty(kk2)&&kk2.replace(/^\d+px\s+/,'')===k.replace(/^\d+px\s+/,'')){hit=FONTFP[kk2];break;} } }
  var w=hit?hit.width:0, asc=hit?hit.asc:0;
  // 同一字体下不同字符串的宽度按字符宽度比例估算，
  // 保证 BotGuard 换字符串时不会拿到恒定值。
  if(!hit){
    var per=s.length?(w|| (823.1038208007812/17)):0;
    w=per*s.length; asc=58;
  } else if(s.length!==17){
    w=w*s.length/17; asc=asc;
  }
  return {width:w,actualBoundingBoxLeft:0,actualBoundingBoxRight:w,actualBoundingBoxAscent:asc,actualBoundingBoxDescent:0,
    fontBoundingBoxAscent:asc,fontBoundingBoxDescent:0,fontBoundingBoxLeft:0,fontBoundingBoxRight:w,
    emHeightAscent:asc,emHeightDescent:0,alphabeticBaseline:0,hangingBaseline:0,ideographicBaseline:0};
};
var fc={fillRect:_=>0,clearRect:_=>0,drawImage:_=>0,fillText:_=>0,strokeText:_=>0,beginPath:_=>0,closePath:_=>0,arc:_=>0,moveTo:_=>0,lineTo:_=>0,rect:_=>0,fill:_=>0,stroke:_=>0,save:_=>0,restore:_=>0,translate:_=>0,rotate:_=>0,scale:_=>0,setTransform:_=>0,measureText:_measure,getImageData:(a,b,c,d)=>({data:new Uint8ClampedArray(4*(c||1)*(d||1)),width:c||1,height:d||1}),putImageData:_=>0,createLinearGradient:_=>({addColorStop:_=>0}),createRadialGradient:_=>({addColorStop:_=>0}),isPointInPath:_=>false};
var WP={37445:${JSON.stringify(FP.webgl.unmaskedVendor)},37446:${JSON.stringify(FP.webgl.unmaskedRenderer)},7936:${JSON.stringify(FP.webgl.vendor)},7937:${JSON.stringify(FP.webgl.renderer)},7938:${JSON.stringify(FP.webgl.version)},35724:${JSON.stringify(FP.webgl.shading)},3379:16384,34024:16384,34076:16384,34921:16,36347:4096,36349:1024,35660:32,35661:80,34930:32,34047:16,34852:8,3413:8,3414:8,3415:0,3412:8,3411:8,3410:8};
var glExts=['ANGLE_instanced_arrays','EXT_blend_minmax','EXT_clip_control','EXT_color_buffer_half_float','EXT_depth_clamp','EXT_disjoint_timer_query','EXT_float_blend','EXT_frag_depth','EXT_polygon_offset_clamp','EXT_shader_texture_lod','EXT_texture_compression_bptc','EXT_texture_compression_rgtc','EXT_texture_filter_anisotropic','EXT_texture_mirror_clamp_to_edge','EXT_sRGB','KHR_parallel_shader_compile','OES_element_index_uint','OES_fbo_render_mipmap','OES_standard_derivatives','OES_texture_float','OES_texture_float_linear','OES_texture_half_float','OES_texture_half_float_linear','OES_vertex_array_object','WEBGL_blend_func_extended','WEBGL_color_buffer_float','WEBGL_compressed_texture_s3tc','WEBGL_compressed_texture_s3tc_srgb','WEBGL_debug_renderer_info','WEBGL_debug_shaders','WEBGL_depth_texture','WEBGL_draw_buffers','WEBGL_lose_context','WEBGL_multi_draw','WEBGL_polygon_mode'].slice(0,${FP.webgl.exts});
var gl={VENDOR:7936,RENDERER:7937,VERSION:7938,SHADING_LANGUAGE_VERSION:35724,getParameter:function(p){return (p in WP)?WP[p]:null},getExtension:function(n){if(n==='WEBGL_debug_renderer_info')return{UNMASKED_VENDOR_WEBGL:37445,UNMASKED_RENDERER_WEBGL:37446};if(/lose_context/i.test(n))return{loseContext:_=>0,restoreContext:_=>0};return null},getSupportedExtensions:function(){return glExts.slice()},getContextAttributes:function(){return{alpha:true,antialias:true,depth:true,desynchronized:false,failIfMajorPerformanceCaveat:false,powerPreference:'default',premultipliedAlpha:true,preserveDrawingBuffer:false,stencil:false,xrCompatible:false}},getShaderPrecisionFormat:function(){return{rangeMin:127,rangeMax:127,precision:23}},getError:function(){return 0},isContextLost:function(){return false},createBuffer:_=>({}),bindBuffer:_=>0,bufferData:_=>0,createShader:_=>({}),shaderSource:_=>0,compileShader:_=>0,createProgram:_=>({}),attachShader:_=>0,linkProgram:_=>0,useProgram:_=>0,getProgramParameter:_=>true,getShaderParameter:_=>true,getProgramInfoLog:_=>'',getShaderInfoLog:_=>'',getAttribLocation:_=>0,getUniformLocation:_=>({}),enableVertexAttribArray:_=>0,vertexAttribPointer:_=>0,drawArrays:_=>0,drawElements:_=>0,readPixels:_=>0,viewport:_=>0,clearColor:_=>0,clearDepth:_=>0,clear:_=>0,enable:_=>0,disable:_=>0,depthFunc:_=>0,activeTexture:_=>0,createTexture:_=>({}),bindTexture:_=>0,texParameteri:_=>0,texImage2D:_=>0,pixelStorei:_=>0,generateMipmap:_=>0,uniform1f:_=>0,uniform2f:_=>0,uniform1i:_=>0,uniformMatrix4fv:_=>0,createFramebuffer:_=>({}),bindFramebuffer:_=>0,framebufferTexture2D:_=>0,checkFramebufferStatus:_=>36053,deleteBuffer:_=>0,deleteShader:_=>0,deleteProgram:_=>0,deleteTexture:_=>0,deleteFramebuffer:_=>0,finish:_=>0,flush:_=>0,blendFunc:_=>0,frontFace:_=>0,cullFace:_=>0,lineWidth:_=>0,hint:_=>0,scissor:_=>0,colorMask:_=>0,depthMask:_=>0,vertexAttrib1f:_=>0};
if(typeof HTMLCanvasElement!=='undefined'){var _oGC=HTMLCanvasElement.prototype.getContext;var _oTDU=HTMLCanvasElement.prototype.toDataURL;var REALC=${process.env.V3_REALCANVAS ? 'true' : 'false'};var _mk2d=function(cv){var ctx=Object.create(fc);ctx.canvas=cv;ctx._font='10px sans-serif';try{Object.defineProperty(ctx,'font',{configurable:true,enumerable:true,get:function(){return ctx._font;},set:function(v){ctx._font=String(v);}});}catch(e){ctx.font='10px sans-serif';}return ctx;};HTMLCanvasElement.prototype.getContext=function(t,o){if((t&&String(t).indexOf('webgl')>=0)||t==='experimental-webgl'){gl.canvas=this;return gl}if(REALC){try{var rc=_oGC.call(this,t,o);if(rc)return rc;}catch(e){}}return _mk2d(this);};HTMLCanvasElement.prototype.toDataURL=function(){if(REALC){try{return _oTDU.apply(this,arguments);}catch(e){}}return 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=='}}
// ---- 兜底：直接拦截 document.createElement('canvas') ----
// jsdom 与 js-env-patcher 各自维护 HTMLCanvasElement 原型，
// 只 patch prototype 会漏（实测 createElement 出来的对象原型对不上），
// 这里给 canvas 元素挂 own-property getContext/toDataURL，100% 命中。
try{
  var _installCanvas=function(el){
    try{
      Object.defineProperty(el,'getContext',{configurable:true,writable:true,value:function(t,o){
        if((t&&String(t).indexOf('webgl')>=0)||t==='experimental-webgl'){try{gl.canvas=el;}catch(e){};return gl;}
        if(typeof REALC!=='undefined'&&REALC){try{var rc=_oGC.call(el,t,o);if(rc)return rc;}catch(e){}}
        return _mk2d(el);
      }});
      Object.defineProperty(el,'toDataURL',{configurable:true,writable:true,value:function(){return 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=='}});
    }catch(e){}
  };
  var _ce=document.createElement.bind(document);
  document.createElement=function(tag,opts){var el=_ce(tag,opts);try{if(String(tag).toLowerCase()==='canvas')_installCanvas(el);}catch(e){};return el;};
  try{
    var _cens=document.createElementNS&&document.createElementNS.bind(document);
    if(_cens){document.createElementNS=function(ns,tag,opts){var el=_cens(ns,tag,opts);try{if(String(tag).toLowerCase()==='canvas')_installCanvas(el);}catch(e){};return el;};}
  }catch(e){}
}catch(e){}
// canvas.font 必须可读可写：BotGuard 先设 font 再 measureText。
if(typeof CanvasRenderingContext2D!=='undefined'){
  try{
    var _curFont='10px sans-serif';
    Object.defineProperty(CanvasRenderingContext2D.prototype,'font',{
      configurable:true, enumerable:true,
      get:function(){return _curFont;},
      set:function(v){_curFont=String(v);}
    });
  }catch(e){}
}
def(navigator,'userAgent',${JSON.stringify(FP.userAgent)});
def(navigator,'appVersion',${JSON.stringify(FP.userAgent.replace('Mozilla/', ''))});
def(navigator,'platform',${JSON.stringify(FP.platform)});
def(navigator,'vendor',${JSON.stringify(FP.vendor)});
def(navigator,'vendorSub','');
def(navigator,'productSub',${JSON.stringify(FP.productSub)});
def(navigator,'webdriver',false);
def(navigator,'hardwareConcurrency',${FP.hardwareConcurrency});
def(navigator,'deviceMemory',${FP.deviceMemory});
def(navigator,'maxTouchPoints',${FP.maxTouchPoints});
def(navigator,'language',${JSON.stringify(FP.language)});
def(navigator,'languages',${JSON.stringify(FP.languages)});
var BRANDS=${JSON.stringify(FP.uaData.brands)};
def(navigator,'userAgentData',{brands:BRANDS,mobile:false,platform:'Windows',getHighEntropyValues:function(h){return Promise.resolve({architecture:'x86',bitness:'64',brands:BRANDS,fullVersionList:FULLVL,mobile:false,model:'',platform:'Windows',platformVersion:'19.0.0',uaFullVersion:FULLVER,wow64:false})},toJSON:function(){return{brands:BRANDS,mobile:false,platform:'Windows'}}});
try{def(navigator,'connection',{effectiveType:${JSON.stringify(FP.connection.effectiveType)},rtt:${FP.connection.rtt},downlink:${FP.connection.downlink},saveData:false,onchange:null,addEventListener:_=>0,removeEventListener:_=>0})}catch(e){}
try{def(screen,'width',${FP.screen.w});def(screen,'height',${FP.screen.h});def(screen,'availWidth',${FP.screen.aw});def(screen,'availHeight',${FP.screen.ah});def(screen,'colorDepth',${FP.screen.cd});def(screen,'pixelDepth',${FP.screen.pd})}catch(e){}
try{def(window,'devicePixelRatio',${FP.screen.dpr});def(window,'innerWidth',${FP.screen.iw});def(window,'innerHeight',${FP.screen.ih});def(window,'outerWidth',${FP.screen.ow});def(window,'outerHeight',${FP.screen.oh});def(window,'screenX',0);def(window,'screenY',0);def(window,'pageXOffset',0);def(window,'pageYOffset',0)}catch(e){}
// ---- 真实浏览器采集到、但 VM 原来缺/错的项（见 artifacts/bg-trace-2.json）----
// navigator.javaEnabled / appCodeName / doNotTrack / cookieEnabled / onLine
try{def(navigator,'product','Gecko');def(navigator,'pdfViewerEnabled',true);def(navigator,'vendorSub','');def(navigator,'tainted',false)}catch(e){}
try{
  var PLUGN=['PDF Viewer','Chrome PDF Viewer','Chromium PDF Viewer','Microsoft Edge PDF Viewer','WebKit built-in PDF'];
  var _mkPluginArray=function(){
    var arr=PLUGN.map(function(nm){
      var p={name:nm,filename:'internal-pdf-viewer',description:'Portable Document Format',length:1,
        item:function(i){return i===0?p:null;},namedItem:function(k){return k===nm?p:null;}};
      return p;
    });
    arr.item=function(i){return arr[i]||null;};
    arr.namedItem=function(k){for(var i=0;i<arr.length;i++)if(arr[i].name===k)return arr[i];return null;};
    arr.refresh=function(){};
    return arr;
  };
  def(navigator,'plugins',_mkPluginArray());
  var _mt=[{type:'application/pdf',suffixes:'pdf',description:'Portable Document Format'},
          {type:'text/pdf',suffixes:'pdf',description:'Portable Document Format'}];
  _mt.item=function(i){return _mt[i]||null;};
  _mt.namedItem=function(k){for(var i=0;i<_mt.length;i++)if(_mt[i].type===k)return _mt[i];return null;};
  def(navigator,'mimeTypes',_mt);
}catch(e){}

try{def(navigator,'javaEnabled',function javaEnabled(){return false;});def(navigator,'appCodeName','Mozilla');def(navigator,'appName','Netscape');def(navigator,'doNotTrack',null);def(navigator,'cookieEnabled',true);def(navigator,'onLine',true)}catch(e){}
try{def(window,'crossOriginIsolated',false);def(window,'origin','${ORIGIN}');def(window,'name','')}catch(e){}
try{def(screen,'availLeft',0);def(screen,'availTop',0)}catch(e){}
window.chrome={app:{isInstalled:false,InstallState:{DISABLED:'disabled',INSTALLED:'installed',NOT_INSTALLED:'not_installed'},RunningState:{CANNOT_RUN:'cannot_run',READY_TO_RUN:'ready_to_run',RUNNING:'running'},getDetails:function(){return null},getIsInstalled:function(){return false}},runtime:{},loadTimes:function(){return{}},csi:function(){return{}}};
try{def(performance,'memory',{jsHeapSizeLimit:${FP.perfMem.jsHeapSizeLimit},totalJSHeapSize:${FP.perfMem.totalJSHeapSize},usedJSHeapSize:${FP.perfMem.usedJSHeapSize}})}catch(e){}
}catch(e){window.__shimErr=String(e)}})();`;

const MINIMAL_SHIM = `(function(){try{
var def=function(o,k,v){try{Object.defineProperty(o,k,{value:v,configurable:true})}catch(e){}};
var fc={fillRect:_=>0,clearRect:_=>0,drawImage:_=>0,fillText:_=>0,beginPath:_=>0,arc:_=>0,fill:_=>0,measureText:_=>({width:0}),getImageData:(a,b,c,d)=>({data:new Uint8ClampedArray(4*(c||1)*(d||1)),width:c||1,height:d||1})};
if(typeof HTMLCanvasElement!=='undefined'){HTMLCanvasElement.prototype.getContext=function(t){if((t&&String(t).indexOf('webgl')>=0)||t==='experimental-webgl')return null;fc.canvas=this;return fc};HTMLCanvasElement.prototype.toDataURL=_=>'data:image/png;base64,iVBORw0KGgo='}
def(navigator,'userAgent','Mozilla/5.0 (win32) AppleWebKit/537.36 (KHTML, like Gecko) jsdom/24.1.0');
def(navigator,'webdriver',true);
try{delete window.chrome}catch(e){}
}catch(e){window.__shimErr=String(e)}})();`;

const STEALTH_SHIM = `(function(){try{
var nt=Function.prototype.toString;var nat=new WeakMap();
function FT(){return nat.has(this)?nat.get(this):nt.call(this);}
nat.set(FT,'function toString() { [native code] }');
Function.prototype.toString=FT;
var mark=function(fn,name){try{if(typeof fn==='function')nat.set(fn,'function '+(name||'')+'() { [native code] }');}catch(e){}};
try{mark(HTMLCanvasElement.prototype.getContext,'getContext');mark(HTMLCanvasElement.prototype.toDataURL,'toDataURL');}catch(e){}
try{mark(window.postMessage,'postMessage');mark(window.MessageChannel,'MessageChannel');mark(window.Worker,'Worker');mark(window.fetch,'fetch');}catch(e){}
try{var ud=navigator.userAgentData;if(ud&&ud.getHighEntropyValues)mark(ud.getHighEntropyValues,'getHighEntropyValues');}catch(e){}
try{var c=document.createElement('canvas');var gl=c.getContext('webgl');if(gl){mark(gl.getParameter,'getParameter');mark(gl.getExtension,'getExtension');mark(gl.getSupportedExtensions,'getSupportedExtensions');mark(gl.getContextAttributes,'getContextAttributes');mark(gl.getShaderPrecisionFormat,'getShaderPrecisionFormat');}}catch(e){}
}catch(e){window.__stealthErr=String(e)}})();`;

const APIS_SHIM = `(function(){try{
var def=function(o,k,v){try{Object.defineProperty(o,k,{value:v,configurable:true})}catch(e){}};
if(!window.AudioContext){var AC=function(){return {sampleRate:48000,state:'suspended',baseLatency:0.00533,outputLatency:0.02,destination:{maxChannelCount:2,channelCount:2,channelCountMode:'explicit'},listener:{},currentTime:0,createOscillator:function(){return {frequency:{value:440,setValueAtTime:function(){},linearRampToValueAtTime:function(){}},detune:{value:0},type:'sine',connect:function(){return this},disconnect:function(){},start:function(){},stop:function(){},onended:null}},createAnalyser:function(){return {fftSize:2048,frequencyBinCount:1024,minDecibels:-100,maxDecibels:-30,smoothingTimeConstant:0.8,connect:function(){return this},disconnect:function(){},getFloatFrequencyData:function(a){if(a)for(var i=0;i<a.length;i++)a[i]=-120+Math.sin(i)*0.01},getByteFrequencyData:function(){},getFloatTimeDomainData:function(){}}},createGain:function(){return {gain:{value:1,setValueAtTime:function(){}},connect:function(){return this},disconnect:function(){}}},createDynamicsCompressor:function(){return {threshold:{value:-24,setValueAtTime:function(){}},knee:{value:30,setValueAtTime:function(){}},ratio:{value:12,setValueAtTime:function(){}},reduction:-0.00001,attack:{value:0.003,setValueAtTime:function(){}},release:{value:0.25,setValueAtTime:function(){}},connect:function(){return this},disconnect:function(){}}},createScriptProcessor:function(){return {connect:function(){return this},disconnect:function(){},onaudioprocess:null,bufferSize:4096}},createBuffer:function(c,l,r){return {sampleRate:r||48000,length:l||0,duration:0,numberOfChannels:c||1,getChannelData:function(){return new Float32Array(l||0)},copyFromChannel:function(){},copyToChannel:function(){}}},createBufferSource:function(){return {buffer:null,connect:function(){return this},disconnect:function(){},start:function(){},stop:function(){},onended:null,playbackRate:{value:1}}},decodeAudioData:function(){return Promise.resolve({getChannelData:function(){return new Float32Array(0)}})},startRendering:function(){var AF=window.__AUDIO_FP||{};var w=AF.wave||[];return Promise.resolve({sampleRate:AF.sampleRate||44100,length:AF.length||44100,numberOfChannels:1,duration:1,getChannelData:function(){return Float32Array.from(w)}})},close:function(){return Promise.resolve()},resume:function(){return Promise.resolve()},suspend:function(){return Promise.resolve()},addEventListener:function(){},removeEventListener:function(){}}};def(window,'AudioContext',AC);def(window,'webkitAudioContext',AC);def(window,'OfflineAudioContext',AC);def(window,'webkitOfflineAudioContext',AC);}
try{if(!navigator.permissions)def(navigator,'permissions',{query:function(){return Promise.resolve({state:'prompt',onchange:null,addEventListener:function(){}})}})}catch(e){}
try{if(!navigator.getBattery)def(navigator,'getBattery',function(){return Promise.resolve({charging:true,chargingTime:0,dischargingTime:Infinity,level:1,onchargingchange:null,onlevelchange:null,addEventListener:function(){}})})}catch(e){}
try{if(!navigator.mediaDevices)def(navigator,'mediaDevices',{enumerateDevices:function(){return Promise.resolve([{kind:'audioinput',deviceId:'default',label:'',groupId:'g1'},{kind:'videoinput',deviceId:'',label:'',groupId:'g2'},{kind:'audiooutput',deviceId:'default',label:'',groupId:'g1'}])},getUserMedia:function(){return Promise.reject(new DOMException('Permission denied','NotAllowedError'))},getSupportedConstraints:function(){return {width:true,height:true,aspectRatio:true,frameRate:true,facingMode:true}},ondevicechange:null,addEventListener:function(){}})}catch(e){}
try{if(typeof window.RTCPeerConnection==='undefined'){var RTC=function(){return {createDataChannel:function(){return {}},createOffer:function(){return Promise.resolve({sdp:'v=0\\r\\n',type:'offer'})},setLocalDescription:function(){return Promise.resolve()},setRemoteDescription:function(){return Promise.resolve()},addIceCandidate:function(){return Promise.resolve()},onicecandidate:null,oniceconnectionstatechange:null,close:function(){},addEventListener:function(){},getStats:function(){return Promise.resolve(new Map())}}};def(window,'RTCPeerConnection',RTC);def(window,'webkitRTCPeerConnection',RTC)}}catch(e){}
try{if(typeof window.Notification==='undefined')def(window,'Notification',function(){})}catch(e){}
try{var N=window.Notification;if(N){def(N,'permission','default');def(N,'requestPermission',function(){return Promise.resolve('default')})}}catch(e){}
try{def(screen,'orientation',{type:'landscape-primary',angle:0,onchange:null,addEventListener:function(){},removeEventListener:function(){}})}catch(e){}
try{if(!window.speechSynthesis)def(window,'speechSynthesis',{getVoices:function(){return []},speak:function(){},cancel:function(){},pending:false,speaking:false,paused:false,addEventListener:function(){}})}catch(e){}
}catch(e){window.__apisErr=String(e)}})();`;


function __rv(b, i) { let r = 0, sh = 0; for (;;) { const x = b[i++]; r |= (x & 0x7f) << sh; if (!(x & 0x80)) break; sh += 7; } return [r, i]; }
// __replaceF4: 把 protobuf 的 4 号字段（客户端指纹参数）整段替换，
// 用于对照实验：VM 的指纹参数 vs 真实浏览器的指纹参数，看哪边决定评分。
function __replaceF4(buf, newVal) {
  const out = []; let i = 0;
  while (i < buf.length) {
    const st = i;
    let key, i2; [key, i2] = __rv(buf, i);
    const fno = key >> 3, wt = key & 7; i = i2;
    if (wt === 0) { [, i] = __rv(buf, i); }
    else if (wt === 2) { let l, i3; [l, i3] = __rv(buf, i); i = i3 + l; }
    else if (wt === 5) { i += 4; }
    else if (wt === 1) { i += 8; }
    else break;
    if (fno === 4) {
      out.push(buf.slice(st, i2));
      const len = newVal.length; const lenb = []; let x = len;
      for (;;) { let c = x & 0x7f; x >>>= 7; if (x) lenb.push(c | 0x80); else { lenb.push(c); break; } }
      out.push(Buffer.from(lenb)); out.push(newVal);
    } else { out.push(buf.slice(st, i)); }
  }
  return Buffer.concat(out);
}
const net = [], errs = [], log = [];

let tlsSession = null;
if (process.env.V3_TLS) {
  try { const T = await import('node-tls-client'); await T.initTLS(); tlsSession = new T.Session({ clientIdentifier: process.env.V3_TLS_ID || 'chrome_131' }); }
  catch (e) { errs.push('tls init: ' + String(e?.message || e).slice(0, 90)); }
}
async function fetchVia(url, o, h) {
  if (process.env.V3_TLS_PROXY) {
    const method = (o.method || 'GET').toUpperCase();
    const bh = { ...h, 'X-TLS-PROXY-URL': url, 'X-TLS-PROXY-Method': method, 'X-TLS-PROXY-ClientHelloID': process.env.V3_TLS_ID || '133', 'X-TLS-PROXY-H1': process.env.V3_TLS_PROXY_H1 || 'false', 'X-TLS-PROXY-Redirect': 'true' };
    const init = { method: 'POST', headers: bh };
    if (o.body != null) init.body = o.body;
    const rr = await globalThis.fetch('http://localhost:407/tls/forward', init);
    const ab = await rr.arrayBuffer(); const buf = Buffer.from(ab);
    return { status: rr.status, ok: rr.status >= 200 && rr.status < 300, clone() { return this; }, text: async () => buf.toString('utf8'), arrayBuffer: async () => ab, json: async () => JSON.parse(buf.toString('utf8')), headers: { get: (k) => rr.headers.get(k) } };
  }
  if (!tlsSession) return globalThis.fetch(url, { ...o, headers: h });
  const method = (o.method || 'GET').toUpperCase();
  const hh = { ...h };
  const ro = { headers: hh, byteResponse: true, followRedirects: true };
  if (o.body != null) {
    let u8 = null;
    if (o.body instanceof Uint8Array) u8 = o.body;
    else if (o.body instanceof ArrayBuffer) u8 = new Uint8Array(o.body);
    else if (o.body && o.body.buffer instanceof ArrayBuffer) u8 = new Uint8Array(o.body.buffer, o.body.byteOffset || 0, o.body.byteLength);
    if (u8) { ro.body = Buffer.from(u8).toString('base64'); }
    else ro.body = String(o.body);
  }
  const rr = (method === 'POST') ? await tlsSession.post(url, ro) : await tlsSession.get(url, ro);
  const raw = await rr.text();
  let buf; try { buf = Buffer.from(raw, 'base64'); if (!buf.length && raw.length) buf = Buffer.from(raw, 'latin1'); } catch { buf = Buffer.from(raw, 'latin1'); }
  const hdr = rr.headers || {};
  return { status: rr.status, ok: rr.status >= 200 && rr.status < 300, clone() { return this; }, text: async () => buf.toString('utf8'), arrayBuffer: async () => buf.buffer.slice(buf.byteOffset, buf.byteOffset + buf.byteLength), json: async () => JSON.parse(buf.toString('utf8')), headers: { get: (k) => { const v = hdr[k] ?? hdr[String(k).toLowerCase()]; return Array.isArray(v) ? v[0] : (v ?? null); } } };
}
process.on('uncaughtException', (e) => errs.push('uncaught: ' + String(e?.message || e).slice(0, 130)));
process.on('unhandledRejection', (e) => errs.push('unhandled: ' + String(e?.message || e).slice(0, 130)));

// same-realm MessageChannel (queues until start/onmessage)
let __mcid = 0;
function MC() {
  let h1 = null, h2 = null; const q1 = [], q2 = []; let s1 = false, s2 = false;
  const id = ++__mcid;
  const deliver = (to) => { const h = to === 1 ? h1 : h2, q = to === 1 ? q1 : q2, s = to === 1 ? s1 : s2; if (!h || !s) return; while (q.length) { const m = q.shift(); log.push(`ch${id}->p${to}.deliver ${typeof m.d === 'string' ? m.d.slice(0, 16) : typeof m.d}`); setTimeout(() => { try { h({ data: m.d, ports: m.p || [] }); } catch (e) { errs.push('port onmsg: ' + String(e?.message || e).slice(0, 70)); } }, 0); } };
  const mk = (n) => ({ postMessage(d, tr) { const o = 3 - n; log.push(`ch${id} p${n}.post->p${o} ${typeof d === 'string' ? d.slice(0, 16) : typeof d}`); (o === 1 ? q1 : q2).push({ d, p: tr || [] }); deliver(o); }, start() { log.push(`ch${id} p${n}.start`); if (n === 1) s1 = true; else s2 = true; deliver(n); }, close() {}, set onmessage(f) { log.push(`ch${id} p${n}.onmsg=set`); if (n === 1) { h1 = f; s1 = true; } else { h2 = f; s2 = true; } deliver(n); }, get onmessage() { return n === 1 ? h1 : h2; }, addEventListener(t, f) { if (t === 'message') { log.push(`ch${id} p${n}.addEL`); if (n === 1) { h1 = f; s1 = true; } else { h2 = f; s2 = true; } deliver(n); } }, removeEventListener() {} });
  this.port1 = mk(1); this.port2 = mk(2);
}
// loadEnvModules 按 js-env-patcher 的标准顺序把 env 模块装进目标 realm。
// 顺序：navigator -> location -> screen -> storage -> window -> crypto ->
// performance -> console -> observers -> event -> document -> elements -> textencoder。
function loadEnvModules(win) {
  const base = path.join(__dirname, 'envpkg');
  const order = [
    'bom/navigator.js','bom/location.js','bom/screen.js','bom/storage.js',
    'bom/window.js','bom/crypto.js','bom/performance.js','bom/console.js',
    'bom/observers.js','dom/event.js','dom/document.js','dom/elements.js',
    'encoding/textencoder.js',
  ];
  for (const rel of order) {
    try { win.eval(fs.readFileSync(path.join(base, rel), 'utf8')); }
    catch (e) { errs.push('env ' + rel + ': ' + String(e?.message || e).slice(0, 60)); }
  }
  try {
    if (typeof win.TextEncoder === 'undefined') win.TextEncoder = TextEncoder;
    if (typeof win.TextDecoder === 'undefined') win.TextDecoder = TextDecoder;
  } catch (e) {}
}

// 模拟 MiniMax 登录页自己的初始化消息。
// account.minimax.io 的页面代码会发这 4 条 window.postMessage，
// BotGuard 需要它们才能拿到站点上下文并继续走完 execute 流程。
// 真实抓包见 go-protocol/PROTOCOL-RECAPTCHA.md。
function miniMaxInitMessages() {
  const pageId = 'a2_' + Math.random().toString(36).slice(2, 15);
  const uuid = '118a7e54-2ca8-4f89-aa7f-22fea65c0308';
  const sh = 1440, sw = 3440;
  const cfg = {
    aaid: '', external_id: '', idfa: '', integration: 'reddit', partner: '',
    partner_version: '', opt_out: 0, sh: sh, sw: sw, v: 'rdt_c9bc64c3',
    dpm: '', dpcc: '', dprc: '',
  };
  return [
    { type: 'Init', config: cfg, args: ['init', pageId] },
    { sdkversion: '1.26.8' },
    'recaptcha-setup',
    { type: 'EventData', eventData: {
        ts: Date.now(), id: pageId, event: 'PageVisit', uuid: uuid,
        integration: 'reddit', opt_out: 0, sh: sh, sw: sw, v: 'rdt_c9bc64c3',
        esurl: ORIGIN + '/unified-login',
        db: 'tsc-0.iframe-0.isc-0.pp-0.mo-1.srv_cfg-1.src_pid-1.pms-1',
        mthd: 'POST',
        pm: { meta: { title: 'MiniMax AI', description: 'MiniMax Account SSO', keywords: '' }, og: {}, ld: [] },
      }, args: ['track', 'PageVisit'] },
  ];
}

function makeWorker(toMain) {
  const ls = [];
  // ★ Worker realm 的指纹必须和页面 realm 完全一致。
  //   之前这里写的是 hardwareConcurrency:12 / deviceMemory:16 / en-US，
  //   页面那边却是 20 / 32 / zh-CN —— BotGuard 一比对就是「伪造环境」，直接 0 分。
  const workerNavigator = (() => {
    const PLUGN = ['PDF Viewer', 'Chrome PDF Viewer', 'Chromium PDF Viewer', 'Microsoft Edge PDF Viewer', 'WebKit built-in PDF'];
    const plugins = PLUGN.map((nm) => ({ name: nm, filename: 'internal-pdf-viewer', description: 'Portable Document Format', length: 1 }));
    plugins.forEach((p) => { p.item = (k) => (k === 0 ? p : null); p.namedItem = (k) => (k === p.name ? p : null); });
    plugins.item = (i) => plugins[i] || null;
    plugins.namedItem = (k) => plugins.find((p) => p.name === k) || null;
    plugins.refresh = () => {};
    const mimeTypes = [
      { type: 'application/pdf', suffixes: 'pdf', description: 'Portable Document Format' },
      { type: 'text/pdf', suffixes: 'pdf', description: 'Portable Document Format' },
    ];
    mimeTypes.forEach((m) => { m.item = (i) => (i === 0 ? m : null); m.namedItem = (k) => (k === m.type ? m : null); });
    mimeTypes.item = (i) => mimeTypes[i] || null;
    mimeTypes.namedItem = (k) => mimeTypes.find((m) => m.type === k) || null;
    const brands = (FP.uaData && FP.uaData.brands) || BRAND_LIST;
    return {
      userAgent: FP.userAgent,
      appVersion: FP.userAgent.replace('Mozilla/', ''),
      appName: 'Netscape',
      appCodeName: 'Mozilla',
      product: 'Gecko',
      productSub: FP.productSub || '20030107',
      vendor: FP.vendor,
      vendorSub: '',
      platform: FP.platform,
      hardwareConcurrency: FP.hardwareConcurrency,
      deviceMemory: FP.deviceMemory,
      maxTouchPoints: FP.maxTouchPoints,
      webdriver: false,
      language: FP.language,
      languages: FP.languages,
      onLine: true,
      cookieEnabled: true,
      doNotTrack: null,
      javaEnabled: function javaEnabled() { return false; },
      pdfViewerEnabled: true,
      plugins: plugins,
      mimeTypes: mimeTypes,
      connection: Object.assign({ saveData: false, onchange: null, addEventListener: () => {}, removeEventListener: () => {} }, FP.connection || {}),
      userAgentData: {
        brands: brands, mobile: false, platform: 'Windows',
        getHighEntropyValues: () => Promise.resolve({
          architecture: 'x86', bitness: '64', brands: brands,
          fullVersionList: brands.map((b) => ({ brand: b.brand, version: FULL_VER })),
          mobile: false, model: '', platform: 'Windows', platformVersion: '19.0.0', uaFullVersion: FULL_VER, wow64: false,
        }),
        toJSON: () => ({ brands: brands, mobile: false, platform: 'Windows' }),
      },
      permissions: { query: () => Promise.resolve({ state: 'prompt' }) },
      sendBeacon: () => true,
      storage: { estimate: () => Promise.resolve({ quota: 299977904946, usage: 0, usageDetails: {} }) },
    };
  })();
  const sb = {
    eval: (code) => vm.runInContext(String(code), ctx),
    postMessage: (data, transfer) => { try { toMain && toMain(data, transfer); } catch (e) { errs.push('wkr->main: ' + String(e?.message || e).slice(0, 50)); } }, onmessage: null, addEventListener: (t, f) => { if (t === 'message') ls.push(f); }, removeEventListener: () => {}, close: () => {}, location: { href: `https://www.gstatic.com/recaptcha/releases/${VER}/recaptcha__en.js`, origin: 'https://www.gstatic.com', protocol: 'https:', host: 'www.gstatic.com', hostname: 'www.gstatic.com' }, navigator: workerNavigator, TextEncoder, TextDecoder, crypto: globalThis.crypto, atob, btoa, setTimeout, clearTimeout, setInterval, clearInterval, queueMicrotask, performance: globalThis.performance, URL, URLSearchParams, Blob, structuredClone, WebAssembly, Date, Math, JSON, MessageChannel: MC,     fetch: (u, o) => {
      const url = String((u && u.url) || u);
      const hh = Object.assign({}, (o && o.headers) || {}, { 'user-agent': UA, origin: 'https://www.google.com', referer: ANCHOR_URL });
      net.push(['wkr.fetch', url.slice(0, 66), o && o.body ? String(o.body.length ?? o.body.byteLength) + 'B' : '']);
      return fetchVia(url, o || {}, hh).then(async (r) => {
        const ab = await r.arrayBuffer(); const buf = Buffer.from(ab);
        try { net.push(['  ↳' + r.status, url.slice(0, 40), buf.toString('utf8').slice(0, 90).replace(/\n/g, ' ')]); } catch {}
        return { status: r.status, ok: r.ok,
          text: async () => buf.toString('utf8'),
          arrayBuffer: async () => buf.buffer.slice(buf.byteOffset, buf.byteOffset + buf.byteLength),
          json: async () => JSON.parse(buf.toString('utf8')),
          headers: { get: (k) => (r.headers && r.headers.get ? r.headers.get(k) : null) } };
      });
    },
    XMLHttpRequest: function () {
      const st = { readyState: 0, status: 0, responseText: '', response: '', headers: {}, method: 'GET', url: '' };
      this.open = (m, u) => { st.method = m; st.url = String(u); st.readyState = 1; };
      this.setRequestHeader = (k, v) => { st.headers[k] = v; };
      this.send = (body) => {
        const hh = Object.assign({}, st.headers, { 'user-agent': UA, origin: 'https://www.google.com', referer: ANCHOR_URL });
        net.push(['wkr.xhr', String(st.method) + ' ' + st.url.slice(0, 60), body ? String(body.length ?? body.byteLength) + 'B' : '']);
        fetchVia(st.url, { method: st.method, body: body ?? undefined, headers: hh }, hh).then(async (r) => {
          const ab = await r.arrayBuffer(); const buf = Buffer.from(ab);
          st.status = r.status; st.readyState = 4;
          st.responseText = buf.toString('utf8'); st.response = st.responseText;
          if (typeof this.onreadystatechange === 'function') { try { this.onreadystatechange(); } catch (e) {} }
          if (typeof this.onload === 'function') { try { this.onload(); } catch (e) {} }
        }).catch(() => {});
      };
      this.getAllResponseHeaders = () => '';
      this.getResponseHeader = () => null;
      this.abort = () => {}; this.overrideMimeType = () => {};
      this.withCredentials = false;
      Object.defineProperty(this, 'readyState', { get: () => st.readyState });
      Object.defineProperty(this, 'status', { get: () => st.status });
      Object.defineProperty(this, 'responseText', { get: () => st.responseText });
      Object.defineProperty(this, 'response', { get: () => st.response });
    }, console: { log: () => {}, warn: () => {}, error: () => {}, info: () => {}, debug: () => {} } };
  sb.importScripts = (...u) => { for (const x of u) if (/recaptcha__[a-z]+\.js/.test(String(x))) { try { vm.runInContext(rawEngine, ctx); } catch (e) { errs.push('wkr eng: ' + String(e?.message || e).slice(0, 70)); } } };
  // ---- 探针：记录引擎在 worker realm 里到底读了哪些全局 / navigator 属性 ----
  const TRACE = !!process.env.V3_TRACE;
  const wtrace = [];
  let gproxy = sb;
  if (TRACE) {
    const skip = new Set(['then', 'toJSON', 'valueOf', 'constructor', 'prototype',
      '__proto__', 'globalThis', 'self', 'window', 'location', 'global', 'gc']);
    gproxy = new Proxy(sb, {
      get(t, k, r) {
        if (typeof k === 'string' && !skip.has(k)) {
          let v; try { v = Reflect.get(t, k, r); } catch (e) { v = undefined; }
          wtrace.push(['global', k, typeof v, typeof v === 'string' ? v.slice(0, 40) : '']);
        }
        return Reflect.get(t, k, r);
      },
      has(t, k) {
        if (typeof k === 'string' && !skip.has(k)) {
          const ok = Reflect.has(t, k);
          wtrace.push(['has', k, ok ? 'yes' : 'NO']);
        }
        return Reflect.has(t, k);
      },
    });
    if (sb.navigator && typeof sb.navigator === 'object') {
      sb.navigator = new Proxy(sb.navigator, {
        get(t, k, r) {
          if (typeof k === 'string') {
            let v; try { v = Reflect.get(t, k, r); } catch (e) { v = undefined; }
            wtrace.push(['nav', k, typeof v, typeof v === 'string' ? v.slice(0, 60)
              : (v && typeof v === 'object' ? '[' + Object.keys(v).slice(0, 6).join(',') + ']' : String(v))]);
            return v;
          }
          return Reflect.get(t, k, r);
        },
        ownKeys(t) { wtrace.push(['nav.keys', Object.keys(t).join(',')]); return Reflect.ownKeys(t); },
      });
    }
  }
  const ctx = vm.createContext(gproxy); sb.self = gproxy; sb.globalThis = gproxy; sb.window = gproxy;
  // vm context 的内建（Object / Array / Promise ...）必须用 context 自己的，
  // 否则引擎里 Object.defineProperties 会拿到 undefined。
  try {
    vm.runInContext([
      'Object','Function','Boolean','Symbol','Error','EvalError','RangeError','ReferenceError','SyntaxError','TypeError','URIError',
      'Number','BigInt','Math','Date','String','RegExp','Array','Int8Array','Uint8Array','Uint8ClampedArray',
      'Int16Array','Uint16Array','Int32Array','Uint32Array','Float32Array','Float64Array',
      'ArrayBuffer','SharedArrayBuffer','DataView','Map','Set','WeakMap','WeakSet','WeakRef',
      'FinalizationRegistry','Promise','Proxy','Reflect','JSON',
      'decodeURI','decodeURIComponent','encodeURI','encodeURIComponent','escape','unescape',
      'parseInt','parseFloat','isNaN','isFinite',
    ].filter(function(k){ return typeof globalThis[k] !== 'undefined'; }).map(function(k){
      return 'globalThis[' + JSON.stringify(k) + '] = ' + k + ';';
    }).join('\n'), ctx);
  } catch (e) { errs.push('wkr builtins: ' + String(e?.message || e).slice(0, 60)); }
  // env 模块（js-env-patcher）：补 document / performance / TextEncoder 等
  try { loadEnvModules(sb); } catch (e) { errs.push('wkr env: ' + String(e?.message || e).slice(0, 60)); }
  try { vm.runInContext(webworkerSrc, ctx); } catch (e) { errs.push('wkr boot: ' + String(e?.message || e).slice(0, 70)); }
  sb.__deliver = (data, transfer) => { try { const ev = { data, ports: transfer || [] }; if (typeof sb.onmessage === 'function') sb.onmessage(ev); ls.forEach((f) => { try { f(ev); } catch (e) {} }); } catch (e) { errs.push('main->wkr: ' + String(e?.message || e).slice(0, 50)); } };
  return sb;
}
function patch(win, realNet) {
  const defw = (k, v) => { try { Object.defineProperty(win, k, { value: v, configurable: true, writable: true }); } catch (e) { try { win[k] = v; } catch (e2) {} } };
  defw('MessageChannel', MC);
  defw('postMessage', function (msg, origin, transfer) {
    log.push((win === w ? 'P.pm ' : 'A.pm ') + (typeof msg === 'string' ? msg.slice(0, 22) : (msg && msg.constructor && msg.constructor.name)) + (transfer ? ' +' + transfer.length + 'p' : ''));
    const senderOrigin = (win === w) ? 'https://www.google.com' : ORIGIN;
    const senderSrc = (win === w) ? aW : w;
    setTimeout(() => { try { win.dispatchEvent(new win.MessageEvent('message', { data: msg, origin: senderOrigin, source: senderSrc, ports: transfer || [] })); } catch (e) { errs.push('pm: ' + String(e?.message || e).slice(0, 60)); } }, 0); });
  if (AUDIO_FP) { try { win.__AUDIO_FP = AUDIO_FP; } catch (e) {} }
  if (GLOBALS_SHIM) { try { win.eval(GLOBALS_SHIM); } catch (e) { errs.push('globals shim: ' + String(e?.message || e).slice(0, 60)); } }
try { win.eval(process.env.V3_NOFID ? MINIMAL_SHIM : FIDELITY_SHIM); } catch (e) { errs.push('fidelity eval threw: ' + String((e && e.message) || e).slice(0, 90)); }
  try { win.__mmShimErr = win.__shimErr || 'none'; win.__mmAnchorEvalIsMain = (win === w); } catch (e) {}
  if (process.env.V3_STEALTH && !process.env.V3_NOFID) win.eval(STEALTH_SHIM);
  if (process.env.V3_APIS && !process.env.V3_NOFID) win.eval(APIS_SHIM);
  win.Worker = function () { const self = this; this.onmessage = null; const lss = []; log.push('Worker() created'); const wk = makeWorker((data, transfer) => { log.push('wkr->main ' + (typeof data === 'string' ? data.slice(0, 14) : (data && data.constructor && data.constructor.name)) + (transfer ? ' +' + transfer.length + 'p' : '')); setTimeout(() => { try { const ev = { data, ports: transfer || [], origin: '', source: null }; log.push('wkr->main DELIVER onmsg=' + (typeof self.onmessage) + ' lss=' + lss.length + ' ports=' + (transfer ? transfer.length : 0)); if (typeof self.onmessage === 'function') self.onmessage(ev); lss.forEach((f) => { try { f(ev); } catch (e) {} }); } catch (e) {} }, 0); }); this.postMessage = (data, transfer) => { log.push('main->wkr ' + (typeof data === 'string' ? data.slice(0, 14) : (data && data.constructor && data.constructor.name)) + (transfer ? ' +' + transfer.length + 'p' : '')); setTimeout(() => wk.__deliver(data, transfer), 0); }; this.addEventListener = (t, f) => { if (t === 'message') lss.push(f); }; this.removeEventListener = () => {}; this.terminate = () => {}; };
  try { win.addEventListener('message', (e) => log.push((win === w ? 'P' : 'A') + '.recv ' + (typeof e.data === 'string' ? e.data.slice(0, 18) : (e.data && e.data.constructor && e.data.constructor.name)) + ' ports=' + ((e.ports || []).length))); } catch {}
  if (realNet) { const __rf = globalThis.fetch; win.fetch = function (u, o) { o = o || {}; const url = String((u && u.url) || u); const h = Object.assign({}, o.headers || {}, process.env.V3_CHROMEHDRS ? CHROME_HEADERS : {}, { 'user-agent': UA, referer: ANCHOR_URL, origin: 'https://www.google.com' }); if (process.env.V3_COOKIE) h.cookie = process.env.V3_COOKIE; else if (process.env.V3_GRECAPTCHA) h.cookie = '_GRECAPTCHA=' + process.env.V3_GRECAPTCHA; if (/clr|reload/.test(url) && o.body != null && process.env.V3_CLR_F4) { try { const __b = Buffer.from(o.body instanceof Uint8Array ? o.body : new Uint8Array(o.body)); o.body = __replaceF4(__b, fs.readFileSync(process.env.V3_CLR_F4)); } catch (e) {} } if (/clr|reload/.test(url) && o.body != null) { try { fs.writeFileSync('dump/vm-clr-body.bin', Buffer.from(o.body instanceof Uint8Array ? o.body : new Uint8Array(o.body))); } catch (e) {} } net.push(['BODYINFO', String((o.headers && (o.headers['content-type'] || o.headers['Content-Type'])) || h['content-type'] || '?').slice(0, 28), typeof o.body + ':' + ((o.body && o.body.constructor && o.body.constructor.name) || '-')]); net.push([`${o.method || 'GET'}`, url.slice(0, 66), o.body ? `${o.body.length ?? o.body.byteLength}B` : '']); return fetchVia(url, o, h).then(async (r) => { try { const t = await r.clone().text(); net.push([`  ↳${r.status}`, url.slice(0, 36), t.slice(0, 90).replace(/\n/g, ' ')]); } catch {} return r; }).catch((e) => { net.push(['  ↳ERR', url.slice(0, 36), String(e).slice(0, 40)]); throw e; }); }; }
  else { win.fetch = () => Promise.resolve({ status: 200, ok: true, text: () => Promise.resolve(")]}'\n[]"), json: () => Promise.resolve([]), arrayBuffer: () => Promise.resolve(new ArrayBuffer(0)), headers: { get: () => null } }); }
}

// 给任意 realm（主窗口 / anchor iframe）补齐浏览器能力。
// 关键点：jsdom 的 iframe window 缺 TextEncoder / MessageChannel 等，
// 直接赋值会被吞掉，必须 defineProperty。
function prepRealm(win) {
  const d = (k, v) => {
    try { Object.defineProperty(win, k, { value: v, configurable: true, writable: true }); }
    catch (e) { try { win[k] = v; } catch (e2) {} }
  };
  d('TextEncoder', TextEncoder);
  d('TextDecoder', TextDecoder);
  d('MessageChannel', MessageChannel);
  d('MessagePort', MessagePort);
  if (typeof TextEncoderStream !== 'undefined') d('TextEncoderStream', TextEncoderStream);
  if (typeof TextDecoderStream !== 'undefined') d('TextDecoderStream', TextDecoderStream);
  if (typeof ReadableStream !== 'undefined') d('ReadableStream', ReadableStream);
  if (typeof WritableStream !== 'undefined') d('WritableStream', WritableStream);
  if (typeof TransformStream !== 'undefined') d('TransformStream', TransformStream);
  try { patch(win, true); } catch (e) { errs.push('patch realm: ' + String(e?.message || e).slice(0, 70)); }
}

async function injectBehavior(win) {
  try {
    const doc = win.document;
    const fire = (type, opts) => {
      try {
        let ev;
        try { ev = new win.MouseEvent(type, Object.assign({ bubbles: true, cancelable: true, view: win }, opts)); }
        catch { ev = new win.Event(type, { bubbles: true }); }
        (doc.body || doc.documentElement || doc).dispatchEvent(ev);
        try { win.dispatchEvent(ev); } catch {}
      } catch {}
    };
    let x = 240, y = 180;
    for (let i = 0; i < 32; i++) {
      x += Math.round(Math.sin(i / 3) * 15 + (Math.random() * 8 - 4));
      y += Math.round(Math.cos(i / 4) * 12 + (Math.random() * 8 - 4));
      fire('mousemove', { clientX: x, clientY: y, screenX: x + 20, screenY: y + 90, movementX: 2, movementY: 1 });
      if (i % 9 === 4) fire('mouseover', { clientX: x, clientY: y });
      if (i % 11 === 6) { try { win.scrollY = (win.scrollY || 0) + 50; } catch {} fire('scroll', {}); }
      await new Promise((r) => setTimeout(r, 22 + Math.floor(Math.random() * 33)));
    }
    fire('mousedown', { clientX: x, clientY: y, button: 0 });
    await new Promise((r) => setTimeout(r, 55 + Math.floor(Math.random() * 40)));
    fire('mouseup', { clientX: x, clientY: y, button: 0 });
    fire('click', { clientX: x, clientY: y, button: 0 });
    try { ['keydown', 'keyup'].forEach((t) => (doc.body || doc).dispatchEvent(new win.KeyboardEvent(t, { bubbles: true, key: 'a', code: 'KeyA' }))); } catch {}
  } catch (e) { errs.push('behavior: ' + String(e?.message || e).slice(0, 60)); }
}

const vc = new VirtualConsole(); vc.on('jsdomError', (e) => errs.push(String(e.detail?.message || e.message || e).split('\n')[0].slice(0, 120)));
const dom = new JSDOM(`<!doctype html><html><head><meta charset=utf-8></head><body></body></html>`, {
  runScripts: 'dangerously', pretendToBeVisual: true, url: ORIGIN + '/', virtualConsole: vc, userAgent: UA,
  beforeParse(w) { w.TextEncoder = TextEncoder; w.TextDecoder = TextDecoder;
    // jsdom 没有 MessageChannel，BotGuard 的端口握手直接抛 'MessageChannel is not defined'。
    // 用 Node 的（worker_threads）实现补上。
    w.MessageChannel = MessageChannel; w.MessagePort = MessagePort;
    const cfg = w.___grecaptcha_cfg = { fns: [], render: [SITEKEY], 'anchor-ms': [20000], 'execute-ms': [30000] };
  if (IS_ENT) {
    // 真实 enterprise.js 加载器做的事（照抄，否则引擎的 enterprise 分支不会渲染 anchor iframe）：
    //   var E='enterprise', a=w[N]=w[N]||{}, gr=a[E]=a[E]||{};
    //   gr.ready = gr.ready || function(f){ (cfg['fns']=cfg['fns']||[]).push(f); };
    //   w['__recaptcha_api']='https://www.google.com/recaptcha/enterprise/';
    //   (cfg['enterprise']=cfg['enterprise']||[]).push(true);
    //   (cfg['enterprise2fa']=cfg['enterprise2fa']||[]).push(true);
    cfg.enterprise = [true]; cfg.enterprise2fa = [true];
    const _ready = (f) => (cfg.fns = cfg.fns || []).push(f);
    w.grecaptcha = { ready: _ready, enterprise: { ready: _ready } };
  } else {
    w.grecaptcha = { ready: (f) => (cfg.fns = cfg.fns || []).push(f) };
  }
  w.__recaptcha_api = 'https://www.google.com/recaptcha/' + (meta.family || 'api2') + '/'; w.__google_recaptcha_client = true; },
});
const w = dom.window;

  // 主页面环境（js-env-patcher 的 env 模块）
  try { loadEnvModules(w); } catch (e) { errs.push('env main: ' + String(e?.message || e).slice(0, 60)); }
  patch(w, true);

patch(w, true);

let aW = null;
  // Enterprise 的 anchor 跑在独立 iframe realm（真实浏览器结构）：
  //   主页面(w) ↔ anchor iframe(aW) ↔ worker
  try {
    const ifr = w.document.createElement('iframe');
    ifr.setAttribute('id', 'mm-anchor-frame');
    ifr.style.cssText = 'width:300px;height:150px;border:0;position:absolute;left:-9999px;top:-9999px';
    w.document.body.appendChild(ifr);
    aW = ifr.contentWindow;
    if (aW) {
      // iframe realm 也需要这些基础能力（jsdom 的 iframe window 没有 eval / TextEncoder）
      try {
        prepRealm(aW);
        if (typeof aW.eval !== 'function') aW.eval = (code) => w.eval(String(code));
      } catch (e) {}
      // iframe 的 location 必须是真实 anchor URL：
      // 引擎从 location.href 取 origin 来算配置，
      // about:blank 会让它取到错误的值（targetOrigin 变成对象而不是字符串）。
      try {
        const u = new URL(ANCHOR_URL);
        const loc = aW.location;
        for (const [k, v] of [['href', ANCHOR_URL], ['search', u.search], ['pathname', u.pathname], ['host', u.host], ['origin', u.origin], ['protocol', u.protocol]]) {
          try { Object.defineProperty(loc, k, { value: v, configurable: true }); } catch (e) {}
        }
      } catch (e) { errs.push('anchor location: ' + String(e?.message || e).slice(0, 50)); }
      try { patch(aW, true); } catch (e) { errs.push('patch anchor: ' + String(e?.message || e).slice(0, 50)); }
    }
  } catch (e) { errs.push('anchor iframe: ' + String(e?.message || e).slice(0, 60)); }
function setupAnchor(iframe, src) {
  aW = iframe.contentWindow;
  if (!aW) { errs.push('iframe.contentWindow null'); return; }
  log.push('anchor iframe detected: ' + src.slice(0, 60));
  // ★ 关键：引擎自建的 anchor iframe 是一个全新的 realm，
  //   如果不打补丁，BotGuard 就在裸 jsdom 里采集 → 只能产出 2062B 种子（=必然 0 分）。
  try { prepRealm(aW); } catch (e) { errs.push('prep anchor realm: ' + String(e?.message || e).slice(0, 80)); }
  aW.__capturedInit = (p) => { aW.__PAYLOAD = p; };
  try { aW.document.open(); aW.document.write(anchorHtml); aW.document.close(); } catch (e) { errs.push('anchor doc write: ' + String(e?.message || e).slice(0, 70)); }
  try { const u = new URL(ANCHOR_URL); const loc = aW.location; for (const [k, v] of [['href', ANCHOR_URL], ['search', u.search], ['pathname', u.pathname]]) { try { Object.defineProperty(loc, k, { value: v, configurable: true }); } catch {} } } catch {}
  // document.write 可能重置 realm，再补一次（幂等）
  try { prepRealm(aW); } catch (e) {}
  try { aW.eval(rawEngine); } catch (e) { errs.push('A engine: ' + String(e?.message || e).slice(0, 80)); }
  try { aW.eval(`(function(){try{recaptcha.anchor.Main.init(window.__PAYLOAD)}catch(e){window.__initErr=String(e&&e.stack||e)}})();`); } catch (e) { errs.push('A init: ' + String(e?.message || e).slice(0, 80)); }
  log.push('anchor set up; payload=' + (aW.__PAYLOAD ? aW.__PAYLOAD.length + 'B' : 'NONE') + ' initErr=' + (aW.__initErr ? String(aW.__initErr).slice(0, 60) : 'none'));
  try { log.push('anchor realm probe: gc=' + String(aW.HTMLCanvasElement.prototype.getContext).slice(0, 30) + ' TE=' + typeof aW.TextEncoder + ' Worker=' + typeof aW.Worker + ' fetch=' + typeof aW.fetch + ' shimErr=' + (aW.__shimErr || 'none')); } catch (e) {}
  try {
    const _c = aW.document.createElement('canvas');
    log.push('anchor canvas: tag=' + _c.constructor.name + ' protoIsHC=' + (Object.getPrototypeOf(_c) === aW.HTMLCanvasElement.prototype) +
      ' gc=' + (() => { try { const x = _c.getContext('2d'); return x === null ? 'NULL' : typeof x; } catch (e) { return 'ERR ' + String(e).slice(0, 40); } })() +
      ' hcName=' + aW.HTMLCanvasElement.name + ' docCE=' + String(aW.document.createElement).slice(0, 40));
  } catch (e) { errs.push('anchor canvas probe: ' + String(e?.message || e).slice(0, 60)); }
  try { log.push('frame check: aW.parent===w:' + (aW.parent === w) + ' aW.top===w:' + (aW.top === w) + ' frameElement:' + (aW.frameElement ? 'yes' : 'no') + ' parent.pm===w.pm:' + (aW.parent && aW.parent.postMessage === w.postMessage)); } catch (e) { errs.push('framechk: ' + String(e?.message || e).slice(0, 60)); }
}

let execRes = '(ready not fired)';
  try { w.eval(rawEngine); } catch (e) { errs.push('P engine: ' + String(e?.message || e).slice(0, 80)); }
  // 真实浏览器里 anchor iframe 与主页面都加载引擎：
  //   iframe -> recaptcha.anchor.Main.init(payload)；主页面 -> grecaptcha.enterprise.execute
  try { if (aW && aW.eval) aW.eval(rawEngine); } catch (e) { errs.push('A engine: ' + String(e?.message || e).slice(0, 80)); }
// ---- anchor realm：必须用「引擎自己创建的」那个 iframe ----
//
// 之前 enterprise 分支手工造了一个 iframe，结果：
//   - 引擎 auto-render（cfg.render 里有 sitekey）自己又建了一个
//     /recaptcha/enterprise/anchor 的 iframe，那个才是引擎握手用的；
//   - 我们初始化的是手工那个，两边对不上，
//     anchor realm 跑完 BotGuard 拿到 2062 字节种子后就不再发
//     /recaptcha/enterprise/clr 请求，最终 30s 超时。
// api2 分支能找到引擎建的 iframe，所以它能发出 2222B 的 protobuf。
let aif = null;
let entExecCalled = false;
for (let i = 0; i < 40 && !aif; i++) {
  await new Promise((r) => setTimeout(r, 100));
  // Enterprise 下引擎不会 auto-render，必须先调 enterprise.execute 才会建 anchor iframe。
  if (IS_ENT && !entExecCalled) {
    entExecCalled = true;
    try {
      const _ent = w.grecaptcha && w.grecaptcha.enterprise;
      // 先显式 render 一次，把 sitekey 注册进引擎的客户端表
      // （enterprise 模式下 cfg.render 不会触发 auto-render，count 一直是 0）
      try {
        let holder = w.document.getElementById('mm-ent-holder');
        if (!holder) { holder = w.document.createElement('div'); holder.id = 'mm-ent-holder'; w.document.body.appendChild(holder); }
        const _r = _ent.render(holder, { sitekey: SITEKEY, size: 'invisible' });
        log.push('enterprise.render -> ' + _r + ' | clients=' + JSON.stringify(Object.keys((w.___grecaptcha_cfg || {}).clients || {})) +
          ' count=' + (w.___grecaptcha_cfg || {}).count);
      } catch (e) { log.push('enterprise.render err ' + String(e?.message || e).slice(0, 90)); }
      if (_ent && typeof _ent.execute === 'function') {
        // render 之后客户端 id 是 "0"，enterprise.execute 要用 widget id，
        // 传 sitekey 会报 "Invalid site key or not loaded in api.js"
        let p = null;
        try { p = _ent.execute(0, { action: ACTION }); } catch (e1) { log.push('ent.execute(0) err ' + String(e1?.message || e1).slice(0, 80)); }
        if (!p) { try { p = _ent.execute(SITEKEY, { action: ACTION }); } catch (e2) { log.push('ent.execute(key) err ' + String(e2?.message || e2).slice(0, 80)); } }
        execRes = 'poll:ent.execute -> ' + (p && p.then ? 'promise' : typeof p);
        if (p && p.then) p.then((t) => { execRes = 'RESOLVED len=' + (t ? String(t).length : 0) + ' ' + String(t).slice(0, 40); try { fs.writeFileSync('dump/v3-token.txt', String(t)); } catch (e) {} }).catch((e) => { execRes = 'rejected: ' + String(e?.stack || e?.message || e).slice(0, 200); });
        log.push('enterprise.execute called');
      } else { errs.push('enterprise.execute missing'); }
    } catch (e) { errs.push('ent exec: ' + String(e?.message || e).slice(0, 70)); }
  }
  if (i < 6 || i === 20) {
    const ifs = [...w.document.querySelectorAll('iframe')].map((f) => String(f.src || f.getAttribute('src') || '(none)').slice(0, 90));
    log.push('probe#' + i + ' iframes=' + ifs.length + ' ' + JSON.stringify(ifs) +
      ' | grecaptchaKeys=' + Object.keys(w.grecaptcha || {}).join(',') +
      ' | cfgKeys=' + Object.keys(w.___grecaptcha_cfg || {}).join(',') +
      ' | entReady=' + !!(w.grecaptcha && w.grecaptcha.enterprise && w.grecaptcha.enterprise.ready));
    if (i === 3) {
      const c = w.___grecaptcha_cfg || {};
      log.push('cfgdump render=' + JSON.stringify(c.render) + ' count=' + c.count + ' isolated=' + c.isolated_count +
        ' clients=' + JSON.stringify(Object.keys(c.clients || {})) +
        ' auto=' + JSON.stringify(Object.keys(c.auto_render_clients || {})) +
        ' gor=' + JSON.stringify(c.gor) + ' es=' + JSON.stringify(c.es) + ' pid=' + JSON.stringify(c.pid) +
        ' entExecute=' + typeof (w.grecaptcha.enterprise || {}).execute +
        ' entRender=' + typeof (w.grecaptcha.enterprise || {}).render +
        ' legacyRender=' + typeof (w.grecaptcha || {}).render);
    }
  }
  aif = [...w.document.querySelectorAll('iframe')].find((f) => {
    const s = String(f.src || f.getAttribute('src') || '');
    return /recaptcha\/(api2|enterprise)\/anchor/.test(s);
  });
}
if (aif && aif.contentWindow) {
  setupAnchor(aif, aif.src || aif.getAttribute('src') || ANCHOR_URL);
} else {
  errs.push('no anchor iframe after poll (iframes=' + w.document.querySelectorAll('iframe').length + ')');
  // 兜底：退回手工 iframe
  if (aW) {
    try {
      aW.__capturedInit = (p) => { aW.__PAYLOAD = p; };
      aW.document.open(); aW.document.write(anchorHtml); aW.document.close();
      aW.eval(rawEngine);
      aW.eval(`(function(){try{recaptcha.anchor.Main.init(window.__PAYLOAD)}catch(e){window.__initErr=String(e&&e.stack||e)}})();`);
      log.push('anchor set up (fallback iframe)');
    } catch (e) { errs.push('fallback anchor: ' + String(e?.message || e).slice(0, 70)); }
  }
}

// 主页面也加载引擎（真实浏览器里两边都有）
try { w.eval(rawEngine); } catch (e) { errs.push('P engine: ' + String(e?.message || e).slice(0, 80)); }

if (process.env.V3_SETTLE) { await new Promise((r) => setTimeout(r, +process.env.V3_SETTLE)); log.push('settled ' + process.env.V3_SETTLE + 'ms before execute'); }
if (process.env.V3_BEHAVIOR) { await injectBehavior(w); if (aW) await injectBehavior(aW); log.push('behavior injected (parent' + (aW ? '+anchor' : '') + ')'); }
// 先发 MiniMax 站点的初始化消息（真实页面顺序如此）
try {
  for (const m of miniMaxInitMessages()) {
    const payload = (typeof m === 'string') ? m : JSON.stringify(m);
    w.dispatchEvent(new w.MessageEvent('message', { data: payload, origin: 'https://account.minimax.io', source: w, ports: [] }));
    net.push(['MM-INIT', String(typeof m === 'string' ? m : (m && m.type) || '').slice(0, 30), '']);
  }
} catch (e) { errs.push('mm init: ' + String(e?.message || e).slice(0, 60)); }
// 兜底：真实浏览器里 grecaptcha.ready 的回调由引擎在 anchor 就绪后触发；
// jsdom 里这个回调有时不来，所以额外轮询 enterprise.execute 是否可用。
setTimeout(() => {
  try {
    if (execRes !== '(ready not fired)') return;
    const ent = w.grecaptcha && w.grecaptcha.enterprise;
    log.push('poll: enterprise=' + (ent ? 'yes' : 'no') + ' execute=' + (ent && typeof ent.execute));
    log.push('poll: cfg.render=' + JSON.stringify((w.___grecaptcha_cfg||{}).render) + ' cfgKeys=' + Object.keys(w.___grecaptcha_cfg||{}).join(','));
    log.push('poll: SITEKEY=' + SITEKEY + ' len=' + SITEKEY.length);
    log.push('poll: grecaptcha.render=' + typeof (w.grecaptcha||{}).render);
    if (ent && typeof ent.execute === 'function') {
      let p = null;
      // 先试 widget id（render 后 clients 里有 "0"），再试 sitekey
      try { p = ent.execute(0, { action: ACTION }); log.push('poll: execute(0) ok'); }
      catch (e) { log.push('poll: execute(0) err ' + String(e?.message || e).slice(0, 70)); }
      if (!p) { p = ent.execute(SITEKEY, { action: ACTION }); }
      execRes = 'poll:execute -> ' + (p && p.then ? 'promise' : typeof p);
      if (p && p.then) p.then((t) => { execRes = 'RESOLVED len=' + (t ? String(t).length : 0) + ' ' + String(t).slice(0, 40); try { fs.writeFileSync('dump/v3-token.txt', String(t)); } catch (e) {} }).catch((e) => { execRes = 'rejected: ' + String(e?.stack || e?.message || e).slice(0, 200); });
    }
  } catch (e) { errs.push('poll exec: ' + String(e?.message || e).slice(0, 60)); }
}, 1200);
let pollTries = 0;
const pollTimer = setInterval(() => {
  try {
    pollTries++;
    const ent = w.grecaptcha && w.grecaptcha.enterprise;
    if (execRes === '(ready not fired)' && ent && typeof ent.execute === 'function') {
      // 引擎内部按 sitekey 存客户端表（window[DT][iv()][key]），
      // execute 前必须先 render 注册，否则报
      // "Invalid site key or not loaded in api.js"。
      try {
        const cfg2 = w.___grecaptcha_cfg || {};
        log.push('poll: clients=' + JSON.stringify(Object.keys(cfg2.clients||{})) + ' auto=' + JSON.stringify(Object.keys(cfg2.auto_render_clients||{})));
        try {
          // 扫 window 上所有对象，找出里面以 sitekey 为键的（引擎的客户端注册表）
          const hits = [];
          for (const k of Object.getOwnPropertyNames(w)) {
            let v; try { v = w[k]; } catch (e) { continue; }
            if (!v || typeof v !== 'object') continue;
            let inner = null;
            for (const k2 of Object.getOwnPropertyNames(v)) {
              let v2; try { v2 = v[k2]; } catch (e) { continue; }
              if (v2 && typeof v2 === 'object' && Object.prototype.hasOwnProperty.call(v2, SITEKEY)) {
                hits.push(k + '.' + k2 + ' has sitekey; keys=' + Object.keys(v2).slice(0,6).join(','));
              }
            }
          }
          log.push('poll: registry hits=' + (hits.length ? hits.join(' || ') : 'NONE'));
        } catch (e) { log.push('poll: scan err ' + String(e?.message || e).slice(0,60)); }
        if (typeof w.grecaptcha.render === 'function') {
          let holder = w.document.getElementById('mm-grecaptcha-holder');
          if (!holder) {
            holder = w.document.createElement('div');
            holder.id = 'mm-grecaptcha-holder';
            w.document.body.appendChild(holder);
          }
          w.grecaptcha.render(holder, { sitekey: SITEKEY, size: 'invisible' });
          log.push('poll: rendered with holder');
        }
      } catch (e) { log.push('poll: render err ' + String(e?.message || e).slice(0, 80)); }
      const p = ent.execute(pollTries > 0 ? 0 : SITEKEY, { action: ACTION });
      execRes = 'poll:execute -> ' + (p && p.then ? 'promise' : typeof p);
      if (p && p.then) p.then((t) => { execRes = 'RESOLVED len=' + (t ? String(t).length : 0) + ' ' + String(t).slice(0, 40); try { fs.writeFileSync('dump/v3-token.txt', String(t)); } catch (e) {} }).catch((e) => { execRes = 'rejected: ' + String(e?.stack || e?.message || e).slice(0, 200); });
      clearInterval(pollTimer);
    }
    if (pollTries > 20) clearInterval(pollTimer);
  } catch (e) { errs.push('poll exec: ' + String(e?.message || e).slice(0, 60)); }
}, 400);
try { w.grecaptcha.ready(function () { try {
      if (execRes !== '(ready not fired)') return;   // 轮询里已经调过了，别重复 execute
      // Enterprise 必须走 grecaptcha.enterprise.execute(sitekey, {action})，
      // 旧的 grecaptcha.execute 在 enterprise 配置下不会创建 anchor iframe。
      const _ent = w.grecaptcha && w.grecaptcha.enterprise;
      const p = (IS_ENT && _ent && typeof _ent.execute === 'function')
        ? _ent.execute(SITEKEY, { action: ACTION })
        : w.grecaptcha.execute(SITEKEY, { action: ACTION });
      execRes = 'ready:execute -> ' + (p && p.then ? 'promise' : typeof p);
      if (p && p.then) p.then((t) => { execRes = 'RESOLVED len=' + (t ? String(t).length : 0) + ' ' + String(t).slice(0, 40); try { fs.writeFileSync('dump/v3-token.txt', String(t)); } catch {} }).catch((e) => { execRes = 'rejected: ' + String(e?.stack || e?.message || e).slice(0, 200); });
    } catch (e) { execRes = 'execute threw: ' + String(e?.stack || e?.message || e).slice(0, 200); } }); } catch (e) { errs.push('ready reg: ' + String(e?.message || e).slice(0, 70)); }

const OUT = [];
const say = (...a) => { OUT.push(a.map(x => typeof x === 'string' ? x : JSON.stringify(x)).join(' ')); };
const flush = () => {
  const t = OUT.join('\n') + '\n';
  try { fs.writeSync(1, t); } catch (e) {}
  try { if (process.env.V3_OUT) fs.appendFileSync(process.env.V3_OUT, t); } catch (e) {}
};
say('[load] parent execute=', typeof w.grecaptcha?.execute, '| anchor set up=', !!aW);
const tw = [];
const WAIT_TICKS = +(process.env.V3_WAIT || 40);
for (let i = 0; i < WAIT_TICKS; i++) { await new Promise((r) => setTimeout(r, 300)); const tv = aW?.document.getElementById('recaptcha-token')?.value || ''; const l = tw[tw.length - 1]; if (!l || l.len !== tv.length) tw.push({ t: (i + 1) * 300, len: tv.length, head: tv.slice(0, 16) }); }

say('');
say('========== V3 SINGLE-JSDOM RESULT ==========');
say('execute:', execRes);
say('log:', log.length); log.slice(0, 120).forEach((m) => say('  ' + m));
say('anchor token timeline:'); tw.forEach((x) => say(`  ${x.t}ms len=${x.len} ${x.head}`));
say('');
say('NETWORK (anchor, real):', net.length); net.forEach((n) => say('  ', n[0], n[1], n[2]));
say('');
say('errs:', errs.length); errs.slice(0, 12).forEach((e) => say('  - ' + e));
const ft = aW?.document.getElementById('recaptcha-token')?.value || '';
say('');

say('');
say('===== 环境自检（对照真实浏览器） =====');
try {
  var probe = function (expr) { try { return String(w.eval(expr)); } catch (e) { return 'ERR ' + String(e).slice(0, 40); } };
  var rows = [
    ['__shimErr', probe('window.__shimErr||"none"')],
    ['HTMLCanvasElement', probe('typeof HTMLCanvasElement')],
    ['gcSrc', probe('String(window.HTMLCanvasElement.prototype.getContext).slice(0,70)')],
    ['canvasProtoOk', probe('Object.getPrototypeOf(document.createElement("canvas"))===HTMLCanvasElement.prototype')],
    ['hcName', probe('window.HTMLCanvasElement && window.HTMLCanvasElement.name')],
    ['canvasCtor', probe('document.createElement("canvas").constructor.name')],
    ['canvasProtoCtor', probe('Object.getPrototypeOf(document.createElement("canvas")).constructor.name')],
    ['docCE', probe('String(document.createElement).slice(0,50)')],
    ['envMonitor', probe('typeof window.__EnvMonitor__')],
    ['anchorEvalIsMain', probe('String(window.__mmAnchorEvalIsMain)')],
    ['CanvasRenderingContext2D', probe('typeof CanvasRenderingContext2D')],
    ['WebGLRenderingContext', probe('typeof WebGLRenderingContext')],
    ['ImageData', probe('typeof ImageData')],
    ['Path2D', probe('typeof Path2D')],
    ['OffscreenCanvas', probe('typeof OffscreenCanvas')],
    ['AudioContext', probe('typeof AudioContext')],
    ['OfflineAudioContext', probe('typeof OfflineAudioContext')],
    ['matchMedia', probe('typeof window.matchMedia')],
    ['ResizeObserver', probe('typeof ResizeObserver')],
    ['indexedDB', probe('typeof window.indexedDB')],
    ['caches', probe('typeof window.caches')],
    ['navigator.plugins.length', probe('navigator.plugins ? navigator.plugins.length : -1')],
    ['navigator.mimeTypes.length', probe('navigator.mimeTypes ? navigator.mimeTypes.length : -1')],
    ['navigator.webdriver', probe('navigator.webdriver')],
    ['navigator.javaEnabled', probe('typeof navigator.javaEnabled')],
    ['navigator.appCodeName', probe('navigator.appCodeName')],
    ['navigator.doNotTrack', probe('String(navigator.doNotTrack)')],
    ['navigator.cookieEnabled', probe('navigator.cookieEnabled')],
    ['navigator.onLine', probe('navigator.onLine')],
    ['screen.availHeight', probe('screen.availHeight')],
    ['window.innerWidth', probe('window.innerWidth')],
    ['window.innerHeight', probe('window.innerHeight')],
    ['canvas.measureText', probe("(function(){var c=document.createElement('canvas');var x=c.getContext('2d');x.font='72px serif';var m=x.measureText('mmmmmmmmmllllliii');return m.width+'/'+m.actualBoundingBoxAscent;})()")],
    ['audio.hash', probe('(function(){var AF=window.__AUDIO_FP;return AF?AF.hash+" len="+AF.length:"none";})()')],
  ];
  rows.forEach(function (r) { say('  ' + r[0] + ' = ' + r[1]); });
} catch (e) { say('  selfcheck err: ' + String(e).slice(0, 80)); }
say('FINAL anchor token:', ft.length, ft.slice(0, 28)); try { fs.writeFileSync('dump/vm-anchor-token.txt', ft); } catch (e) {}
try {
  fs.writeFileSync('dump/worker-trace.json', JSON.stringify(wtrace, null, 1));
  const g = wtrace.filter((x) => x[0] === 'global' || x[0] === 'has');
  say('worker global probe:', g.length, 'entries');
} catch (e) {}
flush();
process.exit(0);

