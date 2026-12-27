  // storageArea 返回同 VM 内顶层与 iframe 共享的存储区，账户初始条目按键名排序写入
  const storageArea = brand => {
    const name = brand.area;
    if (!R.host.storage[name]) {
      const items = new R.E.Map();
      const restored = name === 'localStorage' ? R.profile.localStorage || {} : name === 'sessionStorage' ? R.profile.sessionStorage || {} : {};
      for (const key of Object.keys(restored).sort()) items.set(key, String(restored[key]));
      R.host.storage[name] = { items, table: null, used: 0, snapshot: name === 'localStorage' };
    }
    return R.host.storage[name];
  };
  // storageTable 返回当前 PLDHashTable 键表；area.used 单位为 ms
  // localStorage 对应 Firefox LSNG 快照，空闲满 5000 ms 后按存储区顺序重建；sessionStorage 常驻不重建
  const storageTable = area => {
    const now = Date.now();
    if (!area.table || (area.snapshot && now - area.used >= 5000)) {
      area.table = keyTable(3);
      for (const key of area.items.keys()) tableAdd(area.table, key);
    }
    area.used = now;
    return area.table;
  };
  const storageKeys = area => storageTable(area).keys.filter(key => key !== null);
  const storageSet = (area, key, value) => {
    const table = storageTable(area);
    if (!area.items.has(key)) tableAdd(table, key);
    area.items.set(key, value);
  };
  const storageRemove = (area, key) => {
    const table = storageTable(area);
    if (!area.items.has(key)) return;
    tableRemove(table, key);
    area.items.delete(key);
  };
  const domString = value => {
    if (typeof value === 'symbol') throw new R.E.TypeError("can't convert symbol to string");
    return String(value);
  };
  const requireArguments = (member, args, count) => {
    if (args.length < count) throw new R.E.TypeError(member + ': At least ' + count + (count === 1 ? ' argument' : ' arguments') + ' required, but only ' + args.length + ' passed');
  };
  // storageProxy 为 Storage 提供 WebIDL 命名属性代理，ownKeys 先按 PLDHashTable 槽位顺序输出可见存储键再接自有键
  function storageProxy(target, brand) {
    const realm = R;
    const named = key => {
      if (typeof key !== 'string') return false;
      const area = storageArea(brand);
      storageTable(area);
      if (!area.items.has(key) || hasOwn(target, key)) return false;
      const proto = reflectPrototype(target);
      return proto === null || !reflectHas(proto, key);
    };
    const proxy = new R.E.Proxy(target, {
      get(target, key, receiver) { const p = R; R = realm; try { return named(key) ? storageArea(brand).items.get(key) : reflectGet(target, key, receiver); } finally { R = p; } },
      has(target, key) { const p = R; R = realm; try { return named(key) || reflectHas(target, key); } finally { R = p; } },
      getOwnPropertyDescriptor(target, key) { const p = R; R = realm; try { return named(key) ? { value: storageArea(brand).items.get(key), writable: true, enumerable: true, configurable: true } : reflectDescriptor(target, key); } finally { R = p; } },
      defineProperty(target, key, descriptor) {
        const p = R; R = realm;
        try {
          if (typeof key !== 'string' || hasOwn(target, key)) return reflectDefine(target, key, descriptor);
          if (!('value' in descriptor) && !('writable' in descriptor)) throw new R.E.TypeError("can't define a getter/setter for element '" + JSON.stringify(key) + "' of Storage object");
          storageSet(storageArea(brand), key, domString(descriptor.value));
          return true;
        } finally { R = p; }
      },
      deleteProperty(target, key) { const p = R; R = realm; try { if (!named(key)) return reflectDelete(target, key); storageRemove(storageArea(brand), key); return true; } finally { R = p; } },
      ownKeys(target) { const p = R; R = realm; try { return storageKeys(storageArea(brand)).filter(named).concat(reflectOwnKeys(target)); } finally { R = p; } },
      preventExtensions() { throw new realm.E.TypeError("can't prevent extensions on this object"); },
    });
    R.brands.set(proxy, brand);
    return proxy;
  }
  Object.assign(methods, {
    'EventTarget.addEventListener': function (brand, [type, listener, options]) {
      const name = String(type);
      const parsed = listenerOptions(options);
      if (listener == null) return;
      if (parsed.signal && brandFor(parsed.signal).over.aborted) return;
      const list = listenersOf(brand).get(name) || [];
      if (list.some(entry => !entry.handler && entry.listener === listener && entry.capture === parsed.capture)) return;
      const entry = { listener, capture: parsed.capture, once: parsed.once, passive: parsed.passive === null ? defaultPassive(this, name) : parsed.passive, removed: false };
      listenersOf(brand).set(name, [...list, entry]);
      R.listenerCounts[name] = (R.listenerCounts[name] || 0) + 1;
      if (parsed.signal) { const realm = R; onAbort(parsed.signal, () => { const p = R; R = realm; try { removeListener(brand, name, entry); } finally { R = p; } }); }
    },
    'EventTarget.removeEventListener': (brand, [type, listener, options]) => {
      const name = String(type);
      const capture = captureOption(options);
      const entry = (listenersOf(brand).get(name) || []).find(item => !item.handler && item.listener === listener && item.capture === capture);
      if (entry) removeListener(brand, name, entry);
    },
    'EventTarget.dispatchEvent': function (brand, [event]) { brandOf(event, 'Event', 'dispatchEvent'); return dispatch(this, event); },
    'Node.appendChild': function (brand, [node]) { return insert(this, node, null); },
    'Node.insertBefore': function (brand, [node, before]) { return insert(this, node, before || null); },
    'Node.removeChild': function (brand, [node]) { detach(node); return node; },
    'Node.replaceChild': function (brand, [node, old]) { insert(this, node, old); detach(old); return old; },
    'Node.contains': function (brand, [node]) { if (node === this) return true; return walk(this, child => child === node); },
    'Node.hasChildNodes': brand => childrenOf(brand).length > 0,
    'Node.cloneNode': function (brand, [deep]) { return cloneTree(brand, Boolean(deep)); },
    'Element.remove': function () { detach(this); },
    'Element.append': function (brand, nodes) { for (const node of nodes) insert(this, typeof node === 'string' ? R.api.singleton('document').createTextNode(node) : node, null); },
    'Element.prepend': function (brand, nodes) { for (const node of nodes.reverse()) insert(this, typeof node === 'string' ? R.api.singleton('document').createTextNode(node) : node, childrenOf(brand)[0] || null); },
    'Element.getAttribute': (brand, [name]) => attribute(brand, String(name).toLowerCase()),
    'Element.setAttribute': function (brand, [name, value]) {
      const key = String(name).toLowerCase();
      const text = String(value);
      (brand.attrs || (brand.attrs = new R.E.Map())).set(key, text);
      if (brand.iface === 'HTMLImageElement' && key === 'src') trustedImage(this, brand, text);
    },
    'Element.removeAttribute': (brand, [name]) => {
      const key = String(name).toLowerCase();
      if (brand.attrs) brand.attrs.delete(key);
      if (brand.iface === 'HTMLImageElement' && key === 'src') {
        brand.imageLoadSeq = (brand.imageLoadSeq || 0) + 1;
        Object.assign(brand.over, { complete: true, currentSrc: '', naturalWidth: 0, naturalHeight: 0 });
      }
    },
    'Element.hasAttribute': (brand, [name]) => Boolean(brand.attrs && brand.attrs.has(String(name).toLowerCase())),
    'Element.getAttributeNames': brand => brand.attrs ? R.E.Array.from(brand.attrs.keys()) : new R.E.Array(),
    'Element.matches': function (brand, [selector]) { return matchesParsedSelector(this, parseSelector(String(selector), 'Element.matches')); },
    'Element.closest': function (brand, [selector]) {
      const parsed = parseSelector(String(selector), 'Element.closest');
      for (let node = this; node; node = brandFor(node)?.parent || null) {
        if (matchesParsedSelector(node, parsed)) return node;
      }
      return null;
    },
    'Element.getElementsByTagName': function (brand, [name]) {
      const tag = String(name);
      const lower = tag.toLowerCase();
      return liveCollection(this, 'tag:' + tag, 'HTMLCollection', () => descendants(this, node => isElement(node) && (tag === '*' || brandFor(node).tag === lower)));
    },
    'Element.getElementsByClassName': function (brand, [name]) {
      const text = String(name);
      const classes = text.split(/[ \t\n\f\r]+/).filter(Boolean);
      return liveCollection(this, 'class:' + text, 'HTMLCollection', () => classes.length ? descendants(this, node => isElement(node) && classes.every(item => String(attribute(brandFor(node), 'class') || '').split(/[ \t\n\f\r]+/).includes(item))) : []);
    },
    'Element.querySelector': function (brand, [selector]) { return queryFirst(this, selector, 'Element.querySelector'); },
    'Element.querySelectorAll': function (brand, [selector]) { return queryAll(this, selector, 'Element.querySelectorAll'); },
    'Element.getBoundingClientRect': function () { return rect('DOMRect', layoutRect(this)); },
    'HTMLElement.click': function () {
      const event = create('PointerEvent');
      Object.assign(brandFor(event).over, { type: 'click', bubbles: true, cancelable: true, composed: true, detail: 0, view: null, pointerId: -1, pointerType: '', width: 1, height: 1, pressure: 0, isPrimary: true, altitudeAngle: Math.PI / 2, azimuthAngle: 0, timeStamp: R.host.performanceNow() });
      dispatch(this, event);
    },
    'IntersectionObserver.observe': function (brand, [target]) {
      brandOf(target, 'Element', 'observe');
      if (!brand.targets.includes(target)) brand.targets.push(target);
      const observer = this;
      const realm = R; R.host.queueTask(16, () => { const p = R; R = realm; try { if (brand.targets.includes(target)) brand.callback.call(observer, intersectionEntries([target]), observer); } finally { R = p; } });
    },
    'IntersectionObserver.unobserve': (brand, [target]) => { brand.targets = brand.targets.filter(item => item !== target); },
    'IntersectionObserver.disconnect': brand => { brand.targets = []; },
    'IntersectionObserver.takeRecords': () => new R.E.Array(),
    'Element.getClientRects': () => collection('DOMRectList', []),
    'Document.createElement': function (brand, [name]) { return elementFor(this, name); },
    'Document.createElementNS': function (brand, [, name]) { return elementFor(this, name); },
    'Document.createTextNode': function (brand, [data]) { const node = create('Text'); brandFor(node).over.data = String(data); brandFor(node).over.textContent = String(data); brandFor(node).over.nodeValue = String(data); brandFor(node).document = this; return node; },
    'Document.createComment': function (brand, [data]) { const node = create('Comment'); brandFor(node).over.data = String(data); brandFor(node).document = this; return node; },
    'Document.createDocumentFragment': function () { const node = create('DocumentFragment'); brandFor(node).document = this; return node; },
    'Document.createEvent': (brand, [type]) => {
      const iface = eventInterfaces[String(type).toLowerCase()];
      if (!iface || !hasInterface(iface)) throw domException('Operation is not supported', 'NotSupportedError');
      const event = create(iface);
      brandFor(event).over.timeStamp = R.g.performance ? R.g.performance.now() : 0;
      return event;
    },
    'Document.createRange': () => create('Range'),
    'Document.getElementById': function (brand, [id]) { let found = null; walk(this, node => { if (isElement(node) && attribute(brandFor(node), 'id') === String(id)) { found = node; return true; } }); return found; },
    'Document.getElementsByTagName': function (brand, args) { return methods['Element.getElementsByTagName'].call(this, brand, args); },
    'Document.getElementsByClassName': function (brand, args) { return methods['Element.getElementsByClassName'].call(this, brand, args); },
    'Document.querySelector': function (brand, [selector]) { return queryFirst(this, selector, 'Document.querySelector'); },
    'Document.querySelectorAll': function (brand, [selector]) { return queryAll(this, selector, 'Document.querySelectorAll'); },
    'DocumentFragment.querySelector': function (brand, [selector]) { return queryFirst(this, selector, 'DocumentFragment.querySelector'); },
    'DocumentFragment.querySelectorAll': function (brand, [selector]) { return queryAll(this, selector, 'DocumentFragment.querySelectorAll'); },
    'Document.hasFocus': () => Boolean(R.profile.hasFocus),
    'Event.initEvent': (brand, [type, bubbles, cancelable]) => { brand.over.type = String(type); brand.over.bubbles = Boolean(bubbles); brand.over.cancelable = Boolean(cancelable); },
    'UIEvent.initUIEvent': (brand, [type, bubbles, cancelable, view, detail]) => { Object.assign(brand.over, { type: String(type), bubbles: Boolean(bubbles), cancelable: Boolean(cancelable), view: view === undefined ? null : view, detail: Number(detail) || 0 }); },
    'MouseEvent.initMouseEvent': (brand, args) => {
      const names = ['type', 'bubbles', 'cancelable', 'view', 'detail', 'screenX', 'screenY', 'clientX', 'clientY', 'ctrlKey', 'altKey', 'shiftKey', 'metaKey', 'button', 'relatedTarget'];
      names.forEach((name, index) => { if (index < args.length) brand.over[name] = coerceLike(brand.values[name], args[index]); });
    },
    'Event.preventDefault': brand => cancelEvent(brand),
    'Event.stopPropagation': brand => { brand.stop = true; },
    'Event.stopImmediatePropagation': brand => { brand.stop = true; brand.stopImmediate = true; },
    'Event.composedPath': brand => brand.path ? R.E.Array.from(brand.path) : new R.E.Array(),
    'IdleDeadline.timeRemaining': brand => brand.remaining(),
    'NodeList.item': (brand, [index]) => brand.items ? brand.items[index >>> 0] ?? null : null,
    'HTMLCollection.item': (brand, [index]) => brand.items ? brand.items[index >>> 0] ?? null : null,
    'HTMLCollection.namedItem': (brand, [name]) => { const key = String(name); return key && brand.items ? brand.items.find(node => attribute(brandFor(node), 'id') === key || attribute(brandFor(node), 'name') === key) ?? null : null; },
    'AbortController.abort': (brand, [reason]) => abortSignal(brand.over.signal, reason),
    'AbortSignal.throwIfAborted': brand => { if (brand.over.aborted) throw brand.over.reason; },
    'AbortSignal.abort:static': (brand, [reason]) => { const signal = newSignal(); Object.assign(brandFor(signal).over, { aborted: true, reason: reason === undefined ? domException('The operation was aborted. ', 'AbortError') : reason }); return signal; },
    'AbortSignal.timeout:static': (brand, [milliseconds]) => { const signal = newSignal(); const realm = R; R.host.queueTask(Number(milliseconds), () => { const p = R; R = realm; try { abortSignal(signal, domException('The operation timed out.', 'TimeoutError')); } finally { R = p; } }); return signal; },
    'AbortSignal.any:static': (brand, [signals]) => {
      const sources = [...signals];
      const signal = newSignal();
      const aborted = sources.find(source => brandFor(source).over.aborted);
      if (aborted) {
        Object.assign(brandFor(signal).over, { aborted: true, reason: brandFor(aborted).over.reason });
        return signal;
      }
      const realm = R; for (const source of sources) onAbort(source, () => { const p = R; R = realm; try { abortSignal(signal, brandFor(source).over.reason); } finally { R = p; } });
      return signal;
    },
    'Storage.getItem': (brand, args) => { requireArguments('Storage.getItem', args, 1); const area = storageArea(brand); const key = domString(args[0]); storageTable(area); return area.items.has(key) ? area.items.get(key) : null; },
    'Storage.setItem': (brand, args) => { requireArguments('Storage.setItem', args, 2); storageSet(storageArea(brand), domString(args[0]), domString(args[1])); },
    'Storage.removeItem': (brand, args) => { requireArguments('Storage.removeItem', args, 1); storageRemove(storageArea(brand), domString(args[0])); },
    'Storage.key': (brand, args) => { requireArguments('Storage.key', args, 1); const keys = storageKeys(storageArea(brand)); const index = args[0] >>> 0; return index < keys.length ? keys[index] : null; },
    'Storage.clear': brand => { const area = storageArea(brand); storageTable(area); area.items.clear(); area.table = keyTable(3); },
    'Location.toString': function (brand) { return readValue(this, brand, 'href'); },
    'Location.valueOf': function () { return this; },
    'Location.assign': () => {},
    'Location.replace': () => {},
    'Location.reload': () => {},
    'Permissions.query': (brand, [descriptor]) => { const status = create('PermissionStatus'); brandFor(status).over.name = String(descriptor && descriptor.name); brandFor(status).over.state = 'prompt'; return R.E.Promise.resolve(status); },
    'Navigator.javaEnabled': () => false,
    'Navigator.taintEnabled': () => false,
    'Navigator.getGamepads': () => new R.E.Array(),
    'Navigator.sendBeacon': () => true,
    'Performance.now': brand => (brand.performanceNow || R.host.performanceNow)(),
    // *.toJSON 为 WebIDL 默认 toJSON：按基类到子类顺序收集声明了 toJSON 的各级接口 getter
    // 原始值、带 toJSON 方法的对象及这类对象的数组原样收入，on<type> 事件处理属性与其他对象跳过
    '*.toJSON': function (brand) {
      const chain = [];
      for (let current = brand.iface; current && !ES.has(current); current = R.shape.interfaces.parents[current]) chain.unshift(current);
      const json = value => value === null || typeof value === 'string' || typeof value === 'number' || typeof value === 'boolean' || (value && typeof value.toJSON === 'function') ? value : undefined;
      const result = new R.E.Object();
      for (const iface of chain) {
        if (!hasInterface(iface) || !R.shape.members(iface).some(entry => entry.n === 'toJSON')) continue;
        for (const entry of R.shape.members(iface)) {
          if (entry.k !== 'a' || !entry.g || /^on[a-z]/.test(entry.n)) continue;
          const value = read(this, brand, entry.n, iface);
          const converted = Array.isArray(value) ? R.E.Array.from(value, json) : json(value);
          if (converted !== undefined && !(Array.isArray(converted) && converted.includes(undefined))) result[entry.n] = converted;
        }
      }
      return result;
    },
    'Performance.getEntries': () => navigationEntries(),
    'Performance.getEntriesByType': (brand, [type]) => String(type) === 'navigation' ? navigationEntries() : new R.E.Array(),
    'Performance.getEntriesByName': (brand, [name]) => R.E.Array.from(navigationEntries().filter(entry => readValue(entry, brandFor(entry), 'name') === String(name))),
    'HTMLCanvasElement.getContext': function (brand, [type]) { if (String(type) !== '2d') return null; if (!brand.context2d) { brand.context2d = create('CanvasRenderingContext2D'); brandFor(brand.context2d).over.canvas = this; } return brand.context2d; },
    'Window.getComputedStyle': () => create('CSSStyleProperties', R.shape.defaults.CSSStyleProperties),
    'Window.matchMedia': (brand, [query]) => {
      const list = create('MediaQueryList');
      Object.assign(brandFor(list).over, evaluateMediaQuery(String(query)));
      return list;
    },
    'Window.getSelection': () => R.api.singleton('selection') || create('Selection'),
    // requestAnimationFrame 时间戳对齐账户刷新率周期 R.frameMs 与每页共享相位 R.framePhase 且单调递增（单位 ms，保留 2 位小数）
    'Window.requestAnimationFrame': (brand, [callback]) => {
      const frame = R.frameMs;
      const now = R.host.performanceNow();
      const next = Math.max(Math.floor((now - R.framePhase) / frame) * frame + R.framePhase + frame, R.animationFrameTime + frame);
      const handle = ++R.animationHandle;
      getAnimationCallbacks().add(handle);
      const realm = R; R.host.queueTask(Math.max(0, Math.ceil(next - now)), () => { const p = R; R = realm; try { if (getAnimationCallbacks().delete(handle)) { R.animationFrameTime = next; callback(Math.round(next * 100) / 100); } } finally { R = p; } });
      return handle;
    },
    'Window.cancelAnimationFrame': (brand, [id]) => { getAnimationCallbacks().delete(id); },
    // postMessage 支持 (msg, targetOrigin, transfer) 与 (msg, options) 两种重载，须先校验 origin 语法并完成克隆与 transfer
    // targetOrigin 匹配时排 0 ms 任务派发可信 MessageEvent，source 取调用方 Realm 窗口 incumbent()
    'Window.postMessage': function (brand, args) {
      const [message, second, third] = args;
      let targetOrigin = '/';
      let transfer = [];
      if (args.length >= 3 || (second !== undefined && second !== null && typeof second !== 'object' && typeof second !== 'function')) {
        targetOrigin = String(second);
        if (third !== undefined) transfer = [...third];
      } else if (second !== undefined && second !== null) {
        if (second.targetOrigin !== undefined) targetOrigin = String(second.targetOrigin);
        if (second.transfer !== undefined) transfer = [...second.transfer];
      }
      const origin = pageOrigin();
      let accepted = true;
      if (targetOrigin !== '*' && targetOrigin !== '/') {
        const parsed = urlOrigin(targetOrigin);
        if (parsed === null) throw domException('An invalid or illegal string was specified', 'SyntaxError');
        accepted = parsed === origin;
      }
      const data = cloneValue(message, transferMemory(transfer));
      if (!accepted) return;
      const source = R.host.incumbent();
      const realm = R; R.host.queueTask(0, () => {
        const p = R; R = realm;
        try {
          const event = create('MessageEvent');
          Object.assign(brandFor(event).over, { type: 'message', data, origin, lastEventId: '', source, ports: Object.freeze(new R.E.Array()), isTrusted: true, bubbles: false, cancelable: false, timeStamp: R.host.performanceNow() });
          dispatch(R.g, event);
        } finally { R = p; }
      });
    },
    'Window.structuredClone': (brand, [value, options]) => cloneValue(value, transferMemory(options && options.transfer !== undefined ? [...options.transfer] : [])),
    'TrustedTypePolicyFactory.createPolicy': (brand, [name, rules]) => { const policy = create('TrustedTypePolicy'); brandFor(policy).rules = rules || {}; brandFor(policy).over.name = String(name); return policy; },
    'TrustedTypePolicyFactory.isHTML': (brand, [value]) => Boolean(value && brandFor(value) && brandFor(value).iface === 'TrustedHTML'),
    'TrustedTypePolicyFactory.isScript': (brand, [value]) => Boolean(value && brandFor(value) && brandFor(value).iface === 'TrustedScript'),
    'TrustedTypePolicyFactory.isScriptURL': (brand, [value]) => Boolean(value && brandFor(value) && brandFor(value).iface === 'TrustedScriptURL'),
    'TrustedTypePolicy.createHTML': (brand, args) => trusted(brand, 'createHTML', 'TrustedHTML', args),
    'TrustedTypePolicy.createScript': (brand, args) => trusted(brand, 'createScript', 'TrustedScript', args),
    'TrustedTypePolicy.createScriptURL': (brand, args) => trusted(brand, 'createScriptURL', 'TrustedScriptURL', args),
    'TrustedHTML.toString': brand => brand.text === undefined ? '' : brand.text,
    'TrustedHTML.toJSON': brand => brand.text,
    'TrustedScript.toString': brand => brand.text,
    'TrustedScript.toJSON': brand => brand.text,
    'TrustedScriptURL.toString': brand => brand.text,
    'TrustedScriptURL.toJSON': brand => brand.text,
    'Window.focus': () => {},
    'Element.requestFullscreen': () => R.E.Promise.reject(new R.E.TypeError('Fullscreen request denied')),
    'Element.mozRequestFullScreen': () => R.E.Promise.reject(new R.E.TypeError('Fullscreen request denied')),
    'Element.requestPointerLock': () => R.E.Promise.reject(domException('The document is not focused.', 'WrongDocumentError')),
    'Document.exitFullscreen': () => R.E.Promise.reject(new R.E.TypeError('Not in fullscreen mode')),
    'Document.mozCancelFullScreen': () => R.E.Promise.reject(new R.E.TypeError('Not in fullscreen mode')),
    'Document.hasStorageAccess': () => R.E.Promise.resolve(true),
    'Document.requestStorageAccess': () => R.E.Promise.resolve(undefined),
    'WakeLock.request': () => {
      const sentinel = create('WakeLockSentinel');
      Object.assign(brandFor(sentinel).over, { released: false, type: 'screen', onrelease: null });
      return R.E.Promise.resolve(sentinel);
    },
    'WakeLockSentinel.release': function (brand) {
      if (!brand.over.released) {
        brand.over.released = true;
        const event = create('Event');
        Object.assign(brandFor(event).over, { type: 'release', isTrusted: true, timeStamp: R.host.performanceNow() });
        dispatch(this, event);
      }
      return R.E.Promise.resolve(undefined);
    },
    'CookieStore.get': (brand, args) => {
      if (args.length === 0) return R.E.Promise.reject(new R.E.TypeError('CookieStore.get: CookieStoreGetOptions must not be empty'));
      const name = args[0] !== null && typeof args[0] === 'object' ? String(args[0].name) : String(args[0]);
      return R.E.Promise.resolve(cookieItems().find(item => item.name === name) || null);
    },
    'CookieStore.getAll': (brand, args) => {
      const name = args.length === 0 || args[0] === undefined ? undefined : args[0] !== null && typeof args[0] === 'object' ? args[0].name : String(args[0]);
      return R.E.Promise.resolve(R.E.Array.from(cookieItems().filter(item => name === undefined || item.name === String(name))));
    },
    'GPU.requestAdapter': () => R.E.Promise.resolve(null),
    'MediaDevices.enumerateDevices': () => R.E.Promise.resolve(R.E.Array.from(R.profile.mediaInputs, kind => {
      const device = create('MediaDeviceInfo');
      Object.assign(brandFor(device).over, { deviceId: '', kind, label: '', groupId: '' });
      return device;
    })),
    'MediaDevices.getUserMedia': (brand, [constraints]) => {
      if (!constraints || (!constraints.audio && !constraints.video)) return R.E.Promise.reject(new R.E.TypeError('audio and/or video is required'));
      return pending();
    },
    'MediaDevices.getDisplayMedia': () => R.E.Promise.reject(domException('getDisplayMedia requires transient activation from a user gesture.', 'InvalidStateError')),
    'MediaDevices.selectAudioOutput': () => R.E.Promise.reject(domException('selectAudioOutput requires transient user activation.', 'InvalidStateError')),
    'StorageManager.persisted': () => R.E.Promise.resolve(false),
    'StorageManager.estimate': () => R.E.Promise.resolve(Object.assign(new R.E.Object(), { quota: 10737418240, usage: 0 })),
    'StorageManager.getDirectory': () => {
      const handle = create('FileSystemDirectoryHandle');
      Object.assign(brandFor(handle).over, { kind: 'directory', name: '' });
      return R.E.Promise.resolve(handle);
    },
    'Scheduler.yield': () => new R.E.Promise(resolve => R.host.queueTask(0, () => resolve(undefined))),
    'Scheduler.postTask': (brand, [callback, options]) => {
      if (typeof callback !== 'function') throw new R.E.TypeError('Scheduler.postTask: Argument 1 is not callable.');
      const delay = options && options.delay > 0 ? Number(options.delay) : 0;
      return new R.E.Promise((resolve, reject) => R.host.queueTask(delay, () => {
        try { resolve(callback()); } catch (error) { reject(error); }
      }));
    },
    'IDBFactory.databases': () => R.E.Promise.resolve(new R.E.Array()),
    'ServiceWorkerContainer.getRegistration': () => R.E.Promise.resolve(undefined),
    'ServiceWorkerContainer.getRegistrations': () => R.E.Promise.resolve(new R.E.Array()),
    'LockManager.query': () => R.E.Promise.resolve(Object.assign(new R.E.Object(), { held: new R.E.Array(), pending: new R.E.Array() })),
    'CredentialsContainer.get': () => R.E.Promise.reject(domException('CredentialsContainer request is not supported.', 'NotSupportedError')),
    'CredentialsContainer.create': () => R.E.Promise.reject(domException('CredentialsContainer request is not supported.', 'NotSupportedError')),
    'CredentialsContainer.preventSilentAccess': () => R.E.Promise.resolve(undefined),
    'CacheStorage.keys': () => R.E.Promise.resolve(new R.E.Array()),
    'CacheStorage.has': () => R.E.Promise.resolve(false),
    'CacheStorage.match': () => R.E.Promise.resolve(undefined),
    'CacheStorage.delete': () => R.E.Promise.resolve(false),
    'Response.error:static': () => {
      const response = constructors.Response([null, { status: 200 }]);
      Object.assign(brandFor(response).over, { type: 'error', status: 0, ok: false, statusText: '' });
      return response;
    },
    'Response.json:static': (brand, [data, init]) => {
      const text = R.E.JSON.stringify(data);
      if (text === undefined) throw new R.E.TypeError('Response.json: Value could not be serialized as JSON.');
      const supplied = headerList(newHeaders(init && init.headers)).some(([name]) => name === 'content-type');
      const response = constructors.Response([text, init]);
      if (!supplied) {
        const headers = brandFor(response).over.headers;
        brandFor(headers).list = headerList(headers).filter(([name]) => name !== 'content-type');
        headerList(headers).push(['content-type', 'application/json']);
      }
      return response;
    },
    'Notification.requestPermission:static': (brand, [callback]) => {
      if (typeof callback === 'function') R.host.queueTask(0, () => callback('default'));
      return R.E.Promise.resolve('default');
    },
    'Clipboard.read': () => R.E.Promise.reject(domException('Clipboard read request was blocked due to lack of user activation.', 'NotAllowedError')),
    'Clipboard.readText': () => R.E.Promise.reject(domException('Clipboard read request was blocked due to lack of user activation.', 'NotAllowedError')),
    'Blob.text': brand => R.E.Promise.resolve(bodyText(brand.bytes || new R.E.Uint8Array(0))),
    'Blob.arrayBuffer': brand => R.E.Promise.resolve((brand.bytes || new R.E.Uint8Array(0)).slice().buffer),
    'Blob.bytes': brand => R.E.Promise.resolve((brand.bytes || new R.E.Uint8Array(0)).slice()),
    'Blob.slice': (brand, [start, end, contentType]) => {
      const bytes = brand.bytes || new R.E.Uint8Array(0);
      const size = bytes.length;
      const clamp = (value, fallback) => { if (value === undefined) return fallback; const number = Math.trunc(Number(value)) || 0; return number < 0 ? Math.max(size + number, 0) : Math.min(number, size); };
      const from = clamp(start, 0);
      const to = clamp(end, size);
      const blob = blobFromParts('Blob', [bytes.slice(from, Math.max(from, to))], contentType);
      return blob;
    },
    'Response.text': (brand, args) => { const realm = R; return consumeBody(brand, 'Response', 'text').then(bytes => { const p = R; R = realm; try { return bodyText(bytes); } finally { R = p; } }); },
    'Response.json': (brand, args) => { const realm = R; return consumeBody(brand, 'Response', 'json').then(bytes => { const p = R; R = realm; try { return R.E.JSON.parse(bodyText(bytes)); } finally { R = p; } }); },
    'Response.arrayBuffer': (brand, args) => consumeBody(brand, 'Response', 'arrayBuffer').then(bytes => bytes.slice().buffer),
    'Response.bytes': (brand, args) => consumeBody(brand, 'Response', 'bytes').then(bytes => bytes.slice()),
    'Response.blob': (brand, args) => { const realm = R; return consumeBody(brand, 'Response', 'blob').then(bytes => { const p = R; R = realm; try { const type = brand.over.headers ? methods['Headers.get'](brandFor(brand.over.headers), ['content-type']) : null; return blobFromParts('Blob', [bytes], type === null ? '' : type); } finally { R = p; } }); },
    'URL.toString': brand => brand.url.href,
    'URL.toJSON': brand => brand.url.href,
    'URL.parse:static': (brand, [input, base]) => { const [record] = parseURLRecord(input, base); return record === null ? null : newURL(record); },
    'URL.canParse:static': (brand, [input, base]) => parseURLRecord(input, base)[0] !== null,
    'URL.createObjectURL:static': (brand, [object]) => {
      const target = R.host.brandCheck(object, 'Blob');
      if (!target) throw new R.E.TypeError('URL.createObjectURL: Argument 1 could not be converted to any of: Blob, MediaSource.');
      const url = 'blob:' + pageOrigin() + '/' + R.host.randomUUID();
      R.host.blobURLs.set(url, { bytes: target.bytes || new R.E.Uint8Array(0), type: String(target.over.type || '') });
      return url;
    },
    'URL.revokeObjectURL:static': (brand, [url]) => { R.host.blobURLs.delete(String(url)); },
    'URLSearchParams.append': (brand, [name, value]) => { brand.list.push([String(name), String(value)]); updateQuery(brand); },
    'URLSearchParams.delete': (brand, [name, value]) => {
      const key = String(name);
      brand.list = brand.list.filter(([item, itemValue]) => item !== key || (value !== undefined && itemValue !== String(value)));
      updateQuery(brand);
    },
    'URLSearchParams.get': (brand, [name]) => { const pair = brand.list.find(([item]) => item === String(name)); return pair ? pair[1] : null; },
    'URLSearchParams.getAll': (brand, [name]) => R.E.Array.from(brand.list.filter(([item]) => item === String(name)), ([, value]) => value),
    'URLSearchParams.has': (brand, [name, value]) => brand.list.some(([item, itemValue]) => item === String(name) && (value === undefined || itemValue === String(value))),
    'URLSearchParams.set': (brand, [name, value]) => {
      const key = String(name);
      const index = brand.list.findIndex(([item]) => item === key);
      if (index < 0) brand.list.push([key, String(value)]);
      else brand.list = brand.list.filter(([item], position) => item !== key || position === index).map((pair, position) => position === index ? [key, String(value)] : pair);
      updateQuery(brand);
    },
    'URLSearchParams.sort': brand => {
      brand.list = brand.list.map((pair, index) => [pair, index]).sort(([a, i], [b, j]) => a[0] < b[0] ? -1 : a[0] > b[0] ? 1 : i - j).map(([pair]) => pair);
      updateQuery(brand);
    },
    'URLSearchParams.toString': brand => serializeQuery(brand.list),
    'Crypto.getRandomValues': (brand, [array]) => {
      if (array === null || typeof array !== 'object') throw new R.E.TypeError('Crypto.getRandomValues: Argument 1 is not an object.');
      if (!integerArrays.has(typedArrayTag.call(array))) throw domException('The type of an object is incompatible with the expected type of the parameter associated to the object', 'TypeMismatchError');
      if (array.byteLength > 65536) throw domException('Crypto.getRandomValues: getRandomValues can only generate maximum 65536 bytes', 'QuotaExceededError');
      new R.E.Uint8Array(array.buffer, array.byteOffset, array.byteLength).set(new R.E.Uint8Array(R.host.randomBytes(array.byteLength)));
      return array;
    },
    'Crypto.randomUUID': () => R.host.randomUUID(),
    'Headers.get': (brand, [name]) => { const key = String(name).toLowerCase(); const values = (brand.list || []).filter(([item]) => item === key).map(([, value]) => value); return values.length ? values.join(', ') : null; },
    'Headers.has': (brand, [name]) => (brand.list || []).some(([item]) => item === String(name).toLowerCase()),
    'Headers.set': (brand, [name, value]) => { const key = String(name).toLowerCase(); brand.list = (brand.list || []).filter(([item]) => item !== key); brand.list.push([key, String(value).trim()]); },
    'Headers.append': (brand, [name, value]) => { (brand.list || (brand.list = [])).push([String(name).toLowerCase(), String(value).trim()]); },
    'Headers.delete': (brand, [name]) => { const key = String(name).toLowerCase(); brand.list = (brand.list || []).filter(([item]) => item !== key); },
    'SubtleCrypto.digest': (brand, [algorithm, data]) => {
      const bytes = bytesOf(data);
      if (bytes === null) return R.E.Promise.reject(new R.E.TypeError('SubtleCrypto.digest: Argument 2 could not be converted to any of: ArrayBufferView, ArrayBuffer.'));
      const name = String(algorithm !== null && typeof algorithm === 'object' ? algorithm.name : algorithm).toUpperCase();
      if (!digestNames[name]) return R.E.Promise.reject(domException('Operation is not supported', 'NotSupportedError'));
      const raw = R.host.digest(digestNames[name], bytes.buffer);
      const copy = new R.E.Uint8Array(raw.byteLength);
      copy.set(new R.E.Uint8Array(raw));
      return R.E.Promise.resolve(copy.buffer);
    },
    'TextEncoder.encode': (brand, [text]) => utf8Encode(text === undefined ? '' : String(text)),
    'TextEncoder.encodeInto': (brand, [text, target]) => {
      const source = String(text);
      let read = 0, written = 0;
      for (const character of source) {
        const encoded = utf8Encode(character);
        if (written + encoded.length > target.length) break;
        target.set(encoded, written);
        written += encoded.length;
        read += character.length;
      }
      return Object.assign(new R.E.Object(), { read, written });
    },
    'TextDecoder.decode': (brand, [input, options]) => {
      const bytes = input === undefined ? new R.E.Uint8Array(0) : bytesOf(input);
      const stream = Boolean(options && options.stream);
      let text;
      if (brand.over.encoding === 'utf-8') text = utf8Decode(bytes, brand.state, stream, brand.over.fatal);
      else {
        text = R.host.decodeText(brand.over.encoding, bytes.buffer, brand.over.fatal);
        if (text === null) throw new R.E.TypeError('TextDecoder.decode: Decoding failed.');
      }
      if (!brand.over.ignoreBOM && !brand.bomSeen && text.length > 0) {
        brand.bomSeen = true;
        if (text.charCodeAt(0) === 0xfeff) text = text.slice(1);
      }
      if (!stream) brand.bomSeen = false;
      return text;
    },
    'Window.blur': () => {},
  });
  for (const field of urlFields) {
    getters['URL.' + field] = brand => brand.url[field];
    if (field !== 'origin') setters['URL.' + field] = (brand, value) => setURLField(brand, field, value);
  }
  getters['URL.searchParams'] = brand => brand.params;
  getters['URLSearchParams.size'] = brand => brand.list.length;
