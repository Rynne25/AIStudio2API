package aistudio

import (
	"bytes"
	"encoding/json"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/mozjs"
	"io"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type pageElements struct {
	send   func(clearcutShape, []byte)
	locale string
	zone   *time.Location
	// context 是上下文中权益之前的字段
	context []any
	model   string

	mu     sync.Mutex
	closed bool
	// origin 是第一条事件的微秒时刻，各事件以它与序号引用
	origin int64
	seq    int
	batch  []encodedEvent
	timer  *time.Timer
	// due 是这一批按第一条事件时刻应发出的时刻，之后时刻的事件进入下一批，tier 是写入事件上下文的权益串
	due  time.Time
	tier string
	// contextJSON 是带 contextTier 权益的上下文编码后的 JSON 字符串字面量，同一权益的事件共用
	contextJSON []byte
	contextTier string
	// shellAt 是页面框架元素的曝光时刻，shellDone 表示已曝光
	shellAt   time.Time
	shellDone bool
	// mainAt 是主体元素的曝光时刻，权益与模型目录返回前为零值，mainShown 表示主体已曝光，mainTier 是账户的权益串，主体曝光后随权益页面事件写入上下文
	mainAt    time.Time
	mainShown bool
	mainTier  string
	// benefit 是主体曝光后记录的权益页面事件，没有时为 0
	benefit int
	// modules 是已载入、即将在侧栏渲染的前端模块与渲染它们的扫描完成时刻
	modules map[string]time.Time
	// tracked 是页面框架中跟踪可见性元素的序号与 VE，trackedSeen 表示它们已进入视口
	tracked     [][2]int
	trackedSeen bool
	// series 是页面模型所属的入门卡片系列，cardsAt 非零时入门卡片已到渲染时刻、等待 series
	series            *starterSeries
	cardsAt           time.Time
	cards             bool
	galleryApplets    []galleryApplet
	galleryRequested  bool
	galleryCardsShown bool
	// promos 是页面数据中的模型推广，promoShown 表示推广位已曝光
	promos     []promoCard
	promoShown bool
	// needGallery 在主体渲染且页面模型所属系列引用画廊示例时触发一次后台 GetAppletGalleryConfig 请求；onMainShown 在主体渲染发出字体请求后回调
	needGallery func()
	onMainShown func()
	// exposed 是各元素最近一次曝光的序号，点击引用它
	exposed map[int]int
	// level 是思考档位下拉框的当前值，页面模型没有思考档位时为 0
	level int64
	// levelChanged 表示上次点击 Run 之后改过思考档位，下一次回答随回答占位再曝光一次下拉框
	levelChanged bool
	// models 是页面 ListModels 中的模型，模型面板按它列出各行
	models []catalogModel
	// recorded 是上一条事件的时刻
	recorded time.Time
	// queued 是以 later 安排、尚未执行的后续事件
	queued []laterAction
	// allSeries 是 starterModule 中全部模型系列，换模型后按新模型取入门卡片
	allSeries []starterSeries
	// tabs 是模型面板中还没有进入视口的搜索框按钮与分类页签的曝光序号与 VE，allTab 是 All 页签的曝光序号
	tabs   [][2]int
	allTab int
	// listing 是模型面板当前分类的元素参数，还没有打开过面板时为空；rows 是各模型行最近一次曝光的序号，links 是各模型行第一次渲染时随行曝光的链接与标记，listed 是当前分类列出的各行，listScroll 是列表的滚动位置
	listing    string
	rows       map[string]int
	links      map[string]*rowLinks
	listed     []panelRow
	listScroll float64
	// theme 是页面主题偏好（1 为浅色、2 为深色、3 为跟随系统），dark 表示页面显示深色
	theme int
	dark  bool
	// viewport 与 width 是页面视口的高度与宽度（CSS 像素）
	viewport, width float64
	// instructions 是写入页面的系统指令，groundingOff 表示关闭了 Grounding with Google Search
	instructions string
	groundingOff bool
	// navigated 表示当前对话的轮次导航已在页面上，ran 表示本页已渲染过对话轮次
	navigated, ran bool
	// answers 是本页已完成的回答数，thoughts 是当前对话中各已完成的回答是否带思考
	answers  int
	thoughts []bool
	// chips 是上次点击 Run 之后输入框中附件的 CountTokens，还没有时为 nil
	chips   *pageChips
	pending *pageTurn
	// imageFiles 是本页经 Drive 上传的图片附件文件 ID 集合，供渲染回答占位时区分图片与非图片附件
	imageFiles map[string]bool
	// scanned 是 VE 记录器上一次扫描曝光元素的时刻，scanQueued 表示节流窗口结束时还有一次扫描
	scanned    time.Time
	scanQueued bool
	// render 在页面框架、主体与入门卡片渲染时请求其中的图片与字体
	render func(part pageRenderPart, images []string)
}

// pageRenderPart 是页面依次渲染的部分
type pageRenderPart int

const (
	// pageRenderShell 是页面框架
	pageRenderShell pageRenderPart = iota
	// pageRenderMain 是新对话页主体
	pageRenderMain
	// pageRenderCards 是入门卡片
	pageRenderCards
	// pageRenderCode 是函数声明编辑框中的代码
	pageRenderCode
)

// rendered 在页面某部分渲染时请求其中的资源；调用方持有 mu
func (log *pageElements) rendered(part pageRenderPart, images []string) {
	if log.render != nil {
		log.render(part, images)
	}
}

// newPageElements 建立页面载入的界面元素日志：window 为浏览器窗口 ID，experiments 为页面 WIZ 数据的实验 ID
func newPageElements(send func(clearcutShape, []byte), locale string, zone *time.Location, experiments []int64, window string, language string, model string) *pageElements {
	return &pageElements{
		send: send, locale: locale, zone: zone, model: model, exposed: map[int]int{}, rows: map[string]int{}, links: map[string]*rowLinks{}, modules: map[string]time.Time{}, theme: 3, width: chatColumn + chatSides,
		context: []any{nil, nil, nil, nil, experiments, pageElementsPath, window, nil, language, nil, pageElementsHost, newUUIDv4()},
	}
}

// pageWindowID 返回官网页面存入 sessionStorage 的浏览器窗口 ID
func pageWindowID() string {
	return strings.ToUpper(newUUIDv4())
}

// ref 返回事件引用 [[origin(微秒), 0, 0], seq]；调用方持有 mu
func (log *pageElements) ref(seq int) []any {
	return []any{[]any{log.origin, 0, 0}, seq}
}

// record 以下一个序号记录 body 构造的事件，事件时刻为 at（早于上一条事件时取上一条的时刻），第一条事件开始计时发出这一批；调用方持有 mu
func (log *pageElements) record(at time.Time, body func(seq int) []any) int {
	log.runPending(at)
	log.seq++
	if log.contextJSON == nil || log.contextTier != log.tier {
		context := log.context
		if log.tier != "" {
			context = append(slices.Clone(context), nil, nil, log.tier)
		}
		encodedContext, _ := scriptJSON(context)
		literal, _ := scriptJSON(encodedContext)
		log.contextJSON, log.contextTier = []byte(literal), log.tier
	}
	now := at
	if now.Before(log.recorded) {
		now = log.recorded
	}
	log.recorded = now
	if log.timer != nil && !now.Before(log.due) {
		log.timer.Stop()
		events := log.batch
		log.batch, log.timer = nil, nil
		log.sendGzip(clearcutClient(log.locale, nil, 4), events, time.Now())
	}
	_, offset := now.In(log.zone).Zone()
	head := append(strconv.AppendInt([]byte{'['}, now.UnixMilli(), 10), ",null,null,null,null,null,null,"...)
	tail := strconv.AppendInt([]byte(",null,null,null,null,null,null,"), int64(-offset), 10)
	tail = strconv.AppendInt(append(tail, ",null,null,null,null,null,"...), int64(log.seq), 10)
	encodedBody, _ := scriptJSON(body(log.seq))
	encodedLiteral, _ := scriptJSON(encodedBody)
	tail = append(append(append(tail, ",null,null,"...), encodedLiteral...), ']')
	log.batch = append(log.batch, encodedEvent{head: head, context: log.contextJSON, tail: tail})
	if log.timer == nil {
		log.due = now.Add(pageElementsDelay)
		log.timer = time.AfterFunc(max(time.Until(log.due), pageElementsBurst), log.flush)
	}
	return log.seq
}

// flush 发出积攒的一批事件：持锁取出这一批并记下发出时刻，编码与压缩在锁外进行
func (log *pageElements) flush() {
	log.mu.Lock()
	if log.closed {
		log.mu.Unlock()
		return
	}
	events, now := log.batch, time.Now()
	log.batch, log.timer = nil, nil
	log.mu.Unlock()
	log.sendGzip(clearcutClient(log.locale, nil, 4), events, now)
}

// sendGzip 以官网页面 CompressionStream 压缩的 gzip 正文发出 events，客户端信息为 client，now 为发出时刻
func (log *pageElements) sendGzip(client []any, events []encodedEvent, now time.Time) {
	body := elementsPayloads.Get().(*bytes.Buffer)
	body.Reset()
	writeElementsPayload(body, client, events, now)
	compressed := mozjs.Gzip(body.Bytes())
	elementsPayloads.Put(body)
	log.send(clearcutGzip, compressed)
}

// elementsPayloads 是压缩界面元素日志批次前复用的正文缓冲区
var elementsPayloads = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// writeElementsPayload 把客户端信息为 client、发出时刻为 now 的一批事件按官网上报正文写入 writer
func writeElementsPayload(writer io.Writer, client []any, events []encodedEvent, now time.Time) {
	head, _ := scriptJSON([]any{client, pageElementsSource})
	_, _ = writer.Write([]byte(head[:len(head)-1] + ",["))
	for index, event := range events {
		if index > 0 {
			_, _ = writer.Write([]byte{','})
		}
		_, _ = writer.Write(event.head)
		_, _ = writer.Write(event.context)
		_, _ = writer.Write(event.tail)
	}
	_, _ = writer.Write([]byte("]," + strconv.FormatInt(now.UnixMilli(), 10) + "]"))
}

// encodedEvent 是一条已编码为 JSON 的界面元素事件：载荷之前的字段、上下文载荷与载荷之后的字段
type encodedEvent struct {
	head, context, tail []byte
}

// pageEvent 记录页面事件；调用方持有 mu
func (log *pageElements) pageEvent(ve int, at time.Time, page any) int {
	return log.record(at, func(seq int) []any {
		element := append([]any{ve, nil, 1}, make([]any, 11)...)
		element = append(element, []any{veData{at: at.UnixMilli(), page: page}})
		return []any{log.ref(seq), nil, nil, element, nil, nil, nil, nil, []any{}}
	})
}

// shown 记录元素曝光并记下序号，tracked 表示跟踪可见性；调用方持有 mu
func (log *pageElements) shown(ve int, at time.Time, detail any, tracked bool) int {
	return log.expose(at, tracked, veElement{ve: ve, detail: detail})
}

// veElement 是一次曝光中的一个元素与它的参数，tracked 表示作为子元素曝光时还没有进入视口
type veElement struct {
	ve      int
	detail  any
	tracked bool
}

// expose 记录 element 与页面上属于它的 children 在 at 一起曝光，tracked 表示 element 曝光时还没有进入视口，返回事件序号；调用方持有 mu
func (log *pageElements) expose(at time.Time, tracked bool, element veElement, children ...veElement) int {
	seq := log.record(at, func(seq int) []any {
		var list []any
		for index, item := range append([]veElement{element}, children...) {
			fields := []any{item.ve}
			if index == 0 && len(children) > 0 {
				numbers := make([]any, len(children))
				for child := range children {
					numbers[child] = child + 1
				}
				fields = append(fields, nil, nil, numbers)
			}
			if index == 0 && tracked || index > 0 && item.tracked {
				fields = append(append(fields, make([]any, 5-len(fields))...), 1)
			}
			list = append(list, append(fields, veData{shown: at.UnixMilli(), detail: item.detail}))
		}
		return []any{log.ref(seq), list, nil, nil, nil, nil, nil, nil, []any{log.ref(seq)}}
	})
	log.exposed[element.ve] = seq
	log.settleScan(at)
	if !log.scanQueued && !at.Before(log.scanned.Add(veThrottle)) {
		log.scanned = at
	}
	return seq
}

// veThrottle 是官网 VE 记录器扫描曝光元素的节流间隔：页面内容变化（对话区滚动、载入）后立即扫描，此后这段时间内的变化合并到窗口结束时再扫描一次
const veThrottle = 500 * time.Millisecond

// scan 返回 at 时刻页面内容变化后 VE 记录器扫描的时刻：节流窗口外即为 at，窗口内为窗口结束时；调用方持有 mu
func (log *pageElements) scan(at time.Time) time.Time {
	log.settleScan(at)
	if end := log.scanned.Add(veThrottle); at.Before(end) {
		log.scanQueued = true
		return end
	}
	log.scanned = at
	return at
}

// settleScan 把 at 之前已到窗口结束时刻的扫描记为上一次扫描；调用方持有 mu
func (log *pageElements) settleScan(at time.Time) {
	if end := log.scanned.Add(veThrottle); log.scanQueued && !at.Before(end) {
		log.scanned, log.scanQueued = end, false
	}
}

// scanFrame 返回扫描时刻 scan 之后在其后的动画帧中完成扫描、曝光新元素的时刻（15–44 ms 后），同一次扫描的元素时刻相同
func scanFrame(scan time.Time) time.Time {
	return scan.Add(time.Duration(15+scan.UnixMilli()%30) * time.Millisecond)
}

// visible 记录序号为 target 的曝光中 items（元素在这次曝光中的下标与 VE）进入视口；调用方持有 mu
func (log *pageElements) visible(target int, at time.Time, items ...[2]int) int {
	return log.record(at, func(seq int) []any {
		state := make([]any, len(items))
		for index, item := range items {
			state[index] = []any{[]any{nil, []any{item[0], item[1]}, log.ref(target)}, 1, nil, at.UnixMilli() * 1000}
		}
		return []any{log.ref(seq), nil, log.ref(target), nil, nil, nil, []any{state}, nil, []any{log.ref(target)}}
	})
}

// clicked 记录对 target 处元素的点击；调用方持有 mu
func (log *pageElements) clicked(target int, ve int, detail any, at time.Time) int {
	return log.record(at, func(seq int) []any {
		element := []any{ve}
		if detail != nil {
			element = append(element, detail)
		}
		action := append([]any{ve, 0, 3}, make([]any, 10)...)
		action = append(action, []any{element}, []any{veData{at: at.UnixMilli()}})
		return []any{log.ref(seq), nil, log.ref(target), action, nil, nil, nil, nil, []any{log.ref(target)}}
	})
}

// laterAction 是以 later 安排在 at 时刻执行的后续事件
type laterAction struct {
	at     time.Time
	action func()
}

// later 安排在 at 时刻持有 mu 执行 action，at 之后时刻的事件记录前先执行它，日志关闭后不再执行；调用方持有 mu
func (log *pageElements) later(at time.Time, action func()) {
	log.queued = append(log.queued, laterAction{at, action})
	time.AfterFunc(time.Until(at), func() {
		log.mu.Lock()
		defer log.mu.Unlock()
		if !log.closed {
			log.runPending(at)
		}
	})
}

// runPending 按时刻先后执行 at 及之前以 later 安排的后续事件；调用方持有 mu
func (log *pageElements) runPending(at time.Time) {
	for {
		index := -1
		for current, item := range log.queued {
			if !item.at.After(at) && (index < 0 || item.at.Before(log.queued[index].at)) {
				index = current
			}
		}
		if index < 0 {
			return
		}
		item := log.queued[index]
		log.queued = slices.Delete(log.queued, index, index+1)
		item.action()
	}
}

// after 在 at 时刻持有 mu 执行 action，日志关闭后不再执行
func (log *pageElements) after(at time.Time, action func()) {
	time.AfterFunc(time.Until(at), func() {
		log.mu.Lock()
		defer log.mu.Unlock()
		if !log.closed {
			action()
		}
	})
}

// modelDetail 返回带模型名的元素参数
func modelDetail(model string) []any {
	return []any{nil, []any{model}}
}

// load 按官网页面应用启动的顺序安排页面载入事件与页面框架元素的曝光：interactive 为导航计时的 domInteractive 时刻
func (log *pageElements) load(interactive time.Time) {
	loaded := interactive.Add(time.Duration(60+rand.IntN(140)) * time.Millisecond)
	log.mu.Lock()
	log.shellAt = loaded.Add(time.Duration(60+rand.IntN(220)) * time.Millisecond)
	log.mu.Unlock()
	log.after(loaded, func() {
		log.origin = loaded.UnixMicro()
		scheme := 1
		if log.dark {
			scheme = 2
		}
		log.pageEvent(veLoaded, loaded, []any{nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{log.theme, scheme}})
		log.after(log.shellAt, log.showShell)
	})
}

// showShell 曝光页面框架元素，主体元素的渲染时刻已定时随后安排主体元素；调用方持有 mu
func (log *pageElements) showShell() {
	if log.shellDone {
		return
	}
	for _, element := range pageShellElements {
		seq := log.shown(element.ve, log.shellAt, nil, element.tracked)
		if element.tracked {
			log.tracked = append(log.tracked, [2]int{seq, element.ve})
		}
	}
	log.shellDone = true
	log.rendered(pageRenderShell, nil)
	seen := log.shellAt.Add(time.Duration(405+rand.IntN(10)) * time.Millisecond)
	log.later(seen, func() { log.showTracked(seen) })
	if !log.mainAt.IsZero() && !log.mainShown {
		log.after(log.mainAt, log.showMain)
	}
}

// moduleLoaded 在前端模块 name 于 at 载入后曝光它在侧栏渲染的元素
// 新元素取代框架中同编号的跟踪元素，还没有进入视口的那个不再记录
func (log *pageElements) moduleLoaded(name string, at time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed || len(pageModuleElements[name]) == 0 {
		return
	}
	if at.Before(log.shellAt) {
		at = log.shellAt
	}
	render := at.Add(time.Duration(150+rand.IntN(80)) * time.Millisecond)
	log.later(render, func() {
		shown := scanFrame(log.scan(render))
		log.modules[name] = shown
		log.later(shown, func() { log.showModules(shown) })
	})
}

// showModules 在扫描完成时刻 shown 按页面顺序曝光这次扫描渲染的各模块元素；调用方持有 mu
func (log *pageElements) showModules(shown time.Time) {
	// 同一次扫描的其余模块先就位，再按页面顺序一并曝光
	log.runPending(shown)
	for _, name := range pageModuleOrder {
		if due, ok := log.modules[name]; !ok || !due.Equal(shown) {
			continue
		}
		delete(log.modules, name)
		for _, ve := range pageModuleElements[name] {
			log.tracked = slices.DeleteFunc(log.tracked, func(item [2]int) bool { return item[1] == ve })
			log.shown(ve, shown, nil, false)
		}
	}
}

// showTracked 记录页面框架跟踪元素在 at 进入视口，每页仅执行一次；调用方持有 mu
// 框架曝光约 405–414 ms 后触发，主体先渲染时在其后 4–6 ms 提前触发
func (log *pageElements) showTracked(at time.Time) {
	if log.trackedSeen {
		return
	}
	log.trackedSeen = true
	for _, item := range log.tracked {
		log.visible(item[0], at, [2]int{0, item[1]})
	}
}

// setInitialModel 在页面载入取得 ListModels 并按官网顺序确定实际页面模型后更新模型名，必须在 catalog 之前调用
func (log *pageElements) setInitialModel(model string) {
	if model == "" {
		return
	}
	log.mu.Lock()
	log.model = model
	if len(log.allSeries) > 0 {
		log.series = modelSeries(log.allSeries, log.model)
	}
	log.mu.Unlock()
}

// catalog 在权益与模型目录返回（at）后定下新对话页主体渲染时刻（at 后 30–104 ms，不早于 shellAt）
// tier 为官网权益串（免费账户为空），benefit 为主体曝光后的权益页面事件（见 benefitEvent），models 为页面 ListModels 解析结果，思考档位取当前页面模型默认值
func (log *pageElements) catalog(at time.Time, tier string, benefit int, models []catalogModel) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.benefit = benefit
	if index := slices.IndexFunc(models, func(model catalogModel) bool { return model.name == log.model }); index >= 0 {
		log.level = models[index].level
	}
	log.models = models
	log.mainTier = tier
	log.mainAt = at.Add(time.Duration(30+rand.IntN(75)) * time.Millisecond)
	if log.mainAt.Before(log.shellAt) {
		log.mainAt = log.shellAt
	}
	if log.shellDone && !log.mainShown {
		log.after(log.mainAt, log.showMain)
	}
}

