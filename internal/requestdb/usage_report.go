package requestdb

import (
	"cmp"
	"context"
	"database/sql"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/pricing"
	"golang.org/x/sync/errgroup"
	"maps"
	"slices"
	"time"
)

// cost 是一段时间内按 API 单价估算的美元费用、各分桶与各 API key 的费用，以及有 token 但没有单价的模型
type cost struct {
	total    float64
	buckets  []float64
	keys     map[string]float64
	unpriced map[string]bool
	longCtx  map[string]bool
}

// add 按条目的长上下文分档与模态或计数明细累加估算费用，bucket 不小于 0 时同时累加到该分桶；汇总条目由 plan 保证不跨分桶与单价切换，与逐条请求计价相同
func (target *cost) add(value *entry, bucket int) {
	output := value.reasoningTokens + value.replyTokens
	hasLong, known := target.longCtx[value.model]
	if !known {
		hasLong = pricing.HasLongContext(value.model)
		if target.longCtx == nil {
			target.longCtx = map[string]bool{}
		}
		target.longCtx[value.model] = hasLong
	}
	at := time.UnixMilli(value.time)
	var amount float64
	var isUnpriced bool
	if hasLong {
		amount, isUnpriced = pricing.UsageCost(value.model, at, false, pricing.Usage{
			Input: value.inputTokens - value.longInputTokens, Cached: value.cachedTokens - value.longCachedTokens,
			Output: output - value.longOutputTokens, Breakdown: value.breakdown != 0,
		})
		if value.longInputTokens != 0 || value.longCachedTokens != 0 || value.longOutputTokens != 0 {
			longAmount, longUnpriced := pricing.UsageCost(value.model, at, true, pricing.Usage{
				Input: value.longInputTokens, Cached: value.longCachedTokens,
				Output: value.longOutputTokens, Breakdown: value.breakdown != 0,
			})
			amount += longAmount
			isUnpriced = isUnpriced || longUnpriced
		}
	} else {
		amount, isUnpriced = pricing.UsageCost(value.model, at, false, pricing.Usage{
			Input: value.inputTokens, Cached: value.cachedTokens,
			InputAudio: value.inputAudioTokens, CachedAudio: value.cachedAudioTokens,
			InputMedia: value.inputMediaTokens, CachedMedia: value.cachedMediaTokens,
			Output: output, OutputImage: value.outputImageTokens, OutputVideo: value.outputVideoTokens, OutputAudio: value.outputAudioTokens,
			OutputImageCount: value.outputImageCount, OutputSongCount: value.outputSongCount,
			AudioSeconds: value.audioSeconds, AudioVideoSeconds: value.audioVideoSeconds,
			Breakdown: value.breakdown != 0,
		})
	}
	if isUnpriced {
		target.unpriced[value.model] = true
	}
	target.total += amount
	if target.keys != nil {
		target.keys[value.apiKey] += amount
	}
	if bucket >= 0 {
		target.buckets[bucket] += amount
	}
}

var usageDimensions = append(slices.Clone(api.UsageDimensions), "status")

