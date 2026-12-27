package aistudio

import (
	"bytes"
	"encoding/json"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
)

const thoughtRender = 10 * time.Millisecond

// thought 在回答的第一个思考 Part 到达（at）后渲染思考面板与轮次状态（官网现场到面板曝光 25–197 ms），面板曝光后随即渲染思考标题，页面在这次扫描的节流窗口结束时再扫描一次；带图片以外附件的对话约 1 s 后长出对话区滚动条
func (turn *pageTurn) thought(at time.Time) {
	log := turn.log
	log.mu.Lock()
	defer log.mu.Unlock()
	turn.thoughts = true
	log.changed(at.Add(thoughtRender), func(shown time.Time) {
		log.shown(veChunkOptions, shown, nil, false)
		log.shown(veThoughts, shown, append(make([]any, 20), []any{2, nil, 0, 0}), false)
		log.shown(veTurnStatus, shown, nil, turn.text)
		log.scan(shown)
	})
	if turn.attachments > turn.imageAttachments && !turn.rerun && !turn.scrolled {
		turn.scrolled, log.navigated = true, true
		scrollbar := at.Add(time.Duration(980+rand.IntN(30)) * time.Millisecond)
		log.changed(scrollbar, func(shown time.Time) { log.shown(veScrollbar, shown, nil, false) })
	}
}

// answerText 在首个回答正文 Part 到达（at）时渲染正文段并曝光其中的按钮与轮次状态
// 与回答结束同一次扫描时由 done 按页面顺序排在模型轮次按钮之后，此时轮次状态已不显示
func (turn *pageTurn) answerText(at time.Time) {
	log := turn.log
	log.mu.Lock()
	defer log.mu.Unlock()
	turn.text, turn.texted = true, at
	turn.part(at, func(shown time.Time) {
		// 与回答结束组同一次扫描时正文段归入结束组
		if turn.text && !turn.endShown.Equal(shown) {
			turn.showText(shown)
			log.shown(veTurnStatus, shown, nil, false)
		}
	})
}

// showText 曝光回答正文段的按钮；调用方持有 mu
func (turn *pageTurn) showText(shown time.Time) {
	turn.text = false
	turn.log.shown(veCopy, shown, nil, false)
	if turn.thoughts {
		turn.log.shown(veChunkOptions, shown, nil, false)
	}
}

// functionCall 在回答的第一个函数调用 Part 到达（at）时渲染函数调用块，在其后的扫描中曝光其中的函数响应输入区
func (turn *pageTurn) functionCall(at time.Time) {
	log := turn.log
	log.mu.Lock()
	defer log.mu.Unlock()
	turn.call, turn.block = true, true
	turn.part(at, func(shown time.Time) {
		if turn.block {
			turn.showBlock(shown)
		}
	})
}

// partRender 是响应中的正文或函数调用 Part 到达后页面渲染它的间隔
const partRender = 35 * time.Millisecond

// part 安排在 at 到达的 Part 渲染后的扫描中执行 show，渲染之前响应已结束时由回答结束组曝光它；调用方持有 mu
func (turn *pageTurn) part(at time.Time, show func(shown time.Time)) {
	render := at.Add(partRender)
	turn.log.later(render, func() {
		if turn.ended {
			return
		}
		turn.log.changed(render, func(shown time.Time) {
			turn.log.later(shown, func() { show(shown) })
		})
	})
}

// showBlock 曝光函数调用块的输入区；调用方持有 mu
func (turn *pageTurn) showBlock(shown time.Time) {
	turn.block = false
	for _, ve := range pageFunctionCallBlock {
		turn.log.shown(ve, shown, nil, false)
	}
}

// endRail 在回答结束组的扫描 shown 曝光同一次扫描中的轮次导航，按页面顺序排在输入区之后、Run 之前：流式回答安排的导航到了这次扫描，或回答结束组撑出对话容器（Rerun 时导航随结束组重新渲染）；调用方持有 mu
func (turn *pageTurn) endRail(shown time.Time) {
	if turn.railAt.Equal(shown) {
		turn.showRail(shown)
		return
	}
	if turn.overflows(chatDisclaimer) {
		for range turn.users {
			turn.log.shown(veScrollbar, shown, nil, false)
		}
	}
}

