// 浏览器全局补全模块（CommonJS 字符串，供 live-v3-ent.mjs 内联进 FIDELITY_SHIM）。
// 背景：jsdom 不带 canvas 包，所以这些全局在 VM 里全是 undefined：
//   CanvasRenderingContext2D / WebGLRenderingContext / ImageData / Path2D
//   OffscreenCanvas / AudioContext / OfflineAudioContext / matchMedia
//   ResizeObserver / IntersectionObserver / PerformanceObserver / indexedDB / caches
// BotGuard 只要发现 typeof CanvasRenderingContext2D === 'undefined'
// 或者 navigator.plugins.length === 0，直接判定「不是浏览器」。
// 这份清单来自真实 Chrome 的采集结果（artifacts/bg-trace-5.json）。
(function(){
try{
var def=function(o,k,v){try{Object.defineProperty(o,k,{value:v,configurable:true,writable:true})}catch(e){}};
var NATIVE=function(src){return src};

// ---- ImageData ----
if(typeof ImageData==='undefined'){
  def(window,'ImageData',function ImageData(data,w,h){
    if(typeof data==='number'){this.width=data;this.height=h;this.data=new Uint8ClampedArray(w*h*4);}
    else{this.data=data;this.width=w;this.height=h;}
    this.colorSpace='srgb';
  });
  window.ImageData.prototype.toDataURL=function(){return 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=='};
}

// ---- Path2D ----
if(typeof Path2D==='undefined'){
  def(window,'Path2D',function Path2D(){this._segs=[];});
  window.Path2D.prototype.addPath=function(){};
  window.Path2D.prototype.closePath=function(){};
  window.Path2D.prototype.moveTo=function(){};
  window.Path2D.prototype.lineTo=function(){};
  window.Path2D.prototype.bezierCurveTo=function(){};
  window.Path2D.prototype.quadraticCurveTo=function(){};
  window.Path2D.prototype.arc=function(){};
  window.Path2D.prototype.arcTo=function(){};
  window.Path2D.prototype.ellipse=function(){};
  window.Path2D.prototype.rect=function(){};
  window.Path2D.prototype.roundRect=function(){};
}

// ---- CanvasGradient / CanvasPattern / CanvasRenderingContext2D ----
if(typeof CanvasGradient==='undefined'){
  def(window,'CanvasGradient',function CanvasGradient(){this._stops=[];});
  window.CanvasGradient.prototype.addColorStop=function(o,c){this._stops.push([o,c]);};
}
if(typeof CanvasPattern==='undefined'){
  def(window,'CanvasPattern',function CanvasPattern(){this._src=null;});
  window.CanvasPattern.prototype.setTransform=function(){};
}
if(typeof DOMMatrix==='undefined'){
  def(window,'DOMMatrix',function DOMMatrix(){this.a=1;this.b=0;this.c=0;this.d=1;this.e=0;this.f=0;this.m11=1;this.m12=0;this.m13=0;this.m14=0;this.m21=0;this.m22=1;this.m23=0;this.m24=0;this.m41=0;this.m42=0;this.m43=0;this.m44=1;this.is2D=true;});
  window.DOMMatrix.prototype.multiply=function(){return this;};
  window.DOMMatrix.prototype.translate=function(){return this;};
  window.DOMMatrix.prototype.scale=function(){return this;};
  window.DOMMatrix.prototype.invertSelf=function(){return this;};
  window.DOMMatrix.prototype.transformPoint=function(p){return {x:p.x||0,y:p.y||0,z:0,w:1};};
}
if(typeof CanvasRenderingContext2D==='undefined'){
  // 只提供「构造器存在」这一层语义：
  // BotGuard 只会用它做 new / instanceof 判断，不会真的 2D 绘制
  // （真实绘制发生在 FIDELITY_SHIM 的 fc 里）。
  def(window,'CanvasRenderingContext2D',function CanvasRenderingContext2D(){this.canvas=null;});
  window.CanvasRenderingContext2D.prototype.getImageData=function(x,y,w,h){return new window.ImageData(w,h);};
  window.CanvasRenderingContext2D.prototype.createLinearGradient=function(){return new window.CanvasGradient();};
  window.CanvasRenderingContext2D.prototype.createRadialGradient=function(){return new window.CanvasGradient();};
  window.CanvasRenderingContext2D.prototype.createPattern=function(){return new window.CanvasPattern();};
  window.CanvasRenderingContext2D.prototype.measureText=function(t){return {width:0};};
}
if(typeof TextMetrics==='undefined'){
  def(window,'TextMetrics',function TextMetrics(){});
}

// ---- WebGL 构造器（jsdom 完全没有） ----
if(typeof WebGLRenderingContext==='undefined'){
  def(window,'WebGLRenderingContext',function WebGLRenderingContext(){this.canvas=null;});
}
if(typeof WebGL2RenderingContext==='undefined'){
  def(window,'WebGL2RenderingContext',function WebGL2RenderingContext(){this.canvas=null;});
}
if(typeof WebGLRenderingContextBinding==='undefined'){
  def(window,'WebGLRenderingContextBinding',function WebGLRenderingContextBinding(){});
}
if(typeof WebGLUniformLocation==='undefined'){
  def(window,'WebGLUniformLocation',function WebGLUniformLocation(){});
}
if(typeof WebGLShaderPrecisionFormat==='undefined'){
  def(window,'WebGLShaderPrecisionFormat',function WebGLShaderPrecisionFormat(r,m,p){this.rangeMin=r;this.rangeMax=m;this.precision=p;});
}
if(typeof WebGLTexture==='undefined'){
  def(window,'WebGLTexture',function WebGLTexture(){});
}
if(typeof WebGLBuffer==='undefined'){
  def(window,'WebGLBuffer',function WebGLBuffer(){});
}
if(typeof WebGLProgram==='undefined'){
  def(window,'WebGLProgram',function WebGLProgram(){});
}
if(typeof WebGLShader==='undefined'){
  def(window,'WebGLShader',function WebGLShader(){});
}
if(typeof WebGLFramebuffer==='undefined'){
  def(window,'WebGLFramebuffer',function WebGLFramebuffer(){});
}
if(typeof WebGLRenderbuffer==='undefined'){
  def(window,'WebGLRenderbuffer',function WebGLRenderbuffer(){});
}
if(typeof WebGLContextAttributes==='undefined'){
  def(window,'WebGLContextAttributes',function WebGLContextAttributes(){});
}
if(typeof WebGLTextureParameter==='undefined'){
  def(window,'WebGLTextureParameter',function WebGLTextureParameter(){});
}

// ---- OffscreenCanvas ----
if(typeof OffscreenCanvas==='undefined'){
  def(window,'OffscreenCanvas',function OffscreenCanvas(w,h){this.width=w||300;this.height=h||150;});
  window.OffscreenCanvas.prototype.getContext=function(){return null;};
  window.OffscreenCanvas.prototype.convertToBlob=function(){return Promise.resolve(new window.Blob([]));};
  window.OffscreenCanvas.prototype.transferToImageBitmap=function(){return null;};
}
if(typeof ImageBitmap==='undefined'){
  def(window,'ImageBitmap',function ImageBitmap(w,h){this.width=w||0;this.height=h||0;});
}
if(typeof createImageBitmap==='undefined'){
  def(window,'createImageBitmap',function createImageBitmap(){return Promise.resolve(new window.ImageBitmap());});
}

// ---- matchMedia（真实 Chrome 有，jsdom 没有） ----
if(typeof window.matchMedia!=='function'){
  var _mm=function(query){
    var q=String(query||'');
    var res={matches:false,media:q,onchange:null,
      addListener:function(){},removeListener:function(){},
      addEventListener:function(){},removeEventListener:function(){},dispatchEvent:function(){return false;}};
    // 常见断点按真实桌面 Chrome 的取值
    if(/prefers-color-scheme:\s*dark/i.test(q)){res.matches=false;}
    else if(/prefers-reduced-motion:\s*reduce/i.test(q)){res.matches=false;}
    else if(/prefers-contrast:\s*more/i.test(q)){res.matches=false;}
    else if(/forced-colors:\s*active/i.test(q)){res.matches=false;}
    else if(/any-hover:\s*hover/i.test(q)){res.matches=true;}
    else if(/any-pointer:\s*fine/i.test(q)){res.matches=true;}
    else if(/pointer:\s*fine/i.test(q)){res.matches=true;}
    else if(/hover:\s*hover/i.test(q)){res.matches=true;}
    else if(/display-mode:\s*browser/i.test(q)){res.matches=true;}
    else if(/orientation:\s*landscape/i.test(q)){res.matches=true;}
    else if(/min-resolution/i.test(q)){res.matches=true;}
    else if(/update:\s*fast/i.test(q)){res.matches=false;}
    else res.matches=false;
    return res;
  };
  try{def(window,'matchMedia',_mm);}catch(e){}
}

// ---- Observer 家族 ----
function mkObs(name){
  if(typeof window[name]==='function')return;
  def(window,name,function(){
    this.observe=function(){};this.unobserve=function(){};
    this.disconnect=function(){};this.takeRecords=function(){return [];};
  });
}
['ResizeObserver','IntersectionObserver','PerformanceObserver','MutationObserver','ReportingObserver','VisualViewport'].forEach(mkObs);

// ---- indexedDB / caches ----
if(typeof window.indexedDB==='undefined'){
  def(window,'indexedDB',{
    open:function(){return {onupgradeneeded:null,onsuccess:null,onerror:null,result:null,transaction:function(){return {objectStore:function(){return {put:function(){},get:function(){return null;},add:function(){},delete:function(){}}},oncomplete:null,onerror:null};},addEventListener:function(){},removeEventListener:function(){}};},
    deleteDatabase:function(){return {};},databases:function(){return Promise.resolve([]);}
  });
}
if(typeof window.caches==='undefined'){
  def(window,'caches',{
    open:function(){return Promise.resolve({match:function(){return Promise.resolve(undefined);},put:function(){return Promise.resolve();},delete:function(){return Promise.resolve(false);},keys:function(){return Promise.resolve([]);}});},
    match:function(){return Promise.resolve(undefined);},
    has:function(){return Promise.resolve(false);},
    delete:function(){return Promise.resolve(false);},
    keys:function(){return Promise.resolve([]);}
  });
}
if(typeof window.getSelection!=='function'){
  def(window,'getSelection',function getSelection(){return {rangeCount:0,isCollapsed:true,empty:function(){},toString:function(){return '';},removeAllRanges:function(){},addRange:function(){}};});
}
if(typeof window.scrollTo!=='function'){def(window,'scrollTo',function scrollTo(){});}
if(typeof window.scrollBy!=='function'){def(window,'scrollBy',function scrollBy(){});}
if(typeof window.alert!=='function'){def(window,'alert',function alert(){});}
if(typeof window.confirm!=='function'){def(window,'confirm',function confirm(){return true;});}
if(typeof window.prompt!=='function'){def(window,'prompt',function prompt(){return '';});}
if(typeof window.requestIdleCallback!=='function'){
  def(window,'requestIdleCallback',function requestIdleCallback(cb){return setTimeout(function(){cb({didTimeout:false,timeRemaining:function(){return 15;}});},1);});
  def(window,'cancelIdleCallback',function cancelIdleCallback(id){clearTimeout(id);});
}
if(typeof window.queueMicrotask!=='function'){def(window,'queueMicrotask',function queueMicrotask(cb){Promise.resolve().then(cb);});}
if(typeof window.structuredClone!=='function'){def(window,'structuredClone',function structuredClone(v){return JSON.parse(JSON.stringify(v));});}
}catch(e){window.__globErr=String(e)}})();
