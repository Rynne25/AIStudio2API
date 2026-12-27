package camoufoxnative

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// bridgeStream 聚合主窗口流式桥为单次 Generate 转发的响应通道与发出确认通道
type bridgeStream struct {
	channel *bidiChannel
	sentAck chan string
}

// ensureChromeStreamBridge 一次性在当前账户窗口界面层安装常驻流式响应桥并启动单通道分发协程
func (worker *Worker) ensureChromeStreamBridge(ctx context.Context) error {
	worker.mu.Lock()
	if worker.chromeBridgeReady {
		worker.mu.Unlock()
		return nil
	}
	worker.mu.Unlock()
	worker.bridgeInitMu.Lock()
	defer worker.bridgeInitMu.Unlock()
	worker.mu.Lock()
	if worker.chromeBridgeReady {
		worker.mu.Unlock()
		return nil
	}
	worker.mu.Unlock()
	if _, err := worker.ensureChromeChannel(ctx); err != nil {
		return err
	}
	bridgeChID := "bridge:" + rand.Text()
	bridgeCh, err := worker.client.openChannel(bridgeChID)
	if err != nil {
		return fmt.Errorf("打开主窗口流式响应桥通道: %w", err)
	}
	if _, err := worker.chromeCallFunction(ctx, chromeStreamBridgeFunction, bidiChannelArgument(bridgeChID), int(worker.userContextID)); err != nil {
		worker.client.closeChannel(bridgeChID)
		return fmt.Errorf("安装主窗口流式响应桥: %w", err)
	}
	bridgeCtx, cancel := context.WithCancelCause(context.Background())
	worker.bridgeMu.Lock()
	if worker.bridgeStreams == nil {
		worker.bridgeStreams = make(map[string]*bridgeStream)
	}
	worker.bridgeCancel = cancel
	worker.bridgeMu.Unlock()
	worker.mu.Lock()
	worker.chromeBridgeReady = true
	worker.chromeBridgeChID = bridgeChID
	worker.mu.Unlock()
	go func() {
		for {
			raw, err := bridgeCh.next(bridgeCtx)
			if err != nil {
				if bridgeCtx.Err() != nil {
					err = context.Cause(bridgeCtx)
				}
				worker.bridgeMu.Lock()
				for _, entry := range worker.bridgeStreams {
					select {
					case entry.sentAck <- err.Error():
					default:
					}
					entry.channel.finish(err)
				}
				worker.bridgeMu.Unlock()
				return
			}
			sid, payload, ok := strings.Cut(raw, "|")
			if !ok {
				continue
			}
			if sid == "cookies" {
				worker.reportCookies()
				continue
			}
			if sid == "load" {
				if ctxID, body, ok := strings.Cut(payload, "|"); ok {
					worker.client.applyBridgeLoadEvent(ctxID, body)
				}
				continue
			}
			worker.bridgeMu.Lock()
			entry := worker.bridgeStreams[sid]
			worker.bridgeMu.Unlock()
			if entry == nil {
				continue
			}
			if payload == `{"sent":true}` {
				select {
				case entry.sentAck <- "":
				default:
				}
				continue
			}
			if strings.HasPrefix(payload, `{"error":`) {
				var msg protectedMessage
				if json.Unmarshal([]byte(payload), &msg) == nil && msg.Error != "" {
					select {
					case entry.sentAck <- msg.Error:
					default:
					}
				}
			}
			entry.channel.push(payload)
		}
	}()
	return nil
}

func (worker *Worker) stopChromeStreamBridge() {
	worker.bridgeMu.Lock()
	cancel := worker.bridgeCancel
	worker.bridgeCancel = nil
	worker.bridgeMu.Unlock()
	worker.mu.Lock()
	reason := worker.closedReason
	worker.mu.Unlock()
	if cancel != nil {
		cancel(reason)
	}
	worker.mu.Lock()
	chID := worker.chromeBridgeChID
	chromeCtxID := worker.chromeCtxID
	wasReady := worker.chromeBridgeReady
	client := worker.client
	host := worker.host
	worker.chromeBridgeChID = ""
	worker.chromeBridgeReady = false
	worker.mu.Unlock()
	if wasReady && chromeCtxID != "" && client != nil && (host == nil || host.alive()) {
		destroyCtx, cancelDestroy := context.WithTimeout(context.Background(), time.Second)
		_, _ = client.evaluate(destroyCtx, chromeCtxID, "window.__aistudioBridge?.destroy?.()")
		cancelDestroy()
	}
	if chID != "" && client != nil {
		client.closeChannel(chID)
	}
}

func (worker *Worker) openBridgeStream(streamID string) *bridgeStream {
	entry := &bridgeStream{
		channel: &bidiChannel{notify: make(chan struct{}, 1)},
		sentAck: make(chan string, 1),
	}
	worker.bridgeMu.Lock()
	if worker.bridgeStreams == nil {
		worker.bridgeStreams = make(map[string]*bridgeStream)
	}
	worker.bridgeStreams[streamID] = entry
	worker.bridgeMu.Unlock()
	return entry
}

func (worker *Worker) closeBridgeStream(streamID string) {
	worker.bridgeMu.Lock()
	delete(worker.bridgeStreams, streamID)
	worker.bridgeMu.Unlock()
}

// notifyGenRoute 唤醒等待同一标签页 GenerateContent 路由槽释放的协程；调用方持有 genRouteMu
func (worker *Worker) notifyGenRoute() {
	if worker.genRouteChanged != nil {
		close(worker.genRouteChanged)
		worker.genRouteChanged = nil
	}
}

// acquireArmedGenerate 等待标签页上正在进行的 SendProtected(GenerateContent) 结束后登记界面 Generate 占用
func (worker *Worker) acquireArmedGenerate(ctx context.Context, contextID string) error {
	for {
		worker.genRouteMu.Lock()
		if worker.directGen[contextID] == 0 {
			if worker.armedGen == nil {
				worker.armedGen = make(map[string]bool)
			}
			worker.armedGen[contextID] = true
			worker.genRouteMu.Unlock()
			return nil
		}
		if worker.genRouteChanged == nil {
			worker.genRouteChanged = make(chan struct{})
		}
		changed := worker.genRouteChanged
		worker.genRouteMu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (worker *Worker) releaseArmedGenerate(contextID string) {
	worker.genRouteMu.Lock()
	if worker.armedGen[contextID] {
		delete(worker.armedGen, contextID)
		worker.notifyGenRoute()
	}
	worker.genRouteMu.Unlock()
}

// enterDirectGenerate 等待标签页上在途的界面 Generate 发出后登记 SendProtected(GenerateContent)，返回幂等释放函数
func (worker *Worker) enterDirectGenerate(ctx context.Context, contextID string) (func(), error) {
	for {
		worker.genRouteMu.Lock()
		if !worker.armedGen[contextID] {
			if worker.directGen == nil {
				worker.directGen = make(map[string]int)
			}
			worker.directGen[contextID]++
			worker.genRouteMu.Unlock()
			break
		}
		if worker.genRouteChanged == nil {
			worker.genRouteChanged = make(chan struct{})
		}
		changed := worker.genRouteChanged
		worker.genRouteMu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			worker.genRouteMu.Lock()
			if worker.directGen[contextID] <= 1 {
				delete(worker.directGen, contextID)
			} else {
				worker.directGen[contextID]--
			}
			worker.notifyGenRoute()
			worker.genRouteMu.Unlock()
		})
	}, nil
}

// countTokensRewriteWindow 是未切 UI 模型时在浏览器桥内保留伴随 CountTokens 模型改写的有效期
