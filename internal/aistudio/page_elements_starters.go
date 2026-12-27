package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// pageElementsSource 是官网页面界面元素日志的 log source
	pageElementsSource = 2712
	// pageElementsDelay 是官网界面元素日志从一批的第一条事件到发出这批的延迟
	pageElementsDelay = 10 * time.Second
	// pageElementsBurst 是虚拟时钟上一串界面操作在真实时间中执行完所需的上限，发出时刻已过的一批等它结束再发出
	pageElementsBurst = 200 * time.Millisecond
	// pageElementsBeaconSize 与 pageElementsBeacons 是页面隐藏时每个 sendBeacon 的事件数与 sendBeacon 个数上限
	pageElementsBeaconSize, pageElementsBeacons = 32, 10
	// pageElementsPath 是界面元素日志上下文中官网新对话页的路由
	pageElementsPath = "/" + pageRoute
	// pageElementsHost 是界面元素日志上下文中的页面主机名
	pageElementsHost = "aistudio.google.com"
	// starterModule 是官网新对话页按需加载、内含各模型入门卡片的前端模块
	starterModule = "AgQvWc"
	// starterDependency 是官网新对话页在 starterModule 之前加载的前端模块
	starterDependency = "XVDWwe"
)

// 官网新对话页界面元素的 VE 编号
const (
	veLoaded   = 319850
	veRun      = 225921
	veCard     = 261405
	veAnswered = 312781
	veRerun    = 228331
	// veUpgrade 是侧栏推广位的升级卡片，vePromo 是其中可直接使用的模型的试用卡片，vePromoDismiss 是卡片的关闭按钮
	veUpgrade      = 365044
	vePromo        = 394564
	vePromoDismiss = 394563
	// veDefaultUpgrade 是没有可用的模型推广时免费账户的通用升级卡片
	veDefaultUpgrade = 317593
	// veNewChat 是顶栏的 New chat 按钮，veDiscard 与 veGoBack 是点它之后确认框的 Discard and continue 与 Go back 按钮
	veNewChat = 394533
	veDiscard = 394517
	veGoBack  = 394518
	// veCopy 是对话中一段内容的复制按钮，veTurnStatus 是生成期间显示已用秒数的轮次状态
	veCopy       = 282205
	veTurnStatus = 243616
	// veDeclarationsSave 是函数声明编辑框的保存按钮
	veDeclarationsSave = 397444
	// veSelector 是运行设置中的模型选择卡片
	veSelector = 274382
	// veSystem 是运行设置中的系统指令卡片
	veSystem = 274527
	// veLevel 是运行设置中的思考档位下拉框
	veLevel = 334163
	// veInsert 是输入框旁插入图片、视频、音频与文件的按钮
	veInsert = 225926
	// veImageBlock、veImageOverlay 与 veImageAction 为用户轮次中图片附件块的图片、遮罩与操作按钮
	veImageBlock   = 253131
	veImageAction  = 253132
	veImageOverlay = 253133
)

// systemDetail 是系统指令卡片在对话页的元素参数
var systemDetail = []any{nil, nil, nil, nil, nil, nil, nil, "CHAT"}

// levelDetail 返回思考档位下拉框取值为目录编号 level 时的元素参数
func levelDetail(level int64) []any {
	return append(make([]any, 17), []any{strconv.FormatInt(level, 10)})
}

// shellElement 是页面框架中的一个元素，tracked 表示跟踪可见性
type shellElement struct {
	ve      int
	tracked bool
}

// pageShellElements 是页面框架渲染时按页面顺序曝光的元素
var pageShellElements = []shellElement{
	{ve: 394562}, {ve: 394569}, {281710, true}, {394547, true}, {281711, true}, {394548, true}, {268858, true}, {281712, true}, {281713, true},
	{ve: 305470}, {ve: 227591}, {ve: 394565}, {ve: 227417}, {ve: 317577},
}

// pageModuleElements 是前端模块载入后在侧栏渲染的元素：WvFmde 为五个模态的入口，tU9ySb 为年度回顾入口
var pageModuleElements = map[string][]int{
	"WvFmde": {281710, 396524, 396528, 396522, 396523},
	"tU9ySb": {391302},
}

