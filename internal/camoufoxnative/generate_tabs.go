package camoufoxnative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"
	"unicode/utf16"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
)

const (
	modelSelectorCardSelector = "button.model-selector-card"
	// modelSelectorAllTabSelector 是模型选择面板中的分类页签按钮（VE 274388）
	modelSelectorAllTabSelector      = `button[jslog*="274388"]`
	modelSelectorSearchInputSelector = `.cdk-overlay-pane input, [role="dialog"] input, ms-model-selector-v3 input, ms-model-selector input, input[aria-label="Search"]`
	runSettingsToggleSelector        = `button[aria-label="Toggle run settings panel"]`
	runSettingsCloseSelector         = `button[aria-label="Close run settings panel"]`
)

// coldPrepareDelay 为标签页首次就绪后立即安排预装常驻拦截与预悬停 Run 的延迟（不打开模态抽屉）
var coldPrepareDelay = 50 * time.Millisecond

// idleModelSwitchDelay 为响应结束后页面确实静置无紧随请求再启动后台切模型抽屉的空闲时长，避免在连续对话间隔中打开抽屉被新请求打断
var idleModelSwitchDelay = 5 * time.Second

// modelPanelSlidInExpression 判断模型选择抽屉已完全滑入视口水平范围（贴右边界时 r.right == innerWidth）
// 无外层抽屉容器的最小页面回退检查可见模型行
const modelPanelSlidInExpression = `(() => {
  const vis = el => el.checkVisibility({visibilityProperty: true});
  const inX = el => {
    const r = el.getBoundingClientRect();
    return r.width > 0 && r.height > 0 && r.left >= 0 && r.right <= window.innerWidth + 1;
  };
  const panels = [...document.querySelectorAll('.cdk-overlay-pane, [role="dialog"], ms-model-selector-v3, ms-model-selector')].filter(el => vis(el) && el.querySelector('button.content-button, button[jslog*="274388"], input'));
  if (panels.length > 0) return panels.some(inX);
  const btns = [...document.querySelectorAll('button.content-button')].filter(vis);
  return btns.length > 0 && btns.some(inX);
})()`

const modelPanelClosedExpression = `![
  ...document.querySelectorAll('button.content-button'),
  ...document.querySelectorAll('.cdk-overlay-pane input, [role="dialog"] input, ms-model-selector-v3 input, ms-model-selector input'),
].some(node => node.checkVisibility({visibilityProperty: true}))`

// locateModelRowFunction 在模型选择面板可见行中匹配 modelID，滚入视口并确认未被遮挡后返回可见矩形与状态 JSON
const locateModelRowFunction = `(modelID) => {
  const visible = el => el.checkVisibility({visibilityProperty: true});
  const rows = [...document.querySelectorAll('button.content-button')].filter(visible);
  const match = rows.find(row => {
    const sub = row.querySelector('.model-subtitle')?.textContent.trim();
    if (sub) return sub === modelID;
    if (row.getAttribute('data-model-id') === modelID) return true;
    return row.textContent.trim().split(/\s+/).includes(modelID);
  });
  if (!match) return JSON.stringify({status: 'missing', rows: rows.length});
  const clickable = el => {
    const r = el.getBoundingClientRect();
    if (r.width <= 0 || r.height <= 0) return false;
    if (r.left < 0 || r.top < 0 || r.right > window.innerWidth + 1 || r.bottom > window.innerHeight + 1) return false;
    const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
    return Boolean(hit && (hit === el || el.contains(hit)));
  };
  match.scrollIntoView({block: 'center', inline: 'nearest'});
  if (!clickable(match)) match.scrollIntoView({block: 'end', inline: 'nearest'});
  if (!clickable(match)) return JSON.stringify({status: 'offscreen'});
  const box = match.getBoundingClientRect();
  const vw = window.innerWidth || Math.ceil(box.right);
  const vh = window.innerHeight || Math.ceil(box.bottom);
  const left = Math.max(0, box.left);
  const top = Math.max(0, box.top);
  const right = Math.min(vw, box.right);
  const bottom = Math.min(vh, box.bottom);
  return JSON.stringify({status: 'found', left, top, width: Math.max(0, right - left), height: Math.max(0, bottom - top), vw, vh});
}`

type modelRowLocation struct {
	Status string `json:"status"`
	pointerRect
}

