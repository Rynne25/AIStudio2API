package camoufoxnative

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
)

const bidiCommandTimeout = 150 * time.Second

type bidiClient struct {
	connection *websocket.Conn
	// writeLock 串行化连接写入，与 mu 不嵌套
	writeLock sync.Mutex
	// actionsMu 仅串行化共享浏览器内并发的“写剪贴板加 Ctrl+V”临界区，防止跨窗口覆盖系统剪贴板，不包前导停顿、普通按键与鼠标点击，不与 mu 嵌套
	actionsMu sync.Mutex
	// mu 保护连接可变状态：nextID、pending、channels、failure、denials、listener、pointerPos、
	// contextRhythms、contextPointerStyles、pageHandles、loads、localStoragePreloads、writeErr 与 tabClosed
	mu       sync.Mutex
	nextID   int
	pending  map[int]bidiPending
	channels map[string]*bidiChannel
	// failure 为读取连接失败的原因，之后的命令立即以它返回
	failure error
	// done 在读取连接失败时关闭
	done chan struct{}
	// accessTokenStatus 为最近一次 GenerateAccessToken 的响应状态
	accessTokenStatus atomic.Int64
	// multiContext 为真表示连接服务多个独立账户容器，拒绝态严格按 contextID 隔离而不波及无 context 参数命令
	multiContext bool
	// headed 为真表示浏览器以可见窗口运行，粘贴时共享宿主机系统剪贴板并改用全进程剪贴板锁
	headed bool
	// denials 按标签页 contextID 保存导航到官网拒绝页时的原因，该标签页之后的命令立即以它返回
	denials map[string]*AccessDenial
	// listener 接收 BiDi 事件，在读取连接的协程中调用
	listener func(map[string]any)
	// rhythm 是默认账户点击与粘贴的事件节奏，未登记按标签页覆盖时使用
	rhythm rhythm.Rhythm
	// pointerStyle 是默认账户持久化的指针移动与落点风格，未登记按标签页覆盖时使用
	pointerStyle PointerStyle
	// contextRhythms 与 contextPointerStyles 按标签页隔离多账户共享浏览器时的账户节奏与指针风格
	contextRhythms       map[string]rhythm.Rhythm
	contextPointerStyles map[string]PointerStyle
	// pointerPos 记录各标签页最近一次可信指针落点，供分段弧线轨迹计算起点
	pointerPos map[string]pointerPoint
	// pageHandles 记录各标签页最近由 pageObjectFunction 创建的页面对象句柄，供剪贴板激活复用
	pageHandles map[string]pageHandle
	// loads 是正在载入官网页面的标签页记下的网络状态，键为标签页的 context
	loads map[string]*pageLoad
	// localStoragePreloads 是各标签页载入前安装的 localStorage preload 脚本 ID，在 endLoad 时移除
	localStoragePreloads map[string]string
	// browser 是提供这条连接的 Camoufox 进程，连接断开时据它判断浏览器是否已退出
	browser *browserProcess
	// writeErr 是第一次写出失败的原因，连接因此关闭时作为连接断开的原因
	writeErr error
	// tabClosed 是有头窗口中各标签页被用户关掉时的处理，键为标签页的 context；服务自己关闭标签页前先移除
	tabClosed map[string]func()
}

// pageLoad 是一个标签页载入官网页面期间由主窗口桥送达的网络状态
type pageLoad struct {
	notify chan struct{}
	// rpcBodies 是解压缩后的目录 RPC 响应正文，键为 RPC 方法名
	rpcBodies map[string][]byte
	// headers 是页面第一个带 x-aistudio-visit-id 的 MakerSuite 请求的请求头，键为小写名称
	headers map[string]string
	// image 表示官方 WAA 程序的 /generate_204 图片请求已结束，网络错误与 204 一样在页面中以 error 事件结束
	image bool
	// bundle 是页面载入的官网前端主程序（boq-makersuite 的 m=_b 模块）地址
	bundle string
	// accessTokenBody、accessTokenStatus 与 accessTokenAt 是冷启动 GenerateAccessToken 的响应正文、状态码与完成时刻
	accessTokenBody   []byte
	accessTokenStatus int
	accessTokenAt     time.Time
}

type bidiPending struct {
	method   string
	response chan bidiResponse
}

// bidiCommandError 是 BiDi 命令返回的错误，windowClosed 表示有头窗口中的标签页已不存在，即用户关掉了窗口
type bidiCommandError struct {
	method       string
	code         string
	message      string
	windowClosed bool
}

func commandErrorContains(err error, text string) bool {
	var command *bidiCommandError
	return errors.As(err, &command) && strings.Contains(command.message, text)
}

func (err *bidiCommandError) Error() string {
	if err.windowClosed {
		return errWindowClosed.Error()
	}
	return fmt.Sprintf("BiDi %s 失败: %s", err.method, err.code+": "+err.message)
}

