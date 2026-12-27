package aistudio

import (
	"encoding/json"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
)

const vePaidNotice = 296304

const (
	// veSubscribed 与 veTrial 是 Pro、Ultra 账户的权益载入后页面记录的付费订阅与试用订阅事件
	veSubscribed = 396967
	veTrial      = 396968
)

// benefitEvent 返回 GetAiStudioBenefitTier 响应 raw 对应的权益页面事件：Pro 与 Ultra 账户 field 3 为真时为 veSubscribed、为假时为 veTrial，其余为 0
func benefitEvent(raw []byte) int {
	var root []json.RawMessage
	var tier BenefitTier
	var paid any
	if json.Unmarshal(raw, &root) != nil || len(root) < 3 || json.Unmarshal(root[0], &tier) != nil || tier != BenefitTierPro && tier != BenefitTierUltra || json.Unmarshal(root[2], &paid) != nil {
		return 0
	}
	switch paid {
	case true, float64(1):
		return veSubscribed
	case false, float64(0):
		return veTrial
	}
	return 0
}

// paidNotice 判断新对话页显示付费提示：免费账户的页面模型在 ListModels 中标为需要付费；调用方持有 mu
func (log *pageElements) paidNotice() bool {
	if log.mainTier != "" {
		return false
	}
	index := slices.IndexFunc(log.models, func(item catalogModel) bool { return item.name == log.model })
	return index >= 0 && log.models[index].paid
}

// ensureGalleryLocked 在需要画廊示例且尚未发出 GetAppletGalleryConfig 时触发后台请求；调用方持有 mu
func (log *pageElements) ensureGalleryLocked() {
	if log.galleryRequested || log.closed || log.needGallery == nil {
		return
	}
	log.galleryRequested = true
	go log.needGallery()
}

// gallery 在 GetAppletGalleryConfig 返回后记下画廊示例，当前页面正在显示引用画廊的系列时在随后的扫描中曝光对应示例卡片并加载预览图
func (log *pageElements) gallery(applets []galleryApplet) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.galleryApplets = applets
	if !log.closed && log.cards && !log.galleryCardsShown && log.series != nil && log.series.GalleryTag != "" {
		log.changed(time.Now(), func(shown time.Time) {
			if log.cards && log.series != nil && log.series.GalleryTag != "" {
				log.showGalleryCards(shown)
			}
		})
	}
}

// showGalleryCards 曝光当前系列从画廊匹配的示例应用卡片并请求预览图；调用方持有 mu
func (log *pageElements) showGalleryCards(at time.Time) {
	if log.galleryCardsShown {
		return
	}
	cards := galleryCardsForSeries(log.series, log.galleryApplets)
	if len(cards) == 0 {
		return
	}
	log.galleryCardsShown = true
	var previews []string
	for _, card := range cards {
		if card.Preview != "" {
			previews = append(previews, card.Preview)
		}
	}
	if len(previews) > 0 {
		log.rendered(pageRenderCards, previews)
	}
	for _, card := range cards {
		var applet any
		if card.Applet != "" {
			applet = []any{card.Applet}
		}
		log.shown(veCard, at, []any{nil, []any{log.model}, applet, nil, log.series.ID + ":" + card.Title}, false)
	}
	if log.series.Carousel {
		if nextCard, ok := galleryCarouselNextCard(log.series, log.galleryApplets); ok {
			series := log.series
			slideAt := at.Add(time.Duration(6000+rand.IntN(200)) * time.Millisecond)
			log.after(slideAt, func() {
				if log.closed || log.answers > 0 || log.pending != nil || log.series != series {
					return
				}
				if nextCard.Preview != "" {
					log.rendered(pageRenderCards, []string{nextCard.Preview})
				}
				var applet any
				if nextCard.Applet != "" {
					applet = []any{nextCard.Applet}
				}
				log.shown(veCard, slideAt, []any{nil, []any{log.model}, applet, nil, series.ID + ":" + nextCard.Title}, false)
			})
		}
	}
}