// pageModuleOrder 是侧栏模块元素的页面顺序，同一次扫描渲染的模块按它曝光
var pageModuleOrder = []string{"WvFmde", "tU9ySb"}

// pageMainElements 是权益与模型目录返回后新对话页在第一个元素与入门卡片之后曝光的元素
var pageMainElements = []int{veInsert, 296303, 282217, veRun, veSelector, veSystem, veLevel, 228153, 228152, 228154, 233242, 233241, 242417, veMaps, veBrowse, veAdvanced}

// pageMainHeader 是权益与模型目录返回后新对话页最先曝光的顶栏元素（比较按钮、New chat 与更多菜单），入门卡片与它们同时渲染时紧跟其后
var pageMainHeader = []int{233240, veNewChat, 394536}

const (
	// headerSides 是视口宽度中导航栏、运行设置面板与对话区两侧留白的宽度，headerStacked 是临时对话页顶栏把比较按钮收进更多菜单、标题与 token 数分两行显示的最大宽度（CSS 像素）
	headerSides   = 560
	headerStacked = 880
	// headerStackedRow 是顶栏两行显示时多出的高度
	headerStackedRow = 10
)

// headerElements 返回新对话页顶栏曝光的元素，顶栏不宽于 headerStacked 时没有比较按钮；调用方持有 mu
func (log *pageElements) headerElements() []int {
	if log.width-headerSides > headerStacked {
		return pageMainHeader
	}
	return pageMainHeader[1:]
}

// declarationsElements 是函数声明编辑框打开时曝光的元素
var declarationsElements = []int{397441, 397442, 397450, 397443, veDeclarationsSave}

// veTurnLate 是模型轮次下方按钮组的第三个元素
const veTurnLate = 269715

// pageRunElements 是回答结束后输入区重新曝光的元素
var pageRunElements = []int{234541, 234542}

// pageFunctionCallElements 是回答为函数调用时在回答结束时曝光的模型轮次按钮，veTurnLate 与 Run 按钮随后，输入区不重新曝光
var pageFunctionCallElements = []int{228330, veRerun}

// pageFunctionCallBlock 是函数调用块渲染时曝光的函数响应输入区
var pageFunctionCallBlock = []int{273046, 273045}

// pageFunctionResultElements 是在函数调用块中提交函数结果后的回答结束时曝光的两个模型轮次的按钮，正文段、输入区与 Run 按钮随后，veTurnLate 在下一次扫描中单独曝光
var pageFunctionResultElements = []int{228330, veRerun, veTurnLate, veRerun, veRerun}

// veData 是界面元素事件的附加数据，按 JS 对象整数键的升序编码：126 为事件毫秒时刻，340 为页面事件参数，618 为曝光毫秒时刻，1174 为元素参数
type veData struct {
	at     int64
	page   any
	shown  int64
	detail any
}

// MarshalJSON 按官网页面的键序编码附加数据
func (data veData) MarshalJSON() ([]byte, error) {
	wire := struct {
		At     [][1]int64 `json:"126,omitempty"`
		Page   any        `json:"340,omitempty"`
		Shown  [][1]int64 `json:"618,omitempty"`
		Detail any        `json:"1174,omitempty"`
	}{Page: data.page, Detail: data.detail}
	if data.at != 0 {
		wire.At = [][1]int64{{data.at}}
	}
	if data.shown != 0 {
		wire.Shown = [][1]int64{{data.shown}}
	}
	encoded, err := scriptJSON(wire)
	return []byte(encoded), err
}

// starterSeries 是 starterModule 中一个模型系列的入门卡片，Models 为匹配页面模型的名单
// GalleryTag 非空时示例应用由 GetAppletGalleryConfig 按标签匹配，Carousel 表示轮播展示
type starterSeries struct {
	ID         string        `json:"id"`
	Models     []string      `json:"models"`
	Cards      []starterCard `json:"cards"`
	GalleryTag string        `json:"gallery_tag,omitempty"`
	Carousel   bool          `json:"carousel,omitempty"`
}