func locateModelRow(ctx context.Context, client *bidiClient, contextID, modelID string) (modelRowLocation, error) {
	raw, err := client.callFunctionString(ctx, contextID, locateModelRowFunction, modelID)
	if err != nil {
		return modelRowLocation{}, err
	}
	var loc modelRowLocation
	if err := json.Unmarshal([]byte(raw), &loc); err != nil {
		return modelRowLocation{}, err
	}
	return loc, nil
}

// modelAllTabLabelPattern 返回匹配模型选择面板中 All/全部 分类按钮文字的正则（官网首位按钮可能是 "4" 等专题分类）
func modelAllTabLabelPattern() string {
	labels := map[string]string{
		"en": "All", "zh-CN": "全部", "ja": "すべて|全て", "fr": "Tous", "de": "Alle", "es": "Todos",
	}
	return "^(" + labels["en"] + "|" + labels["zh-CN"] + "|" + labels["ja"] + "|" + labels["fr"] + "|" + labels["de"] + "|" + labels["es"] + ")$"
}

// switchModel 在页面空闲期经官网模型选择面板切换至 model，以对齐 2712 界面遥测与伴随 CountTokens
// 先在当前列表查找，未命中时用抽屉搜索框或 All 分类筛选；仍未找到则按 Escape 关闭并记入 tab.unselectable
func (worker *Worker) switchModel(ctx context.Context, tab *chatTab, model string) error {
	wantID := shortModelName(model)
	if wantID == "" {
		return nil
	}
	worker.mu.Lock()
	if tab.model == model || tab.unselectable[model] {
		worker.mu.Unlock()
		return nil
	}
	worker.mu.Unlock()
	client := worker.client
	currentModel := ""
	if raw, evalErr := client.evaluateString(ctx, tab.contextID, pageSelectedModelExpression); evalErr == nil {
		currentModel = fullModelName(raw)
	}
	if currentModel == model {
		worker.mu.Lock()
		tab.model = model
		worker.mu.Unlock()
		return nil
	}
	cardVisible, err := client.evaluateBool(ctx, tab.contextID, `[...document.querySelectorAll('`+modelSelectorCardSelector+`')].some(node => node.checkVisibility({visibilityProperty: true}))`)
	if err != nil {
		return err
	}
	openedDrawer := false
	if !cardVisible {
		worker.mu.Lock()
		tab.runHovered = false
		worker.mu.Unlock()
		found, err := client.pointer(ctx, tab.contextID, runSettingsToggleSelector, "", true, pointerMoveDuration)
		if err != nil || !found {
			return err
		}
		openedDrawer = true
		if err := client.waitFor(ctx, tab.contextID, `[...document.querySelectorAll('`+modelSelectorCardSelector+`')].some(node => { const r = node.getBoundingClientRect(); return node.checkVisibility({visibilityProperty: true}) && r.width > 0 && r.left >= 0 && r.right <= window.innerWidth + 1; })`, 3*time.Second); err != nil {
			return err
		}
	}
	panelOpen := false
	usedSearch := false
	closePanel := func() {
		if !panelOpen {
			return
		}
		panelOpen = false
		canceled := ctx.Err() != nil
		closeLimit, waitLimit := 2*time.Second, 1500*time.Millisecond
		if canceled {
			closeLimit, waitLimit = 400*time.Millisecond, 200*time.Millisecond
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), closeLimit)
		defer cancel()
		if usedSearch && !canceled {
			_ = pressKeys(closeCtx, client, tab.contextID, selectAllKeyActions(client.rhythmFor(tab.contextID).Sample()))
			_ = pressKeys(closeCtx, client, tab.contextID, []map[string]any{
				{"type": "keyDown", "value": "\uE003"}, pause(client.rhythmFor(tab.contextID).Sample().Release), {"type": "keyUp", "value": "\uE003"},
			})
		}
		_ = pressKeys(closeCtx, client, tab.contextID, []map[string]any{
			{"type": "keyDown", "value": "\uE00C"}, pause(client.rhythmFor(tab.contextID).Sample().Release), {"type": "keyUp", "value": "\uE00C"},
		})
		_ = client.waitFor(closeCtx, tab.contextID, modelPanelClosedExpression, waitLimit)
	}
	defer func() {
		closePanel()
		if openedDrawer {
			drawerLimit := 2 * time.Second
			if ctx.Err() != nil {
				drawerLimit = 400 * time.Millisecond
			}
			closeCtx, cancel := context.WithTimeout(context.Background(), drawerLimit)
			defer cancel()
			_, _ = client.pointer(closeCtx, tab.contextID, runSettingsCloseSelector, "", true, pointerMoveDuration)
		}
	}()
	worker.mu.Lock()
	tab.runHovered = false
	worker.mu.Unlock()
	if err := worker.click(ctx, tab.contextID, modelSelectorCardSelector, "", "官网模型选择卡片", pointerMoveDuration); err != nil {
		return err
	}
	panelOpen = true
	if err := client.waitFor(ctx, tab.contextID, modelPanelSlidInExpression, 2*time.Second); err != nil {
		return fmt.Errorf("等待官网模型选择面板滑入视口: %w", err)
	}
	loc, err := locateModelRow(ctx, client, tab.contextID, wantID)
	if err != nil {
		return err
	}
	if loc.Status != "found" && loc.Status != "offscreen" {
		searched := false
		hasSearch, _ := client.evaluateBool(ctx, tab.contextID, `[...document.querySelectorAll('`+modelSelectorSearchInputSelector+`')].some(node => { const r = node.getBoundingClientRect(); return node.checkVisibility({visibilityProperty: true}) && r.width > 0 && r.left >= 0 && r.right <= window.innerWidth + 1; })`)
		if hasSearch {
			if found, clickErr := client.pointer(ctx, tab.contextID, modelSelectorSearchInputSelector, "", true, pointerMoveDuration); clickErr == nil && found {
				_ = pressKeys(ctx, client, tab.contextID, selectAllKeyActions(client.rhythmFor(tab.contextID).Sample()))
				if pasteErr := pasteText(ctx, client, tab.contextID, wantID, false); pasteErr == nil {
					searched = true
					usedSearch = true
				}
			}
		}
		if !searched {
			clickedAll, err := client.pointer(ctx, tab.contextID, modelSelectorAllTabSelector, modelAllTabLabelPattern(), true, pointerMoveDuration)
			if err != nil {
				return err
			}
			if !clickedAll {
				clickedAll, err = client.pointer(ctx, tab.contextID, modelSelectorAllTabSelector, "", true, pointerMoveDuration)
				if err != nil {
					return err
				}
			}
			searched = clickedAll
		}
		if searched {
			deadline := time.Now().Add(800 * time.Millisecond)
			for time.Now().Before(deadline) {
				loc, err = locateModelRow(ctx, client, tab.contextID, wantID)
				if err != nil || loc.Status == "found" || loc.Status == "offscreen" {
					break
				}
				if err := waitContext(ctx, pagePollInterval); err != nil {
					return err
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if loc.Status != "found" {
		closePanel()
		worker.mu.Lock()
		if tab.unselectable == nil {
			tab.unselectable = make(map[string]bool)
		}
		tab.unselectable[model] = true
		worker.mu.Unlock()
		return nil
	}
	if err := client.pointerToRect(ctx, tab.contextID, loc.pointerRect, true, false, pointerMoveDuration); err != nil {
		return fmt.Errorf("点击官网模型行 %s: %w", wantID, err)
	}
	if err := client.waitFor(ctx, tab.contextID, modelPanelClosedExpression, 2*time.Second); err != nil {
		return fmt.Errorf("点击官网模型行 %s 后选择面板未关闭: %w", wantID, err)
	}
	panelOpen = false
	worker.mu.Lock()
	tab.model = model
	worker.mu.Unlock()
	return nil
}

func selectAllKeyActions(account rhythm.Rhythm) []map[string]any {
	return []map[string]any{
		{"type": "keyDown", "value": "\uE009"}, pause(account.Control),
		{"type": "keyDown", "value": "a"}, pause(account.Key),
		{"type": "keyUp", "value": "a"}, pause(account.Release),
		{"type": "keyUp", "value": "\uE009"},
	}
}

// promptFillLimit 是界面运行写入官网输入框的最多 UTF-16 码元数，与官网把更长的粘贴转为文本附件的长度相同；页面发出时正文整体换成服务的正文
const promptFillLimit = 25000

// promptHead 返回界面运行写入官网输入框的提示词开头，最多 promptFillLimit 个 UTF-16 码元，不拆开代理对
func promptHead(prompt string) string {
	units := 0
	for index, char := range prompt {
		units += utf16.RuneLen(char)
		if units > promptFillLimit {
			return prompt[:index]
		}
	}
	return prompt
}

// waitRunnable 等页面处理完输入后官网 Run 按钮可点；期间弹出的已知弹层在此关闭，页面忙于处理时随之等待，页面空闲时 Run 按钮持续不可点时以页面给出的原因失败
func (worker *Worker) waitRunnable(ctx context.Context, tab *chatTab) error {
	for checks := 1; ; checks++ {
		state, err := readRunState(ctx, worker.client, tab.contextID, tab.page, "")
		if err != nil {
			return err
		}
		if state.Enabled {
			return nil
		}
		if len(state.Dialogs) > 0 || state.Cover != "" {
			clicked, err := dismissKnownOverlays(ctx, worker.client, tab.contextID)
			if err != nil {
				return err
			}
			if clicked > 0 {
				checks = 0
			}
		}
		if checks == runSettleChecks {
			return fmt.Errorf("页面空闲后仍不可点: %s", state.reason())
		}
		if err := waitContext(ctx, pagePollInterval); err != nil {
			return err
		}
	}
}

var errInputEnded = errors.New("界面输入已结束")

// waitSent 等待页面应用发出 GenerateContent 并返回发出标记，同时监听界面输入结果通道 turned
// 若页面在输入协程收尾前已发出则直接返回；否则待输入结束后报告 StepWaitSent 并转入 waitStarted
func (worker *Worker) waitSent(ctx context.Context, tab *chatTab, turn GenerateTurn, requestID string, sentCh <-chan protectedMessage, turned <-chan error) (protectedMessage, error) {
	inputCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var inputErr error
	ended := make(chan struct{})
	go func() {
		inputErr = <-turned
		close(ended)
		cancel(errInputEnded)
	}()
	select {
	case message := <-sentCh:
		sent, err := sentProof(message)
		if err != nil {
			<-ended
			return protectedMessage{}, fmt.Errorf("等待页面应用发出 GenerateContent: %w", err)
		}
		return sent, nil
	case <-inputCtx.Done():
	}
	<-ended
	if inputErr != nil {
		return protectedMessage{}, inputErr
	}
	if context.Cause(inputCtx) != errInputEnded {
		return protectedMessage{}, fmt.Errorf("等待页面应用发出 GenerateContent: %w", inputCtx.Err())
	}
	turn.report(StepWaitSent)
	sent, err := worker.waitStarted(ctx, tab, requestID, sentCh)
	if err != nil {
		return protectedMessage{}, fmt.Errorf("等待页面应用发出 GenerateContent: %w", err)
	}
	return sent, nil
}

// waitStarted 在界面输入结束后轮询页面状态并等待发出标记
// 页面进入运行态后最多再等 pageSendTimeout；若弹出对话框或连续 runSettleChecks 次仍未运行则以页面原因失败
func (worker *Worker) waitStarted(ctx context.Context, tab *chatTab, requestID string, sentCh <-chan protectedMessage) (protectedMessage, error) {
	for checks := 1; ; checks++ {
		timer := time.NewTimer(pagePollInterval)
		select {
		case message := <-sentCh:
			timer.Stop()
			return sentProof(message)
		case <-ctx.Done():
			timer.Stop()
			return protectedMessage{}, ctx.Err()
		case <-timer.C:
		}
		state, err := readRunState(ctx, worker.client, tab.contextID, tab.page, requestID)
		if err != nil {
			return protectedMessage{}, err
		}
		if state.Started || state.Running {
			sendTimer := time.NewTimer(pageSendTimeout)
			select {
			case message := <-sentCh:
				sendTimer.Stop()
				return sentProof(message)
			case <-ctx.Done():
				sendTimer.Stop()
				return protectedMessage{}, ctx.Err()
			case <-sendTimer.C:
				return protectedMessage{}, fmt.Errorf("%w: 页面已开始运行，官网取 proof 的函数已调用=%t", stepTimeout(StepWaitSent, pageSendTimeout), state.Started)
			}
		}
		if len(state.Dialogs) > 0 || checks == runSettleChecks {
			return protectedMessage{}, fmt.Errorf("点击 Run 后页面没有开始运行: %s", state.reason())
		}
	}
}

func sentProof(message protectedMessage) (protectedMessage, error) {
	if message.Error != "" {
		return protectedMessage{}, errors.New(message.Error)
	}
	if !message.Sent {
		return protectedMessage{}, errors.New("页面应用没有发出 GenerateContent")
	}
	return message, nil
}

// newChat 点击顶栏 New chat，在确认弹窗中丢弃当前对话，等页面清空并显示临时对话标识，临时对话中打开的新对话仍是临时对话
func (worker *Worker) newChat(ctx context.Context, tab *chatTab) error {
	client := worker.client
	if err := worker.click(ctx, tab.contextID, newChatButtonSelector, "", "官网 New chat 按钮", pointerMoveDuration); err != nil {
		return err
	}
	discard := fmt.Sprintf(`[...document.querySelectorAll(%q)].some(node => node.checkVisibility({visibilityProperty: true}))`, discardButtonSelector)
	if err := client.waitFor(ctx, tab.contextID, discard, 5*time.Second); err != nil {
		return fmt.Errorf("等待官网新对话确认: %w", err)
	}
	if err := worker.click(ctx, tab.contextID, discardButtonSelector, "", "官网 Discard and continue 按钮", pointerMoveDuration); err != nil {
		return err
	}
	if err := client.waitFor(ctx, tab.contextID, chatEmptyExpression, 10*time.Second); err != nil {
		return fmt.Errorf("等待官网新对话: %w", err)
	}
	if err := client.waitFor(ctx, tab.contextID, temporaryChatExpression, 10*time.Second); err != nil {
		return fmt.Errorf("等待官网临时对话: %w", err)
	}
	worker.mu.Lock()
	tab.contents = nil
	tab.rerunContents = nil
	tab.unsent = false
	tab.awaitingFunctionUntil = time.Time{}
	worker.mu.Unlock()
	return nil
}

// stopTurn 在标签页仍处于生成态时点击 Stop 按钮中止本轮生成，避免误点已恢复的 Run 按钮
func (worker *Worker) stopTurn(tab *chatTab) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	worker.lockInput()
	defer worker.unlockInput()
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return err
	}
	defer unboost()
	if err := worker.selectChat(ctx, tab); err != nil {
		return err
	}
	running, err := worker.client.evaluateBool(ctx, tab.contextID, generationRunningExpression)
	if err != nil || !running {
		return err
	}
	return worker.click(ctx, tab.contextID, runButtonSelector, "", "官网 Stop 按钮", pointerMoveDuration)
}

func (worker *Worker) click(ctx context.Context, contextID, selector, pattern, name string, move int) error {
	found, err := worker.client.pointer(ctx, contextID, selector, pattern, true, move)
	if err != nil {
		return fmt.Errorf("点击%s: %w", name, err)
	}
	if !found {
		return fmt.Errorf("%s不存在", name)
	}
	return nil
}

func (worker *Worker) clickHovered(ctx context.Context, contextID, selector, pattern, name string, move int) error {
	found, err := worker.client.clickHovered(ctx, contextID, selector, pattern, move)
	if err != nil {
		return fmt.Errorf("点击%s: %w", name, err)
	}
	if !found {
		return fmt.Errorf("%s不存在", name)
	}
	return nil
}

// acquireChat 取得空闲的界面对话标签页并标为忙碌（跳过仍在函数结果预留期内的标签页）
// 优先级：同模型空白页 > 其余空白页 > 同模型非空白页 > 其余空闲页；无空闲页时等待重置或后台新建标签页
func (worker *Worker) acquireChat(ctx context.Context, model string) (*chatTab, error) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	waited := false
	for {
		if worker.closed {
			return nil, worker.closedErrorLocked()
		}
		now := time.Now()
		resetting := false
		var cleanSame, clean, fallbackSame, fallback *chatTab
		for _, tab := range worker.chats {
			if !tab.busy {
				if now.Before(tab.awaitingFunctionUntil) {
					continue
				}
				sameModel := model != "" && tab.model == model
				if tab.contents == nil && !tab.unsent {
					if sameModel && cleanSame == nil {
						cleanSame = tab
					}
					if clean == nil {
						clean = tab
					}
				}
				if sameModel && fallbackSame == nil {
					fallbackSame = tab
				}
				if fallback == nil {
					fallback = tab
				}
				continue
			}
			resetting = resetting || tab.resetting
		}
		chosen := cleanSame
		if chosen == nil {
			chosen = clean
		}
		if chosen == nil {
			chosen = fallbackSame
		}
		if chosen == nil {
			chosen = fallback
		}
		if chosen != nil {
			stopIdlePrepare(chosen)
			stopExtraTabTimer(chosen)
			chosen.busy = true
			chosen.awaitingFunctionUntil = time.Time{}
			worker.useTab(chosen.contextID)
			return chosen, nil
		}
		// 若有标签页正进行可中断的空闲准备，立即取消让它释放给前台请求
		for _, tab := range worker.chats {
			if tab.idlePrepCancel != nil {
				tab.idlePrepCancel()
				tab.idlePrepCancel = nil
			}
		}
		if !resetting && !worker.chatOpening.Load() {
			if waited && worker.chatOpenErr != nil {
				return nil, worker.chatOpenErr
			}
			worker.openChat(model)
		}
		if worker.chatsChanged == nil {
			worker.chatsChanged = make(chan struct{})
		}
		changed := worker.chatsChanged
		worker.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			worker.mu.Lock()
			return nil, ctx.Err()
		}
		worker.mu.Lock()
		waited = true
	}
}

