package requestdb

import (
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/pricing"
	"slices"
	"strconv"
	"time"
)

// stackLimit 是堆叠趋势单独显示的维度取值数，其余合并为其他
const stackLimit = 8

// recentWindow 是当前吞吐的统计窗口
const recentWindow = 5 * time.Minute

// entry 是参与汇总的一条原始记录或一组同键汇总
type entry struct {
	time            int64
	model           string
	account         string
	channel         string
	protocol        string
	apiKey          string
	state           string
	status          int
	requests        int64
	inputTokens     int64
	cachedTokens    int64
	reasoningTokens int64
	replyTokens     int64
	totalTokens     int64
	// long*Tokens 是输入超过长上下文阈值的请求的输入、缓存与输出 token，按长上下文分档计费
	longInputTokens  int64
	longCachedTokens int64
	longOutputTokens int64
	durationMS       int64
	firstEventMS     int64
	firstEvents      int64
	queueMS          int64
	duration         counts
	firstEvent       counts
	lastTime         int64
	// searches 是上游响应带有 Google 搜索依据的请求数
	searches          int64
	breakdown         int
	inputAudioTokens  int64
	inputMediaTokens  int64
	cachedAudioTokens int64
	cachedMediaTokens int64
	outputImageTokens int64
	outputVideoTokens int64
	outputAudioTokens int64
	outputImageCount  int64
	outputSongCount   int64
	audioSeconds      int64
	audioVideoSeconds int64
}

// markLong 在单条请求的输入超过长上下文阈值时把它的全部 token 记入长上下文分档，否则清零
func (value *entry) markLong() {
	value.longInputTokens, value.longCachedTokens, value.longOutputTokens = 0, 0, 0
	if value.inputTokens > pricing.LongContext {
		value.longInputTokens, value.longCachedTokens, value.longOutputTokens = value.inputTokens, value.cachedTokens, value.reasoningTokens+value.replyTokens
	}
}

func rowEntry(row *Row) *entry {
	value := &entry{
		time: row.Time.UnixMilli(), model: row.Model, account: row.Account, channel: row.Channel, protocol: row.Protocol,
		apiKey: row.APIKey, state: row.State, status: row.Status, requests: 1, inputTokens: row.InputTokens, cachedTokens: row.CachedTokens, reasoningTokens: row.ReasoningTokens,
		replyTokens: row.ReplyTokens, totalTokens: row.TotalTokens, durationMS: row.Duration.Milliseconds(),
		queueMS: row.Queue.Milliseconds(), duration: single(row.Duration.Milliseconds()), lastTime: row.Time.UnixMilli(),
	}
	value.markLong()
	if row.Searched {
		value.searches = 1
	}
	if row.HasBreakdown {
		value.breakdown = 1
	}
	value.inputAudioTokens, value.inputMediaTokens = row.InputAudioTokens, row.InputMediaTokens
	value.cachedAudioTokens, value.cachedMediaTokens = row.CachedAudioTokens, row.CachedMediaTokens
	value.outputImageTokens, value.outputVideoTokens, value.outputAudioTokens = row.OutputImageTokens, row.OutputVideoTokens, row.OutputAudioTokens
	value.outputImageCount, value.outputSongCount = row.OutputImageCount, row.OutputSongCount
	value.audioSeconds, value.audioVideoSeconds = row.AudioSeconds, row.AudioVideoSeconds
	if first := row.FirstEvent.Milliseconds(); first > 0 {
		value.firstEventMS, value.firstEvents, value.firstEvent = first, 1, single(first)
	}
	return value
}

// clone 返回不与扫描缓冲共享分布的副本
func (value *entry) clone() *entry {
	copied := *value
	copied.duration, copied.firstEvent = slices.Clone(value.duration), slices.Clone(value.firstEvent)
	return &copied
}

