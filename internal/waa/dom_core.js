// dom.js 按 Firefox 形状表为单个 Realm 生成 Window、WebIDL 接口对象、原型链与宿主实例
// 共享边界：外层无状态常量、算法与成员派发表在分片内仅创建一次；通过模块级指针 R 切换活动 Realm，各 Realm 独占原型、构造器与单例表
(() => {
  'use strict';
  // ES 为 SpiderMonkey 原生内建构造器集合，直接复用引擎自身实现而非生成 WebIDL 包装类
  const ES = new Set(['Object', 'Function', 'Array', 'Boolean', 'Date', 'Number', 'String', 'RegExp', 'Error', 'InternalError', 'AggregateError', 'EvalError', 'RangeError', 'ReferenceError', 'SuppressedError', 'SyntaxError', 'TypeError', 'URIError', 'ArrayBuffer', 'SharedArrayBuffer', 'Int8Array', 'Uint8Array', 'Int16Array', 'Uint16Array', 'Int32Array', 'Uint32Array', 'Float32Array', 'Float64Array', 'Uint8ClampedArray', 'BigInt64Array', 'BigUint64Array', 'Float16Array', 'BigInt', 'Map', 'Set', 'WeakMap', 'WeakSet', 'DataView', 'Symbol', 'Promise', 'Proxy', 'FinalizationRegistry', 'WeakRef', 'Iterator', 'DisposableStack', 'AsyncDisposableStack']);
  // overloaded 与 overloadedObj 标记存在多个 WebIDL 重载签名的成员，参数数不匹配时抛重载错误
  // overloadedObj 供 C++ registerProtoSpec 查表
  const overloaded = new Set(['Window.postMessage']);
  const overloadedObj = Object.assign(Object.create(null), { 'Window.postMessage': true });
  const inputKeys = { Control: { code: 'ControlLeft', keyCode: 17, location: 1, modifier: true }, v: { code: 'KeyV', keyCode: 86, location: 0, modifier: false } };
  // transientActivationMs 为用户瞬时激活窗口时长（单位 ms），与 Firefox 5 秒窗口一致
  const transientActivationMs = 5000;
  // passiveTypes 在 window、document、html 与 body 上未显式传 passive 时默认按 passive: true 注册
  const passiveTypes = new Set(['touchstart', 'touchmove', 'wheel', 'mousewheel', 'DOMMouseScroll', 'MozMousePixelScroll']);
  const serializableInterfaces = new Set(['Blob', 'File', 'FileList', 'ImageData', 'ImageBitmap', 'DOMException', 'DOMRect', 'DOMRectReadOnly', 'DOMPoint', 'DOMPointReadOnly', 'DOMQuad', 'DOMMatrix', 'DOMMatrixReadOnly', 'CryptoKey']);
  const nativeErrorNames = new Set(['EvalError', 'RangeError', 'ReferenceError', 'SyntaxError', 'TypeError', 'URIError']);
  const voidElements = new Set(['area', 'base', 'basefont', 'bgsound', 'br', 'col', 'embed', 'frame', 'hr', 'img', 'input', 'keygen', 'link', 'meta', 'param', 'source', 'track', 'wbr']);
  const rawTextElements = new Set(['style', 'script', 'xmp', 'iframe', 'noembed', 'noframes', 'plaintext', 'noscript']);
  const domExceptionCodes = { IndexSizeError: 1, HierarchyRequestError: 3, WrongDocumentError: 4, InvalidCharacterError: 5, NoModificationAllowedError: 7, NotFoundError: 8, NotSupportedError: 9, InUseAttributeError: 10, InvalidStateError: 11, SyntaxError: 12, InvalidModificationError: 13, NamespaceError: 14, InvalidAccessError: 15, TypeMismatchError: 17, SecurityError: 18, NetworkError: 19, AbortError: 20, URLMismatchError: 21, QuotaExceededError: 22, TimeoutError: 23, InvalidNodeTypeError: 24, DataCloneError: 25 };
  const pairIterables = new Set(['URLSearchParams', 'Headers', 'FormData']);
  const urlFields = ['href', 'origin', 'protocol', 'username', 'password', 'host', 'hostname', 'port', 'pathname', 'search', 'hash'];
  const integerArrays = new Set(['Int8Array', 'Uint8Array', 'Uint8ClampedArray', 'Int16Array', 'Uint16Array', 'Int32Array', 'Uint32Array', 'BigInt64Array', 'BigUint64Array']);
  const digestNames = { 'SHA-1': 'SHA-1', 'SHA-256': 'SHA-256', 'SHA-384': 'SHA-384', 'SHA-512': 'SHA-512' };
  const eventInterfaces = { event: 'Event', events: 'Event', htmlevents: 'Event', svgevents: 'Event', uievent: 'UIEvent', uievents: 'UIEvent', mouseevent: 'MouseEvent', mouseevents: 'MouseEvent', keyboardevent: 'KeyboardEvent', focusevent: 'FocusEvent', customevent: 'CustomEvent', messageevent: 'MessageEvent', compositionevent: 'CompositionEvent', dragevent: 'DragEvent', beforeunloadevent: 'BeforeUnloadEvent', hashchangeevent: 'HashChangeEvent', popstateevent: 'PopStateEvent', storageevent: 'StorageEvent', textevent: 'CompositionEvent', svgzoomevents: 'Event', devicemotionevent: 'DeviceMotionEvent', deviceorientationevent: 'DeviceOrientationEvent', scrollareaevent: 'Event', simplegestureevent: 'SimpleGestureEvent', xulcommandevent: 'XULCommandEvent', commandevent: 'Event', notifypaintevent: 'Event', timeevent: 'TimeEvent', mutationevent: 'MutationEvent', mutationevents: 'MutationEvent' };
  const mediaLengthUnits = { px: 1, em: 16, rem: 16, in: 96, cm: 96 / 2.54, mm: 96 / 25.4, pt: 96 / 72, pc: 16 };
  const mediaResolutionUnits = { dppx: 1, x: 1, dpi: 1 / 96, dpcm: 2.54 / 96 };
  const noopFn = function () {};
  const isDigits = text => {
    if (!text.length) return false;
    for (let i = 0; i < text.length; i++) {
      const c = text.charCodeAt(i);
      if (c < 48 || c > 57) return false;
    }
    return true;
  };
  const isCSSSpace = code => code === 32 || code === 9 || code === 10 || code === 13 || code === 12;
  const trimCSSSpace = text => {
    let start = 0;
    let end = text.length;
    while (start < end && isCSSSpace(text.charCodeAt(start))) start++;
    while (end > start && isCSSSpace(text.charCodeAt(end - 1))) end--;
    return start === 0 && end === text.length ? text : text.slice(start, end);
  };
  const asciiLower = text => {
    for (let i = 0; i < text.length; i++) {
      const code = text.charCodeAt(i);
      if (code >= 65 && code <= 90) return text.replace(/[A-Z]/g, ch => String.fromCharCode(ch.charCodeAt(0) + 32));
    }
    return text;
  };
  const isSimpleTag = text => {
    const len = text.length;
    if (len === 0) return false;
    const c0 = text.charCodeAt(0);
    if (!((c0 >= 97 && c0 <= 122) || (c0 >= 65 && c0 <= 90))) return false;
    for (let i = 1; i < len; i++) {
      const c = text.charCodeAt(i);
      if (!((c >= 97 && c <= 122) || (c >= 65 && c <= 90) || (c >= 48 && c <= 57) || c === 45 || c === 95)) return false;
    }
    return true;
  };
  const escapeText = text => text.replace(/&/g, '&amp;').replace(/\u00a0/g, '&nbsp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
  const escapeAttribute = text => escapeText(text).replace(/"/g, '&quot;');
  const blobType = type => {
    const text = type === undefined ? '' : String(type);
    return /^[\u0020-\u007e]*$/.test(text) ? text.toLowerCase() : '';
  };
  const pixels = value => { const match = /^([\d.]+)px$/.exec(String(value || '')); return match ? Number(match[1]) : null; };
  const urlOrigin = text => {
    const match = /^([a-z][a-z0-9+.-]*):\/\/([^/?#\\]+)/i.exec(text);
    if (!match) return null;
    const scheme = match[1].toLowerCase();
    let hostPart = match[2].replace(/^[^@]*@/, '').toLowerCase();
    if ((scheme === 'https' && hostPart.endsWith(':443')) || (scheme === 'http' && hostPart.endsWith(':80'))) hostPart = hostPart.replace(/:\d+$/, '');
    return scheme + '://' + hostPart;
  };
  // 以下 6 个函数逐槽位复现 Firefox PLDHashTable 与 nsStringHashKey，使 Storage 键枚举与 key(index) 顺序与真实 Firefox 一致
  // - keyHash：以黄金比例乘数 0x9E3779B9 滚动异或并终乘扰动；保留 0 为空槽、1 为墓碑、bit 0 为冲突标记，有效哈希为 >= 2 的偶数
  // - tableSlot/tableResize/tableAdd/tableRemove：双重散列开放寻址
  //   初槽 hash >>> (32 - log2)，奇数步长 (hash & mask) | 1 向低位递减探测
  // - 扩缩容阈值：初始 log2=3（8 槽），已用加墓碑达 3/4 时扩容（墓碑已达 1/4 则同容重排），墓碑达 1/4 或容量 > 8 且条目 <= 1/4 时收缩
  const keyHash = key => {
    let hash = 0;
    for (let index = 0; index < key.length; index++) hash = Math.imul(0x9E3779B9, ((hash << 5) | (hash >>> 27)) ^ key.charCodeAt(index));
    hash = Math.imul(hash, 0x9E3779B9) >>> 0;
    if (hash < 2) hash = (hash - 2) >>> 0;
    return (hash & ~1) >>> 0;
  };
  const keyTable = log2 => ({ log2, hashes: new Array(2 ** log2).fill(0), keys: new Array(2 ** log2).fill(null), count: 0, removed: 0 });
  const tableSlot = (table, key, hash, adding) => {
    const mask = table.hashes.length - 1;
    const step = (hash & mask) | 1;
    let index = hash >>> (32 - table.log2);
    let removed = -1;
    for (;;) {
      const stored = table.hashes[index];
      if (stored === 0) return adding && removed >= 0 ? removed : index;
      if (stored > 1 && (stored & ~1) >>> 0 === hash && table.keys[index] === key) return index;
      if (adding && removed < 0) {
        if (stored === 1) removed = index;
        else table.hashes[index] = (stored | 1) >>> 0;
      }
      index = (index - step) & mask;
    }
  };
  const tableResize = (table, log2) => {
    const { hashes, keys } = table;
    Object.assign(table, keyTable(log2), { count: table.count });
    const mask = table.hashes.length - 1;
    for (let index = 0; index < hashes.length; index++) {
      if (hashes[index] < 2) continue;
      const hash = (hashes[index] & ~1) >>> 0;
      const step = (hash & mask) | 1;
      let slot = hash >>> (32 - log2);
      while (table.hashes[slot] > 1) {
        table.hashes[slot] = (table.hashes[slot] | 1) >>> 0;
        slot = (slot - step) & mask;
      }
      table.hashes[slot] = hash;
      table.keys[slot] = keys[index];
    }
  };
  const tableAdd = (table, key) => {
    const capacity = table.hashes.length;
    if (table.count + table.removed >= capacity - (capacity >> 2)) tableResize(table, table.log2 + (table.removed >= capacity >> 2 ? 0 : 1));
    let hash = keyHash(key);
    const index = tableSlot(table, key, hash, true);
    if (table.hashes[index] > 1) return;
    if (table.hashes[index] === 1) {
      table.removed--;
      hash = (hash | 1) >>> 0;
    }
    table.hashes[index] = hash;
    table.keys[index] = key;
    table.count++;
  };
  const tableRemove = (table, key) => {
    const index = tableSlot(table, key, keyHash(key), false);
    if (table.hashes[index] < 2) return;
    if (table.hashes[index] & 1) {
      table.hashes[index] = 1;
      table.removed++;
    } else table.hashes[index] = 0;
    table.keys[index] = null;
    table.count--;
    const capacity = table.hashes.length;
    if (table.removed >= capacity >> 2 || (capacity > 8 && table.count <= capacity >> 2)) tableResize(table, Math.max(3, Math.ceil(Math.log2(Math.ceil(table.count * 4 / 3)))));
  };
  const parseMediaFeature = text => {
    const trimmed = trimCSSSpace(text);
    if (trimmed.length < 3 || trimmed.charCodeAt(0) !== 40 || trimmed.charCodeAt(trimmed.length - 1) !== 41) return null;
    const inner = trimCSSSpace(trimmed.slice(1, -1));
    if (!inner) return null;
    const colon = inner.indexOf(':');
    const rawName = colon < 0 ? inner : trimCSSSpace(inner.slice(0, colon));
    if (!rawName) return null;
    for (let i = 0; i < rawName.length; i++) {
      const c = rawName.charCodeAt(i);
      if (!((c >= 97 && c <= 122) || (c >= 65 && c <= 90) || (c >= 48 && c <= 57) || c === 45)) return null;
    }
    const name = asciiLower(rawName);
    if (colon < 0) return { name, val: null, canon: '(' + name + ')' };
    const rawVal = trimCSSSpace(inner.slice(colon + 1));
    if (!rawVal) return null;
    for (let i = 0; i < rawVal.length; i++) {
      const c = rawVal.charCodeAt(i);
      if (c === 40 || c === 41 || c === 58) return null;
    }
    const val = asciiLower(rawVal);
    return { name, val, canon: '(' + name + ': ' + val + ')' };
  };
  const parseMediaDimension = val => {
    let i = 0;
    const len = val.length;
    if (i < len && (val.charCodeAt(i) === 43 || val.charCodeAt(i) === 45)) i++;
    let digits = 0;
    while (i < len && val.charCodeAt(i) >= 48 && val.charCodeAt(i) <= 57) { i++; digits++; }
    if (i + 1 < len && val.charCodeAt(i) === 46 && val.charCodeAt(i + 1) >= 48 && val.charCodeAt(i + 1) <= 57) {
      i++;
      while (i < len && val.charCodeAt(i) >= 48 && val.charCodeAt(i) <= 57) { i++; digits++; }
    }
    if (digits === 0) return null;
    if (i < len && val.charCodeAt(i) === 101) {
      let j = i + 1;
      if (j < len && (val.charCodeAt(j) === 43 || val.charCodeAt(j) === 45)) j++;
      let expDigits = 0;
      while (j < len && val.charCodeAt(j) >= 48 && val.charCodeAt(j) <= 57) { j++; expDigits++; }
      if (expDigits > 0) i = j;
    }
    const num = Number(val.slice(0, i));
    if (!Number.isFinite(num)) return null;
    return { num, unit: val.slice(i) };
  };
  const has = (flags, flag) => flags.indexOf(flag) >= 0;
  const memberTable = table => {
    const result = Object.create(null);
    for (const key of Object.keys(table)) {
      const dot = key.indexOf('.');
      const iface = key.slice(0, dot);
      (result[iface] || (result[iface] = Object.create(null)))[key.slice(dot + 1)] = table[key];
    }
    return result;
  };
  const lookupMember = (table, indexed, declared, iface, name) => {
    if (indexed === null) return (declared && table[declared + '.' + name]) || table[iface + '.' + name] || table['*.' + name];
    const own = declared && indexed[declared];
    const exact = indexed[iface];
    const any = indexed['*'];
    return (own && own[name]) || (exact && exact[name]) || (any && any[name]);
  };

  const emptyObj = Object.freeze(Object.create(null));
  const define = Object.defineProperty;
  const keyOf = name => name.startsWith('@@') ? Symbol[name.slice(2)] : name;
  const setLength = (fn, length) => define(fn, 'length', { configurable: true, value: length });
  const { has: reflectHas, get: reflectGet, getOwnPropertyDescriptor: reflectDescriptor, defineProperty: reflectDefine, deleteProperty: reflectDelete, ownKeys: reflectOwnKeys, getPrototypeOf: reflectPrototype } = Reflect;
  const hasOwn = (object, key) => reflectDescriptor(object, key) !== undefined;
  const typedArrayTag = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(Int8Array.prototype), Symbol.toStringTag).get;
  // 分片内所有 Realm 共享的 WebIDL 成员实现表与运行时索引
  // - memberTables 在首次 initShapeTables 时按接口分桶建立，special 汇总所有有特殊 getter 的成员名供 stableValue 排除缓存
  // - R 指向当前在分片 OS 线程中执行的活动 Realm；任何跨 Realm 入口与异步回调必须经 withRealm 或 try/finally 恢复 R
  const getters = {};
  const setters = {};
  const methods = {};
  const constructors = {};
  let memberTables = null;
  let piInstalled = false;
  let R = null;
  const withRealm = (realm, fn, a, b, c) => {
    const prev = R;
    R = realm;
    try { return fn(a, b, c); } finally { R = prev; }
  };
  const getGetterCache = () => R.getterCache || (R.getterCache = new Map());
  const getOwnDescriptors = () => R.ownDescriptors || (R.ownDescriptors = Object.create(null));
  const getIteratorStates = () => R.iteratorStates || (R.iteratorStates = new WeakMap());
  const getIteratorProtos = () => R.iteratorProtos || (R.iteratorProtos = Object.create(null));
  const getAnimationCallbacks = () => R.animationCallbacks || (R.animationCallbacks = new Set());
  const native = (fn, name, sourceName) => {
    Object.defineProperty(fn, 'name', { configurable: true, value: name });
    R.host.markNative(fn, 'function ' + sourceName + '() {\n    [native code]\n}');
    return fn;
  };
  const nativeFunction = (name, fn, length) => R.host.makeRealmFn ? R.host.makeRealmFn(R.g, name, length !== undefined ? length : fn.length, name, fn) : native(fn, name, name);
  // remapName 将形状表中的 Closure 监听表占位名 closure_lm_0 重映射为本 VM 随机全局名 R.closureName
  const remapName = n => n === 'closure_lm_0' ? R.closureName : n;
  const locationFields = address => {
    const record = R.host.parseURL(address);
    return { href: record.href, origin: record.origin, protocol: record.protocol, host: record.host, hostname: record.hostname, port: record.port, pathname: record.pathname, search: record.search, hash: record.hash };
  };
  const canonicalOf = name => R.shape.ifaceAliases[name] || name;
  const hasInterface = name => Boolean(name && Object.prototype.hasOwnProperty.call(R.shape.interfaces.parents, canonicalOf(name)));
  const pending = () => new R.E.Promise(() => {});
  const domException = (message, name) => new (getCtor('DOMException'))(message, name);
  const errorClass = text => {
    const match = /^(\w+): ([\s\S]*)$/.exec(text || '');
    const kind = match && match[1];
    const type = kind && (R.E[kind] || (typeof R.g[kind] === 'function' ? R.g[kind] : null)) || R.E.TypeError;
    return [type, match ? match[2] : text];
  };
  const throwCaptured = text => {
    const [type, message] = errorClass(text);
    const match = /^(\w+): /.exec(text);
    if (type === getCtor('DOMException') || (match && /Error$/.test(match[1]) && typeof R.E[match[1]] !== 'function' && typeof R.g[match[1]] !== 'function')) {
      throw domException(message, match[1]);
    }
    throw new type(message);
  };
  const brandError = (iface, member) => {
    const error = new R.E.TypeError("'" + member + "' called on an object that does not implement interface " + iface + '.');
    return error;
  };
  const brandOf = (self, iface, member) => {
    const brand = R.host.brandCheck(self, iface);
    if (!brand) throw brandError(iface, member);
    return brand;
  };
  const resolveRef = path => {
    if (path.startsWith('top.')) return (R.topRealm || R.api).singleton(path.slice(4));
    return R.api.singleton(path.startsWith('frame.') ? path.slice(6) : path);
  };
  const decode = encoded => {
    switch (encoded.t) {
      case 'u': return undefined;
      case 'null': return null;
      case 's': case 'b': return encoded.v;
      case 'n': return typeof encoded.v === 'string' ? Number(encoded.v) : encoded.v;
      case 'bigint': return BigInt(encoded.v);
      case 'sym': return Symbol(encoded.v);
      case 'a': return R.E.Array.from(encoded.v, decode);
      case 'ref': return resolveRef(encoded.v);
      case 'f': return nativeFunction(encoded.v, noopFn, 0);
      case 'o': return hasInterface(encoded.k) || hasInterface(encoded.c) ? create(hasInterface(encoded.k) ? encoded.k : encoded.c) : plainObject(encoded.c);
      case 'throw': return throwCaptured(encoded.v);
      default: return undefined;
    }
  };
  const plainObject = tag => {
    if (tag === 'Array') return new R.E.Array();
    const object = new R.E.Object();
    if (tag && tag !== 'Object') define(object, Symbol.toStringTag, { configurable: true, value: tag });
    return object;
  };
  const defaultFor = (iface, name) => {
    for (let current = iface; current; current = R.shape.interfaces.parents[current]) {
      const values = R.shape.defaults[current];
      if (values && Object.prototype.hasOwnProperty.call(values, name)) return values[name];
    }
    return undefined;
  };
  const coerceLike = (encoded, value) => {
    if (!encoded) return value;
    if (encoded.t === 's') return value === null ? '' : String(value);
    if (encoded.t === 'n') return Number(value);
    if (encoded.t === 'b') return Boolean(value);
    return value;
  };
  // readValue 按四级顺序解析实例属性：
  // 1. 写入覆盖值与指纹覆盖值（brand.over）
  // 2. 实例缓存值（brand.cache：对象、数组、函数及 stableValue 判定的稳定值）
  // 3. 宿主特殊 getter，按声明接口 -> 实例接口 -> 通配 '*' 顺序查找
  // 4. 实例取值表 brand.values（同步映射 closureName <-> closure_lm_0），缺失时沿父接口查 shape.defaults
  const readValue = (self, brand, name, declared) => {
    const over = brand.over;
    const ov = over[name];
    if (ov !== undefined || name in over) return ov;
    const cache = brand.cache;
    if (cache !== null) {
      const cached = cache.get(name);
      if (cached !== undefined) return cached;
    }
    const special = lookupMember(getters, memberTables && memberTables.getters, declared, brand.iface, name);
    if (special) return special.call(self, brand);
    const vKey = (R.closureName !== 'closure_lm_0' && (name === R.closureName || name === 'closure_lm_0')) ? (name === R.closureName ? 'closure_lm_0' : '') : name;
    const encoded = (vKey !== '' && Object.prototype.hasOwnProperty.call(brand.values, vKey)) ? brand.values[vKey] : defaultFor(brand.iface, name);
    if (encoded === undefined) {
      return undefined;
    }
    const value = decode(encoded);
    if (encoded.t === 'o' || encoded.t === 'a' || encoded.t === 'f' || stableValue(encoded, name, value)) {
      (brand.cache || (brand.cache = new R.E.Map())).set(name, value);
    }
    return value;
  };
  // stableValue 判断解码出的原始值或单例在后续读取中恒定，可写入 brand.cache 复用
  // 约束：任意接口注册了同名特殊 getter 的成员不缓存；document 创建前取得的 document.* 单例由 stableSingleton 排除
  const stableValue = (encoded, name, value) => {
    if (value === undefined || memberTables === null || name in memberTables.special) return false;
    switch (encoded.t) {
      case 's': case 'b': case 'n': case 'null': case 'bigint': return true;
      case 'ref':
        if (encoded.v.startsWith('top.')) return (R.topRealm || R.api).stableSingleton(encoded.v.slice(4));
        return R.api.stableSingleton(encoded.v.startsWith('frame.') ? encoded.v.slice(6) : encoded.v);
      default: return false;
    }
  };
  const read = (self, brand, name, declared) => readValue(self, brand, name, declared);
  const write = (self, brand, name, value, declared) => {
    const special = (declared && setters[declared + '.' + name]) || setters[brand.iface + '.' + name] || setters['*.' + name];
    if (special) return special.call(self, brand, value);
    if (/^on[a-z]+$/.test(name) && !brand.owner) return setEventHandler(brand, name, value);
    const vKey = (R.closureName !== 'closure_lm_0' && (name === R.closureName || name === 'closure_lm_0')) ? (name === R.closureName ? 'closure_lm_0' : '') : name;
    const encoded = (vKey !== '' && Object.prototype.hasOwnProperty.call(brand.values, vKey)) ? brand.values[vKey] : defaultFor(brand.iface, name);
    brand.over[name] = coerceLike(encoded, value);
    if (brand.cache !== null) brand.cache.delete(name);
    if (brand.owner) (brand.owner.attrs || (brand.owner.attrs = new R.E.Map())).set('style', inlineStyle(brand));
  };
  const invoke = (self, brand, iface, name, args) => {
    const implementation = lookupMember(methods, memberTables && memberTables.methods, null, iface, name);
    const result = implementation ? implementation.call(self, brand, args) : undefined;
    return result;
  };
  // toRealmError 将共享锚点 Realm 同步抛出的原生错误按 name/message 重建到当前目标 Realm，其余异常原样返回
  const toRealmError = error => {
    if (!(error instanceof Error)) return error;
    const name = typeof error.name === 'string' && error.name ? error.name : 'Error';
    const Ctor = (name === 'Error' || name === 'InternalError' || nativeErrorNames.has(name)) ? (R.E[name] || R.E.Error) : R.E.Error;
    const rebuilt = new Ctor(typeof error.message === 'string' ? error.message : '');
    if (Ctor === R.E.Error && name !== 'Error') rebuilt.name = name;
    return rebuilt;
  };
  // WebIDL C++ 跳板统一回调表，本 Realm 所有原型与成员共用以下 7 个函数，顺序与 realm.webidlDispatch 槽位 0..6 及 mozjs.cpp 严格绑定：
  // [0] dispatchGet  [1] dispatchSet  [2] dispatchMethod  [3] dispatchStaticGet
  // [4] dispatchStaticMethod  [5] dispatchCtor  [6] dispatchDecode
  // 约束：this 为 null/undefined 时绑定为 R.g
  // isPromise 为真时品牌检查失败、参数不足或同步抛错返回本 Realm rejected Promise，无实现时返回永不完成的 Promise
  const dispatchGet = (rawThis, iface, name, getterName, isPromise) => {
    const self = rawThis == null ? R.g : rawThis;
    if (isPromise) {
      const brand = R.host.brandCheck(self, iface);
      if (!brand) return R.E.Promise.reject(brandError(iface, getterName));
      try {
        const value = read(self, brand, name, iface);
        return R.host.kindOf(value) === 'Promise' ? value : pending();
      } catch (caught) {
        return R.E.Promise.reject(toRealmError(caught));
      }
    }
    return read(self, brandOf(self, iface, getterName), name, iface);
  };
  const dispatchSet = (rawThis, value, iface, name, setterName) => {
    const self = rawThis == null ? R.g : rawThis;
    write(self, brandOf(self, iface, setterName), name, value, iface);
  };
  const arityFail = (iface, member, required, isOverloaded, argc) => {
    if (argc >= required) return null;
    if (isOverloaded) return new R.E.TypeError(iface + '.' + member + ': ' + argc + ' is not a valid argument count for any overload.');
    return new R.E.TypeError(iface + '.' + member + ': At least ' + required + (required === 1 ? ' argument' : ' arguments') + ' required, but only ' + argc + ' passed');
  };
  const dispatchMethod = (rawThis, iface, member, isPromise, required, isOverloaded, args) => {
    const self = rawThis == null ? R.g : rawThis;
    if (isPromise) {
      const brand = R.host.brandCheck(self, iface);
      if (!brand) return R.E.Promise.reject(brandError(iface, member));
      const error = arityFail(iface, member, required, isOverloaded, args.length);
      if (error) return R.E.Promise.reject(error);
      try {
        const value = invoke(self, brand, iface, member, args);
        return value === undefined ? pending() : value;
      } catch (caught) {
        return R.E.Promise.reject(toRealmError(caught));
      }
    }
    const brand = brandOf(self, iface, member);
    const error = arityFail(iface, member, required, isOverloaded, args.length);
    if (error) throw error;
    return invoke(self, brand, iface, member, args);
  };
  const dispatchStaticGet = (iface, name) => {
    const implementation = getters[iface + '.' + name + ':static'];
    return implementation ? implementation() : undefined;
  };
  const dispatchStaticMethod = (rawThis, iface, member, required, isOverloaded, args) => {
    const error = arityFail(iface, member, required, isOverloaded, args.length);
    if (error) throw error;
    const implementation = methods[iface + '.' + member + ':static'];
    return implementation ? implementation.call(rawThis, null, args) : undefined;
  };
  const dispatchCtor = (name, isConstructing, callBehavior, constructBehavior, args) => {
    if (!isConstructing && callBehavior !== 'ok') return throwCaptured(callBehavior);
    const implementation = constructors[name];
    if (implementation) return implementation(args);
    if (R.host.isA(name, 'Event') && /At least 1 argument required/.test(constructBehavior)) {
      if (args.length < 1) return throwCaptured(constructBehavior);
      return eventInit(create(name), args[0], args[1]);
    }
    if (constructBehavior.startsWith('ok')) return create(name);
    const required = /At least (\d+) arguments? required/.exec(constructBehavior);
    if (required && args.length >= Number(required[1])) return create(name);
    return throwCaptured(constructBehavior);
  };
  const dispatchDecode = (iface, name) => {
    for (const entry of R.shape.members(iface)) {
      if (entry.n === name) return entry.v.t === 'ref' || entry.v.t === 'o' ? undefined : decode(entry.v);
    }
    return undefined;
  };
  const makeGetter = (iface, entry) => {
    const cacheKey = 'g:' + iface + ':' + entry.n;
    if (getGetterCache().has(cacheKey)) return getGetterCache().get(cacheKey);
    const name = entry.n;
    const promise = R.shape.promiseSet.has(iface + '.' + name + ':get');
    const getter = R.host.makeWebIDLGetter(R.g, iface, name, entry.g, entry.gl || 0, promise, false, R.webidlDispatch[0]);
    getGetterCache().set(cacheKey, getter);
    return getter;
  };
  const makeSetter = (iface, entry) => {
    const cacheKey = 's:' + iface + ':' + entry.n;
    if (getGetterCache().has(cacheKey)) return getGetterCache().get(cacheKey);
    const name = entry.n;
    const setter = R.host.makeWebIDLSetter(R.g, iface, name, entry.s, entry.sl === undefined ? 1 : entry.sl, R.webidlDispatch[1]);
    getGetterCache().set(cacheKey, setter);
    return setter;
  };
  const makeStaticGetter = (iface, entry) => R.host.makeWebIDLGetter(R.g, iface, entry.n, entry.g, entry.gl || 0, false, true, R.webidlDispatch[3]);
  const makeStatic = (iface, entry) => {
    const member = entry.n;
    const required = entry.nat === false ? 0 : entry.l || 0;
    return R.host.makeWebIDLMethod(R.g, iface, member, entry.fn || member, entry.l || 0, required, false, overloaded.has(iface + '.' + member), true, R.webidlDispatch[4]);
  };
  // makeMethod 创建 WebIDL 原型方法；@@iterator 按 Firefox 约定在 fn 为 values 时复用 Array.prototype.values，
  // fn 为 entries 时与同名 entries 方法共享同一函数引用
  const makeMethod = (iface, entry) => {
    const name = entry.n;
    if (name === '@@iterator' && entry.fn === 'values') return R.E.ArrayProtoValues;
    if (name === '@@iterator' && entry.fn === 'entries') return makeMethod(iface, { n: 'entries', f: entry.f, k: 'm', l: 0, fn: 'entries', nat: true });
    const cacheKey = 'm:' + iface + ':' + name;
    if (name === 'entries' && getGetterCache().has(cacheKey)) return getGetterCache().get(cacheKey);
    const key = keyOf(name);
    const member = typeof key === 'symbol' ? entry.fn : name;
    const promise = R.shape.promiseSet.has(iface + '.' + name);
    const required = entry.nat === false ? 0 : entry.l || 0;
    const method = R.host.makeWebIDLMethod(R.g, iface, member, entry.fn || member, entry.l || 0, required, promise, overloaded.has(iface + '.' + member), false, R.webidlDispatch[2]);
    if (name === 'entries') getGetterCache().set(cacheKey, method);
    return method;
  };
  // memberInstallable 与 installable 过滤形状表成员条目：跳过采集失败的 err 项与顶层占位 slot 项，k === 'i' 仅允许定义 constructor
  const memberInstallable = (name, kind) => keyOf(name) !== undefined && (kind === 'v' || kind === 'm' || kind === 'a' || (kind === 'i' && name === 'constructor'));
  const installable = entry => !entry.err && memberInstallable(entry.n, entry.k);
  const entryDescriptor = (target, iface, entry, ctor) => {
    const flags = entry.f || '';
    const configurable = has(flags, 'c'), enumerable = has(flags, 'e'), writable = has(flags, 'w');
    if (entry.k === 'i') return { configurable, enumerable, writable, value: ctor };
    if (entry.k === 'v') return { configurable, enumerable, writable, value: entry.v.t === 'ref' || entry.v.t === 'o' ? undefined : decode(entry.v) };
    if (entry.k === 'm') return { configurable, enumerable, writable, value: ctor && target === ctor ? makeStatic(iface, entry) : makeMethod(iface, entry) };
    return { configurable, enumerable, get: entry.g ? (ctor && target === ctor ? makeStaticGetter(iface, entry) : makeGetter(iface, entry)) : undefined, set: entry.s ? makeSetter(iface, entry) : undefined };
  };
  const installEntry = (target, iface, entry, ctor) => {
    if (installable(entry)) define(target, keyOf(entry.n), entryDescriptor(target, iface, entry, ctor));
  };
  // ensureProtoSpec 向 C++ 进程级表注册接口原型规格，并在分片共享的 protoSymbols 中缓存建原型时须立即定义的 @@ 符号条目
  // 其余字符串成员由 C++ LazyProtoClass 在首次访问或枚举时按形状表顺序惰性物化
  const ensureProtoSpec = iface => {
    if (!R.host.hasProtoSpec(iface)) {
      R.host.registerProtoSpec(iface, R.shape.members(iface), R.shape.promiseObj, overloadedObj);
    }
    let syms = R.shape.protoSymbols[iface];
    if (syms === undefined) {
      syms = [];
      for (const entry of R.shape.members(iface)) {
        if (!entry.err && entry.n.startsWith('@@') && memberInstallable(entry.n, entry.k)) syms.push(entry);
      }
      R.shape.protoSymbols[iface] = syms;
    }
    return syms;
  };
  // ownFor 沿本接口及最近非 ES 祖先查找 shape.own 并按 Realm 缓存描述符；数组与函数值每次实例化重新解码，其余复用同一描述符
  const ownFor = canonical => {
    let cached = getOwnDescriptors()[canonical];
    if (cached !== undefined) return cached;
    let own = R.shape.own[canonical];
    for (let current = R.shape.interfaces.parents[canonical]; !own && current && !ES.has(current); current = R.shape.interfaces.parents[current]) own = R.shape.own[current];
    if (!own) return (getOwnDescriptors()[canonical] = null);
    const list = [];
    for (let i = 0; i < own.length; i++) {
      const entry = own[i];
      if (!installable(entry)) continue;
      const key = keyOf(remapName(entry.n));
      if (entry.k === 'v' && entry.v && (entry.v.t === 'a' || entry.v.t === 'f')) {
        list.push({ key, entry, desc: null });
      } else {
        list.push({ key, entry: null, desc: entryDescriptor(null, canonical, entry, null) });
      }
    }
    return (getOwnDescriptors()[canonical] = list.length ? list : null);
  };
  // create 创建带品牌记录的 WebIDL 实例并安装 own 属性；Storage 返回命名属性 Proxy 且由 storageProxy 将品牌绑定到 proxy
  const create = (iface, values) => {
    const canonical = canonicalOf(iface);
    const proto = getProto(canonical) || R.E.Object.prototype;
    const object = R.E.Object.create(proto);
    const brand = { iface: canonical, values: values || R.shape.defaults[canonical] || {}, over: Object.create(null), cache: null, children: null, parent: null, attrs: null, listeners: null, realm: R.api };
    if (brand.iface === 'Storage') return storageProxy(object, brand);
    R.brands.set(object, brand);
    const own = ownFor(canonical);
    if (own !== null) {
      for (let i = 0; i < own.length; i++) {
        const item = own[i];
        define(object, item.key, item.desc !== null ? item.desc : entryDescriptor(object, canonical, item.entry, null));
      }
    }
    return object;
  };
  const makeConstructor = (info, proto) => R.host.makeWebIDLCtor(R.g, info.cn, info.l || 0, proto, Boolean(info.pw), info.call || 'TypeError: Illegal constructor.', info.construct || 'TypeError: Illegal constructor.', R.webidlDispatch[5]);
  const getInfo = name => {
    const canonical = canonicalOf(name);
    if (!Object.prototype.hasOwnProperty.call(R.shape.interfaces.parents, canonical)) return undefined;
    return R.shape.iface(canonical);
  };
  // ensureInterface 按父接口优先惰性创建 WebIDL 构造器与原型：ES 内建类直用引擎实现，其余由 C++ LazyProtoClass 建原型
  // 建原型时仅安装构造器静态成员 st 与原型 @@ 符号成员（@@iterator 为 entries 时复用 proto.entries）
  const ensureInterface = name => {
    const canonical = canonicalOf(name);
    if (R.ctors[canonical]) return true;
    if (!Object.prototype.hasOwnProperty.call(R.shape.interfaces.parents, canonical)) return false;
    if (ES.has(canonical)) {
      const ctor = R.E[canonical] || R.g[canonical];
      if (typeof ctor === 'function') {
        R.ctors[canonical] = ctor;
        R.protos[canonical] = ctor.prototype;
        return true;
      }
    }
    const info = getInfo(canonical);
    if (!info) return false;
    const protoParent = info.pp && ensureInterface(info.pp) ? R.protos[canonicalOf(info.pp)] : R.E.Object.prototype;
    const syms = ensureProtoSpec(info.cn);
    const proto = R.host.newLazyProto(R.g, protoParent, info.cn, R.webidlDispatch, undefined);
    const ctor = makeConstructor(info, proto);
    R.host.setLazyProtoCtor(proto, ctor);
    if (info.p && ensureInterface(info.p) && R.ctors[canonicalOf(info.p)]) Object.setPrototypeOf(ctor, R.ctors[canonicalOf(info.p)]);
    R.ctors[canonical] = ctor;
    R.protos[canonical] = proto;
    for (const entry of info.st) installEntry(ctor, info.cn, entry, ctor);
    for (const entry of syms) {
      if (entry.n === '@@iterator' && entry.fn === 'entries') {
        const flags = entry.f || '';
        const fn = proto.entries;
        define(proto, Symbol.iterator, { configurable: has(flags, 'c'), enumerable: has(flags, 'e'), writable: has(flags, 'w'), value: fn });
      } else {
        installEntry(proto, info.cn, entry, ctor);
      }
    }
    return true;
  };
  const getCtor = name => {
    const canonical = canonicalOf(name);
    if (!R.ctors[canonical]) ensureInterface(canonical);
    return R.ctors[canonical];
  };
  const getProto = name => {
    const canonical = canonicalOf(name);
    if (!R.protos[canonical]) ensureInterface(canonical);
    return R.protos[canonical];
  };
  const buildGlobal = (entry, previous) => {
    const name = remapName(entry.n);
    const flags = entry.f || '';
    if (entry.k === 'i') {
      const value = getCtor(name) || (previous && previous.value);
      return value !== undefined ? { configurable: has(flags, 'c'), enumerable: has(flags, 'e'), writable: has(flags, 'w'), value } : null;
    }
    if (entry.k === 'm') {
      let value = previous && 'value' in previous ? previous.value : undefined;
      if (value === undefined) value = R.hostGlobals[name] ? nativeFunction(entry.fn || name, R.hostGlobals[name]) : makeMethod('Window', entry);
      return { configurable: has(flags, 'c'), enumerable: has(flags, 'e'), writable: has(flags, 'w'), value };
    }
    if (entry.k === 'a') {
      return { configurable: has(flags, 'c'), enumerable: has(flags, 'e'), get: entry.g ? makeGetter('Window', entry) : undefined, set: entry.s ? makeSetter('Window', entry) : undefined };
    }
    if (entry.k === 'v') {
      let value = previous && 'value' in previous ? previous.value : undefined;
      if (Object.prototype.hasOwnProperty.call((R.profile.globals || emptyObj), name)) value = Array.isArray((R.profile.globals || emptyObj)[name]) ? R.E.Array.from((R.profile.globals || emptyObj)[name]) : (R.profile.globals || emptyObj)[name];
      else if (value === undefined && name !== 'undefined') {
        const namespace = R.shape.namespaces[name];
        value = namespace ? namespaceObject(name, namespace) : entry.v.t === 'o' ? plainObject(entry.v.c) : entry.v.t === 'ref' ? undefined : decode(entry.v);
      }
      return { configurable: has(flags, 'c'), enumerable: has(flags, 'e'), writable: has(flags, 'w'), value };
    }
    return null;
  };