// notifyChats 唤醒等待界面对话标签页空出或新开结束的请求；调用方持有 mu
func (worker *Worker) notifyChats() {
	if worker.chatsChanged != nil {
		close(worker.chatsChanged)
		worker.chatsChanged = nil
	}
}

// openChat 在后台新建标签页并按请求的 model 载入官网页面（与 ?temporary=true&model=<模型> 一致，不改写偏好）
// 结束后将其作为空闲标签页加入或记下失败原因并唤醒等待请求；期间发生重新载入时关闭该旧标签页；调用方持有 mu
func (worker *Worker) openChat(model string) {
	worker.chatOpenErr = nil
	worker.chatOpening.Store(true)
	generation := worker.reloads
	options := worker.options
	options.StartupProgress = nil
	options.Model = shortModelName(model)
	go func() {
		tab, err := worker.loadChat(context.Background(), options)
		worker.mu.Lock()
		closed := worker.closed
		stale := worker.reloads != generation
		shared := worker.host != nil
		if stale {
			worker.chatOpenErr = nil
		} else {
			worker.chatOpenErr = err
		}
		worker.chatOpening.Store(false)
		if err == nil && !closed && !stale {
			worker.chats = append(worker.chats, tab)
			worker.scheduleExtraTabReclaim(tab)
			worker.syncReadyPages()
		} else if err == nil {
			worker.clearSelectedLocked(tab.contextID)
		}
		worker.notifyChats()
		worker.mu.Unlock()
		if err == nil && ((!closed && stale) || (closed && shared)) {
			if closeErr := worker.closeTab(tab.contextID); closeErr != nil && !closed {
				slog.Warn("关闭重新载入前新开的 Camoufox 标签页失败", "context", tab.contextID, "error", closeErr)
			}
		}
	}()
}