func (value *entry) combine(other *entry) {
	value.requests += other.requests
	value.inputTokens += other.inputTokens
	value.cachedTokens += other.cachedTokens
	value.reasoningTokens += other.reasoningTokens
	value.replyTokens += other.replyTokens
	value.totalTokens += other.totalTokens
	value.longInputTokens += other.longInputTokens
	value.longCachedTokens += other.longCachedTokens
	value.longOutputTokens += other.longOutputTokens
	value.durationMS += other.durationMS
	value.firstEventMS += other.firstEventMS
	value.firstEvents += other.firstEvents
	value.queueMS += other.queueMS
	value.duration = mergeCounts(value.duration, other.duration)
	value.firstEvent = mergeCounts(value.firstEvent, other.firstEvent)
	value.lastTime = max(value.lastTime, other.lastTime)
	value.searches += other.searches
	value.inputAudioTokens += other.inputAudioTokens
	value.inputMediaTokens += other.inputMediaTokens
	value.cachedAudioTokens += other.cachedAudioTokens
	value.cachedMediaTokens += other.cachedMediaTokens
	value.outputImageTokens += other.outputImageTokens
	value.outputVideoTokens += other.outputVideoTokens
	value.outputAudioTokens += other.outputAudioTokens
	value.outputImageCount += other.outputImageCount
	value.outputSongCount += other.outputSongCount
	value.audioSeconds += other.audioSeconds
	value.audioVideoSeconds += other.audioVideoSeconds
}

func statusText(code int) string {
	switch code {
	case 0:
		return "0"
	case 200:
		return "200"
	case 400:
		return "400"
	case 401:
		return "401"
	case 403:
		return "403"
	case 404:
		return "404"
	case 429:
		return "429"
	case 499:
		return "499"
	case 500:
		return "500"
	case 502:
		return "502"
	case 503:
		return "503"
	case 504:
		return "504"
	}
	return strconv.Itoa(code)
}

func (value *entry) dimension(name string) string {
	switch name {
	case "model":
		return value.model
	case "account":
		return value.account
	case "channel":
		return value.channel
	case "protocol":
		return value.protocol
	case "api_key":
		return value.apiKey
	case "state":
		return value.state
	case "status":
		return statusText(value.status)
	}
	return ""
}

// aggregate 累计一组条目；耗时与首个事件只统计成功请求，工具调用、输出上限与上游终止都计为成功
type aggregate struct {
	requests        int64
	succeeded       int64
	failed          int64
	canceled        int64
	rateLimited     int64
	inputTokens     int64
	cachedTokens    int64
	reasoningTokens int64
	replyTokens     int64
	totalTokens     int64
	durationMS      int64
	firstEventMS    int64
	firstEvents     int64
	queueMS         int64
	duration        dense
	firstEvent      dense
	lastTime        int64
	searches        int64
}

func (total *aggregate) add(value *entry) {
	total.requests += value.requests
	switch value.state {
	case "failed":
		total.failed += value.requests
	case "cancelled":
		total.canceled += value.requests
	default:
		total.succeeded += value.requests
		total.durationMS += value.durationMS
		total.firstEventMS += value.firstEventMS
		total.firstEvents += value.firstEvents
		total.duration.add(value.duration)
		total.firstEvent.add(value.firstEvent)
	}
	if value.status == 429 {
		total.rateLimited += value.requests
	}
	total.inputTokens += value.inputTokens
	total.cachedTokens += value.cachedTokens
	total.reasoningTokens += value.reasoningTokens
	total.replyTokens += value.replyTokens
	total.totalTokens += value.totalTokens
	total.queueMS += value.queueMS
	total.lastTime = max(total.lastTime, value.lastTime)
	total.searches += value.searches
}

func (total *aggregate) stats() api.UsageStats {
	stats := api.UsageStats{
		Requests: total.requests, Succeeded: total.succeeded, Failed: total.failed, Canceled: total.canceled,
		RateLimited: total.rateLimited, InputTokens: total.inputTokens, CachedTokens: total.cachedTokens, ReasoningTokens: total.reasoningTokens,
		ReplyTokens: total.replyTokens, TotalTokens: total.totalTokens, Searches: total.searches,
	}
	if total.succeeded > 0 {
		stats.Duration = latency(total.durationMS, total.succeeded, &total.duration)
	}
	if total.firstEvents > 0 {
		stats.FirstEvent = latency(total.firstEventMS, total.firstEvents, &total.firstEvent)
	}
	if total.requests > 0 {
		stats.QueueAvgMS = float64(total.queueMS) / float64(total.requests)
	}
	if total.lastTime > 0 {
		last := time.UnixMilli(total.lastTime).UTC()
		stats.LastAt = &last
	}
	return stats
}

func latency(sum int64, count int64, distribution *dense) api.UsageLatency {
	values := distribution.quantiles(0.5, 0.95, 0.99)
	return api.UsageLatency{AvgMS: float64(sum) / float64(count), P50MS: values[0], P95MS: values[1], P99MS: values[2]}
}
