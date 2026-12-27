package camoufoxnative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const originAttrHelpersJS = `
  const parseSuffix = suffix => {
    const oa = {};
    if (!suffix || !suffix.startsWith("^")) return { ucid: 0, oa };
    for (const part of suffix.slice(1).split("&")) {
      const eq = part.indexOf("=");
      if (eq <= 0) continue;
      const k = part.slice(0, eq), v = part.slice(eq + 1);
      if (k === "userContextId") oa.userContextId = Number(v) || 0;
      else if (k === "privateBrowsingId") oa.privateBrowsingId = Number(v) || 0;
      else oa[k] = v;
    }
    return { ucid: oa.userContextId || 0, oa };
  };
  const makeSuffix = (oa, targetUcid) => {
    const next = { ...oa };
    if (targetUcid > 0) next.userContextId = targetUcid;
    else delete next.userContextId;
    if (Object.keys(next).length === 0) return "";
    return Services.scriptSecurityManager.createContentPrincipal(Services.io.newURI("https://example.com"), next).originSuffix;
  };
`

// restoreContainerPersistedState 从账户缓存目录恢复跨重启保存的权限、HSTS 与 Alt-Svc 到当前容器
func (worker *Worker) restoreContainerPersistedState(ctx context.Context) error {
	raw := readContainerStateJSON(worker.options.CacheDirectory)
	if len(raw) == 0 {
		return nil
	}
	expr := fmt.Sprintf(`(() => {
  const ucid = %d;
  const state = %s;
`+originAttrHelpersJS+`
  for (const p of state.permissions || []) {
    try {
      const oa = {};
      if (ucid > 0) oa.userContextId = ucid;
      if (p.partition_key) oa.partitionKey = p.partition_key;
      const principal = Services.scriptSecurityManager.createContentPrincipal(Services.io.newURI(p.uri), oa);
      Services.perms.addFromPrincipal(principal, p.type, p.capability, p.expire_type, p.expire_time);
    } catch {}
  }
  try {
    const dsm = Cc["@mozilla.org/security/datastoragemanager;1"].getService(Ci.nsIDataStorageManager);
    const hstsStore = dsm.get(Ci.nsIDataStorageManager.SiteSecurityServiceState);
    for (const item of state.hsts || []) {
      try {
        const caret = item.key.indexOf("^");
        const host = caret >= 0 ? item.key.slice(0, caret) : item.key;
        const suffix = caret >= 0 ? item.key.slice(caret) : "";
        const { oa } = parseSuffix(suffix);
        hstsStore.put(host + makeSuffix(oa, ucid), item.value, Ci.nsIDataStorage.Persistent);
      } catch {}
    }
    const altStore = dsm.get(Ci.nsIDataStorageManager.AlternateServices);
    for (const item of state.alt_svc || []) {
      try {
        const kParts = item.key.split(":");
        if (kParts.length < 6) continue;
        const { oa } = parseSuffix(kParts[kParts.length - 2]);
        kParts[kParts.length - 2] = makeSuffix(oa, ucid);
        let val = item.value;
        const pipe = val.indexOf("|");
        if (pipe >= 0) {
          const vHead = val.slice(0, pipe).split(":");
          if (vHead.length >= 13) {
            const { oa: vOa } = parseSuffix(vHead[vHead.length - 2]);
            vHead[vHead.length - 2] = makeSuffix(vOa, ucid);
            val = vHead.join(":") + val.slice(pipe);
          }
        }
        altStore.put(kParts.join(":"), val, Ci.nsIDataStorage.Persistent);
      } catch {}
    }
  } catch {}
  return "ok";
})()`, worker.userContextID, string(raw))
	_, err := worker.chromeEvaluate(ctx, expr)
	return err
}