// PreparePage 在界面对话标签页少于 want 与 limit 且没有标签页正在新开时，于后台按 model 新开一个留给之后的请求
func (worker *Worker) PreparePage(model string, want int, limit int) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if worker.closed || worker.chatOpening.Load() || len(worker.chats) >= min(want, limit) {
		return
	}
	worker.openChat(model)
}

func (worker *Worker) loadChat(ctx context.Context, options Options) (*chatTab, error) {
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return nil, err
	}
	defer unboost()
	contextID, err := worker.createTab(ctx)
	if err != nil {
		return nil, err
	}
	worker.lockInput()
	err = worker.selectTab(ctx, contextID)
	worker.unlockInput()
	if err != nil {
		return nil, errors.Join(err, worker.closeTab(contextID))
	}
	loaded, err := worker.openPage(ctx, options, contextID, false)
	if err != nil {
		return nil, errors.Join(err, worker.closeTab(contextID))
	}
	return &chatTab{contextID: contextID, page: loaded.page, model: loaded.model}, nil
}

// releaseChat 结束标签页上的一轮对话；completed 表示本轮成功完成，标签页未退役时立即在后台新开对话，下一轮在空白对话中直接输入
func (worker *Worker) releaseChat(tab *chatTab, completed bool) {
	worker.mu.Lock()
	stopIdlePrepare(tab)
	retired := worker.tabs[tab.contextID] != nil && worker.tabs[tab.contextID].retired
	reset := completed && !worker.closed && !retired
	if reset {
		tab.resetting = true
		worker.syncReadyPages()
		worker.mu.Unlock()
		go worker.resetChat(tab)
		return
	}
	tab.busy = false
	worker.scheduleExtraTabReclaim(tab)
	worker.notifyChats()
	worker.mu.Unlock()
	worker.finishRequest(tab.contextID)
}

