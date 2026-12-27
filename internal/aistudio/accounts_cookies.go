package aistudio

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
)

func (p *AccountPool) ReloadStorageState(accountID string) (StorageState, error) {
	state, _, err := p.ReloadStorageStateWithGeneration(accountID)
	return state, err
}

// ReloadStorageStateWithGeneration 重新读取账户认证状态并原子返回对应的认证版本号
func (p *AccountPool) ReloadStorageStateWithGeneration(accountID string) (StorageState, uint64, error) {
	account, err := p.Account(accountID)
	if err != nil {
		return StorageState{}, 0, err
	}
	p.WaitCookieSaves(account.ID)
	return p.reloadStorageStateWithGeneration(account)
}

// storageStatMatches 报告当前磁盘文件与已缓存元数据是否指向同一未变更文件（含 inode/FileIndex、大小与修改时间）
func storageStatMatches(cached, current os.FileInfo) bool {
	return cached != nil && current != nil &&
		os.SameFile(cached, current) &&
		current.Size() == cached.Size() &&
		current.ModTime().Equal(cached.ModTime())
}

// cachedStorageState 在磁盘 storage-state.json 未变化时返回内存状态，否则经存储锁重读磁盘并同步缓存
func (p *AccountPool) cachedStorageState(account *Account) (StorageState, error) {
	if account.StoragePath == "" {
		p.mu.Lock()
		state := account.StorageState
		p.mu.Unlock()
		return state, nil
	}
	if info, err := os.Stat(account.StoragePath); err == nil {
		p.mu.Lock()
		if storageStatMatches(account.storageStatInfo, info) {
			state := account.StorageState
			p.mu.Unlock()
			return state, nil
		}
		p.mu.Unlock()
	}
	return p.reloadStorageState(account)
}

// reloadStorageState 在账户存储锁内从磁盘读取认证状态并同步到池内缓存；磁盘文件仍与缓存一致时保留内存状态（避免丢弃节流期未落盘的 SIDCC）
func (p *AccountPool) reloadStorageState(account *Account) (StorageState, error) {
	state, _, err := p.reloadStorageStateWithGeneration(account)
	return state, err
}

// reloadStorageStateWithGeneration 在账户存储锁内按磁盘变更同步缓存并在同一次池锁内返回状态与认证版本号
func (p *AccountPool) reloadStorageStateWithGeneration(account *Account) (StorageState, uint64, error) {
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	info, statErr := os.Stat(account.StoragePath)
	if statErr == nil {
		p.mu.Lock()
		if storageStatMatches(account.storageStatInfo, info) {
			state := account.StorageState
			generation := account.authGeneration
			p.mu.Unlock()
			return state, generation, nil
		}
		p.mu.Unlock()
	}
	state, err := LoadStorageState(account.StoragePath)
	if err != nil {
		return StorageState{}, 0, err
	}
	if statErr != nil {
		info = nil
	}
	p.mu.Lock()
	account.StorageState = state
	account.storageStatInfo = info
	generation := account.authGeneration
	p.mu.Unlock()
	return state, generation, nil
}

// ReloadStorageState 在后台的 Cookie 写回完成后重新读取租约内的认证状态
func (l *AccountLease) ReloadStorageState() (StorageState, error) {
	l.pool.WaitCookieSaves(l.account.ID)
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return StorageState{}, fmt.Errorf("账户租约已释放")
	}
	return l.pool.reloadStorageState(l.account)
}

// ReplaceCookies 以固定指纹浏览器当前 Cookie 替换账户持久状态
// 仅轮换 Cookie 变化且距上次落盘不足 rotatingCookieWriteInterval（30s）时跳过写盘
// 租约认证代次落后，或磁盘仍有有效签名 Cookie 而新 Cookie 缺失时跳过覆写
// 依据见 docs/protocol.md「2. SAPISID、Chrome DBSC、Cookie 与账户状态」
func (l *AccountLease) ReplaceCookies(cookies []StateCookie) error {
	if len(cookies) == 0 {
		return nil
	}
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	return l.pool.replaceCookies(l.account, l.authGeneration, cookies)
}