// showMain 曝光新对话页主体元素并触发画廊请求；调用方持有 mu
// 推广位有一半机会先于首个元素曝光，否则与随后的入门卡片同时曝光；页面模型需付费时曝光付费提示，无入门系列时曝光分类卡片
// 入门卡片已载入时有一半机会随首个元素同时曝光，随后安排跟踪元素可见与其余入门卡片
func (log *pageElements) showMain() {
	if log.mainShown {
		return
	}
	log.mainShown = true
	main := log.mainAt
	if rand.IntN(2) == 0 {
		log.showPromo(main)
	}
	for _, ve := range log.headerElements() {
		log.shown(ve, main, nil, false)
	}
	benefit := main.Add(time.Duration(35+rand.IntN(15)) * time.Millisecond)
	log.after(benefit, func() {
		log.tier = log.mainTier
		if log.benefit != 0 {
			log.pageEvent(log.benefit, benefit, nil)
		}
	})
	log.rendered(pageRenderMain, nil)
	if log.onMainShown != nil {
		log.onMainShown()
	}
	if log.series != nil && log.series.GalleryTag != "" {
		log.ensureGalleryLocked()
	}
	paid := log.paidNotice()
	switch {
	case paid:
		log.shown(vePaidNotice, main, nil, false)
		log.cards = true
		if log.series != nil && log.series.GalleryTag != "" && len(log.galleryApplets) > 0 {
			log.showGalleryCards(main)
		}
	case log.series != nil && rand.IntN(2) == 0:
		log.showCards(main)
	case len(log.allSeries) > 0 && log.series == nil:
		log.showCategories(main)
		log.cards = true
	}
	log.showMainElements(main)
	visible := main.Add(time.Duration(4+rand.IntN(3)) * time.Millisecond)
	log.after(visible, func() {
		log.showTracked(visible)
		if log.cards && log.promoShown {
			return
		}
		cards := main.Add(time.Duration(260+rand.IntN(750)) * time.Millisecond)
		log.after(cards, func() {
			log.showPromo(cards)
			if log.cards {
				return
			}
			log.cardsAt = cards
			if log.paidNotice() {
				log.shown(vePaidNotice, cards, nil, false)
				log.cards = true
				return
			}
			if log.series != nil {
				log.showCards(cards)
			} else if len(log.allSeries) > 0 {
				log.showCategories(cards)
				log.cards = true
			}
		})
	})
}