// flushRest 在 shown 曝光回答结束组中晚一次扫描的部分，页面上它排在同一次扫描曝光的轮次导航之前；调用方持有 mu
func (turn *pageTurn) flushRest(shown time.Time) {
	if rest := turn.rest; rest != nil {
		turn.rest = nil
		rest(shown)
	}
}

// blankPart 记录回答在 at 到达结尾没有其余字段的空正文 Part
func (turn *pageTurn) blankPart(at time.Time) {
	turn.log.mu.Lock()
	turn.blanked = at
	turn.log.mu.Unlock()
}

// grew 记录点击 Run 的回答在 at 到达增量正文 text
func (turn *pageTurn) grew(at time.Time, text string) {
	turn.log.mu.Lock()
	defer turn.log.mu.Unlock()
	turn.answer += text
	turn.texted = at
	if !turn.ended {
		turn.navigate(at.Add(navigationRender), chatDisclaimer)
	}
}

// navigationRender 是流式回答超出对话容器后页面渲染出轮次导航的间隔
const navigationRender = 500 * time.Millisecond

// overflows 判断这一轮回答加 extra 使对话首次超出对话容器，是则记下轮次导航已渲染；调用方持有 mu
func (turn *pageTurn) overflows(extra float64) bool {
	log := turn.log
	if turn.scrolled || log.navigated || turn.answerBlock().end+extra <= log.chatHeight() {
		return false
	}
	turn.scrolled, log.navigated = true, true
	return true
}

// navigate 在流式回答加 extra 首次超出对话容器时安排轮次导航在 at 之后的扫描中曝光，每个用户轮次一项，返回是否安排；调用方持有 mu
func (turn *pageTurn) navigate(at time.Time, extra float64) bool {
	log := turn.log
	if turn.rerun || !turn.overflows(extra) {
		return false
	}
	log.later(at, func() {
		shown := scanFrame(log.scan(at))
		turn.railAt = shown
		log.later(shown, func() { turn.showRail(shown) })
	})
	return true
}

// showRail 在 shown 曝光安排好的轮次导航，同一次扫描中已随回答结束组曝光时跳过；调用方持有 mu
func (turn *pageTurn) showRail(shown time.Time) {
	if turn.railAt.IsZero() {
		return
	}
	turn.railAt = time.Time{}
	turn.flushRest(shown)
	for range turn.users {
		turn.log.shown(veScrollbar, shown, nil, false)
	}
}

// 官网对话区的排版，单位为 CSS 像素
// chatLine 是正文行高，chatTurn 是一轮正文之外的高度与它到上一轮的间距，chatThoughts 是模型轮次收起的思考面板与间距，chatImage 是用户轮次中一个图片附件块与它到下一块的间距，chatPlaceholder 是点击后渲染出的回答占位与它到用户轮次的间距
// chatPadTop 是对话容器的上内边距，chatGap 是相邻两问之间的间距，chatCall 是函数调用块中函数响应的高度，chatLast 是最后一轮的下内边距，chatDisclaimer 是不在生成时对话末尾的提示
// chatChrome 是视口中对话容器之外的高度，chatColumn 与 chatMinColumn 是对话列的最大与最小宽度
// chatSides 是视口宽度中导航栏与运行设置面板，chatPadding 是一轮正文两侧的内边距，chatFont 是正文字号
const (
	chatLine        = 20
	chatTurn        = 77
	chatThoughts    = 84.5
	chatImage       = 131.5
	chatPlaceholder = 125
	chatPadTop      = 20
	chatGap         = 20
	chatCall        = 300
	chatLast        = 24
	chatDisclaimer  = 44
	chatChrome      = 186
	chatColumn      = 1000
	chatMinColumn   = 220
	chatSides       = 600
	chatPadding     = 48
	chatFont        = 14
)