// CookieSaveWait 是读取最新账户 Cookie 与关闭 Worker 前等后台写回完成的上限，长于文件被占用时的重试
// 约束：续签在持有 storageMu 时关闭旧 Worker，写回等的是同一把锁，因此等待必须有上限
const CookieSaveWait = 3 * time.Second

// SaveCookies 在后台把 read 读出的 Cookie 写回租约所属账户，规则见 AccountPool.SaveCookies，取得租约之后账户重新登录过时丢弃
func (l *AccountLease) SaveCookies(read func() (StorageState, error)) {
	l.operation.Lock()
	generation := l.authGeneration
	l.operation.Unlock()
	l.pool.SaveCookies(l.account.ID, generation, read)
}

// SaveCookies 在后台把 read 读出的 Cookie 写回账户，规则见 ReplaceCookiesForGeneration，失败时记日志
// 同一账户的写回依次进行，进行期间再次要求时写完后只再写最后一次；read 在轮到写回时才读，旧 Cookie 不会盖掉新的
func (p *AccountPool) SaveCookies(accountID string, generation uint64, read func() (StorageState, error)) {
	save := func() error {
		state, err := read()
		if err != nil {
			return err
		}
		return p.ReplaceCookiesForGeneration(accountID, generation, state.Cookies)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[accountID]
	if account == nil {
		return
	}
	if account.cookieSaving != nil {
		account.nextCookieSave = save
		return
	}
	saving := make(chan struct{})
	account.cookieSaving = saving
	go func() {
		defer close(saving)
		for save != nil {
			if err := save(); err != nil {
				slog.Warn("页面 Cookie 写回失败", "account", accountID, "error", err)
			}
			p.mu.Lock()
			if save, account.nextCookieSave = account.nextCookieSave, nil; save == nil {
				account.cookieSaving = nil
			}
			p.mu.Unlock()
		}
	}()
}

// WaitCookieSaves 等账户正在后台进行的 Cookie 写回完成，最多 CookieSaveWait
func (p *AccountPool) WaitCookieSaves(accountID string) {
	p.mu.Lock()
	account := p.byID[accountID]
	if account == nil || account.cookieSaving == nil {
		p.mu.Unlock()
		return
	}
	saving := account.cookieSaving
	p.mu.Unlock()
	select {
	case <-saving:
	case <-time.After(CookieSaveWait):
	}
}

// ReplaceCookiesForGeneration 与租约的 ReplaceCookies 相同，用于在没有租约时写回浏览器中变化的 Cookie，认证版本号已不是 generation 时丢弃
func (p *AccountPool) ReplaceCookiesForGeneration(accountID string, generation uint64, cookies []StateCookie) error {
	p.mu.Lock()
	account := p.byID[accountID]
	p.mu.Unlock()
	if account == nil || len(cookies) == 0 {
		return nil
	}
	return p.replaceCookies(account, generation, cookies)
}

// replaceCookies 在 storageMu 内以 cookies 替换账户持久状态中的 Cookie，规则见 AccountLease.ReplaceCookies
// 先更新内存再写盘，写盘失败时之后的读取仍为新 Cookie
func (p *AccountPool) replaceCookies(account *Account, generation uint64, cookies []StateCookie) error {
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	p.mu.Lock()
	stale := p.byID[account.ID] != account || generation != account.authGeneration
	cachedState := account.StorageState
	cachedInfo := account.storageStatInfo
	p.mu.Unlock()
	if stale {
		return nil
	}
	info, statErr := os.Stat(account.StoragePath)
	var state StorageState
	loadedFromDisk := false
	if statErr == nil && len(cachedState.Cookies) > 0 && storageStatMatches(cachedInfo, info) {
		state = cachedState
	} else {
		var err error
		state, err = LoadStorageState(account.StoragePath)
		if err != nil {
			return err
		}
		loadedFromDisk = true
	}
	now := time.Now()
	if hasValidSigningCookies(state, now) && !hasValidSigningCookies(StorageState{Cookies: cookies}, now) {
		return nil
	}
	if !state.needsMarkDeviceBound() && onlyRotatingCookiesChanged(state.Cookies, cookies) {
		if statErr == nil && time.Since(info.ModTime()) < rotatingCookieWriteInterval {
			if loadedFromDisk {
				p.mu.Lock()
				if !storageStatMatches(account.storageStatInfo, info) {
					account.StorageState = state
					account.storageStatInfo = info
				}
				p.mu.Unlock()
			}
			return nil
		}
	}
	hadBound := state.HasBoundSessionCookie()
	state.Cookies = append([]StateCookie(nil), cookies...)
	if hadBound || state.HasBoundSessionCookie() {
		state.MarkDeviceBound()
	}
	p.mu.Lock()
	account.StorageState = state
	account.storageStatInfo = info
	p.mu.Unlock()
	if err := WriteStorageState(account.StoragePath, state); err != nil {
		return err
	}
	writtenInfo, _ := os.Stat(account.StoragePath)
	p.mu.Lock()
	account.storageStatInfo = writtenInfo
	p.mu.Unlock()
	return nil
}

// BindVideoOperation 保存视频任务账户与公开对象元数据
func (l *AccountLease) BindVideoOperation(
	ctx context.Context,
	resourceID string,
	metadata VideoResourceMetadata,
) (ResourceBinding, error) {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return ResourceBinding{}, fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	return l.pool.bindVideoOperation(ctx, resourceID, l.account.ID, metadata)
}

// BindVideoResult 保存视频任务可下载的结果文件并绑定该文件
func (l *AccountLease) BindVideoResult(ctx context.Context, operationID string, fileID string) error {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	return l.pool.bindVideoResult(ctx, strings.TrimSpace(operationID), strings.TrimSpace(fileID), l.account.ID)
}

// VideoOperationBinding 返回当前账户持有的视频任务元数据
func (l *AccountLease) VideoOperationBinding(resourceID string) (ResourceBinding, error) {
	resourceID = strings.TrimSpace(resourceID)
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	if l.pool.byID[l.account.ID] != l.account || l.pool.resources[resourceID] != l.account.ID {
		return ResourceBinding{}, fmt.Errorf("%w: %s", ErrResourceNotFound, resourceID)
	}
	binding, exists := l.account.runtime.Resources[resourceID]
	if !exists || binding.Kind != "video-operation" || binding.Video == nil {
		return ResourceBinding{}, fmt.Errorf("%w: %s", ErrResourceNotFound, resourceID)
	}
	metadata := *binding.Video
	binding.Video = &metadata
	return binding, nil
}

// ReplaceResource 原子替换当前租约账户的单个资源绑定
func (l *AccountLease) ReplaceResource(previousResourceID string, resourceID string, kind string) error {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	return l.pool.replaceResource(previousResourceID, resourceID, l.account.ID, kind)
}

// MergeSetCookieHeaders 将响应 Cookie 合并到账户最新持久状态
func (p *AccountPool) MergeSetCookieHeaders(accountID string, headers []string, requestURL string, now time.Time) error {
	account, err := p.Account(accountID)
	if err != nil {
		return err
	}
	_, err = p.mergeCookiesFor(account, false, 0, []CookieBatch{{RequestURL: requestURL, Headers: headers}}, now)
	return err
}

// MergeSetCookieHeadersForGeneration 仅在账户认证版本号仍等于 expectedGeneration 时把响应 Cookie 合并到账户状态，返回是否已应用
func (p *AccountPool) MergeSetCookieHeadersForGeneration(accountID string, expectedGeneration uint64, headers []string, requestURL string, now time.Time) (bool, error) {
	return p.MergeCookieBatches(accountID, expectedGeneration, []CookieBatch{{RequestURL: requestURL, Headers: headers}}, now)
}

// MergeCookieBatches 与 MergeSetCookieHeadersForGeneration 相同，按顺序合并多个响应的 Cookie 并至多写一次盘
func (p *AccountPool) MergeCookieBatches(accountID string, expectedGeneration uint64, batches []CookieBatch, now time.Time) (bool, error) {
	account, err := p.Account(accountID)
	if err != nil {
		return false, err
	}
	return p.mergeCookiesFor(account, true, expectedGeneration, batches, now)
}

// mergeCookiesFor 在 storageMu 内按顺序合并响应 Set-Cookie 并按需落盘
// 仅轮换 SIDCC 类 Cookie 且距上次落盘不足 rotatingCookieWriteInterval（30s）时仅更新内存，磁盘未变时复用内存状态
// checkGeneration 为真且账户已替换或认证代次落后时跳过写回并返回 applied=false
func (p *AccountPool) mergeCookiesFor(account *Account, checkGeneration bool, expectedGeneration uint64, batches []CookieBatch, now time.Time) (bool, error) {
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	if checkGeneration {
		p.mu.Lock()
		stale := p.byID[account.ID] != account || account.authGeneration != expectedGeneration
		p.mu.Unlock()
		if stale {
			return false, nil
		}
	}
	info, statErr := os.Stat(account.StoragePath)
	var state StorageState
	var cachedInfo os.FileInfo
	p.mu.Lock()
	if statErr == nil && storageStatMatches(account.storageStatInfo, info) {
		state = account.StorageState
		cachedInfo = account.storageStatInfo
	}
	p.mu.Unlock()
	if cachedInfo == nil {
		loaded, err := LoadStorageState(account.StoragePath)
		if err != nil {
			return false, err
		}
		state = loaded
		if statErr == nil {
			cachedInfo = info
		}
	}
	before := state.Cookies
	hadBound := state.HasBoundSessionCookie()
	for _, batch := range batches {
		if err := state.MergeSetCookieHeaders(batch.Headers, batch.RequestURL, now); err != nil {
			return false, err
		}
	}
	markedBound := (hadBound || state.HasBoundSessionCookie()) && state.MarkDeviceBound()
	writeDisk := true
	if !markedBound && onlyRotatingCookiesChanged(before, state.Cookies) {
		if statErr == nil && time.Since(info.ModTime()) < rotatingCookieWriteInterval {
			writeDisk = false
		}
	}
	if writeDisk {
		if err := WriteStorageState(account.StoragePath, state); err != nil {
			return false, err
		}
		cachedInfo, _ = os.Stat(account.StoragePath)
	}
	p.mu.Lock()
	account.StorageState = state
	account.storageStatInfo = cachedInfo
	p.mu.Unlock()
	return true, nil
}

// StorageStateSnapshot 返回账户最新认证状态（磁盘变更时自动重载）与当前认证版本号，账户不存在时 ok 为 false
func (p *AccountPool) StorageStateSnapshot(accountID string) (StorageState, uint64, bool) {
	account, err := p.Account(accountID)
	if err != nil {
		return StorageState{}, 0, false
	}
	p.WaitCookieSaves(account.ID)
	_, _ = p.cachedStorageState(account)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byID[account.ID] != account {
		return StorageState{}, 0, false
	}
	return account.StorageState, account.authGeneration, true
}

// MarkDeviceBound 持久化账户的设备绑定会话标记并同步到池内缓存，已带 Chrome OAuth 材料或已标记时直接返回
func (p *AccountPool) MarkDeviceBound(accountID string) error {
	account, err := p.Account(accountID)
	if err != nil {
		return err
	}
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	info, statErr := os.Stat(account.StoragePath)
	var state StorageState
	var matched bool
	p.mu.Lock()
	if statErr == nil && storageStatMatches(account.storageStatInfo, info) {
		state = account.StorageState
		matched = true
	}
	p.mu.Unlock()
	if !matched {
		loaded, err := LoadStorageState(account.StoragePath)
		if err != nil {
			return err
		}
		state = loaded
	}
	if !state.MarkDeviceBound() {
		return nil
	}
	if err := WriteStorageState(account.StoragePath, state); err != nil {
		return err
	}
	writtenInfo, _ := os.Stat(account.StoragePath)
	p.mu.Lock()
	account.StorageState = state
	account.storageStatInfo = writtenInfo
	p.mu.Unlock()
	return nil
}

// MergeSetCookieHeaders 将响应 Cookie 合并到账户最新持久状态，租约认证版本号落后于最新认证刷新时跳过写回
func (l *AccountLease) MergeSetCookieHeaders(headers []string, requestURL string, now time.Time) error {
	_, err := l.MergeSetCookieHeadersChecked(headers, requestURL, now)
	return err
}

// MergeSetCookieHeadersChecked 将响应 Cookie 合并到账户最新持久状态并返回是否已应用，租约认证版本号落后时跳过并返回 false
func (l *AccountLease) MergeSetCookieHeadersChecked(headers []string, requestURL string, now time.Time) (bool, error) {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return false, fmt.Errorf("账户租约已释放")
	}
	return l.pool.mergeCookiesFor(l.account, true, l.authGeneration, []CookieBatch{{RequestURL: requestURL, Headers: headers}}, now)
}