// galleryApplet 是 GetAppletGalleryConfig 响应中的一个画廊示例应用
type galleryApplet struct {
	ID      string
	Title   string
	Tags    []string
	Preview string
}

// starterCard 是一张入门卡片，applet 为示例应用 ID、preview 为示例应用的预览图，提示词卡片为空
type starterCard struct {
	Title   string `json:"title"`
	Applet  string `json:"applet,omitempty"`
	Preview string `json:"preview,omitempty"`
}

var (
	// starterSeriesPattern 匹配 starterModule 中一个系列对象的开头
	starterSeriesPattern = regexp.MustCompile(`\{id:"([^"\\]+)",type:"[a-z]+"`)
	// starterListPattern 匹配系列以 includes 判断模型名单的变量，属性名随官网构建变化
	starterListPattern = regexp.MustCompile(`[\w$]+:a=>(?:[^,]*?)([\w$]+)\.includes\(a\.getName\(\)\)`)
	// starterArrayPattern 匹配系列中卡片数组的开头，第一个是提示词卡片数组，属性名随官网构建变化
	starterArrayPattern = regexp.MustCompile(`[,{\s]([\w$]+):\[\s*\{\s*title:`)
	// starterTitlePattern 匹配卡片对象的标题
	starterTitlePattern = regexp.MustCompile(`(?:^\{|,)\s*title:("(?:[^"\\]|\\.)*")`)
	// starterAppletPattern 匹配卡片对象的示例应用 ID
	starterAppletPattern = regexp.MustCompile(`,\s*appletId:("(?:[^"\\]|\\.)*")`)
	// starterPreviewPattern 匹配卡片对象的预览图地址
	starterPreviewPattern = regexp.MustCompile(`,\s*preview:("(?:[^"\\]|\\.)*")`)
	// starterGalleryDirectPattern 匹配 examples 直接调用 _.gSa(<标签或变量>, ...) 的形式
	starterGalleryDirectPattern = regexp.MustCompile(`^examples:[\w$.]+\((?:"([^"\\]+)"|([\w$]+))`)
	// starterGallerySpreadPattern 匹配 examples 数组内展开 ..._.gSa(<标签或变量>) 的形式
	starterGallerySpreadPattern = regexp.MustCompile(`\.\.\.[\w$.]+\((?:"([^"\\]+)"|([\w$]+))`)
)

// resolveStarterTagVar 解析 starterModule 中桌面端画廊标签变量的值（如 mQc=_.np()?"...-mobile":"..."）
func resolveStarterTagVar(text, name string) string {
	pattern := regexp.MustCompile(`[,;\s]` + regexp.QuoteMeta(name) + `=(?:[^;,\n]*\?[^;,\n]*:)?("(?:[^"\\]|\\.)*")`)
	match := pattern.FindStringSubmatch(text)
	if match == nil {
		return ""
	}
	tag, err := strconv.Unquote(match[1])
	if err != nil {
		return ""
	}
	return strings.Clone(tag)
}

// parseGalleryApplets 从 GetAppletGalleryConfig 响应提取全部画廊示例应用并按首次出现顺序去重
// 0-based 元组字段：[0] ID、[1] 标题、[6] 标签字符串数组、[5] 或 [8] 预览图地址
func parseGalleryApplets(body []byte) []galleryApplet {
	var root any
	if json.Unmarshal(body, &root) != nil {
		return nil
	}
	var applets []galleryApplet
	seen := map[string]struct{}{}
	var walk func(node any)
	walk = func(node any) {
		list, ok := node.([]any)
		if !ok {
			return
		}
		if len(list) >= 9 {
			id, okID := list[0].(string)
			title, okTitle := list[1].(string)
			rawTags, okTags := list[6].([]any)
			if okID && okTitle && okTags && id != "" && title != "" {
				tags := make([]string, 0, len(rawTags))
				allStrings := len(rawTags) > 0
				for _, item := range rawTags {
					tag, ok := item.(string)
					if !ok {
						allStrings = false
						break
					}
					tags = append(tags, tag)
				}
				if allStrings {
					if _, dup := seen[id]; !dup {
						seen[id] = struct{}{}
						preview, _ := list[5].(string)
						if preview == "" {
							preview, _ = list[8].(string)
						}
						applets = append(applets, galleryApplet{ID: id, Title: title, Tags: tags, Preview: preview})
					}
					return
				}
			}
		}
		for _, child := range list {
			walk(child)
		}
	}
	walk(root)
	return applets
}