// showZeroState 在 at 曝光页面模型没有入门卡片时新对话页的内容：付费提示或各分类卡片；调用方持有 mu
func (log *pageElements) showZeroState(at time.Time) {
	if log.paidNotice() {
		log.shown(vePaidNotice, at, nil, false)
		return
	}
	log.showCategories(at)
}

// starters 设置 starterModule 的模型系列，主体已渲染且尚未触发画廊时补发画廊请求，入门卡片已到渲染时刻时随即曝光
func (log *pageElements) starters(series []starterSeries) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.allSeries = series
	log.series = modelSeries(series, log.model)
	if log.mainShown && log.series != nil && log.series.GalleryTag != "" {
		log.ensureGalleryLocked()
	}
	if !log.closed && !log.cards && !log.cardsAt.IsZero() && !log.paidNotice() {
		if log.series != nil {
			log.showCards(time.Now())
		} else {
			log.showCategories(time.Now())
			log.cards = true
		}
	}
}

// modelSeries 返回以 includes 判断模型名单包含 model 的第一个系列，没有时为 nil
func modelSeries(series []starterSeries, model string) *starterSeries {
	for index := range series {
		if slices.Contains(series[index].Models, model) {
			return &series[index]
		}
	}
	return nil
}

// showCards 曝光页面模型所属系列的入门卡片，每页一次；调用方持有 mu
func (log *pageElements) showCards(at time.Time) {
	if log.cards {
		return
	}
	log.cards = true
	log.renderCards(at, log.model)
}

// renderCards 曝光当前系列的入门卡片，model 为页面选中的模型；调用方持有 mu
func (log *pageElements) renderCards(at time.Time, model string) {
	var previews []string
	for _, card := range log.series.Cards {
		if card.Preview != "" {
			previews = append(previews, card.Preview)
		}
	}
	if len(previews) > 0 {
		log.rendered(pageRenderCards, previews)
	}
	for _, card := range log.series.Cards {
		var applet any
		if card.Applet != "" {
			applet = []any{card.Applet}
		}
		log.shown(veCard, at, []any{nil, []any{model}, applet, nil, log.series.ID + ":" + card.Title}, false)
	}
	if log.series.GalleryTag != "" {
		if len(log.galleryApplets) > 0 {
			log.showGalleryCards(at)
		} else {
			log.ensureGalleryLocked()
		}
	}
}

// press 在 at 时刻记录一次点击 Run（rerun 时为 Rerun），随后发出的 GenerateContent 由 turn 取走
func (log *pageElements) press(at time.Time, rerun bool) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed {
		return
	}
	log.runPending(at)
	if rerun {
		log.clicked(log.exposed[veRerun], veRerun, nil, at)
	} else {
		log.clicked(log.exposed[veRun], veRun, veData{detail: modelDetail(log.model)}, at)
	}
	log.pending = &pageTurn{log: log, rerun: rerun, pressed: at}
}

// submit 记录在函数调用块中提交函数结果：提交按钮没有点击事件，随后的回答按提交函数结果的回答记录
func (log *pageElements) submit() {
	log.mu.Lock()
	defer log.mu.Unlock()
	if !log.closed {
		log.pending = &pageTurn{log: log, result: true, pressed: time.Now()}
	}
}

