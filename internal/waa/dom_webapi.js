  // utf8Decode 按 WHATWG UTF-8 解码器把字节解码为字符串，stream 为真时把末尾不完整的序列留在 state.pending
  const utf8Decode = (bytes, state, stream, fatal) => {
    const input = [...state.pending, ...bytes];
    state.pending = [];
    let output = '';
    let needed = 0, seen = 0, code = 0, lower = 0x80, upper = 0xbf, start = 0;
    const fail = () => { if (fatal) throw new R.E.TypeError('TextDecoder.decode: Decoding failed.'); output += '\ufffd'; };
    for (let index = 0; index < input.length; index++) {
      const byte = input[index];
      if (needed === 0) {
        start = index;
        if (byte <= 0x7f) { output += String.fromCharCode(byte); continue; }
        if (byte >= 0xc2 && byte <= 0xdf) { needed = 1; code = byte & 0x1f; }
        else if (byte >= 0xe0 && byte <= 0xef) { if (byte === 0xe0) lower = 0xa0; if (byte === 0xed) upper = 0x9f; needed = 2; code = byte & 0xf; }
        else if (byte >= 0xf0 && byte <= 0xf4) { if (byte === 0xf0) lower = 0x90; if (byte === 0xf4) upper = 0x8f; needed = 3; code = byte & 0x7; }
        else fail();
        continue;
      }
      if (byte < lower || byte > upper) {
        needed = seen = code = 0; lower = 0x80; upper = 0xbf;
        fail();
        index--;
        continue;
      }
      lower = 0x80; upper = 0xbf;
      code = (code << 6) | (byte & 0x3f);
      if (++seen !== needed) continue;
      output += String.fromCodePoint(code);
      needed = seen = code = 0;
    }
    if (needed !== 0) {
      if (stream) state.pending = input.slice(start);
      else fail();
    }
    return output;
  };
  const bodyText = bytes => utf8Decode(bytes, { pending: [] }, false, false);
  const blobFromParts = (iface, parts, type) => {
    const chunks = [];
    for (const part of parts) {
      const raw = bytesOf(part);
      if (raw) chunks.push(raw);
      else if (part !== null && typeof part === 'object' && brandFor(part) && brandFor(part).bytes) chunks.push(brandFor(part).bytes);
      else chunks.push(utf8Encode(String(part)));
    }
    const bytes = new R.E.Uint8Array(chunks.reduce((sum, chunk) => sum + chunk.length, 0));
    let offset = 0;
    for (const chunk of chunks) { bytes.set(chunk, offset); offset += chunk.length; }
    const blob = create(iface);
    brandFor(blob).bytes = bytes;
    Object.assign(brandFor(blob).over, { size: bytes.length, type: blobType(type) });
    return blob;
  };
  const blobParts = (iface, parts) => {
    if (parts === undefined) return [];
    if (parts === null || typeof parts !== 'object' || typeof parts[Symbol.iterator] !== 'function') throw new R.E.TypeError(iface + " constructor: Argument 1 can't be converted to a sequence.");
    return [...parts];
  };
  const consumeBody = (brand, iface, member) => {
    if (brand.over.bodyUsed) return R.E.Promise.reject(new R.E.TypeError(iface + '.' + member + ': Body has already been consumed.'));
    brand.over.bodyUsed = true;
    return R.E.Promise.resolve(brand.bytes || new R.E.Uint8Array(0));
  };
  const headerList = headers => brandFor(headers).list || (brandFor(headers).list = []);
  const newHeaders = init => {
    const headers = create('Headers');
    const list = headerList(headers);
    if (init !== undefined && init !== null) {
      const entries = typeof init[Symbol.iterator] === 'function' ? [...init] : Object.keys(init).map(name => [name, init[name]]);
      for (const [name, value] of entries) list.push([String(name).toLowerCase(), String(value).trim()]);
    }
    return headers;
  };
  // pairsOf 返回接口实例当前待迭代的键值对；Headers 按名称字典序排列并合并同名值（set-cookie 按 Fetch 规范不合并）
  const pairsOf = (iface, brand) => {
    const list = brand.list || [];
    if (iface !== 'Headers') return list;
    const names = [...new R.E.Set(list.map(([name]) => name))].sort();
    return names.flatMap(name => {
      const values = list.filter(([item]) => item === name).map(([, value]) => value);
      return name === 'set-cookie' ? values.map(value => [name, value]) : [[name, values.join(', ')]];
    });
  };
  // iteratorProto 返回接口默认迭代器的原型，原型链接到 %IteratorPrototype%
  const iteratorProto = iface => {
    if (getIteratorProtos()[iface]) return getIteratorProtos()[iface];
    const proto = R.E.Object.create(R.E.iterProto);
    const realm = R;
    const next = nativeFunction('next', function next() {
      const prev = R; R = realm;
      try {
        const state = getIteratorStates().get(this);
        const pairs = pairsOf(state.iface, state.brand);
        if (state.index >= pairs.length) return Object.assign(new R.E.Object(), { value: undefined, done: true });
        const [key, value] = pairs[state.index++];
        return Object.assign(new R.E.Object(), { value: state.kind === 'key' ? key : state.kind === 'value' ? value : R.E.Array.of(key, value), done: false });
      } finally { R = prev; }
    }, 0);
    define(proto, 'next', { configurable: true, enumerable: true, writable: true, value: next });
    define(proto, Symbol.toStringTag, { configurable: true, value: iface + ' Iterator' });
    return (getIteratorProtos()[iface] = proto);
  };
  // pairIterator 返回 entries、keys 或 values 的迭代器，maplike 接口用 Map 迭代器
  const pairIterator = (iface, brand, kind) => {
    if (!pairIterables.has(iface)) {
      const map = new R.E.Map(pairsOf(iface, brand));
      return kind === 'key' ? map.keys() : kind === 'value' ? map.values() : map.entries();
    }
    const iterator = R.E.Object.create(iteratorProto(iface));
    getIteratorStates().set(iterator, { iface, brand, kind, index: 0 });
    return iterator;
  };
  // percentDecodeText 按 application/x-www-form-urlencoded 解析器解码一个名称或值
  const percentDecodeText = text => {
    const bytes = utf8Encode(text.replace(/\+/g, ' '));
    const output = [];
    const hex = byte => (byte >= 0x30 && byte <= 0x39) || (byte >= 0x41 && byte <= 0x46) || (byte >= 0x61 && byte <= 0x66);
    for (let index = 0; index < bytes.length; index++) {
      if (bytes[index] === 0x25 && index + 2 < bytes.length && hex(bytes[index + 1]) && hex(bytes[index + 2])) {
        output.push(parseInt(String.fromCharCode(bytes[index + 1], bytes[index + 2]), 16));
        index += 2;
      } else output.push(bytes[index]);
    }
    return utf8Decode(output, { pending: [] }, false, false);
  };
  const parseQuery = text => text.split('&').filter(Boolean).map(part => {
    const index = part.indexOf('=');
    return index < 0 ? [percentDecodeText(part), ''] : [percentDecodeText(part.slice(0, index)), percentDecodeText(part.slice(index + 1))];
  });
  // serializeForm 按 application/x-www-form-urlencoded 序列化器编码一个名称或值
  const serializeForm = text => {
    let output = '';
    for (const byte of utf8Encode(text)) {
      if (byte === 0x20) output += '+';
      else if ((byte >= 0x30 && byte <= 0x39) || (byte >= 0x41 && byte <= 0x5a) || (byte >= 0x61 && byte <= 0x7a) || byte === 0x2a || byte === 0x2d || byte === 0x2e || byte === 0x5f) output += String.fromCharCode(byte);
      else output += '%' + (byte < 16 ? '0' : '') + byte.toString(16).toUpperCase();
    }
    return output;
  };
  const serializeQuery = list => list.map(([name, value]) => serializeForm(name) + '=' + serializeForm(value)).join('&');
  const updateQuery = brand => {
    if (!brand.url) return;
    const owner = brandFor(brand.url);
    owner.url = R.host.updateURL(owner.url.href, 'search', serializeQuery(brand.list));
  };
  const newParams = (list, url) => {
    const params = create('URLSearchParams');
    Object.assign(brandFor(params), { list, url });
    return params;
  };
  // parseURLRecord 以可选基址解析 URL，返回 [record, text]；base 本身无效时 text 指向 base，否则指向 input，供报错消息定位出错参数
  const parseURLRecord = (input, base) => {
    const text = String(input);
    if (base === undefined) return [R.host.parseURL(text), text];
    const baseRecord = R.host.parseURL(String(base));
    if (baseRecord === null) return [null, String(base)];
    return [R.host.parseURL(text, baseRecord.href), text];
  };
  const newURL = record => {
    const url = create('URL');
    const brand = brandFor(url);
    brand.url = record;
    brand.params = newParams(parseQuery(record.search.slice(1)), url);
    return url;
  };
  const setURLField = (brand, field, value) => {
    const record = R.host.updateURL(brand.url.href, field, String(value));
    if (record === null) throw new R.E.TypeError('URL.href setter: ' + String(value) + ' is not a valid URL.');
    brand.url = record;
    if (field === 'href' || field === 'search') brandFor(brand.params).list = parseQuery(record.search.slice(1));
  };
  const cookieItems = () => {
    const document = R.api.singleton('document');
    const text = String(readValue(document, brandFor(document), 'cookie') || '');
    return R.E.Array.from(text.split(';').map(part => part.trim()).filter(Boolean), part => {
      const index = part.indexOf('=');
      return Object.assign(new R.E.Object(), index < 0 ? { name: '', value: part } : { name: part.slice(0, index), value: part.slice(index + 1) });
    });
  };
  const descendants = (root, accept) => {
    const found = [];
    walk(root, node => { if (accept(node)) found.push(node); });
    return found;
  };
  const layoutRect = element => {
    if (brandFor(element).rect) return brandFor(element).rect;
    if (R.realmName === 'top' && (element === R.api.singleton('document.body') || element === R.api.singleton('document.documentElement'))) {
      return [0, 0, R.g.innerWidth, R.g.innerHeight];
    }
    return [0, 0, 0, 0];
  };
  const rect = (iface, [x, y, width, height]) => {
    const object = create(iface);
    Object.assign(brandFor(object).over, { x, y, width, height, top: y, left: x, right: x + width, bottom: y + height });
    return object;
  };
  // refreshTime 将 IntersectionObserverEntry.time 对齐到 60 Hz 帧边界（每页共享相位 R.framePhase，单位 ms，保留 2 位小数）
  const refreshTime = () => {
    const frame = 1000 / 60;
    const now = R.host.performanceNow();
    return Math.max(0, Math.round((Math.floor((now - R.framePhase) / frame) * frame + R.framePhase) * 100) / 100);
  };
  const intersectionEntries = targets => R.E.Array.from(targets, target => {
    const bounds = layoutRect(target);
    const viewport = R.realmName === 'top' ? [0, 0, R.g.innerWidth, R.g.innerHeight] : [0, 0, 0, 0];
    const intersecting = bounds[2] > 0 && bounds[3] > 0 && viewport[2] > 0;
    const entry = create('IntersectionObserverEntry');
    Object.assign(brandFor(entry).over, {
      time: refreshTime(),
      rootBounds: rect('DOMRectReadOnly', viewport),
      boundingClientRect: rect('DOMRectReadOnly', bounds),
      intersectionRect: rect('DOMRectReadOnly', intersecting ? bounds : [0, 0, 0, 0]),
      isIntersecting: intersecting,
      intersectionRatio: intersecting ? 1 : 0,
      target,
    });
    return entry;
  });
  const eventInit = (event, type, init) => {
    const brand = brandFor(event);
    brand.over.type = String(type);
    brand.over.timeStamp = R.g.performance ? R.g.performance.now() : 0;
    if (init && typeof init === 'object') {
      for (const name of attributesOf(brand.iface)) {
        if (name === 'isTrusted' || name === 'type' || init[name] === undefined) continue;
        brand.over[name] = coerceLike(brand.values[name] || defaultFor(brand.iface, name), init[name]);
      }
    }
    return event;
  };
  const attributesOf = iface => {
    if (R.shape.attributeCache.has(iface)) return R.shape.attributeCache.get(iface);
    const names = [];
    for (let current = iface; current; current = R.shape.interfaces.parents[current]) {
      if (hasInterface(current)) for (const entry of R.shape.members(current)) if (entry.k === 'a') names.push(entry.n);
    }
    R.shape.attributeCache.set(iface, names);
    return names;
  };
  const elementFor = (document, name) => {
    const tag = String(name).toLowerCase();
    const iface = R.shape.tagMap[tag] || (tag.includes('-') ? 'HTMLElement' : 'HTMLUnknownElement');
    const element = create(iface, R.shape.defaults[iface]);
    const brand = brandFor(element);
    brand.tag = tag;
    brand.document = document;
    return element;
  };
  Object.assign(getters, {
    '*.parentNode': brand => brand.parent || null,
    '*.parentElement': brand => brand.parent && isElement(brand.parent) ? brand.parent : null,
    '*.childNodes': function (brand) { return liveCollection(this, 'childNodes', 'NodeList', () => childrenOf(brand).slice()); },
    'NodeList.length': brand => brand.items ? brand.items.length : 0,
    'HTMLCollection.length': brand => brand.items ? brand.items.length : 0,
    'CharacterData.length': brand => dataOf(brand).length,
    '*.children': function (brand) { return liveCollection(this, 'children', 'HTMLCollection', () => childrenOf(brand).filter(isElement)); },
    '*.firstChild': brand => childrenOf(brand)[0] || null,
    '*.lastChild': brand => childrenOf(brand)[childrenOf(brand).length - 1] || null,
    '*.firstElementChild': brand => childrenOf(brand).find(isElement) || null,
    '*.lastElementChild': brand => childrenOf(brand).filter(isElement).pop() || null,
    '*.childElementCount': brand => childrenOf(brand).filter(isElement).length,
    '*.isConnected': function () { return connected(this); },
    '*.nextSibling': function (brand) { if (!brand.parent) return null; const list = childrenOf(brandFor(brand.parent)); return list[list.indexOf(this) + 1] || null; },
    '*.previousSibling': function (brand) { if (!brand.parent) return null; const list = childrenOf(brandFor(brand.parent)); return list[list.indexOf(this) - 1] || null; },
    'Document.documentElement': brand => childrenOf(brand).find(isElement) || null,
    'Document.head': brand => { const root = childrenOf(brand).find(isElement); return root ? childrenOf(brandFor(root)).find(node => brandFor(node).tag === 'head') || null : null; },
    'Document.body': brand => { const root = childrenOf(brand).find(isElement); return root ? childrenOf(brandFor(root)).find(node => brandFor(node).tag === 'body') || null : null; },
    '*.ownerDocument': brand => R.host.isA(brand.iface, 'Document') ? null : (brand.document || R.api.singleton('document')),
    'Element.tagName': brand => tagName(brand),
    '*.textContent': brand => R.host.isA(brand.iface, 'Document') || R.host.isA(brand.iface, 'DocumentType') ? null : textOf(brand),
    'Element.innerHTML': brand => serializeChildren(brand),
    'Element.outerHTML': function () { return serializeNode(this, null); },
    'FontFaceSet.ready': function (brand) { return brand.ready || (brand.ready = R.E.Promise.resolve(this)); },
    'Element.localName': brand => brand.tag,
    'Node.baseURI': function (brand) {
      const doc = R.host.isA(brand.iface, 'Document') ? this : (brand.document || R.api.singleton('document'));
      return documentBaseURI(doc);
    },
    'HTMLBaseElement.href': brand => {
      const raw = attribute(brand, 'href');
      const fallback = documentFallbackBaseURI(brand.document);
      if (raw === null) return fallback;
      const [record] = parseURLRecord(raw, fallback);
      return record !== null ? record.href : raw;
    },
    'HTMLImageElement.src': brand => {
      const raw = attribute(brand, 'src');
      return raw === null ? '' : resolveURL(raw, brand.document);
    },
    'HTMLImageElement.width': brand => {
      const attr = attribute(brand, 'width');
      if (attr !== null) {
        const parsed = parseInt(attr, 10);
        if (!Number.isNaN(parsed) && parsed >= 0) return parsed;
      }
      return brand.over.naturalWidth || 0;
    },
    'HTMLImageElement.height': brand => {
      const attr = attribute(brand, 'height');
      if (attr !== null) {
        const parsed = parseInt(attr, 10);
        if (!Number.isNaN(parsed) && parsed >= 0) return parsed;
      }
      return brand.over.naturalHeight || 0;
    },
    'Node.nodeName': function (brand) { if (R.host.isA(brand.iface, 'Element') && brand.tag) return tagName(brand); const encoded = brand.values.nodeName || defaultFor(brand.iface, 'nodeName'); return encoded ? decode(encoded) : undefined; },
    'Element.id': brand => attribute(brand, 'id') || '',
    'Element.className': brand => attribute(brand, 'class') || '',
    'HTMLIFrameElement.contentWindow': function (brand) { if (!brand.contentWindow && connected(this) && R.host.createIframeWindow) brand.contentWindow = R.host.createIframeWindow(); return brand.contentWindow || null; },
    'HTMLElement.offsetHeight': function () { return layoutHeight(this); },
    'HTMLIFrameElement.src': brand => {
      const raw = attribute(brand, 'src');
      return raw === null ? '' : resolveURL(raw, brand.document);
    },
    'Window.length': () => Object.getOwnPropertyNames(R.g).filter(name => /^\d+$/.test(name)).length,
    'HTMLElement.style': brand => {
      let style = brand.cache !== null ? brand.cache.get('style') : undefined;
      if (!style) {
        style = create('CSSStyleProperties');
        brandFor(style).owner = brand;
        (brand.cache || (brand.cache = new R.E.Map())).set('style', style);
      }
      return style;
    },
    'HTMLIFrameElement.contentDocument': function (brand) { const window = getters['HTMLIFrameElement.contentWindow'].call(this, brand); return window ? window.document : null; },
    'Event.target': brand => brand.over.target === undefined ? null : brand.over.target,
    'Storage.length': brand => storageKeys(storageArea(brand)).length,
    'Performance.timeOrigin': brand => brand.timeOrigin !== undefined ? brand.timeOrigin : R.host.timeOrigin,
    'UserActivation.hasBeenActive': () => R.userActivation.at !== null,
    'UserActivation.isActive': () => R.userActivation.at !== null && R.host.timeOrigin + R.host.performanceNow() - R.userActivation.at < transientActivationMs,
    'Document.cookie': () => '',
  });
  Object.assign(setters, {
    'HTMLBaseElement.href': (brand, value) => { (brand.attrs || (brand.attrs = new R.E.Map())).set('href', String(value)); },
    'HTMLImageElement.src': function (brand, value) {
      const text = String(value);
      (brand.attrs || (brand.attrs = new R.E.Map())).set('src', text);
      trustedImage(this, brand, text);
    },
    'HTMLImageElement.width': (brand, value) => {
      (brand.attrs || (brand.attrs = new R.E.Map())).set('width', String(Number(value) >>> 0));
    },
    'HTMLImageElement.height': (brand, value) => {
      (brand.attrs || (brand.attrs = new R.E.Map())).set('height', String(Number(value) >>> 0));
    },
    'HTMLIFrameElement.src': function (brand, value) {
      const text = String(value);
      (brand.attrs || (brand.attrs = new R.E.Map())).set('src', text);
      const address = resolveURL(text, brand.document);
      if (brand.contentWindow && connected(this) && /^https?:/i.test(address) && R.host.loadFrame) navigateFrame(this, brand, address);
    },
    'Element.id': (brand, value) => { (brand.attrs || (brand.attrs = new R.E.Map())).set('id', String(value)); },
    'CharacterData.data': (brand, value) => setCharacterData(brand, String(value)),
    'Node.nodeValue': (brand, value) => { if (isCharacterData(brand)) setCharacterData(brand, value === null ? '' : String(value)); },
    '*.textContent': function (brand, value) {
      const text = value === null ? '' : String(value);
      if (isCharacterData(brand)) return setCharacterData(brand, text);
      if (R.host.isA(brand.iface, 'Document') || R.host.isA(brand.iface, 'DocumentType')) return;
      for (const child of childrenOf(brand).slice()) detach(child);
      if (text !== '') insert(this, R.api.singleton('document').createTextNode(text), null);
    },
    'Element.className': (brand, value) => { (brand.attrs || (brand.attrs = new R.E.Map())).set('class', String(value)); },
    'HTMLTextAreaElement.value': (brand, value) => { brand.over.value = String(value).replace(/\r\n?/g, '\n'); },
    'HTMLInputElement.value': (brand, value) => { brand.over.value = String(value).replace(/[\r\n]/g, ''); },
    'Document.cookie': (brand, value) => {
      const [pair, ...attributes] = String(value).split(';');
      const index = pair.indexOf('=');
      const name = index < 0 ? '' : pair.slice(0, index).trim();
      const content = (index < 0 ? pair : pair.slice(index + 1)).trim();
      let expired = false;
      for (const attribute of attributes) {
        const separator = attribute.indexOf('=');
        const key = (separator < 0 ? attribute : attribute.slice(0, separator)).trim().toLowerCase();
        const setting = separator < 0 ? '' : attribute.slice(separator + 1).trim();
        if (key === 'max-age' && /^-?\d+$/.test(setting) && Number(setting) <= 0) expired = true;
        if (key === 'expires' && Date.parse(setting) <= Date.now()) expired = true;
      }
      const items = cookieItems();
      const existing = items.find(item => item.name === name);
      if (expired) items.splice(items.indexOf(existing), existing ? 1 : 0);
      else if (existing) existing.value = content;
      else items.push({ name, value: content });
      brand.over.cookie = items.map(item => item.name === '' ? item.value : item.name + '=' + item.value).join('; ');
    },
  });
  const navigationEntries = () => {
    const entry = R.api.singleton('performance.navigationEntry');
    return entry ? R.E.Array.of(entry) : new R.E.Array();
  };
  const lookupKnownMedia = (text, parsed) => {
    const raw = R.shape.mediaQueries;
    if (!raw) return null;
    const direct = raw[text];
    if (Array.isArray(direct)) return direct;
    if (!parsed) return null;
    if (!R.shape.normalizedMediaQueries) {
      const map = Object.create(null);
      for (const [key, entry] of Object.entries(raw)) {
        const item = parseMediaFeature(key);
        if (item && (!(item.canon in map) || key === item.canon)) map[item.canon] = entry;
      }
      R.shape.normalizedMediaQueries = map;
    }
    return R.shape.normalizedMediaQueries[parsed.canon] || null;
  };
  // evaluateMediaQuery 优先匹配形状表 mediaQueries，对其余视口/配色/指针/分辨率特性按当前 Realm 状态动态求值
  const evaluateMediaQuery = text => {
    const parsed = parseMediaFeature(text);
    const known = lookupKnownMedia(text, parsed);
    if (!parsed) {
      return { media: known ? known[1] : text, matches: known ? Boolean(R.realmName === 'top' ? known[0] : known[2]) : false };
    }
    const { name, val, canon } = parsed;
    if (name === 'prefers-color-scheme') {
      if (val === null) return { media: canon, matches: true };
      if (val === 'dark' || val === 'light') {
        const media = known ? known[1] : canon;
        if (R.profile.colorScheme === 'dark' || R.profile.colorScheme === 'light') return { media, matches: R.profile.colorScheme === val };
        return { media, matches: known ? Boolean(R.realmName === 'top' ? known[0] : known[2]) : false };
      }
      return { media: text, matches: false };
    }
    if (name === 'any-pointer' && val === 'coarse' && Number(R.g.navigator && R.g.navigator.maxTouchPoints) > 0) {
      return { media: known ? known[1] : canon, matches: true };
    }
    if (name === 'orientation' && (val === 'portrait' || val === 'landscape')) {
      const w = Number(R.g.innerWidth);
      const h = Number(R.g.innerHeight);
      const media = known ? known[1] : canon;
      if (Number.isFinite(w) && Number.isFinite(h)) return { media, matches: val === 'portrait' ? h >= w : w > h };
      return { media, matches: known ? Boolean(R.realmName === 'top' ? known[0] : known[2]) : false };
    }
    let prefix = '';
    let base = name;
    if (name.startsWith('min-')) { prefix = 'min'; base = name.slice(4); }
    else if (name.startsWith('max-')) { prefix = 'max'; base = name.slice(4); }
    if ((base === 'width' || base === 'height' || base === 'device-width' || base === 'device-height') && val !== null) {
      const dim = parseMediaDimension(val);
      if (!dim) return { media: text, matches: false };
      const scale = dim.unit === '' ? (dim.num === 0 ? 1 : 0) : (mediaLengthUnits[dim.unit] || 0);
      if (!scale) return { media: text, matches: false };
      const px = dim.num * scale;
      const canonUnit = dim.unit === '' ? 'px' : dim.unit;
      const media = '(' + name + ': ' + String(dim.num === 0 ? 0 : dim.num) + canonUnit + ')';
      const actual = base.startsWith('device-')
        ? (R.g.screen ? Number(base === 'device-width' ? R.g.screen.width : R.g.screen.height) : NaN)
        : Number(base === 'width' ? R.g.innerWidth : R.g.innerHeight);
      if (!Number.isFinite(actual)) return { media, matches: false };
      const matches = prefix === 'min' ? actual >= px : prefix === 'max' ? actual <= px : actual === px;
      return { media, matches };
    }
    if (base === 'resolution' && val !== null) {
      const dim = parseMediaDimension(val);
      if (!dim || dim.num < 0) return { media: text, matches: false };
      const scale = mediaResolutionUnits[dim.unit] || 0;
      if (!scale) return { media: text, matches: false };
      const target = dim.num * scale;
      const media = '(' + name + ': ' + String(dim.num === 0 ? 0 : dim.num) + dim.unit + ')';
      const dpr = Number(R.g.devicePixelRatio);
      if (!(dpr > 0)) return { media, matches: false };
      const matches = prefix === 'min' ? dpr + 1e-6 >= target : prefix === 'max' ? dpr - 1e-6 <= target : Math.abs(dpr - target) < 1e-4;
      return { media, matches };
    }
    if (known) return { media: known[1], matches: Boolean(R.realmName === 'top' ? known[0] : known[2]) };
    return { media: text, matches: false };
  };
  const styleOf = element => {
    const brand = brandFor(element);
    const style = brand && brand.cache !== null ? brand.cache.get('style') : undefined;
    return style ? brandFor(style).over : {};
  };
  const layoutHeight = element => {
    const brand = brandFor(element);
    if (!brand || !connected(element)) return 0;
    const style = styleOf(element);
    if (style.display === 'none') return 0;
    const explicit = pixels(style.height);
    if (explicit !== null) return explicit;
    const elements = childrenOf(brand).filter(isElement);
    if (elements.length) return elements.reduce((sum, child) => sum + layoutHeight(child), 0);
    const text = textOf(brand);
    if (!text) return 0;
    return pixels(style.lineHeight) ?? Math.round((pixels(style.fontSize) || 16) * 1.2);
  };
  // trustedImage 按 Firefox 图片状态机加载图片，递增 brand.imageLoadSeq 使前一次未完成加载失效
  const trustedImage = (element, brand, source) => {
    const seq = (brand.imageLoadSeq = (brand.imageLoadSeq || 0) + 1);
    brand.over.complete = false;
    brand.over.currentSrc = '';
    brand.over.naturalWidth = 0;
    brand.over.naturalHeight = 0;
    const absolute = resolveURL(source, brand.document);
    const realm = R;
    const finish = (loaded, width = 0, height = 0) => {
      const prev = R; R = realm;
      try {
      if (brand.imageLoadSeq !== seq) return;
      brand.over.currentSrc = absolute;
      brand.over.complete = true;
      brand.over.naturalWidth = loaded ? width : 0;
      brand.over.naturalHeight = loaded ? height : 0;
      const event = create('Event');
      Object.assign(brandFor(event).over, { type: loaded ? 'load' : 'error', timeStamp: R.host.performanceNow(), isTrusted: true });
      dispatch(element, event);
      } finally { R = prev; }
    };
    if (/^data:/i.test(absolute)) {
      const decoded = R.host.decodeDataImage(absolute);
      R.host.queueTask(0, () => finish(decoded.ok, decoded.width, decoded.height));
      return;
    }
    if (/^blob:/i.test(absolute)) {
      const entry = R.host.blobURLs.get(absolute);
      let decoded = { ok: false, width: 0, height: 0 };
      if (entry) {
        const raw = entry.bytes.byteOffset === 0 && entry.bytes.byteLength === entry.bytes.buffer.byteLength ? entry.bytes.buffer : entry.bytes.slice().buffer;
        decoded = R.host.decodeBlobImage(raw, entry.type);
      }
      R.host.queueTask(0, () => finish(decoded.ok, decoded.width, decoded.height));
      return;
    }
    if (/^https?:/i.test(absolute) && R.host.loadImage) R.host.loadImage(absolute, loaded => finish(Boolean(loaded), loaded ? 1 : 0, loaded ? 1 : 0));
    else R.host.queueTask(0, () => finish(false, 0, 0));
  };
  const trusted = (brand, method, iface, args) => {
    const rule = brand.rules[method];
    if (typeof rule !== 'function') throw new R.E.TypeError("Policy " + readValue(null, brand, 'name') + "'s TrustedTypePolicyOptions did not specify a '" + method + "' member.");
    const value = rule(...args);
    const text = value === undefined || value === null ? '' : String(value);
    const object = create(iface);
    brandFor(object).text = text;
    if (iface === 'TrustedScript') R.host.trust(object, text);
    return object;
  };