// galleryCardsForSeries 按官网 tyi 与轮播首屏逻辑为 series 匹配画廊示例卡片，跳过与内联示例重复的 appletId
func galleryCardsForSeries(series *starterSeries, applets []galleryApplet) []starterCard {
	if series == nil || series.GalleryTag == "" || len(applets) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	inlineExamples := 0
	for _, card := range series.Cards {
		if card.Applet != "" {
			seen[card.Applet] = struct{}{}
			inlineExamples++
		}
	}
	limit := len(applets)
	if series.Carousel {
		limit = max(3-inlineExamples, 0)
	}
	if limit == 0 {
		return nil
	}
	cards := make([]starterCard, 0, min(limit, 4))
	for _, item := range applets {
		if _, dup := seen[item.ID]; dup || !slices.Contains(item.Tags, series.GalleryTag) {
			continue
		}
		seen[item.ID] = struct{}{}
		cards = append(cards, starterCard{Title: item.Title, Applet: item.ID, Preview: item.Preview})
		if len(cards) >= limit {
			break
		}
	}
	return cards
}

// galleryCarouselNextCard 返回轮播系列在首屏 3 张之后的第 4 张画廊示例卡片（官网轮播约 6 秒自动前进一步时加载）
func galleryCarouselNextCard(series *starterSeries, applets []galleryApplet) (starterCard, bool) {
	if series == nil || !series.Carousel || series.GalleryTag == "" || len(applets) == 0 {
		return starterCard{}, false
	}
	seen := map[string]struct{}{}
	inlineExamples := 0
	for _, card := range series.Cards {
		if card.Applet != "" {
			seen[card.Applet] = struct{}{}
			inlineExamples++
		}
	}
	initial := max(3-inlineExamples, 0)
	matched := 0
	for _, item := range applets {
		if _, dup := seen[item.ID]; dup || !slices.Contains(item.Tags, series.GalleryTag) {
			continue
		}
		seen[item.ID] = struct{}{}
		if matched == initial {
			return starterCard{Title: item.Title, Applet: item.ID, Preview: item.Preview}, true
		}
		matched++
	}
	return starterCard{}, false
}