// pageTurn 是一次点击后页面发出的 GenerateContent 在界面上的回答，全部可变字段由 log.mu 保护
type pageTurn struct {
	log   *pageElements
	rerun bool
	// pressed 是点击 Run、Rerun 或提交函数结果的时刻
	pressed time.Time
	model   string
	// turns 是回答后对话中的模型轮次数，blocks 是此前各模型轮次在对话中的位置
	turns  int
	blocks []turnBlock
	// first 表示这是本页第一次回答，overflowing 表示点击后渲染出的对话（含回答占位）超出对话容器
	first, overflowing bool
	// counting 表示回答伴随一次 CountTokens，counted 为它完成的时刻，prompted 为它统计的输入框 token 数
	counting bool
	counted  time.Time
	prompted int
	// chips 是这一轮输入框中附件的 CountTokens，没有附件时为 nil
	chips  *pageChips
	closed time.Time
	// answeredScheduled 标记本轮已安排回答结束事件，防止重复调度
	answeredScheduled bool
	// attachments 是最后一个 user 轮次的附件数，每个附件在对话中是单独一段；imageAttachments 是其中的图片附件数
	attachments      int
	imageAttachments int
	// thoughts 表示回答中出现了思考 Part
	thoughts bool
	// result 表示这是提交函数结果后的回答，call 表示回答中出现了函数调用 Part
	result, call bool
	// block 与 text 表示函数调用块的输入区与回答正文段还没有曝光，与回答结束组同一次扫描时按页面顺序排在模型轮次按钮之后
	block, text bool
	// texted 是最近一个回答正文 Part 到达的时刻，blanked 是结尾没有其余字段的空正文 Part 到达的时刻，没有时为零值
	texted, blanked time.Time
	// rest 是回答结束组中晚一次扫描曝光、还没有执行的部分，endShown 是回答结束组的扫描完成时刻，railAt 是流式回答安排的轮次导航的扫描完成时刻，都是还没有安排或已曝光时为零值
	rest             func(shown time.Time)
	endShown, railAt time.Time
	// ended 表示响应已结束
	ended bool
	// users 是对话中的用户轮次数，height 是点击 Run 后对话各轮与回答的思考面板的高度（CSS 像素），answer 是已到达正文，scrolled 标记轮次导航已在页面上
	users    int
	height   float64
	answer   string
	scrolled bool
	// input、output 与 total 是响应最后一帧 usage 中的输入、可见输出与总 token 数
	input, output, total int
}

// turnMeta 取走等待中的点击建立回答，meta 非空时直接复用预解析结果，否则解析 body
func (log *pageElements) turnMeta(body []byte, meta *GenerateBodyMeta, counting bool) *pageTurn {
	log.mu.Lock()
	defer log.mu.Unlock()
	turn := log.pending
	log.pending = nil
	if turn == nil {
		return nil
	}
	turn.model = log.model
	turn.turns, turn.users, turn.height = 1, 1, chatPadTop
	if meta != nil {
		if meta.Model != "" {
			turn.model = meta.Model
		}
		for index, item := range meta.Turns {
			images := 0
			if !item.isModel && index < len(meta.Contents) {
				images = log.contentImages(meta.Contents[index])
			}
			turn.addTurn(index, item.isModel, item.text, images)
		}
		turn.attachments = meta.LastUserAttachments
		imgCount := meta.LastUserInlineImgs
		if len(log.imageFiles) > 0 {
			for _, fileID := range meta.LastUserFileIDs {
				if log.imageFiles[fileID] {
					imgCount++
				}
			}
		}
		turn.imageAttachments = imgCount
	} else {
		var contents []json.RawMessage
		if fields, ok := wireArray(body); ok && len(fields) > 1 {
			_ = json.Unmarshal(fields[0], &turn.model)
			contents, _ = wireArray(fields[1])
		}
		images := 0
		for index, raw := range contents {
			content, _ := wireArray(raw)
			var role string
			model := len(content) > 1 && json.Unmarshal(content[1], &role) == nil && role == "model"
			images = 0
			if !model {
				images = log.contentImages(raw)
			}
			turn.addTurn(index, model, wireText(content), images)
		}
		turn.attachments = camoufoxnative.GenerateAttachments(body)
		turn.imageAttachments = images
	}
	// 新一问带图片附件时轮次导航随回答占位渲染
	turn.overflowing = turn.height+chatPlaceholder > log.chatHeight()
	turn.scrolled = !turn.rerun && !turn.result && (turn.overflowing || turn.imageAttachments > 0)
	turn.height += chatThoughts
	turn.first = log.answers == 0
	turn.chips, log.chips = log.chips, nil
	if turn.chips != nil {
		turn.chips.turn = turn
	}
	turn.counting = counting
	return turn
}

