package camoufoxnative

// generateArmFunction 为下一次 Run 安装一次性钩子，拦截 makerSuite[page.key] 注入 digest 并挂载点击取消护栏
// 参数依次为页面对象、请求 ID、digest 与通道；取到 proof 后经通道发出 {sent: true, proof, refresh, compute}，失败时发出 {error}
// request.release 之后返回的 proof 不再通知通道；request.cancel 之后的下一次可信点击在捕获阶段整次拦下
const generateArmFunction = `(page, id, digest, emit) => {
  const makerSuite = window.default_MakerSuite;
  const request = {};
  (page.requests ||= new Map()).set(id, request);
  const guarded = ["pointerdown", "mousedown", "pointerup", "mouseup", "click"];
  let canceled = false, blocking = false, released = false;
  const unguard = () => guarded.forEach(type => removeEventListener(type, guard, true));
  const guard = event => {
    if (!event.isTrusted) return;
    if (event.type === "pointerdown") blocking = canceled;
    if (blocking) {
      event.preventDefault();
      event.stopImmediatePropagation();
    }
    if (event.type === "click") unguard();
  };
  guarded.forEach(type => addEventListener(type, guard, true));
  request.cancel = () => canceled = true;
  makerSuite[page.key] = function(service) {
    makerSuite[page.key] = page.original;
    request.started = true;
    const timing = (` + proofTimingFunction + `)(service);
    return page.original.call(this, service, digest).then(proof => {
      if (!released) {
        const {refresh, compute} = timing();
        emit(JSON.stringify({sent: true, proof, refresh, compute}));
      }
      page.requests?.delete(id);
      return proof;
    }, err => {
      if (!released) emit(JSON.stringify({error: String(err)}));
      page.requests?.delete(id);
      throw err;
    });
  };
  request.release = () => {
    released = true;
    unguard();
    if (makerSuite[page.key] !== page.original) makerSuite[page.key] = page.original;
    page.requests?.delete(id);
  };
}`

