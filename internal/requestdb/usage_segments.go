package requestdb

import (
	"context"
	"errors"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/pricing"
	"slices"
	"sort"
	"strings"
	"time"
)

type source int

const (
	fromRequests source = iota
	fromHours
	fromDays
)

func (from source) table() (string, string) {
	switch from {
	case fromHours:
		return "hours", "start"
	case fromDays:
		return "days", "start"
	}
	return "requests", "time"
}

// segment 是从同一来源读取的半开时间段 [from, to)（Unix 毫秒）
type segment struct {
	from   int64
	to     int64
	source source
}

// localDay 返回包含该时间的服务器本地日起止毫秒；夏令时跳过零点时以 time.Date 归一化后的时刻为界
func localDay(at int64) (int64, int64) {
	year, month, day := time.UnixMilli(at).In(time.Local).Date()
	midnight := func(offset int) int64 { return time.Date(year, month, day+offset, 0, 0, 0, 0, time.Local).UnixMilli() }
	if next := midnight(1); at >= next {
		return next, midnight(2)
	}
	return midnight(0), midnight(1)
}

// bucketStarts 返回覆盖 [from, to) 的对齐分桶起点；按天分桶按时区自然日对齐，其余按查询起点的时区偏移对齐
func bucketStarts(from, to time.Time, size time.Duration, location *time.Location) []int64 {
	if location == nil {
		location = time.UTC
	}
	var starts []int64
	if size >= 24*time.Hour {
		year, month, day := from.In(location).Date()
		for offset := 0; ; offset++ {
			start := time.Date(year, month, day+offset, 0, 0, 0, 0, location)
			if !start.Before(to) {
				return starts
			}
			starts = append(starts, start.UnixMilli())
		}
	}
	if size <= 0 {
		return nil
	}
	_, offset := from.In(location).Zone()
	step, shift := size.Milliseconds(), int64(offset)*1000
	for at := floorDiv(from.UnixMilli()+shift, step)*step - shift; at < to.UnixMilli(); at += step {
		starts = append(starts, at)
	}
	return starts
}

func bucketIndex(starts []int64, at int64) int {
	return sort.Search(len(starts), func(index int) bool { return starts[index] > at }) - 1
}

// sameBucket 判断 [from, to) 是否落在单个分桶内，没有分桶时视为同一分桶
func sameBucket(starts []int64, from, to int64) bool {
	return starts == nil || bucketIndex(starts, from) == bucketIndex(starts, to-1)
}

func appendSegment(segments []segment, part segment) []segment {
	if count := len(segments); count > 0 && segments[count-1].source == part.source && segments[count-1].to == part.from {
		segments[count-1].to = part.to
		return segments
	}
	return append(segments, part)
}

// samePriceWindow 判断 (from, to) 开区间内没有单价切换时刻
func samePriceWindow(cuts []int64, from, to int64) bool {
	return !slices.ContainsFunc(cuts, func(cut int64) bool { return cut > from && cut < to })
}

// priceCuts 返回严格落在开区间 (from, to) 内的单价切换时刻（Unix 毫秒）
func priceCuts(from, to int64) []int64 {
	var cuts []int64
	for _, at := range pricing.Boundaries(time.UnixMilli(from), time.UnixMilli(to)) {
		cuts = append(cuts, at.UnixMilli())
	}
	return cuts
}

// plan 把 [from, to) 切成连续段：完整落在范围、单个分桶与单个单价区间内的服务器本地日读取日汇总，其余部分按 planHours 切分；cuts 是单价切换时刻
func plan(from, to int64, starts, cuts []int64) []segment {
	var segments []segment
	for start, end := localDay(from); start < to; start, end = localDay(end) {
		if start >= from && end <= to && sameBucket(starts, start, end) && samePriceWindow(cuts, start, end) {
			segments = appendSegment(segments, segment{from: start, to: end, source: fromDays})
			continue
		}
		for _, part := range planHours(max(start, from), min(end, to), starts, cuts) {
			segments = appendSegment(segments, part)
		}
	}
	return segments
}

// planHours 把 [from, to) 切成连续段：完整落在范围、单个分桶与单个单价区间内的整小时读取小时汇总，其余读取原始记录
func planHours(from, to int64, starts, cuts []int64) []segment {
	var segments []segment
	for hour := floorDiv(from, hourMS) * hourMS; hour < to; hour += hourMS {
		end, part := hour+hourMS, segment{from: max(hour, from), to: min(hour+hourMS, to)}
		if hour >= from && end <= to && sameBucket(starts, hour, end) && samePriceWindow(cuts, hour, end) {
			part.source = fromHours
		}
		segments = appendSegment(segments, part)
	}
	return segments
}

// filterSQL 返回维度筛选的 SQL 条件与参数，维度名同时是三张表的列名
func filterSQL(filters api.UsageFilters) (string, []any) {
	var clause strings.Builder
	var args []any
	for _, dimension := range api.UsageDimensions {
		values := filters[dimension]
		if len(values) == 0 {
			continue
		}
		clause.WriteString(" AND " + dimension + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(values)), ",") + ")")
		for _, value := range values {
			args = append(args, value)
		}
	}
	return clause.String(), args
}