// addTurn 把对话中第 index 轮计入用户轮次数、模型轮次的位置与对话高度，没有文字的 user 轮次为函数响应，显示在函数调用块中，images 是 user 轮次中图片附件块的个数；调用方持有 mu
func (turn *pageTurn) addTurn(index int, model bool, text string, images int) {
	block := turnBlock{thoughts: turn.height}
	if model {
		if index := len(turn.blocks); index < len(turn.log.thoughts) && turn.log.thoughts[index] {
			turn.height += chatThoughts
		}
	} else if index > 0 && text == "" {
		turn.height += chatCall
	} else if index > 0 {
		turn.users++
		turn.height += chatGap
	}
	block.answer = turn.height
	turn.height += chatTurn + float64(turn.log.chatLines(text))*chatLine + float64(images)*chatImage
	if model {
		block.end = turn.height
		turn.turns++
		turn.blocks = append(turn.blocks, block)
	}
}

// turnBlock 是对话中一个模型轮次的位置：思考面板与回答的上缘和回答的下缘（CSS 像素），没有思考面板时 thoughts 等于 answer
type turnBlock struct {
	thoughts, answer, end float64
}

// answerBlock 返回这一轮回答的位置；调用方持有 mu
func (turn *pageTurn) answerBlock() turnBlock {
	block := turnBlock{thoughts: turn.height - chatThoughts, answer: turn.height}
	if !turn.thoughts {
		block.answer = block.thoughts
	}
	block.end = block.answer + chatTurn + chatLast + float64(turn.log.chatLines(turn.answer))*chatLine
	return block
}

// showButtons 在回答结束的扫描中曝光一个模型轮次的按钮，earlier 表示此前的轮次，这一轮的 veTurnLate 在下一次扫描中单独曝光，last 为 false 时不含最后一段的 Rerun；调用方持有 mu
func (turn *pageTurn) showButtons(block turnBlock, top float64, shown time.Time, earlier, last bool) {
	turn.showAt(block.end, top, shown, 228330, veRerun)
	if block.answer > block.thoughts {
		turn.showAt(block.answer, top, shown, veRerun)
	}
	if earlier {
		turn.showAt(block.end, top, shown, veTurnLate)
	}
	if last {
		turn.showAt(block.end, top, shown, veRerun)
	}
}

// showAt 在 shown 曝光下缘在对话中 bottom 处的 elements；调用方持有 mu
// top 是滚到末尾的对话容器上缘在对话中的位置：不在对话容器内的元素曝光时跟踪可见性，离容器超过两倍容器高的不在页面上
func (turn *pageTurn) showAt(bottom, top float64, shown time.Time, elements ...int) {
	log := turn.log
	if bottom <= top-2*log.chatHeight() {
		return
	}
	for _, ve := range elements {
		log.shown(ve, shown, nil, bottom <= top)
	}
}

// recordImageFile 记录经 Drive 上传的图片附件文件 ID，供随后这一轮对话渲染图片附件块 VE
func (log *pageElements) recordImageFile(id string) {
	log.mu.Lock()
	if log.imageFiles == nil {
		log.imageFiles = map[string]bool{}
	}
	log.imageFiles[id] = true
	log.mu.Unlock()
}

// contentImages 返回一个 user 轮次对话内容 raw 中图片附件的个数（内联 image/* 或已登记的 Drive 图片文件）；调用方持有 mu
func (log *pageElements) contentImages(raw json.RawMessage) int {
	content, ok := wireArray(raw)
	if !ok || len(content) == 0 {
		return 0
	}
	parts, ok := wireArray(content[0])
	if !ok {
		return 0
	}
	count := 0
	for _, rawPart := range parts {
		part, ok := wireArray(rawPart)
		if !ok {
			continue
		}
		if len(part) > 2 {
			if inline, ok := wireArray(part[2]); ok && len(inline) > 0 {
				var mime string
				if json.Unmarshal(inline[0], &mime) == nil && strings.HasPrefix(strings.ToLower(mime), "image/") {
					count++
					continue
				}
			}
		}
		if len(part) > 5 && len(log.imageFiles) > 0 {
			if ref, ok := wireArray(part[5]); ok && len(ref) > 0 {
				var fileID string
				if json.Unmarshal(ref[0], &fileID) == nil && log.imageFiles[fileID] {
					count++
				}
			}
		}
	}
	return count
}

