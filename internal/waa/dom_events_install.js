  // PerformanceTiming 各属性为本 Realm 导航计时加 timeOrigin 的 Unix 毫秒值；未发生的卸载与重定向阶段保持为 0
  for (const name of ['navigationStart', 'unloadEventStart', 'unloadEventEnd', 'redirectStart', 'redirectEnd', 'fetchStart', 'domainLookupStart', 'domainLookupEnd', 'connectStart', 'connectEnd', 'secureConnectionStart', 'requestStart', 'responseStart', 'responseEnd', 'domLoading', 'domInteractive', 'domContentLoadedEventStart', 'domContentLoadedEventEnd', 'domComplete', 'loadEventStart', 'loadEventEnd']) {
    getters['PerformanceTiming.' + name] = () => {
      if (name === 'navigationStart') return R.host.timeOrigin;
      const entry = navigationEntries()[0];
      const entryValue = field => entry ? readValue(entry, brandFor(entry), field) : 0;
      const value = name === 'domLoading' ? (R.profile.domLoading ?? entryValue('responseEnd')) : entryValue(name);
      return value === 0 && /^(unload|redirect)/.test(name) ? 0 : R.host.timeOrigin + value;
    };
  }
  getters['PerformanceObserver.supportedEntryTypes:static'] = () => R.E.Array.of('event', 'first-input', 'largest-contentful-paint', 'mark', 'measure', 'navigation', 'paint', 'resource');
  getters['PushManager.supportedContentEncodings:static'] = () => Object.freeze(R.E.Array.of('aes128gcm'));
  getters['Notification.permission:static'] = () => 'default';
  getters['Notification.maxActions:static'] = () => 2;
  Object.assign(constructors, {
    URL: args => {
      if (args.length < 1) throw new R.E.TypeError('URL constructor: At least 1 argument required, but only 0 passed');
      const [record, text] = parseURLRecord(args[0], args[1]);
      if (record === null) throw new R.E.TypeError('URL constructor: ' + text + ' is not a valid URL.');
      return newURL(record);
    },
    URLSearchParams: ([init]) => {
      if (init === undefined) return newParams([], null);
      if (init === null || (typeof init !== 'object' && typeof init !== 'function')) {
        const text = String(init);
        return newParams(parseQuery(text.startsWith('?') ? text.slice(1) : text), null);
      }
      if (typeof init[Symbol.iterator] !== 'function') return newParams(Object.keys(init).map(name => [name, String(init[name])]), null);
      return newParams([...init].map(pair => {
        const items = [...pair];
        if (items.length !== 2) throw new R.E.TypeError('URLSearchParams constructor: Expected 2 items in pair but got ' + items.length);
        return [String(items[0]), String(items[1])];
      }), null);
    },
    Event: ([type, init]) => { if (type === undefined) throw new R.E.TypeError('Event constructor: At least 1 argument required, but only 0 passed'); return eventInit(create('Event'), type, init); },
    CustomEvent: ([type, init]) => { if (type === undefined) throw new R.E.TypeError('CustomEvent constructor: At least 1 argument required, but only 0 passed'); return eventInit(create('CustomEvent'), type, init); },
    UIEvent: ([type, init]) => { if (type === undefined) throw new R.E.TypeError('UIEvent constructor: At least 1 argument required, but only 0 passed'); return eventInit(create('UIEvent'), type, init); },
    MouseEvent: ([type, init]) => { if (type === undefined) throw new R.E.TypeError('MouseEvent constructor: At least 1 argument required, but only 0 passed'); return eventInit(create('MouseEvent'), type, init); },
    KeyboardEvent: ([type, init]) => { if (type === undefined) throw new R.E.TypeError('KeyboardEvent constructor: At least 1 argument required, but only 0 passed'); return eventInit(create('KeyboardEvent'), type, init); },
    FocusEvent: ([type, init]) => { if (type === undefined) throw new R.E.TypeError('FocusEvent constructor: At least 1 argument required, but only 0 passed'); return eventInit(create('FocusEvent'), type, init); },
    HTMLImageElement: () => { const element = elementFor(R.api.singleton('document'), 'img'); return element; },
    Image: () => elementFor(R.api.singleton('document'), 'img'),
    IntersectionObserver: ([callback, options]) => {
      if (callback === undefined) throw new R.E.TypeError('IntersectionObserver constructor: At least 1 argument required, but only 0 passed');
      if (typeof callback !== 'function') throw new R.E.TypeError('IntersectionObserver constructor: Argument 1 is not callable.');
      const observer = create('IntersectionObserver');
      const brand = brandFor(observer);
      Object.assign(brand, { callback, targets: [] });
      Object.assign(brand.over, { root: options && options.root !== undefined ? options.root : null, rootMargin: '0px 0px 0px 0px', scrollMargin: '0px 0px 0px 0px', thresholds: Object.freeze(R.E.Array.of(0)) });
      return observer;
    },
    Audio: () => elementFor(R.api.singleton('document'), 'audio'),
    Option: () => elementFor(R.api.singleton('document'), 'option'),
    DOMException: ([message, name]) => {
      const error = create('DOMException');
      const kind = name === undefined ? 'Error' : String(name);
      const lines = (new R.E.Error().stack || '').split('\n').filter(line => line && !line.includes('dom.js') && !line.includes('host.js'));
      const stack = lines.length ? lines.join('\n') + '\n' : '';
      const loc = (lines[0] || '').match(/@(.*):(\d+):(\d+)$/);
      Object.assign(brandFor(error).over, {
        message: message === undefined ? '' : String(message),
        name: kind,
        code: domExceptionCodes[kind] || 0,
        stack,
        filename: loc ? loc[1] : '',
        lineNumber: loc ? Number(loc[2]) : 0,
        columnNumber: loc ? Number(loc[3]) : 0,
      });
      return error;
    },
    Blob: ([parts, options]) => blobFromParts('Blob', blobParts('Blob', parts), options && options.type),
    File: ([parts, name, options]) => {
      const file = blobFromParts('File', blobParts('File', parts), options && options.type);
      Object.assign(brandFor(file).over, { name: String(name), lastModified: options && options.lastModified !== undefined ? Number(options.lastModified) : Date.now(), webkitRelativePath: '' });
      return file;
    },
    Response: ([body, init]) => {
      const response = create('Response');
      const brand = brandFor(response);
      const headers = newHeaders(init && init.headers);
      if (body !== undefined && body !== null) {
        const raw = bytesOf(body);
        const blob = brandFor(body);
        brand.bytes = raw || (blob && blob.bytes) || utf8Encode(String(body));
        if (!raw && !(blob && blob.bytes) && !headerList(headers).some(([name]) => name === 'content-type')) headerList(headers).push(['content-type', 'text/plain;charset=UTF-8']);
      }
      const status = init && init.status !== undefined ? Number(init.status) : 200;
      Object.assign(brand.over, { headers, status, ok: status >= 200 && status < 300, statusText: init && init.statusText !== undefined ? String(init.statusText) : '', type: 'default', url: '', redirected: false, bodyUsed: false });
      return response;
    },
    Headers: ([init]) => newHeaders(init),
    TextEncoder: () => create('TextEncoder'),
    TextDecoder: ([label, options]) => {
      const encoding = R.host.encodingName(label === undefined ? 'utf-8' : String(label));
      if (encoding === '') throw new R.E.RangeError("TextDecoder constructor: The given encoding '" + String(label).trim() + "' is not supported.");
      const decoder = create('TextDecoder');
      Object.assign(brandFor(decoder).over, { encoding, fatal: Boolean(options && options.fatal), ignoreBOM: Boolean(options && options.ignoreBOM) });
      brandFor(decoder).state = { pending: [] };
      return decoder;
    },
    AbortController: () => {
      const controller = create('AbortController');
      brandFor(controller).over.signal = newSignal();
      return controller;
    },
  });
  const getSingleton = path => {
    if (path === 'window') return R.g;
    if (R.singletons[path] !== undefined) return R.singletons[path];
    const spec = (R.realmName === 'top' && R.shape.topSingletons[path]) || R.shape.singletons[path];
    if (!spec) return undefined;
    const object = create(spec.iface, spec.values);
    if (spec.iface === 'Storage') R.brands.get(object).area = path;
    const overrides = (R.profile.values || emptyObj)[path];
    if (overrides) { const brand = R.brands.get(object); for (const [name, value] of Object.entries(overrides)) brand.over[name] = value; }
    if (path === 'location' && R.profile.location) Object.assign(R.brands.get(object).over, R.profile.location);
    if (path === 'document' && R.profile.location) Object.assign(R.brands.get(object).over, { URL: R.profile.location.href, documentURI: R.profile.location.href });
    if (path === 'location' && R.frameURL) Object.assign(R.brands.get(object).over, locationFields(R.frameURL));
    if (path === 'document' && R.frameURL) Object.assign(R.brands.get(object).over, { URL: R.frameURL, documentURI: R.frameURL });
    if (path === 'performance') {
      const perfBrand = R.brands.get(object);
      perfBrand.performanceNow = R.host.performanceNow;
      perfBrand.timeOrigin = R.host.timeOrigin;
    }
    R.singletons[path] = object;
    if (path === 'document') {
      const doctype = create('DocumentType', { nodeType: { t: 'n', v: 10 }, nodeName: { t: 's', v: 'html' }, nodeValue: { t: 'null' }, textContent: { t: 'null' }, name: { t: 's', v: 'html' }, publicId: { t: 's', v: '' }, systemId: { t: 's', v: '' } });
      const root = elementFor(object, 'html');
      const head = elementFor(object, 'head');
      const body = elementFor(object, 'body');
      R.brands.get(doctype).document = object;
      R.brands.get(object).over.doctype = doctype;
      R.singletons['document.documentElement'] = root;
      R.singletons['document.head'] = head;
      R.singletons['document.body'] = body;
      insert(object, doctype, null);
      insert(object, root, null);
      insert(root, head, null);
      insert(root, body, null);
    }
    return object;
  };
  // doMouseInput 按官网可信指针与焦点动作派发事件序列
  const doMouseInput = (nodes, rects, target, left, point, movement, blurred, focused, types) => {
    for (let i = 0; i < nodes.length; i++) brandFor(nodes[i]).rect = rects[i];
    const clientX = point[0], clientY = point[1];
    const timeStamp = R.host.inputNow();
    let screenX, screenY;
    for (let i = 0; i < types.length; i++) {
      const type = types[i];
      if (type === 'pointerdown') R.api.activate();
      if (!(R.listenerCounts[type] > 0)) continue;
      if (type === 'change') {
        const event = create('Event');
        const over = brandFor(event).over;
        over.type = type;
        over.isTrusted = true;
        over.bubbles = true;
        over.cancelable = false;
        over.composed = false;
        over.timeStamp = timeStamp;
        dispatch(blurred, event);
        continue;
      }
      const focus = type === 'focusin' || type === 'focusout';
      const out = type === 'pointerout' || type === 'mouseout';
      const overType = type === 'pointerover' || type === 'mouseover';
      const pointer = type.startsWith('pointer') || type === 'click';
      const pressed = type === 'pointerdown' || type === 'mousedown';
      const changed = pressed || type === 'pointerup' || type === 'mouseup' || type === 'click';
      const moved = type === 'pointermove' || type === 'mousemove';
      const event = create(focus ? 'FocusEvent' : pointer ? 'PointerEvent' : 'MouseEvent');
      const over = brandFor(event).over;
      over.type = type;
      over.isTrusted = true;
      over.bubbles = true;
      over.cancelable = !focus;
      over.composed = true;
      over.view = R.g;
      over.detail = !focus && type !== 'mouseover' && type !== 'mouseout' && (!pointer || type === 'click') ? 1 : 0;
      over.timeStamp = timeStamp;
      if (focus) {
        over.relatedTarget = type === 'focusout' ? focused : blurred;
      } else {
        if (screenX === undefined) {
          screenX = clientX + R.g.mozInnerScreenX;
          screenY = clientY + R.g.mozInnerScreenY;
        }
        over.relatedTarget = out ? target : overType ? left : null;
        over.button = pointer && !changed ? -1 : 0;
        over.buttons = pressed ? 1 : 0;
        over.clientX = clientX;
        over.clientY = clientY;
        over.screenX = screenX;
        over.screenY = screenY;
        over.movementX = moved ? movement[0] : 0;
        over.movementY = moved ? movement[1] : 0;
      }
      if (pointer) {
        over.pointerId = 0;
        over.pointerType = 'mouse';
        over.width = 1;
        over.height = 1;
        over.pressure = pressed ? 0.5 : 0;
        over.isPrimary = true;
        over.altitudeAngle = Math.PI / 2;
        over.azimuthAngle = 0;
      }
      dispatch(type === 'focusout' ? blurred : type === 'focusin' ? focused : out ? left : target, event);
    }
  };
  // doKeyInput 按官网 Ctrl+V 粘贴序列派发可信键盘、剪贴板与输入事件
  const doKeyInput = (target, text, types) => {
    const timeStamp = R.host.inputNow();
    for (let i = 0; i < types.length; i++) {
      const entry = types[i];
      const colon = entry.indexOf(':');
      const type = colon >= 0 ? entry.slice(0, colon) : entry;
      const name = colon >= 0 ? entry.slice(colon + 1) : '';
      const key = name ? inputKeys[name] : undefined;
      if (key) {
        if (type === 'keydown' && !key.modifier) R.api.activate();
      } else if (type === 'input') {
        const isInput = R.host.isA(brandFor(target).iface, 'HTMLInputElement');
        const setter = isInput
          ? (R.inputValSetter || (R.inputValSetter = Object.getOwnPropertyDescriptor(getProto('HTMLInputElement'), 'value').set))
          : (R.textareaValSetter || (R.textareaValSetter = Object.getOwnPropertyDescriptor(getProto('HTMLTextAreaElement'), 'value').set));
        setter.call(target, text);
      }
      if (!(R.listenerCounts[type] > 0)) continue;
      const event = create(key ? 'KeyboardEvent' : type === 'paste' ? 'ClipboardEvent' : 'InputEvent');
      const over = brandFor(event).over;
      over.type = type;
      over.isTrusted = true;
      over.bubbles = true;
      over.cancelable = type !== 'input';
      over.composed = true;
      over.timeStamp = timeStamp;
      if (key) {
        over.view = R.g;
        over.detail = 0;
        over.key = name;
        over.code = key.code;
        over.keyCode = key.keyCode;
        over.which = key.keyCode;
        over.charCode = 0;
        over.location = key.location;
        over.ctrlKey = !(type === 'keyup' && name === 'Control');
        over.altKey = false;
        over.shiftKey = false;
        over.metaKey = false;
        over.repeat = false;
        over.isComposing = false;
      } else if (type === 'paste') {
        const data = create('DataTransfer');
        const dOver = brandFor(data).over;
        dOver.types = Object.freeze(R.E.Array.of('text/plain'));
        dOver.dropEffect = 'none';
        dOver.effectAllowed = 'uninitialized';
        over.clipboardData = data;
      } else {
        over.view = R.g;
        over.detail = 0;
        over.inputType = 'insertFromPaste';
        over.data = text;
        over.dataTransfer = null;
        over.isComposing = false;
      }
      dispatch(target, event);
    }
  };
  const captureIntrinsics = (E, g, host) => {
    E.Object = g.Object;
    E.Array = g.Array;
    E.ArrayProtoValues = host.arrayProtoValues ? host.arrayProtoValues(g) : g.Array.prototype.values;
    E.Date = g.Date;
    E.RegExp = g.RegExp;
    E.Error = g.Error;
    E.EvalError = g.EvalError;
    E.InternalError = g.InternalError;
    E.RangeError = g.RangeError;
    E.ReferenceError = g.ReferenceError;
    E.SyntaxError = g.SyntaxError;
    E.TypeError = g.TypeError;
    E.URIError = g.URIError;
    E.Promise = g.Promise;
    E.Uint8Array = g.Uint8Array;
    E.Uint8ClampedArray = g.Uint8ClampedArray;
    E.Int8Array = g.Int8Array;
    E.ArrayBuffer = g.ArrayBuffer;
    E.DataView = g.DataView;
    E.Map = g.Map;
    E.Set = g.Set;
    E.Proxy = g.Proxy;
    E.JSON = g.JSON;
    E.iterProto = Object.getPrototypeOf(Object.getPrototypeOf((new g.Array())[Symbol.iterator]()));
    return E;
  };
  const windowOwnSet = new Set(['queueMicrotask', 'atob', 'btoa', 'setTimeout', 'setInterval', 'clearTimeout', 'clearInterval', 'requestIdleCallback', 'cancelIdleCallback']);
  const eagerStdTop = new Set(['Function', 'Object', 'eval', 'globalThis', 'Array', 'Date', 'RegExp', 'Error', 'EvalError', 'InternalError', 'RangeError', 'ReferenceError', 'SyntaxError', 'TypeError', 'URIError', 'Promise', 'Uint8Array', 'Uint8ClampedArray', 'Int8Array', 'ArrayBuffer', 'DataView', 'Map', 'Set', 'Proxy', 'JSON']);
  const nonConfigStd = new Set(['undefined', 'NaN', 'Infinity']);
  // warmHelper 在顶层 VM 就绪后由宿主任务预热请求路径上的 32 个接口原型、默认值、祖先缓存与 7 个全局属性
  // 约束：该过程不推进 VM 时钟且保持全局键顺序不变
  const warmHelper = {
    warm: () => {
      for (const name of ['Event', 'UIEvent', 'MouseEvent', 'PointerEvent', 'FocusEvent', 'KeyboardEvent', 'InputEvent', 'ClipboardEvent', 'DataTransfer', 'EventTarget', 'Node', 'Element', 'HTMLElement', 'Document', 'HTMLDocument', 'HTMLTextAreaElement', 'HTMLInputElement', 'HTMLButtonElement', 'HTMLSpanElement', 'HTMLDivElement', 'HTMLFormElement', 'HTMLLIElement', 'HTMLHeadingElement', 'HTMLParagraphElement', 'SVGElement', 'SVGSVGElement', 'SVGGElement', 'SVGPathElement', 'DOMRect', 'DOMRectReadOnly', 'NodeList', 'HTMLCollection']) {
        getProto(name);
        void R.shape.defaults[name];
        R.host.isA(name, 'EventTarget');
      }
      for (const name of ['innerWidth', 'innerHeight', 'mozInnerScreenX', 'mozInnerScreenY', 'HTMLTextAreaElement', 'InputEvent', 'Event']) {
        void R.g[name];
      }
    },
  };
  // initShapeTables 在分片首次安装时补建形状表共享派生索引，一次性挂载 shape.interfaces.pi 的成对迭代方法并冻结 memberTables
  const initShapeTables = shape => {
    if (!shape.ifaceAliases) shape.ifaceAliases = Object.assign(Object.create(null), shape.interfaces.aliases || {});
    if (!shape.promiseSet) shape.promiseSet = new Set(shape.promises || []);
    if (!shape.promiseObj) {
      const m = Object.create(null);
      for (const p of shape.promiseSet) m[p] = true;
      shape.promiseObj = m;
    }
    if (!shape.protoSymbols) shape.protoSymbols = Object.create(null);
    if (!shape.attributeCache) shape.attributeCache = new Map();
    if (!piInstalled) {
      piInstalled = true;
      for (const iface of shape.interfaces.pi) {
        if (ES.has(iface)) continue;
        methods[iface + '.entries'] = brand => pairIterator(iface, brand, 'key+value');
        methods[iface + '.keys'] = brand => pairIterator(iface, brand, 'key');
        methods[iface + '.values'] = brand => pairIterator(iface, brand, 'value');
        methods[iface + '.forEach'] = function (brand, [callback, thisArg]) {
          if (typeof callback !== 'function') throw new R.E.TypeError(iface + '.forEach: Argument 1 is not callable.');
          for (let index = 0; index < pairsOf(iface, brand).length; index++) {
            const [key, value] = pairsOf(iface, brand)[index];
            callback.call(thisArg, value, key, this);
          }
        };
      }
      memberTables = { getters: memberTable(getters), methods: memberTable(methods), special: Object.create(null) };
      for (const key of Object.keys(getters)) memberTables.special[key.slice(key.indexOf('.') + 1)] = true;
    }
  };

  return function installDOM(g, shape, profile, host) {
    initShapeTables(shape);
    if (!shape.stdSet) {
      shape.stdSet = new Set(host.stdClassNames ? host.stdClassNames(g) : []);
      shape.stdSet.add('globalThis');
    }
    // framePhase（[0, frameMs) 随机相位，ms）与 userActivation（5000 ms 瞬时激活）由顶层 Realm 与其 iframe 共享
    // 其余表与状态按 Realm 独立隔离
    const realmName = host.realm;
    const topRealm = host.topRealm || null;
    const frameMs = profile.frameRate > 0 ? 1000 / profile.frameRate : 1000 / 60;
    const framePhase = topRealm && topRealm.framePhase !== undefined ? topRealm.framePhase : Math.floor(Math.random() * frameMs * 100) / 100;
    const userActivation = topRealm ? topRealm.userActivation : { at: null };
    const E = {
      Object: g.Object,
      Array: g.Array,
      ArrayProtoValues: host.arrayProtoValues ? host.arrayProtoValues(g) : g.Array.prototype.values,
    };
    const realm = {
      g,
      shape,
      profile,
      host,
      E,
      hostGlobals: host.globals || emptyObj,
      brands: host.brands,
      listenerCounts: host.listenerCounts || Object.create(null),
      realmName,
      topRealm,
      closureName: host.closureName || 'closure_lm_0',
      frameMs,
      framePhase,
      userActivation,
      frameURL: realmName === 'frame' ? 'about:blank' : '',
      protos: Object.create(null),
      ctors: Object.create(null),
      singletons: Object.create(null),
      getterCache: null,
      ownDescriptors: null,
      iteratorProtos: null,
      iteratorStates: null,
      animationCallbacks: null,
      animationHandle: 0,
      animationFrameTime: -Infinity,
      reporting: false,
      inputValSetter: null,
      textareaValSetter: null,
      webidlDispatch: null,
      api: null,
    };
    realm.webidlDispatch = [
      (a, b, c, d, e) => { const p = R; R = realm; try { return dispatchGet(a, b, c, d, e); } finally { R = p; } },
      (a, b, c, d, e) => { const p = R; R = realm; try { return dispatchSet(a, b, c, d, e); } finally { R = p; } },
      (a, b, c, d, e, f, h) => { const p = R; R = realm; try { return dispatchMethod(a, b, c, d, e, f, h); } finally { R = p; } },
      (a, b) => { const p = R; R = realm; try { return dispatchStaticGet(a, b); } finally { R = p; } },
      (a, b, c, d, e, f) => { const p = R; R = realm; try { return dispatchStaticMethod(a, b, c, d, e, f); } finally { R = p; } },
      (a, b, c, d, e) => { const p = R; R = realm; try { return dispatchCtor(a, b, c, d, e); } finally { R = p; } },
      (a, b) => { const p = R; R = realm; try { return dispatchDecode(a, b); } finally { R = p; } },
    ];
    const prev = R;
    R = realm;
    try {
      const realmShape = shape[realmName];
      const profileWindow = profile.window || emptyObj;
      const windowBrand = { iface: 'Window', values: realmShape.windowValues, over: Object.create(null), cache: null, children: null, parent: null, attrs: null, listeners: null, realm: null };
      for (const [name, value] of Object.entries(profileWindow)) windowBrand.over[name] = value;
      if (realmName === 'frame') {
        windowBrand.navigate = address => {
          const p = R; R = realm;
          try {
            R.frameURL = address;
            if (R.singletons.location) Object.assign(R.brands.get(R.singletons.location).over, locationFields(address));
            if (R.singletons.document) Object.assign(R.brands.get(R.singletons.document).over, { URL: address, documentURI: address });
          } finally { R = p; }
        };
      }
      realm.brands.set(g, windowBrand);
      // 按 Firefox Window 原型链组装：g -> Window.prototype -> WindowProperties -> EventTarget.prototype
      const windowProperties = E.Object.create(getProto('EventTarget'));
      const windowPropertiesLevel = realmShape.chain.find(level => level.name === 'WindowProperties');
      if (windowPropertiesLevel) for (const entry of windowPropertiesLevel.own) installEntry(windowProperties, 'WindowProperties', entry, null);
      const windowProto = getProto('Window');
      Object.setPrototypeOf(windowProto, windowProperties);
      Object.setPrototypeOf(g, windowProto);

      let globalEntries = realmShape.global;
      let frameLazySet = null;
      if (realmShape.freshKeys && realmShape.freshKeys.length) {
        if (!realmShape.sortedGlobal) {
          const rank = new Map(realmShape.freshKeys.map((name, index) => [name, index]));
          const fallback = realmShape.freshKeys.length;
          realmShape.sortedGlobal = realmShape.global.slice().sort((a, b) => (rank.get(a.n) ?? fallback) - (rank.get(b.n) ?? fallback));
        }
        globalEntries = realmShape.sortedGlobal;
        if (realmName === 'frame') {
          if (!realmShape.frameLazySet) {
            const split = realmShape.freshKeys.indexOf('Function');
            realmShape.frameLazySet = split > 0 ? new Set(realmShape.freshKeys.slice(0, split)) : null;
          }
          frameLazySet = realmShape.frameLazySet;
        }
      }

      const pageGlobals = profile.globals || emptyObj;
      let lazyResolved = null;
      let lazyMap = null;
      let stdLazySet = null;
      let resolvedTop = null;
      let topLazyKeys = null;
      let lazyDelete = null;

      // 按 Realm 类型与引擎能力安装全局属性（topPlan/framePlan 按分片缓存一次）：
      // - top：可配置非热标准类与可配置接口/访问器/方法/命名空间进 lazyMap 延后物化，其余（含 eagerStdTop、windowOwnSet、profile.globals）立即定义
      // - frame：以 freshKeys 中 'Function' 为界，之前归惰性（windowOwnSet 先存描述符至 lazyResolved 并列入 lazyDelete），其后立即定义
      // - else：无 resolveStandard 能力时的全量重建回退路径，删除形状表外多余可配置全局键（保留 __waa* 前缀）
      if (realmName === 'top' && host.resolveStandard) {
        if (!realmShape.topPlan) {
          const planLazyMap = new Map();
          const planStdLazy = new Set();
          const planLazyKeys = [];
          const planEager = [];
          for (const entry of globalEntries) {
            const rawName = entry.n;
            if (isDigits(rawName) || nonConfigStd.has(rawName)) continue;
            const key = keyOf(rawName);
            if (key === undefined) continue;
            const flags = entry.f || '';
            const isStd = shape.stdSet.has(rawName);
            if (isStd && !eagerStdTop.has(rawName) && has(flags, 'c')) {
              planLazyMap.set(rawName, entry);
              planStdLazy.add(rawName);
              planLazyKeys.push(rawName);
              continue;
            }
            if (!isStd && !windowOwnSet.has(rawName) && has(flags, 'c') && (entry.k === 'i' || entry.k === 'a' || entry.k === 'm' || (entry.k === 'v' && shape.namespaces[rawName]))) {
              planLazyMap.set(rawName, entry);
              planLazyKeys.push(rawName);
              continue;
            }
            planEager.push(entry);
          }
          realmShape.topPlan = { lazyMap: planLazyMap, stdLazy: planStdLazy, lazyKeys: planLazyKeys, eager: planEager };
        }
        const plan = realmShape.topPlan;
        lazyMap = plan.lazyMap;
        stdLazySet = plan.stdLazy;
        topLazyKeys = plan.lazyKeys;
        host.resolveStandard(g, 'undefined');
        host.resolveStandard(g, 'NaN');
        host.resolveStandard(g, 'Infinity');
        host.resolveStandard(g, 'Object');
        host.resolveStandard(g, 'eval');
        host.resolveStandard(g, 'globalThis');
        const hasPageGlobals = Object.keys(pageGlobals).length > 0;
        for (let i = 0; i < plan.eager.length; i++) {
          const entry = plan.eager[i];
          const name = remapName(entry.n);
          const key = keyOf(name);
          if (shape.stdSet.has(entry.n)) {
            host.resolveStandard(g, entry.n);
            continue;
          }
          const previous = host.hasOwn(g, key) ? Object.getOwnPropertyDescriptor(g, key) : undefined;
          if (previous && !previous.configurable) continue;
          if (previous) delete g[key];
          const descriptor = buildGlobal(entry, previous);
          if (descriptor) define(g, key, descriptor);
        }
        if (hasPageGlobals) {
          for (const name of Object.keys(pageGlobals)) {
            const spec = lazyMap.get(name);
            if (spec) {
              (resolvedTop || (resolvedTop = new Set())).add(name);
              const descriptor = buildGlobal(spec, undefined);
              if (descriptor) define(g, keyOf(name), descriptor);
            }
          }
        }
      } else if (realmName === 'frame' && frameLazySet && host.resolveStandard) {
        lazyResolved = new Map();
        lazyDelete = [];
        if (!realmShape.framePlan) {
          const planLazyMap = new Map();
          const planStdLazy = new Set();
          const planLazyOwn = [];
          const planEager = [];
          for (const entry of globalEntries) {
            const rawName = entry.n;
            if (isDigits(rawName) || nonConfigStd.has(rawName)) continue;
            const key = keyOf(rawName);
            if (key === undefined) continue;
            if (frameLazySet.has(rawName)) {
              if (windowOwnSet.has(rawName)) {
                planLazyOwn.push(entry);
              } else if (shape.stdSet.has(rawName)) {
                planStdLazy.add(rawName);
                planLazyMap.set(rawName, entry);
              } else {
                planLazyMap.set(rawName, entry);
              }
              continue;
            }
            planEager.push(entry);
          }
          for (const name of frameLazySet) {
            if (shape.stdSet.has(name) && !planStdLazy.has(name)) {
              planStdLazy.add(name);
            }
          }
          realmShape.framePlan = { lazyMap: planLazyMap, stdLazy: planStdLazy, lazyOwn: planLazyOwn, eager: planEager };
        }
        const plan = realmShape.framePlan;
        lazyMap = plan.lazyMap;
        stdLazySet = plan.stdLazy;
        host.resolveStandard(g, 'Object');
        host.resolveStandard(g, 'eval');
        for (let i = 0; i < plan.lazyOwn.length; i++) {
          const entry = plan.lazyOwn[i];
          const name = entry.n;
          const previous = Object.getOwnPropertyDescriptor(g, name);
          const descriptor = buildGlobal(entry, previous);
          if (descriptor) lazyResolved.set(name, descriptor);
          lazyDelete.push(name);
        }
        for (let i = 0; i < plan.eager.length; i++) {
          const entry = plan.eager[i];
          const name = entry.n;
          const key = keyOf(name);
          if (shape.stdSet.has(name)) {
            host.resolveStandard(g, name);
            continue;
          }
          const previous = host.hasOwn(g, key) ? Object.getOwnPropertyDescriptor(g, key) : undefined;
          if (previous && !previous.configurable) continue;
          if (previous) delete g[key];
          const descriptor = buildGlobal(entry, previous);
          if (descriptor) define(g, key, descriptor);
        }
      } else {
        const existing = Object.create(null);
        for (const key of Reflect.ownKeys(g)) existing[typeof key === 'symbol' ? '@@' + key.description.replace(/^Symbol\./, '') : key] = Object.getOwnPropertyDescriptor(g, key);
        const keep = Object.create(null);
        lazyResolved = new Map();
        lazyMap = new Map();
        lazyDelete = [];
        for (const entry of globalEntries) {
          const name = remapName(entry.n);
          if (isDigits(name) || nonConfigStd.has(name)) continue;
          const key = keyOf(name);
          if (key === undefined) continue;
          const previous = existing[name];
          keep[name] = true;
          if (previous && !previous.configurable) continue;
          if (previous) delete g[key];
          const descriptor = buildGlobal(entry, previous);
          if (descriptor) define(g, key, descriptor);
        }
        for (const name of Object.keys(existing)) {
          if (keep[name] || name.startsWith('__waa') || !existing[name].configurable) continue;
          delete g[keyOf(name)];
        }
      }

      // captureIntrinsics 须在全局属性安装后执行；frame 中因此物化的标准类随后由 smhost.js 保存描述符并删回惰性态
      captureIntrinsics(E, g, host);

      const api = {
        realm: realmName,
        create: (iface, values) => withRealm(realm, create, iface, values),
        brandOf: object => realm.brands.get(object),
        singleton: path => withRealm(realm, getSingleton, path),
        stableSingleton: path => !path.startsWith('document.') || realm.singletons.document !== undefined,
        ctor: name => withRealm(realm, getCtor, name),
        proto: name => withRealm(realm, getProto, name),
        buildGlobal: spec => withRealm(realm, buildGlobal, spec, undefined),
        lazyResolved,
        lazyMap,
        stdLazySet,
        resolvedTop,
        topLazyKeys,
        lazyDelete,
        pageOrigin: () => withRealm(realm, pageOrigin),
        baseURI: () => { const p = R; R = realm; try { return documentBaseURI(getSingleton('document')); } finally { R = p; } },
        userActivation,
        framePhase,
        activate: () => { realm.userActivation.at = realm.host.timeOrigin + realm.host.performanceNow(); },
        mouseInput: (a, b, c, d, e, f, h, i, j) => { const p = R; R = realm; try { return doMouseInput(a, b, c, d, e, f, h, i, j); } finally { R = p; } },
        keyInput: (a, b, c) => { const p = R; R = realm; try { return doKeyInput(a, b, c); } finally { R = p; } },
        reportException: error => withRealm(realm, reportException, error),
        reportRejection: (a, b, c) => withRealm(realm, reportRejection, a, b, c),
        idleDeadline: (didTimeout, remaining) => {
          const p = R; R = realm;
          try {
            const deadline = create('IdleDeadline');
            brandFor(deadline).over.didTimeout = didTimeout;
            brandFor(deadline).remaining = remaining;
            return deadline;
          } finally { R = p; }
        },
        warm: () => withRealm(realm, warmHelper.warm),
      };
      realm.api = api;
      windowBrand.realm = api;
      host.onInstalled && host.onInstalled(api);
      return api;
    } finally {
      R = prev;
    }
  };
})()