// parseStarterSeries 从 starterModule 提取以 includes 判断模型名单的各系列与入门卡片
// 先列提示词卡片再列 examples 示例卡片；跳过引用模块外示例（无标题）的系列
// 返回的字符串均已克隆，不引用 script 底层内存
func parseStarterSeries(script []byte) ([]starterSeries, error) {
	text := string(script)
	starts := starterSeriesPattern.FindAllStringSubmatchIndex(text, -1)
	var result []starterSeries
	for index, start := range starts {
		end := len(text)
		if index+1 < len(starts) {
			end = starts[index+1][0]
		}
		block := text[start[0]:end]
		series := starterSeries{ID: strings.Clone(text[start[2]:start[3]])}
		match := starterListPattern.FindStringSubmatch(block)
		if match == nil {
			continue
		}
		definition := regexp.MustCompile(`[,;\s]` + regexp.QuoteMeta(match[1]) + `=(\[[^\]]*\])`).FindStringSubmatch(text)
		if definition == nil || json.Unmarshal([]byte(definition[1]), &series.Models) != nil {
			return nil, fmt.Errorf("入门卡片模块缺少系列 %s 的模型名单 %s", series.ID, match[1])
		}
		var arrays []int
		if prompts := starterArrayPattern.FindStringSubmatchIndex(block); prompts != nil && block[prompts[2]:prompts[3]] != "examples" {
			arrays = append(arrays, prompts[3]+1)
		}
		if position := strings.Index(block, "examples:["); position >= 0 {
			open := position + len("examples:")
			arrays = append(arrays, open)
			exSlice := block[open:jsSpan(block, open)]
			if gm := starterGallerySpreadPattern.FindStringSubmatch(exSlice); gm != nil {
				if gm[1] != "" {
					series.GalleryTag = strings.Clone(gm[1])
				} else if gm[2] != "" {
					series.GalleryTag = resolveStarterTagVar(text, gm[2])
				}
			}
		} else if position := strings.Index(block, "examples:"); position >= 0 {
			if gm := starterGalleryDirectPattern.FindStringSubmatch(block[position:]); gm != nil {
				if gm[1] != "" {
					series.GalleryTag = strings.Clone(gm[1])
				} else if gm[2] != "" {
					series.GalleryTag = resolveStarterTagVar(text, gm[2])
				}
			}
		}
		series.Carousel = strings.Contains(block, `:"carousel"`)
		complete := true
		for _, open := range arrays {
			array := block[open:jsSpan(block, open)]
			for _, item := range jsObjects(array) {
				title := starterTitlePattern.FindStringSubmatch(item)
				if title == nil {
					complete = false
					break
				}
				card := starterCard{}
				var err error
				if card.Title, err = strconv.Unquote(title[1]); err != nil {
					return nil, fmt.Errorf("入门卡片模块系列 %s 的卡片标题: %w", series.ID, err)
				}
				if applet := starterAppletPattern.FindStringSubmatch(item); applet != nil {
					if card.Applet, err = strconv.Unquote(applet[1]); err != nil {
						return nil, fmt.Errorf("入门卡片模块系列 %s 的示例应用: %w", series.ID, err)
					}
				}
				if preview := starterPreviewPattern.FindStringSubmatch(item); preview != nil {
					if card.Preview, err = strconv.Unquote(preview[1]); err != nil {
						return nil, fmt.Errorf("入门卡片模块系列 %s 的预览图: %w", series.ID, err)
					}
				}
				series.Cards = append(series.Cards, starterCard{Title: strings.Clone(card.Title), Applet: strings.Clone(card.Applet), Preview: strings.Clone(card.Preview)})
			}
		}
		if complete && len(series.Cards) > 0 {
			result = append(result, series)
		}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("入门卡片模块缺少模型系列")
	}
	return result, nil
}

// jsSpan 返回 text 中 start 处的括号与之配对的右括号之后的位置，跳过字符串字面量，括号不配对时返回 len(text)
func jsSpan(text string, start int) int {
	depth := 0
	for index := start; index < len(text); index++ {
		switch character := text[index]; character {
		case '"', '\'', '`':
			for index++; index < len(text) && text[index] != character; index++ {
				if text[index] == '\\' {
					index++
				}
			}
		case '[', '{', '(':
			depth++
		case ']', '}', ')':
			depth--
			if depth == 0 {
				return index + 1
			}
		}
	}
	return len(text)
}

// jsObjects 返回 JS 数组字面量中各个顶层对象字面量的文本
func jsObjects(array string) []string {
	var objects []string
	for index := 1; index < len(array); index++ {
		if array[index] == '{' {
			end := jsSpan(array, index)
			objects = append(objects, array[index:end])
			index = end - 1
		}
	}
	return objects
}

// deferredModule 是官网新对话页渲染后按需加载的一个前端模块
type deferredModule struct {
	name string
	// flag 非空时只在该页面开关开启时加载
	flag string
	// wait 是距上一个模块请求的间隔
	wait time.Duration
}

// deferredModules 是官网新对话页在 starterModule 载入后依次加载的前端模块：侧栏记录浮层、画廊浮层、页面主体与冬季特效
var deferredModules = []deferredModule{
	{name: "WvFmde", flag: "45929849", wait: 390 * time.Millisecond},
	{name: "tU9ySb", wait: 110 * time.Millisecond},
	{name: "QrZRi"},
	{name: "ZgM5id", flag: "45931160", wait: 2450 * time.Millisecond},
}

