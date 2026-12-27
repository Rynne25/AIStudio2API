package requestdb

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"slices"
	"strings"
)

// UsagePairs 返回时间范围内符合筛选的账户与模型组合汇总，按请求数降序、账户与模型升序排列
//
// query.Attempts 为 true 时改为按实际发往上游的生成尝试汇总，并排除 CountTokens 路径
func (store *Store) UsagePairs(ctx context.Context, query api.UsageQuery) ([]api.UsagePair, error) {
	if query.Attempts {
		return store.usagePairAttempts(ctx, query)
	}
	totals := map[[2]string]*aggregate{}
	visit := func(value *entry) {
		key := [2]string{value.account, value.model}
		if totals[key] == nil {
			totals[key] = &aggregate{}
		}
		totals[key].add(value)
	}
	if err := store.scanAll(ctx, plan(query.From.UnixMilli(), query.To.UnixMilli(), nil, nil), query.Filters, visit); err != nil {
		return nil, err
	}
	return sortUsagePairs(totals), nil
}

// isCountTokensPath 判断请求路径属于只计 token、不消耗生成额度的 CountTokens 入口
func isCountTokensPath(path string) bool {
	return strings.HasSuffix(path, ":countTokens") || strings.HasSuffix(path, "/count_tokens") || strings.HasSuffix(path, "/input_tokens")
}

// finalAttemptRecorded 判断 upstream_calls 为空时，最终归属账户的这次尝试是否已记录在 attempts 中
func finalAttemptRecorded(account, state, rowErr string, firstEventMS int64, attempts []api.RequestAttempt) bool {
	if len(attempts) == 0 || (state != "failed" && state != "cancelled") {
		return false
	}
	if firstEventMS == 0 {
		return true
	}
	last := attempts[len(attempts)-1]
	return last.Account == account && !last.Superseded && last.Error == rowErr
}

// upstreamCallModel 返回上游调用记录自身的成员模型，旧行没有该字段时回退为请求行模型
func upstreamCallModel(call api.UpstreamCall, rowModel string) string {
	if model := strings.TrimSpace(call.Model); model != "" {
		return model
	}
	return rowModel
}

// deriveUpstreamCalls 在 upstream_calls 为空时由 attempts（排除冷却跳过项）与最终归属账户推导实际发往上游的生成调用
func deriveUpstreamCalls(account, channel, state, rowErr string, status int, firstEventMS int64, attempts []api.RequestAttempt) []api.UpstreamCall {
	calls := make([]api.UpstreamCall, 0, len(attempts)+1)
	for _, attempt := range attempts {
		if attempt.Account == "" || strings.Contains(attempt.Error, "账户已进入冷却") {
			continue
		}
		call := api.UpstreamCall{Account: attempt.Account, Model: attempt.Model, Channel: attempt.Channel}
		if attempt.Superseded {
			call.State = "cancelled"
		} else {
			call.State = "failed"
			call.RateLimited = strings.Contains(attempt.Error, "HTTP 429")
		}
		calls = append(calls, call)
	}
	if account != "" && !finalAttemptRecorded(account, state, rowErr, firstEventMS, attempts) {
		callState := "completed"
		if state == "failed" || state == "cancelled" {
			callState = state
		}
		calls = append(calls, api.UpstreamCall{Account: account, Channel: channel, State: callState, RateLimited: status == 429})
	}
	return calls
}

// rowUpstreamCalls 返回单条请求实际发往上游的生成调用列表，CountTokens 路径返回 nil
//
//   - rawUpstreamCalls 非空时直接解析其 JSON
//   - rawUpstreamCalls 为空时由 rawAttempts（排除冷却跳过项）与最终归属账户推导
func rowUpstreamCalls(path, account, channel, state, rowErr string, status int, firstEventMS int64, rawAttempts, rawUpstreamCalls string) ([]api.UpstreamCall, error) {
	if isCountTokensPath(path) {
		return nil, nil
	}
	if rawUpstreamCalls != "" {
		if rawUpstreamCalls == "[]" {
			return nil, nil
		}
		var calls []api.UpstreamCall
		if err := json.Unmarshal([]byte(rawUpstreamCalls), &calls); err != nil {
			return nil, err
		}
		return calls, nil
	}
	var attempts []api.RequestAttempt
	if rawAttempts != "" && rawAttempts != "[]" {
		if err := json.Unmarshal([]byte(rawAttempts), &attempts); err != nil {
			return nil, err
		}
	}
	return deriveUpstreamCalls(account, channel, state, rowErr, status, firstEventMS, attempts), nil
}

