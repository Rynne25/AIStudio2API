package camoufoxnative

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
)

const servicePreloadFunction = `emit => {
  if (window !== window.top || location.origin !== 'https://aistudio.google.com' || document.readyState !== 'loading') return;
  let pendingSend = null, swallowKeyup = false;
  const pause = Object.assign(Object.create(null), {
    arm: fn => { pendingSend = fn; swallowKeyup = false; },
    release: fn => { if (!fn) { pendingSend = null; swallowKeyup = false; } else if (pendingSend === fn) { pendingSend = null; } },
  });
  window.addEventListener('keydown', event => {
    if (!event.isTrusted || event.key !== 'Pause' || !pendingSend) return;
    event.preventDefault();
    event.stopImmediatePropagation();
    const fn = pendingSend;
    pendingSend = null;
    swallowKeyup = true;
    fn();
  }, true);
  window.addEventListener('keyup', event => {
    if (!event.isTrusted || event.key !== 'Pause' || !swallowKeyup) return;
    swallowKeyup = false;
    event.preventDefault();
    event.stopImmediatePropagation();
  }, true);
  const pauseSymbol = Symbol();
  Object.defineProperty(window, 'default_MakerSuite', {configurable: true, enumerable: false, get: () => undefined, set: namespace => {
    delete window.default_MakerSuite;
    window.default_MakerSuite = namespace;
    queueMicrotask(() => {
      for (const key of Object.keys(namespace)) {
        let prototype, original;
        try {
          prototype = typeof namespace[key] === 'function' ? namespace[key].prototype : null;
          original = prototype && Object.getOwnPropertyDescriptor(prototype, 'getMetadata')?.value;
          if (typeof original !== 'function' || typeof prototype.initialize !== 'function' || !String(original).includes('X-Goog-Api-Key')) continue;
        } catch (_) {
          continue;
        }
        prototype.getMetadata = function() {
          prototype.getMetadata = original;
          this[pauseSymbol] = pause;
          emit(this);
          return original.apply(this, arguments);
        };
        return;
      }
    });
  }});
}`

// pageObjectFunction 从官网 WAA service 构造 Worker 持有的页面对象，找不到高层 proof 函数时返回 null
//   - key、original：default_MakerSuite 中调用 .snapshot({ 的高层 proof 函数名与引用
//   - pause：早期捕获 Pause 键的控制器（提取后立即删除 service 上的临时 Symbol）
//   - snapshot(digest)：以该 service 为上下文调用 original 取 proof
const pageObjectFunction = `service => {
  let pause = null;
  for (const symbol of Object.getOwnPropertySymbols(service)) {
    const value = service[symbol];
    if (value && Object.getPrototypeOf(value) === null && typeof value.arm === 'function' && typeof value.release === 'function') {
      pause = value;
      delete service[symbol];
      break;
    }
  }
  const makerSuite = window.default_MakerSuite;
  for (const key of Object.keys(makerSuite)) {
    let original;
    try {
      original = makerSuite[key];
      if (typeof original !== 'function') continue;
      const source = original.toString();
      if (!source.includes('.snapshot({') || !source.includes('content') || !source.includes('yield')) continue;
    } catch (_) {
      continue;
    }
    return {key, original, service, pause, snapshot: digest => original.call(makerSuite, service, digest)};
  }
  return null;
}`

// pageCatalogRPCs 是官网页面载入时读取条款状态、权益与模型目录的 RPC
var pageCatalogRPCs = []string{"GetLoggingContext", "GetAiStudioBenefitTier", "ListModels"}

func (client *bidiClient) startLoad(contextID string) {
	client.mu.Lock()
	client.loads[contextID] = &pageLoad{
		notify:    make(chan struct{}, 1),
		rpcBodies: make(map[string][]byte),
	}
	client.mu.Unlock()
}

// bridgeLoadEvent 是主窗口桥在页面载入期间推送的单条网络摘要事件
type bridgeLoadEvent struct {
	Headers            map[string]string `json:"headers"`
	RPC                string            `json:"rpc"`
	BodyB64            string            `json:"bodyB64"`
	Image              bool              `json:"image"`
	Bundle             string            `json:"bundle"`
	AccessTokenStatus  int               `json:"accessTokenStatus"`
	AccessTokenBodyB64 string            `json:"accessTokenBodyB64"`
}