// chatHeight 返回对话容器的高度：顶栏两行显示时（见 headerElements）再矮 headerStackedRow；调用方持有 mu
func (log *pageElements) chatHeight() float64 {
	if log.width-headerSides > headerStacked {
		return log.viewport - chatChrome
	}
	return log.viewport - chatChrome - headerStackedRow
}

// chatLines 返回 text 在对话区按正文字号与行宽折行的行数，每个换行另起一行；CJK 字符按全角宽度计
func (log *pageElements) chatLines(text string) int {
	if text == "" {
		return 0
	}
	// column 与 width 的单位为 1/720 像素：interGlyph 的 1/60 像素按 12px 计
	column := int(max(chatMinColumn, min(chatColumn, log.width-chatSides)-chatPadding) * 720)
	lines, width := 0, 0
	for _, char := range text {
		switch {
		case char == '\n':
			lines += max(1, (width+column-1)/column)
			width = 0
		case char >= 0x2E80:
			width += 720 * chatFont
		default:
			width += interGlyph(char) * chatFont
		}
	}
	return lines + max(1, (width+column-1)/column)
}

// wireText 返回 GenerateContent 正文单个对话轮次的非思考正文（0-based part[1] 文本，跳过 part[12]==1 思考）
func wireText(content []json.RawMessage) string {
	if len(content) == 0 {
		return ""
	}
	parts, _ := wireArray(content[0])
	var text strings.Builder
	for _, raw := range parts {
		part, _ := wireArray(raw)
		var value string
		if len(part) < 2 || json.Unmarshal(part[1], &value) != nil || len(part) > 12 && string(part[12]) == "1" {
			continue
		}
		text.WriteString(value)
	}
	return text.String()
}

// done 在响应正文于 at 关闭后安排渲染各模型轮次的按钮与输入区并曝光，点击 Run 的回答再记录回答结束
func (turn *pageTurn) done(at time.Time) {
	log := turn.log
	log.mu.Lock()
	turn.ended = true
	render := at.Add(time.Duration(50+rand.IntN(10)) * time.Millisecond)
	if turn.block {
		// 函数调用块随回答结束渲染：官网现场响应结束到结束组曝光 161–207 ms，正文回答 40–94 ms
		render = at.Add(time.Duration(146+rand.IntN(18)) * time.Millisecond)
	}
	log.later(render, func() {
		scan := log.scan(render)
		shown := scanFrame(scan)
		turn.endShown = shown
		log.later(shown, func() { turn.showEnd(shown, scan.Equal(render)) })
	})
	if turn.rerun || turn.result {
		log.mu.Unlock()
		return
	}
	turn.closed = at
	turn.scheduleAnswered()
	log.mu.Unlock()
}