// Release 归还账户槽位并按需释放文件锁，存在未结束的 Retain 时推迟到最后一次释放生效
func (l *AccountLease) Release() error {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.holds > 0 {
		l.releaseDeferred = true
		return nil
	}
	l.releaseLocked()
	return l.err
}

// ProofDone 记录生成租约已取完 proof，账户不再为它排队取 proof
func (l *AccountLease) ProofDone() {
	l.pool.mu.Lock()
	l.finishProofLocked()
	l.pool.mu.Unlock()
}

// AfterSend 登记租约的受保护请求发完后在后台执行一次的 run，没有发出就归还时不执行
func (l *AccountLease) AfterSend(run func()) {
	l.pool.mu.Lock()
	l.afterSend = run
	l.pool.mu.Unlock()
}

// Sent 在租约的受保护请求发完时由运行时调用，在后台执行 AfterSend 登记的 run，只执行一次
func (l *AccountLease) Sent() {
	l.pool.mu.Lock()
	run := l.afterSend
	l.afterSend = nil
	l.pool.mu.Unlock()
	if run != nil {
		go run()
	}
}

// finishProofLocked 结束租约对账户 pendingProofs 的计数，调用方持有 pool.mu
func (l *AccountLease) finishProofLocked() {
	if l.proofPending {
		l.proofPending = false
		l.account.pendingProofs--
	}
}