// showImageActions 曝光每个图片附件块在图片载入后渲染的操作按钮；图片载入后对话不再超出对话容器时轮次导航随之移除；调用方持有 mu
func (turn *pageTurn) showImageActions(shown time.Time) {
	if turn.imageAttachments == 0 {
		return
	}
	for range turn.imageAttachments {
		turn.log.shown(veImageAction, shown, nil, false)
	}
	if turn.height <= turn.log.chatHeight() {
		turn.scrolled, turn.log.navigated = false, false
	}
}

// changed 安排页面内容在 at 时刻变化并按 VE 节流扫描，show 在扫描完成时刻曝光新渲染元素；调用方持有 mu
func (log *pageElements) changed(at time.Time, show func(shown time.Time)) {
	log.later(at, func() {
		shown := scanFrame(log.scan(at))
		log.later(shown, func() { show(shown) })
	})
}

// started 在点击 Run、Rerun 或提交函数结果后安排页面渲染对话轮次与回答占位的曝光
// Rerun 时这一轮清空：原有思考面板时曝光新的面板操作按钮，Run 换成 Stop；清空后对话不再超出对话容器时轮次导航随之移除
func (turn *pageTurn) started() {
	log := turn.log
	log.mu.Lock()
	defer log.mu.Unlock()
	if turn.rerun {
		render := turn.pressed.Add(time.Duration(80+rand.IntN(70)) * time.Millisecond)
		thoughts := len(log.thoughts) > 0 && log.thoughts[len(log.thoughts)-1]
		if !turn.overflowing {
			log.navigated = false
		}
		log.changed(render, func(shown time.Time) {
			if thoughts {
				log.shown(veChunkOptions, shown, nil, false)
			}
			log.shown(250044, shown, modelDetail(turn.model), false)
		})
		return
	}
	// 本页第一次渲染对话轮次更慢：官网现场点击 Run 到回答占位曝光为第一次 234–543 ms、其后 149–473 ms
	render := turn.pressed.Add(time.Duration(135+rand.IntN(295)) * time.Millisecond)
	if !log.ran {
		render = turn.pressed.Add(time.Duration(220+rand.IntN(280)) * time.Millisecond)
	}
	log.ran = true
	var placeholder time.Time
	together := false
	log.changed(render, func(shown time.Time) {
		together = placeholder.Equal(shown)
		if turn.first {
			log.shown(313896, shown, nil, false)
		}
		// 用户轮次中附件排在正文之前：图片附件为图片块、遮罩与操作菜单，其余附件为操作菜单
		for range turn.imageAttachments {
			log.shown(veImageBlock, shown, nil, false)
			log.shown(veImageOverlay, shown, nil, false)
			log.shown(veChunkOptions, shown, nil, false)
		}
		for range turn.attachments - turn.imageAttachments {
			log.shown(veChunkOptions, shown, nil, false)
		}
		if turn.result {
			log.shown(veChunkOptions, shown, nil, false)
		} else {
			log.shown(veCopy, shown, nil, false)
			log.shown(veChunkOptions, shown, nil, false)
			log.shown(veChunkOptions, shown, nil, false)
		}
		if together {
			turn.showImageActions(shown)
		}
		if turn.scrolled {
			items := turn.users
			if log.navigated {
				items = 1
			}
			log.navigated = true
			for range items {
				log.shown(veScrollbar, shown, nil, false)
			}
		}
		log.shown(250044, shown, modelDetail(turn.model), false)
		if log.levelChanged {
			log.shown(veLevel, shown, levelDetail(log.level), false)
			log.levelChanged = false
		}
	})
	tracked := render.Add(25 * time.Millisecond)
	log.later(tracked, func() {
		placeholder = scanFrame(log.scan(tracked))
		log.later(placeholder, func() {
			if !together {
				turn.showImageActions(placeholder)
			}
		})
	})
}

// thoughtRender 是第一个思考 Part 到达到页面渲染出思考面板的间隔