// showEnd 在回答结束组的扫描完成时刻 shown 曝光各模型轮次的按钮与输入区，prompt 表示这次扫描紧随渲染、没有被节流推迟；调用方持有 mu
func (turn *pageTurn) showEnd(shown time.Time, prompt bool) {
	log := turn.log
	log.answers++
	if turn.rerun && len(log.thoughts) > 0 {
		log.thoughts = log.thoughts[:len(log.thoughts)-1]
	}
	log.thoughts = append(log.thoughts, turn.thoughts)
	late := func(shown time.Time) {
		log.changed(shown.Add(10*time.Millisecond), func(late time.Time) { log.shown(veTurnLate, late, nil, false) })
	}
	if turn.result {
		for _, ve := range pageFunctionResultElements {
			log.shown(ve, shown, nil, false)
		}
		if turn.text {
			turn.showText(shown)
		}
		for _, ve := range pageRunElements {
			log.shown(ve, shown, nil, false)
		}
		log.shown(veRun, shown, modelDetail(turn.model), false)
		late(shown)
		return
	}
	if turn.call {
		for _, ve := range pageFunctionCallElements {
			log.shown(ve, shown, nil, false)
		}
		if turn.block {
			turn.showBlock(shown)
		}
		log.shown(veTurnLate, shown, nil, false)
		log.shown(veRun, shown, modelDetail(turn.model), false)
		return
	}
	answer := turn.answerBlock()
	top := max(answer.end+chatDisclaimer-log.chatHeight(), 0)
	for _, block := range turn.blocks {
		turn.showButtons(block, top, shown, true, true)
	}
	// split 表示回答以空正文 Part 结尾、正文段还没有曝光且回答结束组的扫描紧随渲染、正文还没有渲染完：这一段的 Rerun、正文按钮与输入区在下一次扫描中曝光，Run 先曝光，veTurnLate 再晚一次扫描
	split := turn.text && !turn.blanked.IsZero() && prompt
	turn.showButtons(answer, top, shown, false, !split)
	rest := func(shown time.Time) {
		if split {
			turn.showAt(answer.end, top, shown, veRerun)
		}
		if turn.text {
			turn.showText(shown)
		}
		// 空正文 Part 在上一段正文渲染之后到达时单独成为一段
		if !turn.blanked.IsZero() && turn.blanked.Sub(turn.texted) >= partRender {
			turn.showText(shown)
		}
		for _, ve := range pageRunElements {
			log.shown(ve, shown, nil, false)
		}
	}
	if split {
		turn.rest = func(shown time.Time) {
			rest(shown)
			turn.endRail(shown)
			late(shown)
		}
		log.changed(shown, func(shown time.Time) {
			// 同一次扫描中的轮次导航先执行，由它在曝光前带出这一段
			log.runPending(shown)
			turn.flushRest(shown)
		})
	} else {
		rest(shown)
		turn.endRail(shown)
	}
	log.shown(veRun, shown, modelDetail(turn.model), false)
	if !split {
		late(shown)
	}
}

// count 记录伴随的 CountTokens 在 at 时刻完成、统计出 tokens 个 token，正文已关闭且附件的 CountTokens 都已返回时随即安排回答结束
func (turn *pageTurn) count(at time.Time, tokens int) {
	log := turn.log
	log.mu.Lock()
	turn.counted = at
	turn.prompted = tokens
	turn.scheduleAnswered()
	log.mu.Unlock()
}

// ready 判断回答结束所需的统计都已到齐：正文已关闭，伴随的 CountTokens 与输入框中附件的 CountTokens 都已返回；调用方持有 mu
func (turn *pageTurn) ready() bool {
	return !turn.closed.IsZero() && (!turn.counting || !turn.counted.IsZero()) && (turn.chips == nil || turn.chips.pending == 0)
}

// usage 记下响应最后一帧 usage 中的输入、可见输出与总 token 数
func (turn *pageTurn) usage(input, output, total int) {
	turn.log.mu.Lock()
	turn.input, turn.output, turn.total = input, output, total
	turn.log.mu.Unlock()
}

// pageChips 记录点击 Run 前输入框附件的 CountTokens 状态，由所属 pageElements.mu 保护
// pending 为未返回数，tokens 为已统计 token 总和，counted 为最近返回时刻，turn 指向关联回答
type pageChips struct {
	pending int
	tokens  int
	counted time.Time
	turn    *pageTurn
}

// chipCounting 记下输入框中一个附件发出了 CountTokens，返回它返回时以统计出的 token 数（失败为 0）调用的函数，带这个附件的回答在等它时随即安排回答结束
func (log *pageElements) chipCounting() func(tokens int) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.chips == nil {
		log.chips = &pageChips{}
	}
	chips := log.chips
	chips.pending++
	return func(tokens int) {
		log.mu.Lock()
		chips.pending--
		chips.tokens += tokens
		chips.counted = time.Now()
		turn := chips.turn
		if turn != nil {
			turn.scheduleAnswered()
		}
		log.mu.Unlock()
	}
}