// promoCard 是官网页面数据中的一条模型推广
type promoCard struct {
	ID      string `json:"id"`
	ModelID string `json:"modelId"`
	// Surfaces 是推广出现的页面，1 为对话页
	Surfaces []int `json:"surfaces"`
	// DismissBehavior 为 2 时升级卡片也能关闭
	DismissBehavior int `json:"dismissBehavior"`
}

// promoCardsPattern 匹配页面数据中的 ptWgs
var promoCardsPattern = regexp.MustCompile(`"ptWgs":("(?:[^"\\]|\\.)*")`)

// parsePromoCards 读取官网页面数据中的模型推广，没有时为空
func parsePromoCards(body []byte) []promoCard {
	match := promoCardsPattern.FindSubmatch(body)
	var text string
	var config struct {
		PromoCards []promoCard `json:"promoCards"`
	}
	if match == nil || json.Unmarshal(match[1], &text) != nil || json.Unmarshal([]byte(text), &config) != nil {
		return nil
	}
	return config.PromoCards
}

// showPromo 在 at 曝光侧栏推广位，每页一次；调用方持有 mu
// 取第一条模型在账户目录中的推广：账户能用该模型时为试用卡片（页面模型已是它时不显示），不能用时为升级卡片；免费账户没有可用推广时为通用升级卡片
func (log *pageElements) showPromo(at time.Time) {
	if log.promoShown {
		return
	}
	log.promoShown = true
	for _, promo := range log.promos {
		name := fullModelName(promo.ModelID)
		index := slices.IndexFunc(log.models, func(model catalogModel) bool { return model.name == name })
		if index < 0 || !slices.Contains(promo.Surfaces, 1) {
			continue
		}
		switch blocked := log.models[index].paid && log.mainTier == ""; {
		case blocked:
			detail := []any{nil, nil, nil, promo.ID + "-upgrade"}
			log.shown(veUpgrade, at, detail, false)
			if promo.DismissBehavior == 2 {
				log.shown(vePromoDismiss, at, detail, false)
			}
		case name != log.model:
			detail := []any{nil, nil, nil, promo.ID + "-try"}
			log.shown(vePromo, at, detail, false)
			log.shown(vePromoDismiss, at, detail, false)
		}
		return
	}
	if len(log.promos) > 0 && log.mainTier == "" {
		log.shown(veDefaultUpgrade, at, []any{nil, nil, nil, "upgrade"}, false)
	}
}