// Usage 返回时间范围内的汇总、上一周期、估算费用、逐桶趋势、堆叠序列、分项与筛选候选
func (store *Store) Usage(ctx context.Context, query api.UsageQuery) (api.UsageReport, error) {
	now := time.Now()
	from, to := query.From.UnixMilli(), query.To.UnixMilli()
	starts := bucketStarts(query.From, query.To, query.Bucket, query.Location)
	totals := &aggregate{}
	buckets := make([]*aggregate, len(starts))
	for index := range buckets {
		buckets[index] = &aggregate{}
	}
	groups := map[string]map[string]*aggregate{}
	for _, dimension := range usageDimensions {
		groups[dimension] = map[string]*aggregate{}
	}
	stack := map[string][][2]int64{}
	add := func(target map[string]*aggregate, key string, value *entry) {
		if target[key] == nil {
			target[key] = &aggregate{}
		}
		target[key].add(value)
	}
	byModel := groups["model"]
	byAccount := groups["account"]
	byChannel := groups["channel"]
	byProtocol := groups["protocol"]
	byAPIKey := groups["api_key"]
	byState := groups["state"]
	byStatus := groups["status"]
	current := cost{buckets: make([]float64, len(starts)), keys: map[string]float64{}, unpriced: map[string]bool{}, longCtx: map[string]bool{}}
	lastBucketTime := int64(-1)
	lastBucketIdx := -1
	visit := func(value *entry) {
		index := lastBucketIdx
		if value.time != lastBucketTime || index < 0 {
			index = bucketIndex(starts, value.time)
			lastBucketTime, lastBucketIdx = value.time, index
		}
		totals.add(value)
		buckets[index].add(value)
		current.add(value, index)
		add(byModel, value.model, value)
		add(byAccount, value.account, value)
		add(byChannel, value.channel, value)
		add(byProtocol, value.protocol, value)
		add(byAPIKey, value.apiKey, value)
		add(byState, value.state, value)
		add(byStatus, statusText(value.status), value)
		key := value.dimension(query.Stack)
		series := stack[key]
		if series == nil {
			series = make([][2]int64, len(starts))
			stack[key] = series
		}
		series[index][0] += value.requests
		series[index][1] += value.totalTokens
	}
	// 本期、上一周期、当前吞吐与上游调用各自累计，互不共用变量，并行读取
	segments := plan(from, to, starts, priceCuts(from, to))
	previous, recent := &aggregate{}, &aggregate{}
	before := cost{unpriced: map[string]bool{}}
	var attempts []api.UsagePair
	reads, readCtx := errgroup.WithContext(ctx)
	reads.Go(func() error { return store.scanAll(readCtx, segments, query.Filters, visit) })
	reads.Go(func() error {
		return store.scanAll(readCtx, plan(from-(to-from), from, nil, priceCuts(from-(to-from), from)), query.Filters, func(value *entry) {
			previous.add(value)
			before.add(value, -1)
		})
	})
	reads.Go(func() error {
		return store.scan(readCtx, segment{from: now.Add(-recentWindow).UnixMilli(), to: now.UnixMilli() + 1}, query.Filters, recent.add)
	})
	reads.Go(func() (err error) {
		attempts, err = store.usagePairAttempts(readCtx, query)
		return err
	})
	if err := reads.Wait(); err != nil {
		return api.UsageReport{}, err
	}
	upstream := map[string]map[string]*api.UsageUpstream{"account": {}, "model": {}}
	addUpstream := func(dimension, key string, stats api.UsageStats) {
		total := upstream[dimension][key]
		if total == nil {
			total = &api.UsageUpstream{}
			upstream[dimension][key] = total
		}
		total.Calls += stats.Requests
		total.Succeeded += stats.Succeeded
		total.Failed += stats.Failed
		total.Canceled += stats.Canceled
	}
	for _, pair := range attempts {
		addUpstream("account", pair.Account, pair.UsageStats)
		addUpstream("model", pair.Model, pair.UsageStats)
	}
	unpriced := slices.AppendSeq([]string{}, maps.Keys(current.unpriced))
	slices.Sort(unpriced)
	report := api.UsageReport{
		From: query.From.UTC(), To: query.To.UTC(), BucketSeconds: int64(query.Bucket / time.Second), GeneratedAt: now.UTC(),
		Totals: totals.stats(), Previous: previous.stats(), Cost: current.total, PreviousCost: before.total, APIKeyCost: current.keys,
		UnpricedModels: unpriced, StackBy: query.Stack,
		Recent:  api.UsageRecent{Minutes: int(recentWindow / time.Minute), Requests: recent.requests, Tokens: recent.totalTokens},
		Buckets: make([]api.UsageBucket, len(starts)), Groups: map[string][]api.UsageGroup{},
	}
	for index, start := range starts {
		report.Buckets[index] = api.UsageBucket{At: time.UnixMilli(start).UTC(), Cost: current.buckets[index], UsageStats: buckets[index].stats()}
	}
	for _, dimension := range usageDimensions {
		report.Groups[dimension] = rankGroups(groups[dimension])
		if dimension == query.Stack {
			report.Series = stackSeries(report.Groups[dimension], stack, len(starts))
		}
		if calls, ok := upstream[dimension]; ok {
			for index := range report.Groups[dimension] {
				group := &report.Groups[dimension][index]
				group.Upstream = cmp.Or(calls[group.Key], &api.UsageUpstream{})
			}
			for _, key := range slices.Sorted(maps.Keys(calls)) {
				if groups[dimension][key] == nil {
					report.Groups[dimension] = append(report.Groups[dimension], api.UsageGroup{Key: key, Upstream: calls[key]})
				}
			}
		}
	}
	var latest sql.NullInt64
	if err := store.db.QueryRowContext(ctx, `SELECT MAX(time) FROM requests`).Scan(&latest); err != nil {
		return api.UsageReport{}, err
	}
	if latest.Valid {
		at := time.UnixMilli(latest.Int64).UTC()
		report.LatestAt = &at
	}
	if clause, _ := filterSQL(query.Filters); clause != "" {
		options, err := store.options(ctx, segments)
		if err != nil {
			return api.UsageReport{}, err
		}
		report.Options = options
		return report, nil
	}
	report.Options = map[string][]string{}
	for _, dimension := range api.UsageDimensions {
		report.Options[dimension] = optionValues(groups[dimension])
	}
	return report, nil
}

// optionValues 返回维度取值的升序列表，没有取值时为空切片，输出 []
func optionValues[V any](values map[string]V) []string {
	if len(values) == 0 {
		return []string{}
	}
	return slices.Sorted(maps.Keys(values))
}