// scheduleAnswered 在正文关闭后 44–49 ms 及伴随/附件 CountTokens 完成后 4 ms 中的最晚时刻记录回答结束；调用方持有 log.mu
// 输入 token 为伴随 CountTokens 与各附件 token 之和
// 输出 token 取可见输出，显示思考面板时改为 total - input（含思考）
func (turn *pageTurn) scheduleAnswered() {
	if turn.answeredScheduled || !turn.ready() {
		return
	}
	turn.answeredScheduled = true
	at := turn.closed.Add(time.Duration(44+rand.IntN(6)) * time.Millisecond)
	if counted := turn.counted.Add(4 * time.Millisecond); counted.After(at) {
		at = counted
	}
	input := turn.prompted
	if turn.chips != nil {
		input += turn.chips.tokens
		if counted := turn.chips.counted.Add(4 * time.Millisecond); counted.After(at) {
			at = counted
		}
	}
	model := turn.model
	log := turn.log
	log.after(at, func() {
		output := turn.output
		if turn.thoughts {
			output = turn.total - turn.input
		}
		log.pageEvent(veAnswered, at, []any{nil, nil, nil, nil, nil, nil, nil, nil, []any{input, output, nil, model}})
	})
}

// close 在页面隐藏或卸载时刷出剩余事件并停止日志，客户端标记为页面隐藏
// 先按每批 pageElementsBeaconSize 条发至多 pageElementsBeacons 个明文 sendBeacon，剩余以 gzip 发出
func (log *pageElements) close() {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed {
		return
	}
	log.closed = true
	if log.timer != nil {
		log.timer.Stop()
	}
	client := clearcutClient(log.locale, nil, 3)
	client[10].([]any)[9] = []any{3, 1}
	now := time.Now()
	for beacons := 0; len(log.batch) > 0 && beacons < pageElementsBeacons; beacons++ {
		size := min(len(log.batch), pageElementsBeaconSize)
		var body bytes.Buffer
		writeElementsPayload(&body, client, log.batch[:size], now)
		log.send(clearcutBeacon, body.Bytes())
		log.batch = log.batch[size:]
	}
	if len(log.batch) > 0 {
		log.sendGzip(client, log.batch, now)
	}
	log.batch = nil
}

// 官网对话区中界面元素的 VE 编号
const (
	// veThoughts 是回答中的思考面板
	veThoughts = 339191
	// veScrollbar 是对话区轮次导航中的一项，每个用户轮次一项，对话内容超出容器时显示
	veScrollbar = 273488
	// veChunkOptions 是对话中每段内容的更多选项按钮
	veChunkOptions = 228332
)

// catalogModel 是页面 ListModels 中一个模型的名称、默认思考档位、在模型面板中的分类与排版
type catalogModel struct {
	name string
	// level 是默认思考档位的目录编号，没有思考档位时为 0
	level int64
	// categories 是模型所在的模型面板分类编号
	categories []int64
	// docs 表示模型有文档链接，模型面板中该行多一个文档按钮
	docs bool
	// pricing 是模型面板该行中价格说明链接相对行上缘的位置，没有链接时为 0
	pricing float64
	// environment 表示模型带能力码 65（运行环境），模型面板 All 分类中该行带环境标记
	environment bool
	// height 是模型面板中该行的高度，card 是运行设置中该模型卡片的高度（CSS 像素）
	height, card float64
	// paid 表示模型在免费账户上需要付费（ListModels 下标 77 为 2）
	paid bool
	// chat 表示模型支持 generateContent 且具备 chat_model 能力（能力码 1）
	chat bool
	// temperature、maps 与 browse 表示运行设置面板列出温度滑块（能力码 62）、Grounding with Google Maps（58）与 URL context（13）开关，searchFixed 表示 Grounding with Google Search 固定开启（50）
	temperature, maps, browse, searchFixed bool
}