func (client *bidiClient) applyBridgeLoadEvent(contextID, payload string) {
	var event bridgeLoadEvent
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return
	}
	if event.AccessTokenStatus != 0 {
		client.accessTokenStatus.Store(int64(event.AccessTokenStatus))
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	load := client.loads[contextID]
	if load == nil {
		return
	}
	signal := func() {
		if load.notify != nil {
			select {
			case load.notify <- struct{}{}:
			default:
			}
		}
	}
	if len(event.Headers) > 0 && load.headers == nil {
		load.headers = event.Headers
		signal()
	}
	if event.Image && !load.image {
		load.image = true
		signal()
	}
	if event.Bundle != "" && load.bundle == "" {
		load.bundle = event.Bundle
	}
	if event.RPC != "" && slices.Contains(pageCatalogRPCs, event.RPC) {
		if decoded, err := base64.StdEncoding.DecodeString(event.BodyB64); err == nil {
			load.rpcBodies[event.RPC] = decoded
			signal()
		}
	}
	if event.AccessTokenStatus != 0 {
		load.accessTokenStatus = event.AccessTokenStatus
		load.accessTokenAt = time.Now()
		if event.AccessTokenStatus == http.StatusOK && event.AccessTokenBodyB64 != "" {
			if decoded, err := base64.StdEncoding.DecodeString(event.AccessTokenBodyB64); err == nil {
				load.accessTokenBody = decoded
			}
		} else {
			load.accessTokenBody = nil
		}
	}
}

// endLoad 停止记下 contextID 标签页的网络状态，并移除载入前安装的 localStorage preload
func (client *bidiClient) endLoad(contextID string) {
	client.mu.Lock()
	delete(client.loads, contextID)
	scriptID := client.localStoragePreloads[contextID]
	delete(client.localStoragePreloads, contextID)
	client.mu.Unlock()
	if scriptID != "" {
		removeCtx, cancel := context.WithTimeout(context.Background(), pageReleaseTimeout)
		defer cancel()
		_, _ = client.command(removeCtx, "script.removePreloadScript", map[string]any{"script": scriptID})
	}
}

// waitLoad 在 timeout 内等待 contextID 标签页的载入状态满足 ready，遇到页面拒绝跳转或浏览器断连时立即返回真实原因，what 为超时错误中页面没有做到的事
func (client *bidiClient) waitLoad(ctx context.Context, contextID string, timeout time.Duration, what string, ready func(*pageLoad) bool) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		client.mu.Lock()
		denial := client.denialForLocked(contextID)
		failure := client.failure
		load := client.loads[contextID]
		done := load != nil && ready(load)
		var notify chan struct{}
		if load != nil {
			notify = load.notify
		}
		client.mu.Unlock()
		if denial != nil {
			return denial
		}
		if done {
			return nil
		}
		if failure != nil {
			return failure
		}
		select {
		case <-notify:
		case <-client.done:
			client.mu.Lock()
			err := client.failure
			client.mu.Unlock()
			if err != nil {
				return err
			}
			return errors.New("BiDi 连接已断开")
		case <-timer.C:
			return fmt.Errorf("页面载入 %s 内没有%s", timeout, what)
		case <-ctx.Done():
			return fmt.Errorf("等待页面载入%s: %w", what, ctx.Err())
		}
	}
}

// pageCatalog 等页面目录 RPC 的响应都送达后返回它们的正文
func (client *bidiClient) pageCatalog(ctx context.Context, contextID string, timeout time.Duration) (PageCatalog, error) {
	err := client.waitLoad(ctx, contextID, timeout, "完成目录 RPC", func(load *pageLoad) bool { return len(load.rpcBodies) == len(pageCatalogRPCs) })
	client.mu.Lock()
	bodies, bundle := maps.Clone(client.loads[contextID].rpcBodies), client.loads[contextID].bundle
	client.mu.Unlock()
	if err != nil {
		return PageCatalog{}, fmt.Errorf("%w，已完成 %v", err, slices.Sorted(maps.Keys(bodies)))
	}
	return PageCatalog{Logging: bodies["GetLoggingContext"], Tier: bodies["GetAiStudioBenefitTier"], Models: bodies["ListModels"], Bundle: bundle}, nil
}