// WithoutPendingProofs 返回 accountIDs 中没有生成租约在等待或生成 proof 的账户，保持原顺序
func (p *AccountPool) WithoutPendingProofs(accountIDs []string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	idle := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		if account := p.byID[accountID]; account == nil || account.pendingProofs == 0 {
			idle = append(idle, accountID)
		}
	}
	return idle
}

// Retain 让租约在返回的函数调用前保持占用，期间的 Release 推迟到该函数调用时生效
func (l *AccountLease) Retain() func() error {
	l.operation.Lock()
	l.holds++
	l.operation.Unlock()
	return func() error {
		l.operation.Lock()
		defer l.operation.Unlock()
		l.holds--
		if l.holds == 0 && l.releaseDeferred {
			l.releaseLocked()
		}
		return l.err
	}
}

// AfterRelease 在租约归还后于后台执行 run，租约已归还时立即在后台执行
func (l *AccountLease) AfterRelease(run func()) {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		go run()
		return
	}
	l.afterRelease = append(l.afterRelease, run)
}

// releaseLocked 归还租约占用的账户名额并在后台执行 afterRelease，调用方持有 operation，已归还时不重复归还
func (l *AccountLease) releaseLocked() {
	if l.released {
		return
	}
	l.released = true
	for _, run := range l.afterRelease {
		go run()
	}
	l.afterRelease = nil
	l.pool.mu.Lock()
	l.finishProofLocked()
	if l.exclusive {
		l.account.exclusive = false
	} else if l.account.active > 0 {
		l.account.active--
	}
	if l.channel == ChannelAssistant && !l.assistantDone {
		l.account.assistantBusy = false
	}
	if l.account.active == 0 && !l.account.exclusive && l.account.authRefreshers == 0 && l.account.leaseLock != nil {
		if err := l.account.leaseLock.Unlock(); err != nil {
			l.err = err
		}
		l.account.leaseLock = nil
	}
	l.pool.notifyLocked()
	l.pool.mu.Unlock()
}

// SetCatalog 替换账户的权益等级与实时模型目录