// parseCatalogModels 按目录顺序解析 ListModels 响应的各模型元数据与面板排版高度
// 0-based 字段：[0] 名称、[7] 方法、[38] 详情、[64] 能力、[71][5] 默认档位、[74] 分类、[77] 计费
func parseCatalogModels(body []byte) []catalogModel {
	raw, err := io.ReadAll(newSparseJSONReader(bytes.NewReader(body)))
	if err != nil {
		return nil
	}
	var root []json.RawMessage
	var rows [][]json.RawMessage
	if json.Unmarshal(raw, &root) != nil || len(root) == 0 || json.Unmarshal(root[0], &rows) != nil {
		return nil
	}
	models := make([]catalogModel, 0, len(rows))
	for _, row := range rows {
		var model catalogModel
		if len(row) == 0 || json.Unmarshal(row[0], &model.name) != nil {
			continue
		}
		var methods []string
		hasGenerate := len(row) > 7 && json.Unmarshal(row[7], &methods) == nil && slices.Contains(methods, "generateContent")
		var thinking []json.RawMessage
		if len(row) > 71 && json.Unmarshal(row[71], &thinking) == nil && len(thinking) > 5 {
			_ = json.Unmarshal(thinking[5], &model.level)
		}
		if len(row) > 74 {
			_ = json.Unmarshal(row[74], &model.categories)
		}
		var capabilities []int64
		if len(row) > 64 && json.Unmarshal(row[64], &capabilities) == nil {
			model.environment = slices.Contains(capabilities, 65)
			model.chat = hasGenerate && slices.Contains(capabilities, 1)
			model.temperature, model.maps, model.browse = slices.Contains(capabilities, 62), slices.Contains(capabilities, 58), slices.Contains(capabilities, 13)
			model.searchFixed = slices.Contains(capabilities, 50)
		}
		var details []json.RawMessage
		var docs string
		if len(row) > 38 && json.Unmarshal(row[38], &details) == nil && len(details) > 15 && json.Unmarshal(details[15], &docs) == nil {
			model.docs = docs != ""
		}
		var billing int
		if len(row) > 77 && json.Unmarshal(row[77], &billing) == nil {
			model.paid = billing == 2
		}
		model.height, model.card, model.pricing = modelLayout(details, model.environment)
		models = append(models, model)
	}
	return models
}

// resolveInitialPageModel 按官网 H() 与 _.yz 的顺序确定新对话页实际选中的对话模型全名（models/<ID>）
// 依次优先带对话能力的 prefModel、defaultModel 与目录首个对话模型，无可用模型时返回空串
func resolveInitialPageModel(models []catalogModel, prefModel, defaultModel string) string {
	hasChat := func(name string) bool {
		if name == "" {
			return false
		}
		return slices.ContainsFunc(models, func(item catalogModel) bool { return item.name == name && item.chat })
	}
	if candidate := fullModelName(prefModel); hasChat(candidate) {
		return candidate
	}
	if candidate := fullModelName(defaultModel); hasChat(candidate) {
		return candidate
	}
	for _, item := range models {
		if item.chat {
			return item.name
		}
	}
	return ""
}

// pageModel 返回页面当前的模型
func (log *pageElements) pageModel() string {
	log.mu.Lock()
	defer log.mu.Unlock()
	return log.model
}

// lastRecorded 返回页面上一条已记录事件的时刻
func (log *pageElements) lastRecorded() time.Time {
	log.mu.Lock()
	defer log.mu.Unlock()
	return log.recorded
}

// veDisclaimer 是首次上传素材提示确认框中的确认按钮
const veDisclaimer = 265442

// insertClicked 记录点击输入框旁的插入按钮：官网插入文件时先点它打开菜单，再点菜单中的上传文件，两次都记为该按钮的点击
func (log *pageElements) insertClicked(at time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if !log.closed {
		log.clicked(log.exposed[veInsert], veInsert, nil, at)
	}
}

// disclaimer 记录选好文件后弹出的首次上传素材提示确认框在 shown 显示、在 confirmed 点击确认
func (log *pageElements) disclaimer(shown, confirmed time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if !log.closed {
		log.clicked(log.shown(veDisclaimer, shown, nil, false), veDisclaimer, nil, confirmed)
	}
}