// moduleReferencePattern 匹配前端模块中按需加载另一个模块的调用
var moduleReferencePattern = regexp.MustCompile(`\(0,_\.Wo\)\("(\w+)"\)`)

// moduleReferences 返回前端模块按需加载的模块名，按字节序排列，没有时为空切片
func moduleReferences(body []byte) []string {
	names := []string{}
	for _, match := range moduleReferencePattern.FindAllSubmatch(body, -1) {
		names = append(names, string(match[1]))
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// pageModules 是一次页面载入中官网模块载入器的状态，只由载入模块的协程使用
type pageModules struct {
	// prefix 与 suffix 是模块地址中 exm 列表之前与之后、模块名之前的部分
	prefix, suffix string
	// loaded 是已请求的模块
	loaded []string
}

// newPageModules 由文档预载的模块地址与文档 wLLAl 列出的启动模块建立载入器状态
func newPageModules(document pageDocument, startup []string) (*pageModules, error) {
	for _, resource := range document.resources {
		if resource.kind != pagePreloadScript {
			continue
		}
		prefix, rest, found := strings.Cut(resource.url, "/exm=")
		loaded, rest, more := strings.Cut(rest, "/")
		path, _, last := strings.Cut(rest, "/m=")
		if found && more && last {
			return &pageModules{prefix: prefix + "/exm=", suffix: "/" + path + "/m=", loaded: append(strings.Split(loaded, ","), startup...)}, nil
		}
	}
	return nil, errors.New("AI Studio 页面缺少带 exm 的预载模块")
}

// next 返回载入模块 name 的地址并把它计入已请求的模块，exm 按字节序列出此前请求的模块
func (modules *pageModules) next(name string) string {
	slices.Sort(modules.loaded)
	address := modules.prefix + strings.Join(modules.loaded, ",") + modules.suffix + name
	modules.loaded = append(modules.loaded, name)
	return address
}

// loadDeferred 依次请求页面开关开启且 references 中仍有引用的 deferredModules
func (runtime *goWAARuntime) loadDeferred(ctx context.Context, modules *pageModules, references []string) {
	var missing []string
	for _, deferred := range deferredModules {
		if deferred.flag != "" && !runtime.pageFlags.deferred[deferred.flag] {
			continue
		}
		if !slices.Contains(references, deferred.name) {
			missing = append(missing, deferred.name)
			continue
		}
		pauseContext(ctx, deferred.wait)
		if ctx.Err() != nil {
			return
		}
		target := modules.next(deferred.name)
		runtime.startBackground(ctx, func(bg context.Context) {
			if runtime.fetchCached(bg, target, subresourceHeaders(target, "*/*", "script", "")) == nil {
				runtime.elements.moduleLoaded(deferred.name, time.Now())
			}
		})
	}
	if len(missing) > 0 {
		slog.Warn("官网页面脚本中没有该模块，跳过载入，不影响使用", "modules", strings.Join(missing, ","))
	}
}

// loadStarters 像官网新对话页一样以脚本请求并发载入 starterDependency 与 starterModule，读出页面模型的入门卡片，返回是否都已载入
func (runtime *goWAARuntime) loadStarters(ctx context.Context, dependency, module string) bool {
	errs := make([]error, 2)
	var group sync.WaitGroup
	for index, target := range []string{dependency, module} {
		group.Go(func() {
			errs[index] = runtime.fetchCached(ctx, target, subresourceHeaders(target, "*/*", "script", ""))
		})
	}
	group.Wait()
	if err := errors.Join(errs...); err != nil {
		slog.Warn("载入官网入门卡片模块失败", "error", err)
		return false
	}
	runtime.elements.starters(runtime.pageCache.starters(module))
	return true
}

// pageElements 是一次页面载入的官网界面元素日志（2712）
// mu 保护 mu 以下全部可变字段及关联 pageTurn/pageChips
// 锁序：mu -> elementsMu / session.mu / storage.mu / pageCache.mu / bgMu