// usagePairAttempts 按每次实际发往上游的生成调用汇总账户与模型组合：整日与整小时读取 attempt_days 与 attempt_hours，不足整小时的边缘回落扫描 requests
func (store *Store) usagePairAttempts(ctx context.Context, query api.UsageQuery) ([]api.UsagePair, error) {
	totals := map[[2]string]*aggregate{}
	pairFor := func(account, model string) *aggregate {
		key := [2]string{account, model}
		if totals[key] == nil {
			totals[key] = &aggregate{}
		}
		return totals[key]
	}
	rollupClause, rollupArgs := filterSQL(query.Filters)
	var edgeClause string
	var edgeFilterArgs []any
	edgePrepared := false
	accountFilter := query.Filters["account"]
	channelFilter := query.Filters["channel"]
	match := func(allowed []string, value string) bool {
		return len(allowed) == 0 || slices.Contains(allowed, value)
	}
	for _, part := range plan(query.From.UnixMilli(), query.To.UnixMilli(), nil, nil) {
		if part.source != fromRequests {
			table := "attempt_hours"
			if part.source == fromDays {
				table = "attempt_days"
			}
			args := append([]any{part.from, part.to}, rollupArgs...)
			rows, err := store.db.QueryContext(ctx, `SELECT account, model, SUM(requests), SUM(succeeded), SUM(failed), SUM(canceled), SUM(rate_limited),
 SUM(input_tokens), SUM(cached_tokens), SUM(reasoning_tokens), SUM(reply_tokens), SUM(total_tokens), MAX(last_time)
 FROM `+table+` WHERE start >= ? AND start < ?`+rollupClause+` GROUP BY account, model`, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var account, model string
				var requests, succeeded, failed, canceled, rateLimited int64
				var inputTokens, cachedTokens, reasoningTokens, replyTokens, totalTokens, lastTime int64
				if err := rows.Scan(&account, &model, &requests, &succeeded, &failed, &canceled, &rateLimited,
					&inputTokens, &cachedTokens, &reasoningTokens, &replyTokens, &totalTokens, &lastTime); err != nil {
					return nil, errors.Join(err, rows.Close())
				}
				total := pairFor(account, model)
				total.requests += requests
				total.succeeded += succeeded
				total.failed += failed
				total.canceled += canceled
				total.rateLimited += rateLimited
				total.inputTokens += inputTokens
				total.cachedTokens += cachedTokens
				total.reasoningTokens += reasoningTokens
				total.replyTokens += replyTokens
				total.totalTokens += totalTokens
				total.lastTime = max(total.lastTime, lastTime)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return nil, err
			}
			continue
		}
		if !edgePrepared {
			sqlFilters := api.UsageFilters{}
			for _, dimension := range api.UsageDimensions {
				if dimension == "account" || dimension == "channel" {
					continue
				}
				if values := query.Filters[dimension]; len(values) > 0 {
					sqlFilters[dimension] = values
				}
			}
			edgeClause, edgeFilterArgs = filterSQL(sqlFilters)
			edgePrepared = true
		}
		args := append([]any{part.from, part.to}, edgeFilterArgs...)
		rows, err := store.db.QueryContext(ctx, `SELECT time, path, model, account, channel, state, status, first_event_ms, error, attempts, upstream_calls,
 input_tokens, cached_tokens, reasoning_tokens, reply_tokens, total_tokens
 FROM requests WHERE time >= ? AND time < ?`+edgeClause, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var rowTime, firstEventMS, inputTokens, cachedTokens, reasoningTokens, replyTokens, totalTokens int64
			var path, model, account, channel, state, rowErr, rawAttempts, rawUpstreamCalls string
			var status int
			if err := rows.Scan(&rowTime, &path, &model, &account, &channel, &state, &status, &firstEventMS, &rowErr, &rawAttempts, &rawUpstreamCalls,
				&inputTokens, &cachedTokens, &reasoningTokens, &replyTokens, &totalTokens); err != nil {
				return nil, errors.Join(err, rows.Close())
			}
			if model == "" {
				continue
			}
			calls, err := rowUpstreamCalls(path, account, channel, state, rowErr, status, firstEventMS, rawAttempts, rawUpstreamCalls)
			if err != nil {
				return nil, errors.Join(err, rows.Close())
			}
			if len(calls) == 0 {
				continue
			}
			hasFinalAccount := false
			for _, call := range calls {
				if call.Account == "" || !match(accountFilter, call.Account) || !match(channelFilter, call.Channel) {
					continue
				}
				callModel := upstreamCallModel(call, model)
				if call.Account == account && call.Channel == channel && callModel == model {
					hasFinalAccount = true
				}
				total := pairFor(call.Account, callModel)
				total.requests++
				switch call.State {
				case "failed":
					total.failed++
				case "cancelled":
					total.canceled++
				default:
					total.succeeded++
				}
				if call.RateLimited {
					total.rateLimited++
				}
				total.lastTime = max(total.lastTime, rowTime)
			}
			if !hasFinalAccount || account == "" || !match(accountFilter, account) || !match(channelFilter, channel) {
				continue
			}
			total := pairFor(account, model)
			total.inputTokens += inputTokens
			total.cachedTokens += cachedTokens
			total.reasoningTokens += reasoningTokens
			total.replyTokens += replyTokens
			total.totalTokens += totalTokens
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return sortUsagePairs(totals), nil
}

func sortUsagePairs(totals map[[2]string]*aggregate) []api.UsagePair {
	pairs := make([]api.UsagePair, 0, len(totals))
	for key, total := range totals {
		pairs = append(pairs, api.UsagePair{Account: key[0], Model: key[1], UsageStats: total.stats()})
	}
	slices.SortFunc(pairs, func(a, b api.UsagePair) int {
		return cmp.Or(cmp.Compare(b.Requests, a.Requests), strings.Compare(a.Account, b.Account), strings.Compare(a.Model, b.Model))
	})
	return pairs
}

func rankGroups(values map[string]*aggregate) []api.UsageGroup {
	groups := make([]api.UsageGroup, 0, len(values))
	for key, total := range values {
		groups = append(groups, api.UsageGroup{Key: key, UsageStats: total.stats()})
	}
	slices.SortFunc(groups, func(a, b api.UsageGroup) int {
		return cmp.Or(cmp.Compare(b.Requests, a.Requests), strings.Compare(a.Key, b.Key))
	})
	return groups
}

func stackSeries(ranked []api.UsageGroup, values map[string][][2]int64, buckets int) []api.UsageSeries {
	series := []api.UsageSeries{}
	for index, group := range ranked {
		if index < stackLimit {
			series = append(series, api.UsageSeries{Key: group.Key, Requests: make([]int64, buckets), Tokens: make([]int64, buckets)})
		} else if index == stackLimit {
			series = append(series, api.UsageSeries{Other: true, Requests: make([]int64, buckets), Tokens: make([]int64, buckets)})
		}
		target := &series[len(series)-1]
		for bucket, value := range values[group.Key] {
			target.Requests[bucket] += value[0]
			target.Tokens[bucket] += value[1]
		}
	}
	return series
}

// options 返回各段内维度出现过的取值，带筛选的查询用它列出不受筛选影响的候选
func (store *Store) options(ctx context.Context, segments []segment) (map[string][]string, error) {
	seen := map[string]map[string]struct{}{}
	for _, dimension := range api.UsageDimensions {
		seen[dimension] = map[string]struct{}{}
	}
	values := make([]string, len(api.UsageDimensions))
	targets := make([]any, len(values))
	for index := range values {
		targets[index] = &values[index]
	}
	for _, part := range segments {
		table, column := part.source.table()
		rows, err := store.db.QueryContext(ctx, `SELECT DISTINCT `+strings.Join(api.UsageDimensions, ", ")+` FROM `+table+
			` WHERE `+column+` >= ? AND `+column+` < ?`, part.from, part.to)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			if err := rows.Scan(targets...); err != nil {
				return nil, errors.Join(err, rows.Close())
			}
			for index, dimension := range api.UsageDimensions {
				seen[dimension][values[index]] = struct{}{}
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	options := map[string][]string{}
	for dimension, values := range seen {
		options[dimension] = optionValues(values)
	}
	return options, nil
}