// triggerIdlePrepare 在标签页完全空闲且无前台等待时启动可中断的后台准备（预装桥、切模型、预聚焦与预悬停 Run）
func (worker *Worker) triggerIdlePrepare(tab *chatTab, gen uint64) {
	worker.mu.Lock()
	if worker.closed || tab.idlePrepGen != gen || tab.idlePrepTimer == nil || tab.busy || tab.resetting ||
		worker.chatsChanged != nil || worker.inputWaiterCount().Load() > 0 || !slices.Contains(worker.chats, tab) {
		worker.mu.Unlock()
		return
	}
	if use := worker.tabs[tab.contextID]; use != nil && use.retired {
		tab.idlePrepTimer = nil
		worker.mu.Unlock()
		return
	}
	targetModel := ""
	if tab.desiredModel != "" && tab.desiredModel != tab.model && !tab.unselectable[tab.desiredModel] {
		targetModel = tab.desiredModel
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	tab.idlePrepTimer = nil
	tab.idlePrepCancel = cancel
	tab.busy = true
	tab.resetting = true
	worker.useTab(tab.contextID)
	worker.syncReadyPages()
	worker.mu.Unlock()

	err := worker.runIdlePrepare(ctx, tab, targetModel)
	cancel()

	worker.mu.Lock()
	closed := worker.closed
	tab.idlePrepCancel = nil
	tab.busy, tab.resetting = false, false
	worker.scheduleExtraTabReclaim(tab)
	worker.syncReadyPages()
	worker.notifyChats()
	worker.mu.Unlock()
	worker.finishRequest(tab.contextID)
	if err != nil && !closed && !errors.Is(err, context.Canceled) {
		slog.Warn("Camoufox 空闲准备标签页失败", "model", targetModel, "error", err)
	}
}

func (worker *Worker) runIdlePrepare(ctx context.Context, tab *chatTab, targetModel string) error {
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return err
	}
	defer unboost()
	worker.lockInputIdle()
	defer worker.unlockInput()
	if err := ctx.Err(); err != nil {
		return err
	}
	worker.mu.Lock()
	retired := worker.closed || (worker.tabs[tab.contextID] != nil && worker.tabs[tab.contextID].retired)
	worker.mu.Unlock()
	if retired {
		return nil
	}
	if err := worker.selectChat(ctx, tab); err != nil {
		return err
	}
	if err := worker.client.waitFor(ctx, tab.contextID, `!`+generationRunningExpression, 5*time.Second); err != nil {
		return err
	}
	// 空闲时预装常驻流式响应桥，使请求到来时热路径零装卸开销
	if err := worker.ensureChromeStreamBridge(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if targetModel != "" {
		if err := worker.switchModel(ctx, tab, targetModel); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	focused, err := worker.client.evaluateBool(ctx, tab.contextID, promptFocusedExpression)
	if err != nil {
		return err
	}
	if !focused {
		worker.mu.Lock()
		tab.runHovered = false
		worker.mu.Unlock()
		if err := worker.click(ctx, tab.contextID, promptBoxSelector, "", "官网输入框", pointerMoveDuration); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	worker.mu.Lock()
	alreadyHovered := tab.runHovered
	worker.mu.Unlock()
	if alreadyHovered {
		return nil
	}
	found, err := worker.client.pointer(ctx, tab.contextID, runButtonSelector, "", false, pointerMoveDuration)
	if err != nil {
		return fmt.Errorf("空闲指针移到官网 Run 按钮: %w", err)
	}
	if !found || ctx.Err() != nil {
		return ctx.Err()
	}
	worker.mu.Lock()
	tab.runHovered = true
	worker.mu.Unlock()
	return nil
}

// scheduleIdlePrepare 在标签页首次就绪后的空闲时间内安排一次可中断的预装拦截、预聚焦与指针预悬停
func (worker *Worker) scheduleIdlePrepare(tab *chatTab) {
	if tab == nil {
		return
	}
	worker.mu.Lock()
	if !worker.closed && !tab.busy && !tab.resetting && tab.idlePrepTimer == nil && worker.chatsChanged == nil && worker.inputWaiterCount().Load() == 0 {
		tab.idlePrepGen++
		gen := tab.idlePrepGen
		tab.idlePrepTimer = time.AfterFunc(coldPrepareDelay, func() {
			worker.triggerIdlePrepare(tab, gen)
		})
	}
	worker.mu.Unlock()
}

// resetChat 像官网用户开始新话题一样在标签页上点 New chat 并丢弃当前对话，结束后标签页变为空闲；若期望模型与页面模型尚不一致则再安排可中断的空闲切模型
func (worker *Worker) resetChat(tab *chatTab) {
	worker.yieldReset()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := worker.clearChat(ctx, tab)
	cancel()
	worker.mu.Lock()
	closed := worker.closed
	tab.busy, tab.resetting = false, false
	needIdleSwitch := !closed && tab.desiredModel != "" && tab.desiredModel != tab.model && !tab.unselectable[tab.desiredModel] &&
		worker.chatsChanged == nil && worker.inputWaiterCount().Load() == 0
	if needIdleSwitch && tab.idlePrepTimer == nil {
		tab.idlePrepGen++
		gen := tab.idlePrepGen
		tab.idlePrepTimer = time.AfterFunc(idleModelSwitchDelay, func() {
			worker.triggerIdlePrepare(tab, gen)
		})
	}
	worker.scheduleExtraTabReclaim(tab)
	worker.syncReadyPages()
	worker.notifyChats()
	worker.mu.Unlock()
	worker.finishRequest(tab.contextID)
	if err != nil && !closed {
		slog.Warn("Camoufox 标签页新开对话失败", "context", tab.contextID, "error", err)
	}
}

// yieldReset 在另有空白标签页或请求正在其他标签页操作界面时推迟后台新开对话，最多推迟 resetYield
// 最近一次看到这两种情况后再等 resetYieldTaken，让取消后紧接着的请求先取得界面输入
func (worker *Worker) yieldReset() {
	var seen time.Time
	for deadline := time.Now().Add(resetYield); time.Now().Before(deadline); time.Sleep(resetYieldTaken / 5) {
		worker.mu.Lock()
		closed := worker.closed
		yield := slices.ContainsFunc(worker.chats, func(tab *chatTab) bool {
			return tab.activeGen.Load() != nil || !tab.busy && tab.contents == nil && !tab.unsent
		})
		worker.mu.Unlock()
		if yield {
			seen = time.Now()
		}
		if closed || time.Since(seen) >= resetYieldTaken {
			return
		}
	}
}

func (worker *Worker) clearChat(ctx context.Context, tab *chatTab) error {
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return err
	}
	defer unboost()
	worker.lockInputIdle()
	defer worker.unlockInput()
	worker.mu.Lock()
	retired := worker.closed || (worker.tabs[tab.contextID] != nil && worker.tabs[tab.contextID].retired)
	worker.mu.Unlock()
	if retired {
		return nil
	}
	if err := worker.selectChat(ctx, tab); err != nil {
		return err
	}
	if err := worker.client.waitFor(ctx, tab.contextID, `!`+generationRunningExpression, 15*time.Second); err != nil {
		return fmt.Errorf("等待上一轮生成结束: %w", err)
	}
	if _, err := dismissKnownOverlays(ctx, worker.client, tab.contextID); err != nil {
		return err
	}
	if err := worker.newChat(ctx, tab); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := worker.ensureChromeStreamBridge(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	focused, err := worker.client.evaluateBool(ctx, tab.contextID, promptFocusedExpression)
	if err != nil {
		return err
	}
	if !focused {
		if err := worker.click(ctx, tab.contextID, promptBoxSelector, "", "官网输入框", pointerMoveDuration); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	found, err := worker.client.pointer(ctx, tab.contextID, runButtonSelector, "", false, pointerMoveDuration)
	if err != nil {
		return fmt.Errorf("指针移到官网 Run 按钮: %w", err)
	}
	if !found || ctx.Err() != nil {
		return ctx.Err()
	}
	worker.mu.Lock()
	tab.runHovered = true
	worker.mu.Unlock()
	return nil
}

// selectChat 选中标签页并确保其图层绘制处于开启状态；调用方持有 inputMu 并已提高帧率，界面操作结束时停止全部标签页的绘制
func (worker *Worker) selectChat(ctx context.Context, tab *chatTab) error {
	if worker.getSelected() == tab.contextID {
		return nil
	}
	expr := fmt.Sprintf(selectTabExpression, tab.contextID)
	if worker.options.Headless && !worker.options.liveView {
		expr = fmt.Sprintf(selectTabAndRenderExpression, tab.contextID)
	}
	if _, err := worker.chromeEvaluate(ctx, expr); err != nil {
		return fmt.Errorf("选中标签页: %w", err)
	}
	if err := worker.client.waitFor(ctx, tab.contextID, `document.visibilityState === 'visible'`, 10*time.Second); err != nil {
		return fmt.Errorf("等待标签页可见: %w", err)
	}
	worker.setSelected(tab.contextID)
	return nil
}