// parseAccessToken 解析 GenerateAccessToken 响应数组首槽中的 OAuth access token，非字符串数组时返回空串
func parseAccessToken(body []byte) string {
	var fields []json.RawMessage
	if json.Unmarshal(body, &fields) != nil || len(fields) == 0 {
		return ""
	}
	var token string
	if json.Unmarshal(fields[0], &token) != nil {
		return ""
	}
	return strings.TrimSpace(token)
}

// pageAccessToken 返回冷启动期间已完成的 GenerateAccessToken 的令牌与完成时刻，401 返回 denied=true，未完成或无法解析时返回空值
func (client *bidiClient) pageAccessToken(contextID string) (string, time.Time, bool) {
	client.mu.Lock()
	defer client.mu.Unlock()
	load := client.loads[contextID]
	switch {
	case load == nil:
		return "", time.Time{}, false
	case load.accessTokenStatus == http.StatusUnauthorized:
		return "", load.accessTokenAt, true
	case load.accessTokenStatus != http.StatusOK:
		return "", time.Time{}, false
	}
	token := parseAccessToken(load.accessTokenBody)
	if token == "" {
		return "", time.Time{}, false
	}
	return token, load.accessTokenAt, false
}

func remoteBytesValue(value any) string {
	item, _ := value.(map[string]any)
	raw, _ := item["value"].(string)
	return raw
}

type pointerPoint struct {
	X int
	Y int
}

func (client *bidiClient) lastPointer(contextID string) (pointerPoint, bool) {
	client.mu.Lock()
	defer client.mu.Unlock()
	pos, ok := client.pointerPos[contextID]
	return pos, ok
}

func (client *bidiClient) setPointer(contextID string, x, y int) {
	client.mu.Lock()
	if client.pointerPos == nil {
		client.pointerPos = make(map[string]pointerPoint)
	}
	client.pointerPos[contextID] = pointerPoint{X: x, Y: y}
	client.mu.Unlock()
}

func (client *bidiClient) setPageHandle(contextID string, handle pageHandle) {
	client.mu.Lock()
	if client.pageHandles == nil {
		client.pageHandles = make(map[string]pageHandle)
	}
	client.pageHandles[contextID] = handle
	client.mu.Unlock()
}

func (client *bidiClient) pageHandleFor(contextID string) pageHandle {
	client.mu.Lock()
	defer client.mu.Unlock()
	return client.pageHandles[contextID]
}

func (client *bidiClient) setContextBehavior(contextID string, account rhythm.Rhythm, style PointerStyle) {
	client.mu.Lock()
	if client.contextRhythms == nil {
		client.contextRhythms = make(map[string]rhythm.Rhythm)
	}
	if client.contextPointerStyles == nil {
		client.contextPointerStyles = make(map[string]PointerStyle)
	}
	client.contextRhythms[contextID] = account
	client.contextPointerStyles[contextID] = style
	client.mu.Unlock()
}

func (client *bidiClient) rhythmFor(contextID string) rhythm.Rhythm {
	client.mu.Lock()
	defer client.mu.Unlock()
	if account, ok := client.contextRhythms[contextID]; ok {
		return account
	}
	return client.rhythm
}

func (client *bidiClient) pointerStyleFor(contextID string) PointerStyle {
	client.mu.Lock()
	defer client.mu.Unlock()
	if style, ok := client.contextPointerStyles[contextID]; ok {
		return style
	}
	return client.pointerStyle
}

func (client *bidiClient) clearContextState(contextID string) {
	client.mu.Lock()
	delete(client.pointerPos, contextID)
	delete(client.pageHandles, contextID)
	// 经典单账户模式下关闭标签页仍保留 denials，使整条连接后续命令继续按拒绝态立即失败
	if client.multiContext {
		delete(client.denials, contextID)
	}
	delete(client.contextRhythms, contextID)
	delete(client.contextPointerStyles, contextID)
	client.mu.Unlock()
}

func number(value any) (float64, bool) {
	switch item := value.(type) {
	case float64:
		return item, true
	case int:
		return float64(item), true
	default:
		return 0, false
	}
}