// saveContainerPersistedState 刷新当前容器的 IndexedDB/QuotaManager 落盘
// 随后导出权限、HSTS、Alt-Svc 与 storage/default 回写账户缓存目录
func (worker *Worker) saveContainerPersistedState(ctx context.Context) error {
	if worker.options.CacheDirectory == "" || worker.process == nil {
		return nil
	}
	origins := listContainerStorageOrigins(worker.process.profile, worker.userContextID)
	if origins == nil {
		origins = []string{}
	}
	encodedOrigins, err := json.Marshal(origins)
	if err != nil {
		return err
	}
	expr := fmt.Sprintf(`(async () => {
  const ucid = %d;
  const origins = %s;
`+originAttrHelpersJS+`
  const prevQMTesting = Services.prefs.getBoolPref("dom.quotaManager.testing", false);
  if (!prevQMTesting) Services.prefs.setBoolPref("dom.quotaManager.testing", true);
  try {
    for (const origin of origins) {
      try {
        const principal = Services.scriptSecurityManager.createContentPrincipalFromOrigin(origin);
        await new Promise(resolve => {
          try {
            const req = Services.qms.resetStoragesForPrincipal(principal);
            req.callback = () => resolve();
          } catch { resolve(); }
        });
      } catch {}
    }
  } finally {
    if (!prevQMTesting) Services.prefs.clearUserPref("dom.quotaManager.testing");
  }
  const permissions = [];
  try {
    for (const p of Services.perms.all) {
      const oa = p.principal?.originAttributes;
      if (!oa || (oa.userContextId || 0) !== ucid) continue;
      if (p.expireType === Ci.nsIPermissionManager.EXPIRE_SESSION) continue;
      const uri = p.principal.URI?.spec || "";
      if (!uri || (!uri.startsWith("http://") && !uri.startsWith("https://"))) continue;
      permissions.push({
        uri,
        partition_key: oa.partitionKey || "",
        type: p.type,
        capability: p.capability,
        expire_type: p.expireType,
        expire_time: p.expireTime,
      });
    }
  } catch {}
  const hsts = [];
  const alt_svc = [];
  try {
    const dsm = Cc["@mozilla.org/security/datastoragemanager;1"].getService(Ci.nsIDataStorageManager);
    const hstsStore = dsm.get(Ci.nsIDataStorageManager.SiteSecurityServiceState);
    for (const item of hstsStore.getAll()) {
      if (item.type !== Ci.nsIDataStorage.Persistent) continue;
      const caret = item.key.indexOf("^");
      const host = caret >= 0 ? item.key.slice(0, caret) : item.key;
      const suffix = caret >= 0 ? item.key.slice(caret) : "";
      const { ucid: entryUcid, oa } = parseSuffix(suffix);
      if (entryUcid !== ucid) continue;
      hsts.push({ key: host + makeSuffix(oa, 0), value: item.value });
    }
    const altStore = dsm.get(Ci.nsIDataStorageManager.AlternateServices);
    for (const item of altStore.getAll()) {
      if (item.type !== Ci.nsIDataStorage.Persistent) continue;
      const kParts = item.key.split(":");
      if (kParts.length < 6) continue;
      const { ucid: entryUcid, oa } = parseSuffix(kParts[kParts.length - 2]);
      if (entryUcid !== ucid) continue;
      kParts[kParts.length - 2] = makeSuffix(oa, 0);
      let val = item.value;
      const pipe = val.indexOf("|");
      if (pipe >= 0) {
        const vHead = val.slice(0, pipe).split(":");
        if (vHead.length >= 13) {
          const { oa: vOa } = parseSuffix(vHead[vHead.length - 2]);
          vHead[vHead.length - 2] = makeSuffix(vOa, 0);
          val = vHead.join(":") + val.slice(pipe);
        }
      }
      alt_svc.push({ key: kParts.join(":"), value: val });
    }
  } catch {}
  return JSON.stringify({ permissions, hsts, alt_svc });
})()`, worker.userContextID, string(encodedOrigins))
	res, err := worker.chromeEvaluate(ctx, expr)
	if err != nil {
		return err
	}
	if raw, ok := res["value"].(string); ok && strings.HasPrefix(raw, "{") {
		if err := saveContainerStateJSON(worker.options.CacheDirectory, []byte(raw)); err != nil {
			return err
		}
	}
	return saveContainerStorageDefault(worker.process.profile, worker.options.CacheDirectory, worker.userContextID)
}

// clearContainerRuntimeState 清除指定容器残留在主进程中的 Cookie、权限、HSTS、Alt-Svc 与 QuotaManager 存储
func (worker *Worker) clearContainerRuntimeState(ctx context.Context, ucid uint32) {
	expr := fmt.Sprintf(`(async () => {
  const ucid = %d;
`+originAttrHelpersJS+`
  try {
    Services.cookies.removeCookiesWithOriginAttributes(JSON.stringify({ userContextId: ucid }));
  } catch {}
  try {
    for (const p of [...Services.perms.all]) {
      if ((p.principal?.originAttributes?.userContextId || 0) === ucid) {
        try { Services.perms.removeFromPrincipal(p.principal, p.type); } catch {}
      }
    }
  } catch {}
  try {
    const dsm = Cc["@mozilla.org/security/datastoragemanager;1"].getService(Ci.nsIDataStorageManager);
    const hstsStore = dsm.get(Ci.nsIDataStorageManager.SiteSecurityServiceState);
    for (const item of hstsStore.getAll()) {
      const caret = item.key.indexOf("^");
      const suffix = caret >= 0 ? item.key.slice(caret) : "";
      if (parseSuffix(suffix).ucid === ucid) {
        try { hstsStore.remove(item.key, item.type); } catch {}
      }
    }
    const altStore = dsm.get(Ci.nsIDataStorageManager.AlternateServices);
    for (const item of altStore.getAll()) {
      const kParts = item.key.split(":");
      if (kParts.length >= 6 && parseSuffix(kParts[kParts.length - 2]).ucid === ucid) {
        try { altStore.remove(item.key, item.type); } catch {}
      }
    }
  } catch {}
  try {
    await new Promise(resolve => {
      try {
        const req = Services.qms.clearStoragesForOriginAttributesPattern(JSON.stringify({ userContextId: ucid }));
        req.callback = () => resolve();
      } catch { resolve(); }
    });
  } catch {}
  return "ok";
})()`, ucid)
	if worker.host != nil {
		_, _ = worker.host.chromeEvaluate(ctx, expr)
		return
	}
	_, _ = worker.chromeEvaluate(ctx, expr)
}