// newBiDiClient 创建 browser 进程上的 WebDriver BiDi 客户端，读取协程按命令 ID 交付响应并分发事件，多条命令可同时等待响应
func newBiDiClient(connection *websocket.Conn, browser *browserProcess) *bidiClient {
	client := &bidiClient{
		connection:           connection,
		pending:              make(map[int]bidiPending),
		channels:             make(map[string]*bidiChannel),
		done:                 make(chan struct{}),
		denials:              make(map[string]*AccessDenial),
		contextRhythms:       make(map[string]rhythm.Rhythm),
		contextPointerStyles: make(map[string]PointerStyle),
		pointerPos:           make(map[string]pointerPoint),
		pageHandles:          make(map[string]pageHandle),
		loads:                make(map[string]*pageLoad),
		localStoragePreloads: make(map[string]string),
		browser:              browser,
	}
	go client.read()
	return client
}

type bidiResponse struct {
	result map[string]any
	err    error
}

// isCleanupCommand 判断 method 是否属于关闭或资源回收命令，页面触发拒绝跳转后仍须放行以释放预载脚本、标签页与浏览器
func isCleanupCommand(method string, params map[string]any) bool {
	switch method {
	case "script.removePreloadScript",
		"browsingContext.close", "browser.removeUserContext", "browser.close", "session.end":
		return true
	case "browsingContext.navigate":
		rawURL, _ := params["url"].(string)
		return rawURL == "about:blank"
	default:
		return false
	}
}

// commandContextID 提取 BiDi 命令参数指向的单个标签页 contextID，浏览器级或多标签页命令返回空串
func commandContextID(params map[string]any) string {
	if contextID, _ := params["context"].(string); contextID != "" {
		return contextID
	}
	if target, _ := params["target"].(map[string]any); target != nil {
		if contextID, _ := target["context"].(string); contextID != "" {
			return contextID
		}
	}
	if contexts, _ := params["contexts"].([]string); len(contexts) == 1 {
		return contexts[0]
	}
	return ""
}

// denialForLocked 返回 contextID 对应的页面拒绝原因，调用方持有 mu
// 经典单账户模式（!multiContext）下任意标签页命中拒绝页即令整条连接立即失败
func (client *bidiClient) denialForLocked(contextID string) *AccessDenial {
	if len(client.denials) == 0 {
		return nil
	}
	if !client.multiContext {
		if denial := client.denials[contextID]; denial != nil {
			return denial
		}
		if denial := client.denials[""]; denial != nil {
			return denial
		}
		for _, denial := range client.denials {
			if denial != nil {
				return denial
			}
		}
		return nil
	}
	if contextID != "" {
		if denial := client.denials[contextID]; denial != nil {
			return denial
		}
		return client.denials[""]
	}
	return client.denials[""]
}

// command 发送 BiDi 命令并等待响应，ctx 取消或超过 bidiCommandTimeout 时丢弃迟到响应并返回
// 写出失败时关闭连接并等待读取协程汇总真实断连原因，超时或取消时回退返回写出错误
func (client *bidiClient) command(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, bidiCommandTimeout)
	defer cancel()
	response := make(chan bidiResponse, 1)
	contextID := commandContextID(params)
	client.mu.Lock()
	if !isCleanupCommand(method, params) {
		if denial := client.denialForLocked(contextID); denial != nil {
			client.mu.Unlock()
			return nil, denial
		}
	}
	if client.failure != nil {
		failure := client.failure
		client.mu.Unlock()
		return nil, failure
	}
	client.nextID++
	id := client.nextID
	client.pending[id] = bidiPending{method: method, response: response}
	client.mu.Unlock()
	if err := client.write(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		client.mu.Lock()
		if client.writeErr == nil {
			client.writeErr = err
		}
		client.mu.Unlock()
		_ = client.connection.Close()
		select {
		case result := <-response:
			return nil, result.err
		case <-ctx.Done():
			client.forget(id)
			return nil, err
		}
	}
	select {
	case result := <-response:
		return result.result, result.err
	case <-ctx.Done():
		client.forget(id)
		return nil, ctx.Err()
	}
}

func (client *bidiClient) write(message map[string]any) error {
	client.writeLock.Lock()
	defer client.writeLock.Unlock()
	if err := client.connection.SetWriteDeadline(time.Now().Add(bidiCommandTimeout)); err != nil {
		return err
	}
	return client.connection.WriteJSON(message)
}

func (client *bidiClient) forget(id int) {
	client.mu.Lock()
	delete(client.pending, id)
	client.mu.Unlock()
}

// read 读取连接上的全部消息：带 ID 的交付给等待的命令，其余作为事件处理；连接出错时结束全部等待中的命令与通道
func (client *bidiClient) read() {
	for {
		var message map[string]any
		if err := client.connection.ReadJSON(&message); err != nil {
			client.fail(err)
			return
		}
		if id, ok := number(message["id"]); ok {
			client.respond(int(id), message)
			continue
		}
		client.observe(message)
	}
}