// showMainElements 在 at 曝光新对话页输入区与运行设置面板的元素，运行设置面板中在视口之外的元素跟踪可见性；调用方持有 mu
func (log *pageElements) showMainElements(at time.Time) {
	model := log.pageCatalogModel()
	for _, ve := range pageMainElements {
		var detail any
		switch ve {
		case veMaps:
			if !model.maps {
				continue
			}
		case veBrowse:
			if !model.browse {
				continue
			}
		case veRun:
			detail = modelDetail(log.model)
		case veSystem:
			detail = systemDetail
		case veLevel:
			if log.level == 0 {
				continue
			}
			detail = levelDetail(log.level)
		}
		log.shown(ve, at, detail, !log.settingsInView(ve))
	}
}

// newChat 记录在 opened 点 New chat、在 confirmed 点 Discard and continue，页面在 at 切换到新对话页，之后的回答重新按首次回答计数
// 同一时刻曝光主体元素（无入门系列或需付费时曝光零态），有可用入门系列时在 400–449 ms 后曝光入门卡片
func (log *pageElements) newChat(opened, confirmed, at time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed {
		return
	}
	log.runPending(opened)
	log.clicked(log.exposed[veNewChat], veNewChat, nil, opened)
	dialog := opened.Add(dialogRender())
	log.later(dialog, func() {
		log.shown(veGoBack, dialog, nil, false)
		log.shown(veDiscard, dialog, nil, false)
	})
	log.later(confirmed, func() { log.clicked(log.exposed[veDiscard], veDiscard, nil, confirmed) })
	log.later(at, func() { log.showNewChat(at) })
}

// showNewChat 在 at 曝光新对话页，见 newChat；调用方持有 mu
func (log *pageElements) showNewChat(at time.Time) {
	log.answers, log.thoughts, log.navigated = 0, nil, false
	log.cards = false
	log.galleryCardsShown = false
	for _, ve := range log.headerElements() {
		log.shown(ve, at, nil, false)
	}
	if log.series == nil || log.paidNotice() {
		log.showZeroState(at)
	}
	log.showMainElements(at)
	if log.series != nil && !log.paidNotice() {
		cards := at.Add(260 * time.Millisecond)
		log.later(cards, func() { log.showCards(cards) })
	}
}

// vePaidNotice 是免费账户的页面模型需要付费时新对话页在入门卡片处显示的付费提示