// closeProxyRelay 关闭并清空当前 Worker 持有的本地代理中转
func (worker *Worker) closeProxyRelay() {
	if worker.proxyRelay != nil {
		_ = worker.proxyRelay.Close()
		worker.proxyRelay = nil
	}
}

// teardownContainer 清理共享宿主上该容器的代理过滤、运行期状态（保留 cache2 HTTP 磁盘缓存以供同账户跨重启复用）与偏好，并关闭本地代理中转
func (worker *Worker) teardownContainer(ctx context.Context) {
	worker.closeProxyRelay()
	if worker.host == nil || !worker.host.alive() {
		return
	}
	ucid := worker.userContextID
	if ucid > 0 {
		worker.host.deleteContainerProxyFilter(ctx, ucid)
		worker.clearContainerRuntimeState(ctx, ucid)
	}
	if len(worker.containerPrefKeys) > 0 {
		if encoded, err := json.Marshal(worker.containerPrefKeys); err == nil {
			expr := fmt.Sprintf(`(() => { const def = Services.prefs.getDefaultBranch("roverfox.s."); for (const k of %s) { try { def.setStringPref(k, ""); } catch {} } })()`, encoded)
			_, _ = worker.host.chromeEvaluate(ctx, expr)
		}
	}
}

// releaseSharedHost 原子递减共享宿主引用；非最后使用者当场执行本账户排队的延迟降帧，关闭本账户全部标签页并清理容器态（宿主缓存锁保持持有），最后使用者负责关闭浏览器并释放宿主缓存锁
func (worker *Worker) releaseSharedHost(graceful bool, contexts []string) error {
	worker.closeProxyRelay()
	worker.stopChromeStreamBridge()
	host := worker.host
	if host == nil {
		return releaseAccountCache(worker.cacheLock)
	}
	slot := getSharedHostSlot(host.key)
	slot.launchMu.Lock()
	host.mu.Lock()
	host.refCount--
	last := host.refCount <= 0
	if last {
		host.closed = true
		if slot.host == host {
			slot.host = nil
		}
	}
	host.mu.Unlock()
	slot.launchMu.Unlock()

	if !last {
		var pending []func()
		host.frameMu.Lock()
		for timer, entry := range host.unboostTimers {
			if entry.worker == worker {
				timer.Stop()
				delete(host.unboostTimers, timer)
				pending = append(pending, entry.unboost)
			}
		}
		host.frameMu.Unlock()
		for _, unboost := range pending {
			unboost()
		}
		if host.alive() {
			cleanCtx, cancelClean := context.WithTimeout(context.Background(), 4*time.Second)
			for _, contextID := range contexts {
				worker.mu.Lock()
				worker.clearSelectedLocked(contextID)
				worker.mu.Unlock()
				_ = worker.closeTab(contextID)
			}
			worker.mu.Lock()
			closedChrome := worker.chromeCtxID
			worker.chromeCtxID = ""
			worker.mu.Unlock()
			if closedChrome != "" {
				host.mu.Lock()
				if host.chromeCtxID == closedChrome {
					host.chromeCtxID = ""
				}
				host.mu.Unlock()
			}
			worker.teardownContainer(cleanCtx)
			cancelClean()
		}
		return releaseAccountCache(worker.cacheLock)
	}

	host.stopFrameTimers()
	host.closeDefaultProxyRelay()
	exitedCleanly := false
	if host.client != nil && host.connection != nil {
		if graceful {
			graceCtx, cancelGrace := context.WithTimeout(context.Background(), gracefulBrowserExitTimeout)
			_, _ = host.client.command(graceCtx, "browser.close", map[string]any{})
			if host.process != nil {
				select {
				case <-host.process.done:
					exitedCleanly = true
				case <-graceCtx.Done():
				}
			}
			cancelGrace()
		}
		if !exitedCleanly {
			endCtx, cancelEnd := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = host.client.command(endCtx, "session.end", map[string]any{})
			cancelEnd()
		}
		_ = host.connection.Close()
	}
	if exitedCleanly {
		host.process.markCleanShutdown()
	}
	closeErr := host.process.Close()
	if host.process == nil || host.process.terminated() {
		closeErr = errors.Join(closeErr, host.releaseHostCacheLock())
		closeErr = errors.Join(closeErr, releaseAccountCache(worker.cacheLock))
	}
	return closeErr
}