func (client *bidiClient) respond(id int, message map[string]any) {
	client.mu.Lock()
	pending, ok := client.pending[id]
	delete(client.pending, id)
	client.mu.Unlock()
	if !ok {
		return
	}
	if message["type"] != "success" {
		code, _ := message["error"].(string)
		detail, _ := message["message"].(string)
		pending.response <- bidiResponse{err: &bidiCommandError{method: pending.method, code: code, message: detail, windowClosed: client.headed && code == "no such frame"}}
		return
	}
	result, _ := message["result"].(map[string]any)
	pending.response <- bidiResponse{result: result}
}

// fail 记录连接失败并结束全部等待中的命令与通道：连接因写出失败而关闭时原因为写出错误，Camoufox 进程随之退出时为写明退出码与最近输出的 browserExited
func (client *bidiClient) fail(err error) {
	client.mu.Lock()
	if client.writeErr != nil {
		err = client.writeErr
	}
	client.mu.Unlock()
	var failure error
	if errors.Is(err, errWindowClosed) || errors.Is(err, errBrowserNotResponding) {
		failure = err
	} else if failure = client.browser.exitFailure(browserExitWait); failure == nil {
		failure = fmt.Errorf("BiDi 连接已断开: %w", err)
	}
	client.mu.Lock()
	client.failure = failure
	pending, channels := client.pending, client.channels
	client.pending, client.channels = map[int]bidiPending{}, map[string]*bidiChannel{}
	client.mu.Unlock()
	close(client.done)
	for _, item := range pending {
		item.response <- bidiResponse{err: failure}
	}
	for _, channel := range channels {
		channel.finish(failure)
	}
}

// abandon 以 reason 关闭连接，等待中的命令与通道立即以它结束
func (client *bidiClient) abandon(reason error) {
	client.mu.Lock()
	client.writeErr = reason
	client.mu.Unlock()
	_ = client.connection.Close()
}

// watchTab 在用户关掉标签页时调用 closed，closed 在读取连接的协程中运行，不得阻塞
func (client *bidiClient) watchTab(contextID string, closed func()) {
	client.mu.Lock()
	if client.tabClosed == nil {
		client.tabClosed = make(map[string]func())
	}
	client.tabClosed[contextID] = closed
	client.mu.Unlock()
}

// unwatchTab 取出并移除标签页被用户关掉时的处理，没有登记时返回 nil
func (client *bidiClient) unwatchTab(contextID string) func() {
	client.mu.Lock()
	defer client.mu.Unlock()
	closed := client.tabClosed[contextID]
	delete(client.tabClosed, contextID)
	return closed
}

func (client *bidiClient) setListener(listener func(map[string]any)) {
	client.mu.Lock()
	client.listener = listener
	client.mu.Unlock()
}

// observe 在读取协程中分发 BiDi 事件：通知 listener、路由 script.message，记录页面拒绝跳转与登录窗口中 GenerateAccessToken 的状态
func (client *bidiClient) observe(message map[string]any) {
	client.mu.Lock()
	listener := client.listener
	client.mu.Unlock()
	if listener != nil && message["type"] == "event" {
		listener(message)
	}
	method, _ := message["method"].(string)
	params, _ := message["params"].(map[string]any)
	switch {
	case method == "browsingContext.contextDestroyed":
		contextID, _ := params["context"].(string)
		if closed := client.unwatchTab(contextID); closed != nil {
			closed()
		}
		return
	case method == "script.message":
		name, _ := params["channel"].(string)
		client.mu.Lock()
		channel := client.channels[name]
		client.mu.Unlock()
		if channel == nil {
			return
		}
		data, _ := params["data"].(map[string]any)
		if handle, ok := data["handle"].(string); ok {
			channel.push(handle)
		} else {
			channel.push(remoteBytesValue(data))
		}
		return
	case method == "browsingContext.navigationStarted":
		rawURL, _ := params["url"].(string)
		navContextID, _ := params["context"].(string)
		if parsed, err := url.Parse(rawURL); err == nil {
			if denial := PageDenial(parsed); denial != nil {
				client.mu.Lock()
				if client.denials == nil {
					client.denials = make(map[string]*AccessDenial)
				}
				client.denials[navContextID] = denial
				if client.multiContext && navContextID != "" {
					if load := client.loads[navContextID]; load != nil && load.notify != nil {
						select {
						case load.notify <- struct{}{}:
						default:
						}
					}
				} else {
					for _, load := range client.loads {
						if load != nil && load.notify != nil {
							select {
							case load.notify <- struct{}{}:
							default:
							}
						}
					}
				}
				client.mu.Unlock()
			}
		}
	case method == "network.responseCompleted":
		request, _ := params["request"].(map[string]any)
		rawURL, _ := request["url"].(string)
		parsed, err := url.Parse(rawURL)
		if err != nil || request["method"] != http.MethodPost || parsed.Path != accessTokenPath || !strings.EqualFold(parsed.Hostname(), "alkalimakersuite-pa.clients6.google.com") {
			return
		}
		response, _ := params["response"].(map[string]any)
		if status, ok := number(response["status"]); ok {
			client.accessTokenStatus.Store(int64(status))
		}
	}
}

// bidiChannel 按到达顺序缓存一个 script.message 通道收到的字符串，连接断开时以连接错误结束