// chromeStreamBridgeFunction 在浏览器主窗口界面层一次性安装常驻 XPCOM 网络桥（window.__aistudioBridge）
//   - 页面载入监听（startLoad/endLoad）：采集目录 RPC、GenerateAccessToken、公共头、/generate_204 图片与前端主程序 URL
//   - 请求改写（http-on-modify-request）：替换已登记 GenerateContent 正文与伴随 CountTokens 模型名，
//     未登记或已取消的 GenerateContent 以 NS_BINDING_ABORTED 中止
//   - 响应转发（http-on-examine-*response）：经 nsIStreamListenerTee 与 nsIStreamConverterService 解压，
//     按 "streamId|payload" 流式推回 BiDi 通道
//   - 登录 Cookie（cookie-changed）：同一批变化合并为一次 "cookies|" 通知，每次响应都变的 SIDCC 除外
const chromeStreamBridgeFunction = `(emit, filterUcid) => {
  if (window.__aistudioBridge) return;
  const targetUcid = Number(filterUcid) || 0;
  const { NetUtil } = ChromeUtils.importESModule("resource://gre/modules/NetUtil.sys.mjs");
  const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
  const armedByContext = new Map();
  const boundByChannelId = new Map();
  const activeByStream = new Map();
  const pendingChannels = new Map();
  const readyBodies = new Map();
  const lastTailByContext = new Map();
  const countRewriteByContext = new Map();
  const loadWatch = new Map();
  const loadRespChannels = new Map();
  const loadRPCNames = new Set(["GetLoggingContext", "GetAiStudioBenefitTier", "ListModels"]);
  const statusErrorMessage = code => code === Cr.NS_BINDING_ABORTED
    ? "AbortError: The operation was aborted."
    : "NetworkError when attempting to fetch resource.";
  const bytesToBase64 = bytes => {
    if (typeof bytes.toBase64 === "function") return bytes.toBase64();
    let binary = "";
    for (let start = 0; start < bytes.length; start += 32768) {
      binary += String.fromCharCode(...bytes.subarray(start, start + 32768));
    }
    return btoa(binary);
  };
  const matchContextId = httpChannel => {
    try {
      const li = httpChannel.loadInfo;
      if (!li) return "";
      const bcId = li.browsingContextID || li.frameBrowsingContextID || li.topBrowsingContextID;
      if (!bcId) return "";
      const bc = BrowsingContext.get(bcId);
      if (!bc) return "";
      return NavigableManager.getIdForBrowsingContext(bc) || NavigableManager.getIdForBrowsingContext(bc.top) || "";
    } catch (_) {
      return "";
    }
  };
  const matchTopContextId = httpChannel => {
    try {
      const li = httpChannel.loadInfo;
      if (!li) return "";
      const bcId = li.topBrowsingContextID || li.browsingContextID || li.frameBrowsingContextID;
      if (!bcId) return "";
      const bc = BrowsingContext.get(bcId);
      if (!bc) return "";
      return NavigableManager.getIdForBrowsingContext(bc.top || bc) || NavigableManager.getIdForBrowsingContext(bc) || "";
    } catch (_) {
      return "";
    }
  };
  const channelKey = httpChannel => {
    try {
      return String(httpChannel.QueryInterface(Ci.nsIIdentifiableChannel).channelId);
    } catch (_) {
      try { return String(ChannelWrapper.get(httpChannel).id); } catch (_) { return ""; }
    }
  };
  const teeResponse = (httpChannel, encodingHeader, onChunk, onDone, onError) => {
    const state = {finished: false, pipe: null};
    const finishError = msg => {
      if (state.finished) return;
      state.finished = true;
      try { state.pipe?.outputStream?.close(); } catch (_) {}
      try { state.pipe?.inputStream?.close(); } catch (_) {}
      onError(msg);
    };
    const cancel = () => {
      state.finished = true;
      try { state.pipe?.outputStream?.close(); } catch (_) {}
      try { state.pipe?.inputStream?.close(); } catch (_) {}
    };
    try {
      const pipe = Cc["@mozilla.org/pipe;1"].createInstance(Ci.nsIPipe);
      pipe.init(true, true, 8192, 0xffffffff, null);
      state.pipe = pipe;
      let converter = null, activeReq = null, offset = 0, stopReceived = false, stopStatus = Cr.NS_OK, streamClosed = false;
      const emitSink = {
        QueryInterface: ChromeUtils.generateQI(["nsIStreamListener", "nsIRequestObserver"]),
        onStartRequest() {},
        onDataAvailable(request, inputStream, off, count) {
          if (count <= 0) return;
          const buf = NetUtil.readInputStream(inputStream, count);
          if (state.finished) return;
          onChunk(new Uint8Array(buf));
        },
        onStopRequest() {},
      };
      const maybeFinish = () => {
        if (state.finished || !stopReceived || !streamClosed) return;
        if (!Components.isSuccessCode(stopStatus)) {
          finishError(statusErrorMessage(stopStatus));
          return;
        }
        try { converter?.onStopRequest(activeReq, stopStatus); } catch (err) { finishError(String(err)); return; }
        state.finished = true;
        try { pipe.inputStream.close(); } catch (_) {}
        onDone();
      };
      const reader = {
        QueryInterface: ChromeUtils.generateQI(["nsIInputStreamCallback"]),
        onInputStreamReady() { drain(); },
      };
      const drain = () => {
        if (state.finished) return;
        const sink = converter || emitSink;
        for (;;) {
          let avail = -1;
          try { avail = pipe.inputStream.available(); } catch (_) { avail = -1; }
          if (avail > 0) {
            try { sink.onDataAvailable(activeReq, pipe.inputStream, offset, avail); } catch (err) { finishError(String(err)); return; }
            offset += avail;
            continue;
          }
          if (avail === 0) {
            pipe.inputStream.asyncWait(reader, 0, 0, Services.tm.mainThread);
            return;
          }
          streamClosed = true;
          maybeFinish();
          return;
        }
      };
      const tee = Cc["@mozilla.org/network/stream-listener-tee;1"].createInstance(Ci.nsIStreamListenerTee);
      const requestObserver = {
        QueryInterface: ChromeUtils.generateQI(["nsIRequestObserver"]),
        onStartRequest(request) {
          activeReq = request;
          const encodings = encodingHeader.split(",").map(s => s.trim().toLowerCase()).filter(s => s && s !== "identity");
          if (encodings.length > 0) {
            const scs = Cc["@mozilla.org/streamConverters;1"].getService(Ci.nsIStreamConverterService);
            let nextListener = emitSink;
            for (const rawEnc of encodings) {
              const enc = rawEnc === "x-gzip" ? "gzip" : rawEnc;
              converter = scs.asyncConvertData(enc, "uncompressed", nextListener, null);
              nextListener = converter;
            }
            converter?.onStartRequest(request, null);
          }
          drain();
        },
        onStopRequest(request, statusCode) {
          activeReq = request;
          stopReceived = true;
          stopStatus = statusCode;
          try { pipe.outputStream.close(); } catch (_) {}
          drain();
          if (!state.finished && !Components.isSuccessCode(statusCode)) {
            finishError(statusErrorMessage(statusCode));
          }
        },
      };
      const originalListener = httpChannel.QueryInterface(Ci.nsITraceableChannel).setNewListener(tee);
      tee.init(originalListener, pipe.outputStream, requestObserver);
    } catch (err) {
      finishError(String(err));
    }
    return {cancel};
  };
  const applyBodyBytes = (httpChannel, bin) => {
    const hi = httpChannel.QueryInterface(Ci.nsIHttpChannelInternal);
    const prevObservers = hi.requestObserversCalled;
    hi.requestObserversCalled = false;
    try {
      const up = httpChannel.QueryInterface(Ci.nsIUploadChannel2);
      const stream = Cc["@mozilla.org/io/string-input-stream;1"].createInstance(Ci.nsIStringInputStream);
      stream.setByteStringData(bin);
      up.explicitSetUploadStream(stream, null, -1, httpChannel.requestMethod, false);
      httpChannel.setRequestHeader("Content-Length", String(bin.length), false);
    } finally {
      hi.requestObserversCalled = prevObservers;
    }
  };
  const readUploadBody = httpChannel => {
    let stream;
    try { stream = httpChannel.QueryInterface(Ci.nsIUploadChannel).uploadStream; } catch (_) { return null; }
    if (!stream) return null;
    let seekable = null;
    try { seekable = stream.QueryInterface(Ci.nsISeekableStream); } catch (_) {}
    let pos = 0;
    if (seekable) {
      try { pos = seekable.tell(); seekable.seek(Ci.nsISeekableStream.NS_SEEK_SET, 0); } catch (_) {}
    }
    let raw = "";
    try {
      const avail = stream.available();
      if (avail > 0) {
        const bis = Cc["@mozilla.org/binaryinputstream;1"].createInstance(Ci.nsIBinaryInputStream);
        bis.setInputStream(stream);
        raw = bis.readBytes(avail);
      }
    } finally {
      if (seekable) {
        try { seekable.seek(Ci.nsISeekableStream.NS_SEEK_SET, pos); } catch (_) {}
      }
    }
    const sep = raw.indexOf("\r\n\r\n");
    if (sep >= 0 && !raw.startsWith("[") && raw.slice(0, sep).toLowerCase().includes("content-type:")) {
      return raw.slice(sep + 4);
    }
    return raw;
  };
  const parseUploadFields = bin => {
    if (!bin) return null;
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    try {
      const fields = JSON.parse(new TextDecoder().decode(bytes));
      return Array.isArray(fields) ? fields : null;
    } catch (_) {
      return null;
    }
  };
  const b64urlAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_";
  const makeResponseId = () => {
    const rnd = new Uint8Array(46);
    crypto.getRandomValues(rnd);
    let a = "", b = "";
    for (let i = 0; i < 23; i++) a += b64urlAlphabet[rnd[i] & 63];
    for (let i = 23; i < 46; i++) b += b64urlAlphabet[rnd[i] & 63];
    return "v1_" + btoa("\x0a\x17" + a + "\x12\x17" + b).replace(/=+$/, "");
  };
  const extractBalancedArray = (text, endIdx) => {
    if (endIdx < 0 || text[endIdx] !== "]") return null;
    let depth = 0, inStr = false, esc = false;
    for (let i = endIdx; i >= 0; i--) {
      const ch = text[i];
      if (inStr) {
        if (ch === '"' && !esc) {
          let slashes = 0;
          for (let j = i - 1; j >= 0 && text[j] === "\\"; j--) slashes++;
          if ((slashes & 1) === 0) inStr = false;
        }
        continue;
      }
      if (ch === '"') { inStr = true; continue; }
      if (ch === "]") depth++;
      else if (ch === "[") {
        depth--;
        if (depth === 0) {
          try {
            const parsed = JSON.parse(text.slice(i, endIdx + 1));
            return Array.isArray(parsed) ? parsed : null;
          } catch (_) {
            return null;
          }
        }
      }
    }
    return null;
  };
  const extractResponseTailMeta = text => {
    let timing = null;
    const timingMarker = text.lastIndexOf(",[null,null,null,[");
    if (timingMarker >= 0) {
      let depth = 0, inStr = false;
      for (let i = timingMarker + 1; i < text.length; i++) {
        const ch = text[i];
        if (inStr) {
          if (ch === "\\") { i++; continue; }
          if (ch === '"') inStr = false;
          continue;
        }
        if (ch === '"') { inStr = true; continue; }
        if (ch === "[") depth++;
        else if (ch === "]") {
          depth--;
          if (depth === 0) {
            try {
              const parsed = JSON.parse(text.slice(timingMarker + 1, i + 1));
              if (Array.isArray(parsed) && parsed.length === 4 && Array.isArray(parsed[3]) && parsed[3].length >= 3) {
                timing = parsed[3];
              }
            } catch (_) {}
            break;
          }
        }
      }
    }
    let usage = null;
    const idMarker = text.lastIndexOf(',null,null,null,null,"v1_');
    if (idMarker > 0) {
      usage = extractBalancedArray(text, idMarker - 1);
    }
    return usage || timing ? {usage, timing} : null;
  };
  const buildContinuationEndBody = ctxId => {
    const meta = lastTailByContext.get(ctxId);
    let promptTokens = 0;
    if (meta && Array.isArray(meta.usage)) {
      if (typeof meta.usage[2] === "number" && meta.usage[2] > 0) promptTokens = meta.usage[2];
      else if (typeof meta.usage[0] === "number" && meta.usage[0] > 0) promptTokens = meta.usage[0];
    }
    const usage = [promptTokens, null, promptTokens, null, [[1, promptTokens]]];
    const chunks = [
      [[[[[[null, ""]], "model"], 1]], null, usage, null, null, null, null, makeResponseId()],
    ];
    if (meta && Array.isArray(meta.timing) && meta.timing.length >= 3) {
      chunks.push([null, null, null, [String(Date.now() * 1000), meta.timing[1], meta.timing[2]]]);
    }
    return JSON.stringify([chunks]);
  };
  const replyContinuationEnd = (ctxId, httpChannel) => {
    const replaced = Cc["@mozilla.org/network/replaced-http-response;1"].createInstance(Ci.nsIReplacedHttpResponse);
    replaced.responseStatus = 200;
    replaced.responseStatusText = "OK";
    replaced.responseBody = buildContinuationEndBody(ctxId);
    replaced.setResponseHeader("Content-Type", "application/json+protobuf; charset=UTF-8", false);
    replaced.setResponseHeader("Access-Control-Allow-Origin", "https://aistudio.google.com", false);
    replaced.setResponseHeader("Access-Control-Allow-Credentials", "true", false);
    replaced.setResponseHeader("Cache-Control", "private", false);
    httpChannel.QueryInterface(Ci.nsIHttpChannelInternal).setResponseOverride(replaced);
  };
  const rewriteCountModel = (bin, targetModel) => {
    if (!bin || !targetModel) return null;
    const fields = parseUploadFields(bin);
    if (!fields || fields.length === 0 || typeof fields[0] !== "string" || !fields[0].startsWith("models/")) {
      return null;
    }
    let changed = false;
    if (fields[0] !== targetModel) {
      fields[0] = targetModel;
      changed = true;
    }
    if (fields.length > 2 && Array.isArray(fields[2]) && fields[2].length > 0 && typeof fields[2][0] === "string" && fields[2][0].startsWith("models/") && fields[2][0] !== targetModel) {
      fields[2][0] = targetModel;
      changed = true;
    }
    if (!changed) return null;
    const encoded = new TextEncoder().encode(JSON.stringify(fields));
    let out = "";
    for (let start = 0; start < encoded.length; start += 32768) {
      out += String.fromCharCode(...encoded.subarray(start, start + 32768));
    }
    return out;
  };
  const observer = {
    observe(subject, topic) {
      let httpChannel;
      try { httpChannel = subject.QueryInterface(Ci.nsIHttpChannel); } catch (_) { return; }
      if (targetUcid > 0 && (httpChannel.loadInfo?.originAttributes?.userContextId || 0) !== targetUcid) return;
      if (topic === "http-on-modify-request") {
        let filePath = "";
        try { filePath = httpChannel.URI.filePath; } catch (_) { return; }
        if (loadWatch.size > 0) {
          let host = "";
          try { host = httpChannel.URI.asciiHost.toLowerCase(); } catch (_) {}
          if (httpChannel.requestMethod === "POST" && host === "alkalimakersuite-pa.clients6.google.com") {
            const ctxId = matchTopContextId(httpChannel);
            const watch = ctxId ? loadWatch.get(ctxId) : null;
            if (watch) {
              if (!watch.headersSent) {
                let visitId = "";
                try { visitId = httpChannel.getRequestHeader("x-aistudio-visit-id"); } catch (_) {}
                if (visitId) {
                  const hdrs = {};
                  try {
                    httpChannel.visitRequestHeaders({
                      visitHeader(name, value) {
                        if (name) hdrs[name.toLowerCase()] = value;
                      },
                    });
                  } catch (_) {}
                  watch.headersSent = true;
                  emit("load|" + ctxId + "|" + JSON.stringify({headers: hdrs}));
                }
              }
              if (filePath === "` + accessTokenPath + `") {
                const key = channelKey(httpChannel);
                if (key) loadRespChannels.set(key, {ctxId, kind: "accessToken"});
              } else {
                const base = filePath.slice(filePath.lastIndexOf("/") + 1);
                if (loadRPCNames.has(base)) {
                  const key = channelKey(httpChannel);
                  if (key) loadRespChannels.set(key, {ctxId, kind: "rpc", name: base});
                }
              }
            }
          } else if (host === "aistudio.google.com" && (filePath === "/generate_204" || filePath.endsWith("/generate_204"))) {
            const ctxId = matchTopContextId(httpChannel);
            const watch = ctxId ? loadWatch.get(ctxId) : null;
            if (watch && !watch.imageSent) {
              const key = channelKey(httpChannel);
              if (key) loadRespChannels.set(key, {ctxId, kind: "image"});
            }
          } else if (host === "www.gstatic.com" && filePath.includes("/boq-makersuite/_/js/") && filePath.endsWith("/m=_b")) {
            const ctxId = matchTopContextId(httpChannel);
            const watch = ctxId ? loadWatch.get(ctxId) : null;
            if (watch && !watch.bundleSent) {
              const key = channelKey(httpChannel);
              if (key) loadRespChannels.set(key, {ctxId, kind: "bundle", url: httpChannel.URI.spec});
            }
          }
        }
        if (httpChannel.requestMethod !== "POST") return;
        if (filePath.endsWith("` + generateContentPath + `")) {
          let contentType = "";
          try { contentType = httpChannel.getRequestHeader("Content-Type"); } catch (_) {}
          const directAt = contentType.indexOf("` + directGenerateMark + `");
          if (directAt >= 0) {
            httpChannel.setRequestHeader("Content-Type", contentType.slice(0, directAt), false);
            return;
          }
          const ctxId = matchContextId(httpChannel);
          if (!ctxId) return;
          const streamId = armedByContext.get(ctxId);
          if (!streamId) {
            replyContinuationEnd(ctxId, httpChannel);
            return;
          }
          armedByContext.delete(ctxId);
          const key = channelKey(httpChannel);
          if (!key) {
            readyBodies.delete(streamId);
            try { httpChannel.cancel(Cr.NS_BINDING_ABORTED); } catch (_) {}
            emit(streamId + "|" + JSON.stringify({error: "缺少网络请求标识"}));
            return;
          }
          const ready = readyBodies.get(streamId);
          if (ready !== undefined) {
            readyBodies.delete(streamId);
            try {
              applyBodyBytes(httpChannel, atob(ready));
            } catch (err) {
              try { httpChannel.cancel(Cr.NS_BINDING_ABORTED); } catch (_) {}
              emit(streamId + "|" + JSON.stringify({error: "替换请求正文失败: " + String(err)}));
              return;
            }
            boundByChannelId.set(key, {streamId, ctxId, channel: httpChannel});
            emit(streamId + "|" + JSON.stringify({sent: true}));
          } else {
            boundByChannelId.set(key, {streamId, ctxId, channel: httpChannel});
            httpChannel.suspend();
            pendingChannels.set(streamId, {channel: httpChannel, key});
          }
          return;
        }
        if (countRewriteByContext.size > 0 && filePath.endsWith("` + countTokensPath + `")) {
          const ctxId = matchContextId(httpChannel);
          if (!ctxId) return;
          const rule = countRewriteByContext.get(ctxId);
          if (!rule) return;
          countRewriteByContext.delete(ctxId);
          if (Date.now() > rule.until) return;
          try {
            const raw = readUploadBody(httpChannel);
            const rewritten = rewriteCountModel(raw, rule.model);
            if (rewritten !== null) {
              applyBodyBytes(httpChannel, rewritten);
            }
          } catch (_) {}
        }
        return;
      }
      if (boundByChannelId.size === 0 && loadRespChannels.size === 0) return;
      const key = channelKey(httpChannel);
      if (!key) return;
      const loadEntry = loadRespChannels.get(key);
      if (loadEntry) {
        loadRespChannels.delete(key);
        const watch = loadWatch.get(loadEntry.ctxId);
        if (!watch) return;
        if (loadEntry.kind === "image") {
          watch.imageSent = true;
          emit("load|" + loadEntry.ctxId + "|" + JSON.stringify({image: true}));
          return;
        }
        if (loadEntry.kind === "bundle") {
          if (topic !== "http-on-stop-request") {
            watch.bundleSent = true;
            emit("load|" + loadEntry.ctxId + "|" + JSON.stringify({bundle: loadEntry.url}));
          }
          return;
        }
        if (topic === "http-on-stop-request") return;
        let status = 0;
        try { status = httpChannel.responseStatus; } catch (_) {}
        if (loadEntry.kind === "accessToken" && status !== 200) {
          emit("load|" + loadEntry.ctxId + "|" + JSON.stringify({accessTokenStatus: status}));
          return;
        }
        let encodingHeader = "";
        try {
          httpChannel.visitResponseHeaders({
            visitHeader(name, value) {
              if (name.toLowerCase() === "content-encoding") {
                encodingHeader = encodingHeader ? encodingHeader + "," + value : value;
              }
            },
          });
        } catch (_) {}
        const chunks = [];
        teeResponse(
          httpChannel,
          encodingHeader,
          bytes => chunks.push(bytes),
          () => {
            if (!loadWatch.has(loadEntry.ctxId)) return;
            let total = 0;
            for (const c of chunks) total += c.length;
            const merged = new Uint8Array(total);
            let pos = 0;
            for (const c of chunks) { merged.set(c, pos); pos += c.length; }
            const b64 = bytesToBase64(merged);
            if (loadEntry.kind === "rpc") {
              emit("load|" + loadEntry.ctxId + "|" + JSON.stringify({rpc: loadEntry.name, bodyB64: b64}));
            } else {
              emit("load|" + loadEntry.ctxId + "|" + JSON.stringify({accessTokenStatus: 200, accessTokenBodyB64: b64}));
            }
          },
          () => {},
        );
        return;
      }
      const bound = boundByChannelId.get(key);
      if (!bound) return;
      const streamId = bound.streamId;
      boundByChannelId.delete(key);
      const send = payload => emit(streamId + "|" + payload);
      if (topic === "http-on-stop-request") {
        const code = httpChannel.status || 0;
        send(JSON.stringify({error: Components.isSuccessCode(code) ? "NetworkError: response ended without headers." : statusErrorMessage(code)}));
        return;
      }
      const headers = [];
      let encodingHeader = "";
      try {
        httpChannel.visitResponseHeaders({
          visitHeader(name, value) {
            const lower = name.toLowerCase();
            if (lower === "content-encoding") {
              encodingHeader = encodingHeader ? encodingHeader + "," + value : value;
              return;
            }
            if (lower === "content-length") return;
            headers.push([name, value]);
          },
        });
      } catch (_) {}
      let status = 0;
      try { status = httpChannel.responseStatus; } catch (_) {}
      send(JSON.stringify({status, headers}));
      const tailChunks = [];
      let tailBytes = 0;
      const handle = teeResponse(
        httpChannel,
        encodingHeader,
        bytes => {
          tailChunks.push(bytes);
          tailBytes += bytes.length;
          while (tailBytes > 4096 && tailChunks.length > 1) {
            tailBytes -= tailChunks.shift().length;
          }
          send(bytesToBase64(bytes));
        },
        () => {
          activeByStream.delete(streamId);
          if (tailBytes > 0 && bound.ctxId) {
            const merged = new Uint8Array(tailBytes);
            let pos = 0;
            for (const c of tailChunks) { merged.set(c, pos); pos += c.length; }
            const tailSlice = merged.length > 4096 ? merged.subarray(merged.length - 4096) : merged;
            const meta = extractResponseTailMeta(new TextDecoder("utf-8", {fatal: false}).decode(tailSlice));
            if (meta) lastTailByContext.set(bound.ctxId, meta);
          }
          send(JSON.stringify({done: true}));
        },
        msg => {
          activeByStream.delete(streamId);
          send(JSON.stringify({error: msg}));
        },
      );
      activeByStream.set(streamId, handle);
    },
  };
  const bridgeTopics = [
    "http-on-modify-request",
    "http-on-examine-response",
    "http-on-examine-cached-response",
    "http-on-examine-merged-response",
    "http-on-stop-request",
  ];
  for (const t of bridgeTopics) Services.obs.addObserver(observer, t);
  let cookiesQueued = false;
  const cookieObserver = {
    observe(subject) {
      const cookie = subject?.QueryInterface(Ci.nsICookieNotification).cookie;
      if (!cookie || cookiesQueued || (cookie.originAttributes.userContextId || 0) !== targetUcid) return;
      if (!cookie.name.includes("SID") || cookie.name.endsWith("SIDCC")) return;
      cookiesQueued = true;
      Services.tm.dispatchToMainThread(() => {
        cookiesQueued = false;
        if (!destroyed) emit("cookies|");
      });
    },
  };
  Services.obs.addObserver(cookieObserver, "cookie-changed");
  let destroyed = false;
  const destroy = () => {
    if (destroyed) return;
    destroyed = true;
    for (const t of bridgeTopics) {
      try { Services.obs.removeObserver(observer, t); } catch (_) {}
    }
    try { Services.obs.removeObserver(cookieObserver, "cookie-changed"); } catch (_) {}
    lastTailByContext.clear();
    delete window.__aistudioBridge;
  };
  window.addEventListener("unload", destroy, { once: true });
  window.__aistudioBridge = {
    destroy,
    startLoad(contextId) {
      loadWatch.set(String(contextId), {headersSent: false, bundleSent: false, imageSent: false});
    },
    endLoad(contextId) {
      const ctx = String(contextId);
      loadWatch.delete(ctx);
      for (const [k, v] of loadRespChannels) {
        if (v.ctxId === ctx) loadRespChannels.delete(k);
      }
    },
    armContext(contextId, streamId, countModel, countTtlMs) {
      const ctx = String(contextId), sid = String(streamId);
      readyBodies.delete(sid);
      armedByContext.set(ctx, sid);
      const model = String(countModel || "");
      if (model) {
        countRewriteByContext.set(ctx, {model, until: Date.now() + Number(countTtlMs || 0)});
      } else {
        countRewriteByContext.delete(ctx);
      }
    },
    deliverBody(streamId, b64) {
      const sid = String(streamId);
      const pending = pendingChannels.get(sid);
      if (pending) {
        pendingChannels.delete(sid);
        try {
          applyBodyBytes(pending.channel, atob(String(b64)));
        } catch (err) {
          boundByChannelId.delete(pending.key);
          try { pending.channel.cancel(Cr.NS_BINDING_ABORTED); } catch (_) {}
          try { pending.channel.resume(); } catch (_) {}
          throw err;
        }
        emit(sid + "|" + JSON.stringify({sent: true}));
        pending.channel.resume();
        return "resumed";
      }
      for (const value of armedByContext.values()) {
        if (value === sid) {
          readyBodies.set(sid, String(b64));
          return "queued";
        }
      }
      return "canceled";
    },
    unarm(contextId, streamId) {
      const ctx = String(contextId), sid = String(streamId);
      if (armedByContext.get(ctx) === sid) armedByContext.delete(ctx);
      countRewriteByContext.delete(ctx);
      readyBodies.delete(sid);
      const pending = pendingChannels.get(sid);
      if (pending) {
        pendingChannels.delete(sid);
        boundByChannelId.delete(pending.key);
        try { pending.channel.cancel(Cr.NS_BINDING_ABORTED); } catch (_) {}
        try { pending.channel.resume(); } catch (_) {}
      }
      for (const [k, v] of boundByChannelId) {
        if (v.streamId === sid) {
          boundByChannelId.delete(k);
        }
      }
      const st = activeByStream.get(sid);
      if (st) {
        activeByStream.delete(sid);
        st.cancel();
      }
    },
  };
}`

const (
	chromeBridgeStartLoadFunction   = `contextId => window.__aistudioBridge?.startLoad(contextId)`
	chromeBridgeEndLoadFunction     = `contextId => window.__aistudioBridge?.endLoad(contextId)`
	chromeBridgeArmFunction         = `(contextId, streamId, countModel, countTtlMs) => window.__aistudioBridge?.armContext(contextId, streamId, countModel, countTtlMs)`
	chromeBridgeDeliverBodyFunction = `(streamId, b64) => window.__aistudioBridge ? window.__aistudioBridge.deliverBody(streamId, b64) : "missing"`
	chromeBridgeUnarmFunction       = `(contextId, streamId) => window.__aistudioBridge?.unarm(contextId, streamId)`
)
