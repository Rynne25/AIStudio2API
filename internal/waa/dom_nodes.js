  function namespaceObject(name, namespace) {
    const object = new R.E.Object();
    for (const entry of namespace.own) {
      if (entry.n === '@@toStringTag') { define(object, Symbol.toStringTag, { configurable: true, value: entry.v.v }); continue; }
      if (entry.k === 'm') {
        const nsName = name + '.' + entry.n;
        const realm = R;
        const method = nativeFunction(entry.fn || entry.n, function (...args) {
          const prev = R; R = realm;
          try {
            const implementation = methods[nsName];
            if (implementation) return implementation.call(this, null, args);
            return undefined;
          } finally { R = prev; }
        }, entry.l || 0);
        define(object, entry.n, { configurable: has(entry.f, 'c'), enumerable: has(entry.f, 'e'), writable: has(entry.f, 'w'), value: method });
      } else if (entry.k === 'v') {
        define(object, entry.n, { configurable: has(entry.f, 'c'), enumerable: has(entry.f, 'e'), writable: has(entry.f, 'w'), value: entry.v.t === 'o' ? plainObject(entry.v.c) : decode(entry.v) });
      }
    }
    return object;
  }
  const childrenOf = brand => brand.children || (brand.children = []);
  const brandFor = node => R.brands.get(node);
  const isElement = node => { const brand = brandFor(node); return Boolean(brand) && R.host.isA(brand.iface, 'Element'); };
  const connected = node => {
    for (let current = node; current; ) {
      const brand = brandFor(current);
      if (!brand) return false;
      if (R.host.isA(brand.iface, 'Document')) return true;
      current = brand.parent;
    }
    return false;
  };
  // detach 断开节点与父节点关系；若已连接子树含 iframe，则将其 contentWindow 置为 closed 并经 setNonLive 解除活跃，同时重排父窗口数字帧下标
  const detach = node => {
    const brand = brandFor(node);
    if (!brand || !brand.parent) return;
    const wasConnected = connected(node);
    const parentChildren = childrenOf(brandFor(brand.parent));
    const index = parentChildren.indexOf(node);
    if (index >= 0) parentChildren.splice(index, 1);
    brand.parent = null;
    if (!wasConnected) return;
    const discard = current => {
      const frame = brandFor(current);
      if (frame.iface !== 'HTMLIFrameElement' || !frame.contentWindow) return;
      const deadWin = frame.contentWindow;
      Object.assign(brandFor(deadWin).over, { closed: true, parent: null, top: null, frameElement: null });
      frame.contentWindow = null;
      if (R.host.setNonLive) R.host.setNonLive(deadWin);
    };
    discard(node);
    walk(node, discard);
    syncFrames();
  };
  const syncFrames = () => {
    for (const name of Object.getOwnPropertyNames(R.g)) if (/^\d+$/.test(name)) delete R.g[name];
    const document = R.singletons.document;
    if (!document) return;
    let index = 0;
    walk(document, node => {
      const brand = brandFor(node);
      if (brand.iface === 'HTMLIFrameElement' && brand.contentWindow) define(R.g, String(index++), { configurable: true, enumerable: true, writable: false, value: brand.contentWindow });
    });
  };
  const insert = (parent, node, before) => {
    const parentBrand = brandFor(parent);
    const nodeBrand = brandFor(node);
    if (!nodeBrand) throw new R.E.TypeError("Node.appendChild: Argument 1 does not implement interface Node.");
    if (R.host.isA(nodeBrand.iface, 'DocumentFragment')) {
      for (const child of childrenOf(nodeBrand).slice()) insert(parent, child, before);
      return node;
    }
    detach(node);
    const list = childrenOf(parentBrand);
    const index = before ? list.indexOf(before) : -1;
    if (index >= 0) list.splice(index, 0, node); else list.push(node);
    nodeBrand.parent = parent;
    if (connected(node)) attached(node);
    return node;
  };
  // attached 在节点挂入文档后为未初始化 iframe 建立独立 Realm 并重排数字帧下标
  const attached = node => {
    const brand = brandFor(node);
    if (brand.iface === 'HTMLIFrameElement' && !brand.contentWindow && R.host.createIframeWindow) {
      brand.contentWindow = R.host.createIframeWindow();
      syncFrames();
      const rawSrc = attribute(brand, 'src');
      const address = rawSrc ? resolveURL(rawSrc, brand.document) : '';
      if (/^https?:/i.test(address)) {
        if (R.host.loadFrame) navigateFrame(node, brand, address);
        else { const realm = R; R.host.queueTask(0, () => withRealm(realm, frameLoaded, node)); }
      } else {
        frameLoaded(node);
      }
    }
    for (const child of childrenOf(brand)) attached(child);
  };
  const frameLoaded = node => { const event = create('Event', undefined); brandFor(event).over.isTrusted = true; dispatch(node, event, 'load'); };
  // navigateFrame 经宿主网络载入 iframe 地址，响应到达后提交文档地址并派发可信 load；期间若 iframe 已移除则忽略
  const navigateFrame = (node, brand, address) => {
    const realm = R;
    const view = brand.contentWindow;
    R.host.loadFrame(address, loaded => {
      const prev = R; R = realm;
      try {
        if (brand.contentWindow !== view) return;
        if (loaded) brandFor(view).navigate(address);
        frameLoaded(node);
      } finally { R = prev; }
    });
  };
  const tagName = brand => (brand.tag || '').toUpperCase();
  const walk = (root, visit) => {
    for (const child of childrenOf(brandFor(root))) {
      if (visit(child) === true) return true;
      if (walk(child, visit) === true) return true;
    }
    return false;
  };
  // parseSelector 验证并解析整个选择器列表，语法错误抛与 Firefox 一致的 SyntaxError DOMException
  const parseSelector = (selector, caller) => {
    const fail = () => { throw domException(caller + ": '" + selector + "' is not a valid selector", 'SyntaxError'); };
    const trimmed = trimCSSSpace(selector);
    if (!trimmed) fail();
    if (isSimpleTag(trimmed)) return { simpleTag: asciiLower(trimmed) };
    const rawParts = [];
    let start = 0;
    let depthParen = 0;
    let depthBracket = 0;
    let quote = 0;
    for (let i = 0; i < trimmed.length; i++) {
      const c = trimmed.charCodeAt(i);
      if (quote) {
        if (c === 92) { i++; continue; }
        if (c === quote) quote = 0;
        continue;
      }
      if (c === 34 || c === 39) { quote = c; continue; }
      if (c === 92) { i++; continue; }
      if ((c < 32 && !isCSSSpace(c)) || c === 127) fail();
      if (c === 40) depthParen++;
      else if (c === 41) { if (depthParen === 0) fail(); depthParen--; }
      else if (c === 91) depthBracket++;
      else if (c === 93) { if (depthBracket === 0) fail(); depthBracket--; }
      else if (c === 44 && depthParen === 0 && depthBracket === 0) {
        rawParts.push(trimmed.slice(start, i));
        start = i + 1;
      }
    }
    rawParts.push(trimmed.slice(start));
    const parts = new Array(rawParts.length);
    for (let i = 0; i < rawParts.length; i++) {
      const text = trimCSSSpace(rawParts[i]);
      if (!text) fail();
      const match = /^([a-zA-Z][\w-]*|\*)?(?:#([\w-]+))?((?:\.[\w-]+)*)$/.exec(text);
      parts[i] = match
        ? {
            tag: match[1] && match[1] !== '*' ? asciiLower(match[1]) : '',
            id: match[2] || '',
            classes: match[3] ? match[3].slice(1).split('.') : null,
          }
        : null;
    }
    return { parts };
  };
  const matchesParsedSelector = (node, parsed) => {
    const brand = brandFor(node);
    if (!brand || !R.host.isA(brand.iface, 'Element')) return false;
    if (parsed.simpleTag !== undefined) return parsed.simpleTag === (brand.tag || '');
    const parts = parsed.parts;
    let classes = null;
    for (let i = 0; i < parts.length; i++) {
      const part = parts[i];
      if (!part) continue;
      if (part.tag && part.tag !== (brand.tag || '')) continue;
      if (part.id && attribute(brand, 'id') !== part.id) continue;
      if (part.classes) {
        if (classes === null) classes = String(attribute(brand, 'class') || '').split(/[ \t\n\r\f]+/);
        let all = true;
        for (let j = 0; j < part.classes.length; j++) {
          if (!classes.includes(part.classes[j])) { all = false; break; }
        }
        if (!all) continue;
      }
      return true;
    }
    return false;
  };
  const queryFirst = (root, selector, caller) => {
    const parsed = parseSelector(String(selector), caller);
    let found = null;
    walk(root, node => { if (matchesParsedSelector(node, parsed)) { found = node; return true; } });
    return found;
  };
  const queryAll = (root, selector, caller) => {
    const parsed = parseSelector(String(selector), caller);
    const found = [];
    walk(root, node => { if (matchesParsedSelector(node, parsed)) found.push(node); });
    return collection('NodeList', found);
  };
  const attribute = (brand, name) => brand.attrs ? brand.attrs.get(name) ?? null : null;
  const inlineStyle = brand => Object.entries(brand.over).filter(([, value]) => value !== '').map(([name, value]) => name.replace(/[A-Z]/g, letter => '-' + letter.toLowerCase()) + ': ' + value + ';').join(' ');
  // documentFallbackBaseURI 返回文档忽略 <base> 时的基准地址：about:blank iframe 继承创建者文档的 baseURI，其余取完整文档地址
  const documentFallbackBaseURI = doc => {
    const ownerDoc = doc || R.api.singleton('document');
    const docBrand = ownerDoc ? brandFor(ownerDoc) : null;
    const docURL = docBrand ? String(readValue(ownerDoc, docBrand, 'URL') || '') : '';
    if (docURL && docURL !== 'about:blank') return docURL;
    if (R.topRealm) return R.topRealm.baseURI();
    return R.profile.location ? R.profile.location.href : 'about:blank';
  };
  // documentBaseURI 按 HTML 规范返回文档当前 baseURI：首个带 href 的 <base>、顶层初始 <base> 或文档回退地址
  // <base> 增删后即时生效
  const documentBaseURI = doc => {
    const ownerDoc = doc || R.api.singleton('document');
    const fallback = documentFallbackBaseURI(ownerDoc);
    if (ownerDoc) {
      let baseHref = null;
      walk(ownerDoc, node => {
        const nodeBrand = brandFor(node);
        if (nodeBrand.tag === 'base' && nodeBrand.attrs && nodeBrand.attrs.has('href')) {
          baseHref = nodeBrand.attrs.get('href');
          return true;
        }
      });
      if (baseHref !== null) {
        const [record] = parseURLRecord(baseHref, fallback);
        if (record !== null) return record.href;
      }
    }
    if (R.realmName === 'top' && R.profile.baseURI) return R.profile.baseURI;
    return fallback;
  };
  const resolveURL = (value, doc) => {
    const [record] = parseURLRecord(String(value), documentBaseURI(doc));
    return record !== null ? record.href : String(value);
  };
  const collection = (iface, items) => {
    const object = create(iface);
    items.forEach((item, index) => define(object, index, { configurable: true, enumerable: true, value: item }));
    brandFor(object).items = items;
    return object;
  };
  const listenersOf = brand => brand.listeners || (brand.listeners = new R.E.Map());
  const listenerOptions = options => {
    if (options === null || typeof options !== 'object') return { capture: Boolean(options), once: false, passive: null, signal: null };
    const capture = Boolean(options.capture);
    const once = Boolean(options.once);
    const passive = options.passive === undefined ? null : Boolean(options.passive);
    const signal = options.signal;
    if (signal !== undefined && !R.host.brandCheck(signal, 'AbortSignal')) throw new R.E.TypeError("EventTarget.addEventListener: 'signal' member of AddEventListenerOptions does not implement interface AbortSignal.");
    return { capture, once, passive, signal: signal === undefined ? null : signal };
  };
  const captureOption = options => options === null || typeof options !== 'object' ? Boolean(options) : Boolean(options.capture);
  const defaultPassive = (target, type) => passiveTypes.has(type) && (target === R.g || target === R.api.singleton('document') || target === R.api.singleton('document.documentElement') || target === R.api.singleton('document.body'));
  const removeListener = (brand, type, entry) => {
    if (entry.removed) return;
    entry.removed = true;
    if (R.listenerCounts[type] > 0) R.listenerCounts[type]--;
    const list = listenersOf(brand).get(type);
    if (list) listenersOf(brand).set(type, list.filter(item => item !== entry));
  };
  const setEventHandler = (brand, name, value) => {
    const type = name.slice(2);
    const handler = value !== null && (typeof value === 'object' || typeof value === 'function') ? value : null;
    brand.over[name] = handler;
    const list = listenersOf(brand).get(type) || [];
    const entry = list.find(item => item.handler);
    if (handler === null) {
      if (entry) removeListener(brand, type, entry);
      return;
    }
    if (!entry) {
      listenersOf(brand).set(type, [...list, { handler: true, listener: null, capture: false, once: false, passive: false, removed: false }]);
      R.listenerCounts[type] = (R.listenerCounts[type] || 0) + 1;
    }
  };
  const cancelEvent = eventBrand => {
    if (readValue(null, eventBrand, 'cancelable') && !eventBrand.passive) eventBrand.over.defaultPrevented = true;
  };
  const callHandler = (node, event, eventBrand, name, checkpoint) => {
    const handler = brandFor(node).over['on' + name];
    if (typeof handler !== 'function') return;
    if (name === 'error' && node === R.g && R.host.isA(eventBrand.iface, 'ErrorEvent')) {
      const field = key => readValue(event, eventBrand, key);
      if (R.host.callListener(checkpoint, handler, node, field('message'), field('filename'), field('lineno'), field('colno'), field('error')) === true) cancelEvent(eventBrand);
      return;
    }
    if (R.host.callListener(checkpoint, handler, node, event) === false) cancelEvent(eventBrand);
  };
  // reportException 将未捕获异常封装为可信 ErrorEvent 派发至本 Realm window，R.reporting 阻止处理器抛错重入
  // window.onerror 按 HTML 规范传 5 参且返回 true 取消默认行为，其余 on<type> 返回 false 取消默认行为
  const reportException = error => {
    if (R.reporting) return;
    R.reporting = true;
    try {
      const isError = error !== null && typeof error === 'object' && Object.prototype.toString.call(error) === '[object Error]';
      let message;
      try {
        message = isError ? Error.prototype.toString.call(error) : 'uncaught exception: ' + String(error);
      } catch (e) {
        message = 'uncaught exception: ' + Object.prototype.toString.call(error);
      }
      const [thrownFile, thrownLine, thrownColumn] = R.host.throwLocation();
      const event = create('ErrorEvent');
      Object.assign(brandFor(event).over, {
        type: 'error', message, error,
        filename: isError && typeof error.fileName === 'string' ? error.fileName : thrownFile,
        lineno: isError && typeof error.lineNumber === 'number' ? error.lineNumber : thrownLine,
        colno: isError && typeof error.columnNumber === 'number' ? error.columnNumber : thrownColumn,
        isTrusted: true, bubbles: true, cancelable: true, timeStamp: R.host.performanceNow(),
      });
      dispatch(R.g, event);
    } finally {
      R.reporting = false;
    }
  };
  const reportRejection = (type, promise, reason) => {
    const event = create('PromiseRejectionEvent');
    Object.assign(brandFor(event).over, { type, promise, reason, isTrusted: true, bubbles: false, cancelable: type === 'unhandledrejection', timeStamp: R.host.performanceNow() });
    dispatch(R.g, event);
  };
  const eventPath = target => {
    const path = [target];
    const brand = brandFor(target);
    if (!brand || brand.iface === 'Window') return path;
    for (let current = brand.parent; current; current = brandFor(current).parent) path.push(current);
    if (path[path.length - 1] === R.singletons.document) path.push(R.g);
    return path;
  };
  const invokeListeners = (node, event, eventBrand, name, capture) => {
    const nodeBrand = brandFor(node);
    if (!nodeBrand || nodeBrand.listeners === null) return;
    const list = nodeBrand.listeners.get(name);
    if (list === undefined || list.length === 0) return;
    eventBrand.over.currentTarget = node;
    // 异常上报派发期间跳过逐监听器微任务检查点
    const checkpoint = !R.reporting;
    for (let i = 0; i < list.length; i++) {
      const entry = list[i];
      if (eventBrand.stopImmediate) break;
      if (entry.removed || entry.capture !== capture) continue;
      if (entry.once) removeListener(nodeBrand, name, entry);
      eventBrand.passive = entry.passive;
      try {
        const listener = entry.listener;
        if (entry.handler) callHandler(node, event, eventBrand, name, checkpoint);
        else if (typeof listener === 'function') R.host.callListener(checkpoint, listener, node, event);
        else if (listener !== null && typeof listener === 'object') {
          const handleEvent = listener.handleEvent;
          if (typeof handleEvent !== 'function') throw new R.E.TypeError("Property 'handleEvent' is not callable.");
          R.host.callListener(checkpoint, handleEvent, listener, event);
        }
      } catch (error) {
        reportException(error);
        if (checkpoint && R.host.microtaskCheckpoint) R.host.microtaskCheckpoint();
      }
      eventBrand.passive = false;
    }
  };
  // dispatch 按 DOM 三阶段派发事件并返回 !defaultPrevented，同 VM 共享的 R.listenerCounts[name] 为 0 时直接短路
  const dispatch = (target, event, type) => {
    const eventBrand = brandFor(event);
    if (type !== undefined) eventBrand.over.type = type;
    const name = String(readValue(event, eventBrand, 'type'));
    const bubbles = Boolean(readValue(event, eventBrand, 'bubbles'));
    eventBrand.over.target = target;
    eventBrand.stop = false;
    eventBrand.stopImmediate = false;
    if (!(R.listenerCounts[name] > 0)) {
      eventBrand.path = null;
      eventBrand.over.currentTarget = null;
      eventBrand.over.eventPhase = 0;
      return !eventBrand.over.defaultPrevented;
    }
    const path = eventPath(target);
    eventBrand.path = path;
    for (let index = path.length - 1; index > 0 && !eventBrand.stop; index--) {
      eventBrand.over.eventPhase = 1;
      invokeListeners(path[index], event, eventBrand, name, true);
    }
    eventBrand.over.eventPhase = 2;
    if (!eventBrand.stop) invokeListeners(target, event, eventBrand, name, true);
    if (!eventBrand.stop) invokeListeners(target, event, eventBrand, name, false);
    if (bubbles) {
      for (let index = 1; index < path.length && !eventBrand.stop; index++) {
        eventBrand.over.eventPhase = 3;
        invokeListeners(path[index], event, eventBrand, name, false);
      }
    }
    eventBrand.path = null;
    eventBrand.over.currentTarget = null;
    eventBrand.over.eventPhase = 0;
    return !eventBrand.over.defaultPrevented;
  };
  const abortSignal = (signal, reason) => {
    const brand = brandFor(signal);
    if (brand.over.aborted) return;
    brand.over.aborted = true;
    brand.over.reason = reason === undefined ? domException('The operation was aborted. ', 'AbortError') : reason;
    for (const algorithm of (brand.abortAlgorithms || []).splice(0)) algorithm();
    const event = create('Event');
    Object.assign(brandFor(event).over, { type: 'abort', isTrusted: true, timeStamp: R.host.performanceNow() });
    dispatch(signal, event);
  };
  const onAbort = (signal, algorithm) => {
    const brand = brandFor(signal);
    (brand.abortAlgorithms || (brand.abortAlgorithms = [])).push(algorithm);
  };
  const newSignal = () => {
    const signal = create('AbortSignal');
    Object.assign(brandFor(signal).over, { aborted: false, reason: undefined });
    return signal;
  };
  const dataCloneError = text => domException(text, 'DataCloneError');
  const ownDataValue = (object, key) => {
    const descriptor = Object.getOwnPropertyDescriptor(object, key);
    return descriptor && 'value' in descriptor ? descriptor.value : undefined;
  };
  const cloneProperties = (value, copy, memory) => {
    for (const key of Object.keys(value)) define(copy, key, { configurable: true, enumerable: true, writable: true, value: cloneValue(value[key], memory) });
    return copy;
  };
  // cloneValue 实现 Firefox 结构化克隆，memory 保存已克隆对象与 transferMemory 预先 detach 的 ArrayBuffer 以处理共享与循环引用
  const cloneValue = (value, memory) => {
    if (typeof value === 'symbol') throw dataCloneError('unsupported type for structured data');
    if (value === null || (typeof value !== 'object' && typeof value !== 'function')) return value;
    if (memory.has(value)) return memory.get(value);
    const brand = R.brands.get(value);
    if (brand) {
      if (!serializableInterfaces.has(brand.iface)) throw dataCloneError(brand.iface + ' object could not be cloned.');
      const copy = create(brand.iface, brand.values);
      Object.assign(brandFor(copy).over, brand.over);
      memory.set(value, copy);
      return copy;
    }
    const kind = R.host.kindOf(value);
    let copy;
    switch (kind) {
      case 'Boolean': copy = R.E.Object(Boolean.prototype.valueOf.call(value)); break;
      case 'Number': copy = R.E.Object(Number.prototype.valueOf.call(value)); break;
      case 'String': copy = R.E.Object(String.prototype.valueOf.call(value)); break;
      case 'BigInt': copy = R.E.Object(BigInt.prototype.valueOf.call(value)); break;
      case 'Date': copy = new R.E.Date(Date.prototype.getTime.call(value)); break;
      case 'RegExp': copy = new R.E.RegExp(value.source, value.flags); break;
      case 'ArrayBuffer': {
        copy = new R.E.ArrayBuffer(value.byteLength);
        new R.E.Uint8Array(copy).set(new R.E.Uint8Array(value));
        break;
      }
      case 'DataView': {
        const buffer = cloneValue(value.buffer, memory);
        copy = new R.E.DataView(buffer, value.byteOffset, value.byteLength);
        break;
      }
      case 'TypedArray': {
        const buffer = cloneValue(value.buffer, memory);
        const tag = value[Symbol.toStringTag];
        copy = new (R.E[tag] || R.g[tag])(buffer, value.byteOffset, value.length);
        break;
      }
      case 'Map': {
        const entries = [...Map.prototype.entries.call(value)];
        copy = new R.E.Map();
        memory.set(value, copy);
        for (const [key, item] of entries) copy.set(cloneValue(key, memory), cloneValue(item, memory));
        return copy;
      }
      case 'Set': {
        const items = [...Set.prototype.values.call(value)];
        copy = new R.E.Set();
        memory.set(value, copy);
        for (const item of items) copy.add(cloneValue(item, memory));
        return copy;
      }
      case 'Error': {
        const name = value.name;
        const message = ownDataValue(value, 'message');
        const errName = nativeErrorNames.has(name) ? name : 'Error';
        copy = new (R.E[errName] || R.g[errName])(message === undefined ? undefined : String(message));
        for (const key of ['fileName', 'lineNumber', 'columnNumber']) {
          const field = ownDataValue(value, key);
          if (field !== undefined) define(copy, key, { configurable: true, enumerable: false, writable: true, value: field });
        }
        break;
      }
      case 'Array':
        copy = new R.E.Array(value.length);
        memory.set(value, copy);
        return cloneProperties(value, copy, memory);
      case 'Object': case 'Math': case 'JSON': case 'Arguments':
        copy = new R.E.Object();
        memory.set(value, copy);
        return cloneProperties(value, copy, memory);
      case 'Function': case 'AsyncFunction': case 'GeneratorFunction': case 'AsyncGeneratorFunction':
        throw dataCloneError('Function object could not be cloned.');
      default:
        throw dataCloneError(kind + ' object could not be cloned.');
    }
    memory.set(value, copy);
    return copy;
  };
  const transferMemory = transfer => {
    const memory = new R.E.Map();
    for (const item of transfer) {
      if (R.host.kindOf(item) !== 'ArrayBuffer') throw dataCloneError('Transferable object could not be cloned.');
      if (R.host.bufferDetached(item)) throw dataCloneError('ArrayBuffer object could not be cloned.');
      const copy = new R.E.ArrayBuffer(item.byteLength);
      new R.E.Uint8Array(copy).set(new R.E.Uint8Array(item));
      R.host.transferBuffer(item, 0);
      memory.set(item, copy);
    }
    return memory;
  };
  const pageOrigin = () => R.profile.location ? R.profile.location.origin : (R.topRealm ? R.topRealm.pageOrigin() : '');
  // liveCollection 按 (owner, key) 缓存动态集合 Proxy，每次下标与枚举访问均切回创建者 Realm 重算当前 DOM 树
  const liveCollection = (owner, key, iface, compute) => {
    const ownerBrand = brandFor(owner);
    const cache = ownerBrand.live || (ownerBrand.live = new R.E.Map());
    if (cache.has(key)) return cache.get(key);
    const object = create(iface);
    const brand = brandFor(object);
    define(brand, 'items', { get: compute });
    const indexOf = property => typeof property === 'string' && /^(0|[1-9]\d*)$/.test(property) ? Number(property) : -1;
    const realm = R;
    const runCompute = () => { const prev = R; R = realm; try { return compute(); } finally { R = prev; } };
    const proxy = new R.E.Proxy(object, {
      get: (target, property, receiver) => { const index = indexOf(property); return index >= 0 ? runCompute()[index] : reflectGet(target, property, receiver); },
      has: (target, property) => { const index = indexOf(property); return index >= 0 ? index < runCompute().length : reflectHas(target, property); },
      ownKeys: target => [...runCompute().map((item, index) => String(index)), ...reflectOwnKeys(target)],
      getOwnPropertyDescriptor: (target, property) => {
        const index = indexOf(property);
        if (index < 0) return reflectDescriptor(target, property);
        const items = runCompute();
        return index < items.length ? { value: items[index], writable: false, enumerable: true, configurable: true } : undefined;
      },
    });
    R.brands.set(proxy, brand);
    cache.set(key, proxy);
    return proxy;
  };
  const cloneTree = (brand, deep) => {
    const clone = create(brand.iface, brand.values);
    const cloneBrand = brandFor(clone);
    Object.assign(cloneBrand, { tag: brand.tag, document: brand.document, attrs: brand.attrs ? new R.E.Map(brand.attrs) : null });
    for (const name of ['data', 'textContent', 'nodeValue', 'value', 'checked']) if (Object.prototype.hasOwnProperty.call(brand.over, name)) cloneBrand.over[name] = brand.over[name];
    if (deep) for (const child of childrenOf(brand)) insert(clone, cloneTree(brandFor(child), true), null);
    return clone;
  };
  const isCharacterData = brand => R.host.isA(brand.iface, 'CharacterData');
  const dataOf = brand => brand.over.data === undefined ? '' : String(brand.over.data);
  const textOf = brand => {
    if (isCharacterData(brand)) return dataOf(brand);
    let text = '';
    for (const child of childrenOf(brand)) {
      const childBrand = brandFor(child);
      if (childBrand.iface === 'Text' || childBrand.iface === 'CDATASection') text += dataOf(childBrand);
      else if (!isCharacterData(childBrand)) text += textOf(childBrand);
    }
    return text;
  };
  const setCharacterData = (brand, value) => Object.assign(brand.over, { data: value, nodeValue: value, textContent: value });
  const serializeChildren = brand => childrenOf(brand).map(child => serializeNode(child, brand)).join('');
  const serializeNode = (node, parentBrand) => {
    const brand = brandFor(node);
    if (R.host.isA(brand.iface, 'Element')) {
      const attributes = brand.attrs ? [...brand.attrs].map(([name, value]) => ' ' + name + '="' + escapeAttribute(String(value)) + '"').join('') : '';
      if (voidElements.has(brand.tag)) return '<' + brand.tag + attributes + '>';
      return '<' + brand.tag + attributes + '>' + serializeChildren(brand) + '</' + brand.tag + '>';
    }
    if (brand.iface === 'Text' || brand.iface === 'CDATASection') return parentBrand && rawTextElements.has(parentBrand.tag) ? dataOf(brand) : escapeText(dataOf(brand));
    if (brand.iface === 'Comment') return '<!--' + dataOf(brand) + '-->';
    if (brand.iface === 'DocumentType') return '<!DOCTYPE html>';
    return '';
  };
  const bytesOf = value => {
    const kind = R.host.kindOf(value);
    if (kind === 'ArrayBuffer') return new R.E.Uint8Array(value).slice();
    if (kind === 'TypedArray' || kind === 'DataView') return new R.E.Uint8Array(value.buffer, value.byteOffset, value.byteLength).slice();
    return null;
  };
  const utf8Encode = text => {
    const bytes = [];
    for (let index = 0; index < text.length; index++) {
      let code = text.charCodeAt(index);
      if (code >= 0xd800 && code <= 0xdbff && index + 1 < text.length && (text.charCodeAt(index + 1) & 0xfc00) === 0xdc00) code = 0x10000 + ((code - 0xd800) << 10) + (text.charCodeAt(++index) - 0xdc00);
      else if (code >= 0xd800 && code <= 0xdfff) code = 0xfffd;
      if (code < 0x80) bytes.push(code);
      else if (code < 0x800) bytes.push(0xc0 | (code >> 6), 0x80 | (code & 63));
      else if (code < 0x10000) bytes.push(0xe0 | (code >> 12), 0x80 | ((code >> 6) & 63), 0x80 | (code & 63));
      else bytes.push(0xf0 | (code >> 18), 0x80 | ((code >> 12) & 63), 0x80 | ((code >> 6) & 63), 0x80 | (code & 63));
    }
    return new R.E.Uint8Array(bytes);
  };