// scan 读取一个时间段内符合筛选的条目；visit 收到的条目在返回后会被复用
func (store *Store) scan(ctx context.Context, part segment, filters api.UsageFilters, visit func(*entry)) error {
	clause, filterArgs := filterSQL(filters)
	args := append([]any{part.from, part.to}, filterArgs...)
	table, column := part.source.table()
	value := &entry{}
	if part.source != fromRequests {
		rows, err := store.db.QueryContext(ctx, `SELECT start, model, account, channel, protocol, api_key, state, status, requests,
 input_tokens, cached_tokens, reasoning_tokens, reply_tokens, total_tokens,
 long_input_tokens, long_cached_tokens, long_output_tokens, duration_ms, first_event_ms, first_events, queue_ms,
 duration_hist, first_event_hist, last_time, searches, breakdown,
 input_audio_tokens, input_media_tokens, cached_audio_tokens, cached_media_tokens,
 output_image_tokens, output_video_tokens, output_audio_tokens, output_image_count, output_song_count,
 audio_seconds, audio_video_seconds FROM `+table+` WHERE `+column+` >= ? AND `+column+` < ?`+clause, args...)
		if err != nil {
			return err
		}
		var durations, firstEvents []byte
		var durBuf, firstBuf counts
		for rows.Next() {
			if err := rows.Scan(&value.time, &value.model, &value.account, &value.channel, &value.protocol, &value.apiKey, &value.state,
				&value.status, &value.requests, &value.inputTokens, &value.cachedTokens, &value.reasoningTokens, &value.replyTokens,
				&value.totalTokens, &value.longInputTokens, &value.longCachedTokens, &value.longOutputTokens,
				&value.durationMS, &value.firstEventMS, &value.firstEvents, &value.queueMS, &durations, &firstEvents,
				&value.lastTime, &value.searches, &value.breakdown,
				&value.inputAudioTokens, &value.inputMediaTokens, &value.cachedAudioTokens, &value.cachedMediaTokens,
				&value.outputImageTokens, &value.outputVideoTokens, &value.outputAudioTokens, &value.outputImageCount, &value.outputSongCount,
				&value.audioSeconds, &value.audioVideoSeconds); err != nil {
				return errors.Join(err, rows.Close())
			}
			if durBuf, err = decodeCountsInto(durations, durBuf); err != nil {
				return errors.Join(err, rows.Close())
			}
			if firstBuf, err = decodeCountsInto(firstEvents, firstBuf); err != nil {
				return errors.Join(err, rows.Close())
			}
			value.duration, value.firstEvent = durBuf, firstBuf
			visit(value)
		}
		return errors.Join(rows.Err(), rows.Close())
	}
	rows, err := store.db.QueryContext(ctx, `SELECT time, model, account, channel, protocol, api_key, state, status,
 duration_ms, first_event_ms, queue_ms, input_tokens, reasoning_tokens, reply_tokens, total_tokens, cached_tokens, search, breakdown,
 input_audio_tokens, input_media_tokens, cached_audio_tokens, cached_media_tokens,
 output_image_tokens, output_video_tokens, output_audio_tokens, output_image_count, output_song_count,
 audio_seconds, audio_video_seconds
 FROM requests WHERE time >= ? AND time < ?`+clause, args...)
	if err != nil {
		return err
	}
	var duration, firstEvent [1]bucketCount
	value.requests = 1
	for rows.Next() {
		if err := rows.Scan(&value.time, &value.model, &value.account, &value.channel, &value.protocol, &value.apiKey, &value.state,
			&value.status, &value.durationMS, &value.firstEventMS, &value.queueMS, &value.inputTokens, &value.reasoningTokens, &value.replyTokens,
			&value.totalTokens, &value.cachedTokens, &value.searches, &value.breakdown,
			&value.inputAudioTokens, &value.inputMediaTokens, &value.cachedAudioTokens, &value.cachedMediaTokens,
			&value.outputImageTokens, &value.outputVideoTokens, &value.outputAudioTokens, &value.outputImageCount, &value.outputSongCount,
			&value.audioSeconds, &value.audioVideoSeconds); err != nil {
			return errors.Join(err, rows.Close())
		}
		value.markLong()
		value.lastTime = value.time
		duration[0] = bucketCount{bucket: histogramBucket(value.durationMS), count: 1}
		value.duration, value.firstEvent, value.firstEvents = duration[:], nil, 0
		if value.firstEventMS > 0 {
			firstEvent[0] = bucketCount{bucket: histogramBucket(value.firstEventMS), count: 1}
			value.firstEvent, value.firstEvents = firstEvent[:], 1
		}
		visit(value)
	}
	return errors.Join(rows.Err(), rows.Close())
}

// scanAll 依次读取各时间段内符合筛选的条目
func (store *Store) scanAll(ctx context.Context, segments []segment, filters api.UsageFilters, visit func(*entry)) error {
	for _, part := range segments {
		if err := store.scan(ctx, part, filters, visit); err != nil {
			return err
		}
	}
	return nil
}
