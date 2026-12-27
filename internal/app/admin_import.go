package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/chromeauth"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/Mag1cFall/AIStudio2API/internal/egress"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// CreateAccount 以隔离 Camoufox 登录新增账户：登录即经 accountCommit 落盘，随后在窗口内流式核对验证状态
func (admin *runtimeAdmin) CreateAccount(ctx context.Context, input api.AccountCreateInput, view *camoufoxnative.LiveView) (_ api.AdminAccount, err error) {
	accountConfig := aistudio.DefaultAccountConfig("")
	accountConfig.Proxy = strings.TrimSpace(input.Proxy)
	timezone, err := accountTimezone(input.Timezone)
	if err != nil {
		return api.AdminAccount{}, invalidAccount(err)
	}
	if err := config.ValidateProxy(accountConfig.Proxy); err != nil {
		return api.AdminAccount{}, invalidAccount(err)
	}
	environment := admin.accountEnvironment(ctx, admin.effectiveProxy(accountConfig.Proxy), input.Locale, timezone)()
	accountConfig.Locale, accountConfig.Timezone = environment.Locale, environment.Timezone
	directory, cleanupLoginDir, err := camoufoxnative.CreateLoginTempDir()
	if err != nil {
		return api.AdminAccount{}, err
	}
	defer func() { _ = cleanupLoginDir() }()
	startedAt := time.Now()
	defer func() {
		if err != nil {
			admin.requests.logStage("auth", "ERROR", api.LogStage{Name: "账户添加", State: "failed"}, "账户添加失败", "duration", time.Since(startedAt), "error", err)
		}
	}()
	admin.requests.logStage("auth", "INFO", api.LogStage{Name: "账户添加", Step: 1, Steps: 3}, "等待隔离登录")
	api.ReportTaskStep(ctx, api.TaskStepLogin)
	var savedID string
	var savedLabel string
	saveAccount := func(saveCtx context.Context, logged aistudio.IsolatedLoginResult) (*runtimeAdmin, *aistudio.Account, error) {
		if logged.DriveError != "" {
			admin.requests.logStage("auth", "WARN", api.LogStage{Name: "账户添加"}, "Drive 授权失败", "error", logged.DriveError)
		}
		admin.requests.logStage("auth", "INFO", api.LogStage{Name: "账户添加", Step: 2, Steps: 3}, "保存认证状态")
		api.ReportTaskStep(ctx, api.TaskStepSaving)
		if _, authErr := aistudio.NewSigner().Authorization(logged.StorageState); authErr != nil {
			return nil, nil, fmt.Errorf("认证状态无法用于 AI Studio: %w", authErr)
		}
		accountConfig.Label = logged.Email
		if valErr := accountConfig.Validate(); valErr != nil {
			return nil, nil, invalidAccount(valErr)
		}
		target, done := admin.accountCommit()
		account, upsertErr := target.upsertAccount(saveCtx, accountConfig.Label, accountConfig, logged.StorageState, directory)
		done()
		if upsertErr != nil {
			return nil, nil, upsertErr
		}
		return target, account, nil
	}
	window := &windowCheck{}
	result, err := admin.login.Login(ctx, aistudio.IsolatedLoginRequest{
		Directory: directory,
		Proxy:     admin.effectiveProxy(accountConfig.Proxy),
		Locale:    accountConfig.Locale,
		Timezone:  accountConfig.Timezone,
		View:      view,
		OnLoggedIn: func(saveCtx context.Context, logged aistudio.IsolatedLoginResult) error {
			target, account, saveErr := saveAccount(saveCtx, logged)
			if saveErr != nil {
				return saveErr
			}
			savedID, savedLabel = account.ID, account.Config.Label
			api.ReportTaskLabel(ctx, savedLabel)
			target.publishRuntimeSnapshot(target.lifecycle)
			return nil
		},
		CheckVerification: func(checkCtx context.Context, updated aistudio.StorageState) (bool, error) {
			if savedID == "" {
				return false, nil
			}
			return window.check(func() (bool, error) {
				return admin.checkAccountVerification(checkCtx, api.LogStage{Name: "账户添加", Step: 3, Steps: 3}, savedLabel, savedID, updated)
			})
		},
		OnVerifyStep: func(step string) { window.step(ctx, step) },
	})
	if err != nil {
		return api.AdminAccount{}, err
	}
	if result.CloseError != "" {
		admin.requests.logStage(cmp.Or(savedLabel, "auth"), "WARN", api.LogStage{Name: "账户添加"}, "关闭 Camoufox 失败", "error", result.CloseError)
	}
	var created api.AdminAccount
	if result.Saved {
		if result.VerificationError != "" {
			admin.requests.logStage(savedLabel, "WARN", api.LogStage{Name: "账户添加"}, "账户验证核对失败", "error", result.VerificationError)
		} else if result.VerificationPending && savedID != "" && ctx.Err() == nil {
			reportAccountVerifyStep(ctx, "verifying")
			_, _ = admin.checkAccountVerification(ctx, api.LogStage{Name: "账户添加", Step: 3, Steps: 3}, savedLabel, savedID, aistudio.StorageState{})
		}
		target, done := admin.accountCommit()
		created, err = target.account(savedID)
		done()
	} else {
		var target *runtimeAdmin
		var account *aistudio.Account
		target, account, err = saveAccount(ctx, result)
		if err == nil {
			created, err = target.verifiedAccount(account)
		}
	}
	if err != nil {
		return api.AdminAccount{}, err
	}
	admin.requests.logStage(cmp.Or(savedLabel, "auth"), "INFO", api.LogStage{Name: "账户添加", State: "completed"}, "账户添加完成", "account", created.Label, "duration", time.Since(startedAt))
	admin.emitAccountSaved(ctx, created.ID)
	return created, nil
}

func (admin *runtimeAdmin) ChromeImportProfiles(context.Context) ([]api.ChromeImportProfile, error) {
	root, err := chromeauth.DefaultChromeRoot()
	if err != nil {
		return nil, err
	}
	accounts, err := chromeauth.Discover(root)
	if err != nil {
		return nil, err
	}
	recorded, err := admin.store.RestrictedImports()
	if err != nil {
		return nil, err
	}
	profiles := chromeImportProfiles(accounts, admin.accountIDs(), recorded)
	return enrichChromeImportProfiles(profiles, admin.pool.Status()), nil
}

// enrichChromeImportProfiles 为已存在于账户池的 Chrome 候选补上已导入标记与已知权益
func enrichChromeImportProfiles(profiles []api.ChromeImportProfile, statuses []aistudio.AccountStatus) []api.ChromeImportProfile {
	existing := make(map[string]aistudio.AccountStatus, len(statuses))
	for _, status := range statuses {
		existing[strings.ToLower(strings.TrimSpace(status.ID))] = status
	}
	for index := range profiles {
		status, ok := existing[strings.ToLower(strings.TrimSpace(profiles[index].Email))]
		if !ok {
			continue
		}
		profiles[index].Imported = true
		if status.BenefitTier != "" && status.BenefitTier != "Unknown" {
			profiles[index].BenefitTier = status.BenefitTier
		}
	}
	return profiles
}

// CheckChromeImportTiers 按需并发查询选中本机 Chrome 账号的 AI Studio 权益，每完成一个即通过 emit 回调输出
func (admin *runtimeAdmin) CheckChromeImportTiers(ctx context.Context, input api.ChromeTierCheckInput, emit func(api.ChromeProfileTier)) error {
	root, err := chromeauth.DefaultChromeRoot()
	if err != nil {
		return err
	}
	proxyURL := admin.effectiveProxy(input.Proxy)
	return chromeauth.CheckProfileTiers(ctx, chromeauth.ImportOptions{
		ChromeRoot: root, Proxy: proxyURL, AccountIDs: input.AccountIDs,
	}, func(result chromeauth.ProfileTierResult) {
		if emit != nil {
			emit(api.ChromeProfileTier{
				ID:          result.ID,
				BenefitTier: result.BenefitTier,
				Restricted:  result.Restricted,
				Error:       result.Error,
			})
		}
	})
}

// chromeImportProfiles 返回可导入的 Chrome 账户，已导入且未受限的账户不列出，服务受限的已导入账户与导入时被拒绝的账户带受限原因
func chromeImportProfiles(accounts []chromeauth.Account, existing map[string]string, recorded map[string]string) []api.ChromeImportProfile {
	seen := make(map[string]struct{}, len(accounts))
	profiles := make([]api.ChromeImportProfile, 0, len(accounts))
	for _, account := range accounts {
		email := strings.ToLower(strings.TrimSpace(account.Email))
		if !account.Importable || email == "" {
			continue
		}
		restricted, exists := existing[email]
		if _, duplicate := seen[email]; duplicate || exists && restricted == "" {
			continue
		}
		seen[email] = struct{}{}
		profiles = append(profiles, api.ChromeImportProfile{
			ID: account.ID, Profile: account.Profile, DisplayName: account.DisplayName, Email: email,
			Restricted: cmp.Or(restricted, recorded[email]),
		})
	}
	return profiles
}

// restrictedChromeSelection 在 Chrome 认证交换之前拒绝所选账户中服务受限的已导入账户与导入时被记下服务受限的账户
func restrictedChromeSelection(accounts []chromeauth.Account, ids []string, existing map[string]string, recorded map[string]string) error {
	for _, account := range accounts {
		if !slices.ContainsFunc(ids, func(id string) bool { return strings.EqualFold(strings.TrimSpace(id), account.ID) }) {
			continue
		}
		email := strings.ToLower(strings.TrimSpace(account.Email))
		if reason := cmp.Or(existing[email], recorded[email]); reason != "" {
			return accountRestricted(email, reason)
		}
	}
	return nil
}

// browserDebugReadTimeout 是扫描单个本机远程调试浏览器读取 Cookie 的最长时间
const browserDebugReadTimeout = 15 * time.Second

// CookieBrowsers 扫描本机开启远程调试的浏览器，读取 Cookie 并经 proxy 识别各会话登录的 AI Studio 账户
// 每个会话账户返回一项；proxy 为空时使用默认出口，单浏览器读取超时为 browserDebugReadTimeout
func (admin *runtimeAdmin) CookieBrowsers(ctx context.Context, proxy string) ([]api.CookieBrowser, error) {
	addresses, err := chromeauth.DebugAddresses(ctx)
	if err != nil {
		admin.requests.log("auth", "ERROR", "查找本机调试浏览器失败", "error", err)
		return nil, err
	}
	statuses := admin.pool.Status()
	browsers := make([][]api.CookieBrowser, len(addresses))
	var group sync.WaitGroup
	for index, address := range addresses {
		group.Go(func() {
			browser := api.CookieBrowser{Address: address}
			readCtx, cancel := context.WithTimeout(ctx, browserDebugReadTimeout)
			source, err := chromeauth.ReadBrowserCookies(readCtx, address)
			cancel()
			browser.Browser = source.Product
			if err != nil {
				browser.Error = err.Error()
				browsers[index] = []api.CookieBrowser{browser}
				return
			}
			accounts, err := admin.readCookieBrowser(ctx, &browser, proxy, source.Cookies)
			browser.SignedOut = errors.Is(err, chromeauth.ErrSignedOut) || errors.Is(err, aistudio.ErrLoginCookieMissing)
			if err != nil && !browser.SignedOut {
				browser.Error = err.Error()
			}
			browsers[index] = cookieAccountEntries(browser, accounts, statuses)
		})
	}
	group.Wait()
	return append([]api.CookieBrowser{}, slices.Concat(browsers...)...), nil
}

// readCookieBrowser 解析调试浏览器的 Cookie 文本，经 proxy 识别其中各会话登录 AI Studio 的账户
func (admin *runtimeAdmin) readCookieBrowser(ctx context.Context, browser *api.CookieBrowser, proxy, cookies string) ([]chromeauth.CookieAccount, error) {
	state, err := aistudio.ParseCookieText(cookies)
	if err != nil {
		return nil, err
	}
	browser.DeviceBound = state.DeviceBoundSession()
	return chromeauth.DiscoverCookieAccounts(ctx, &state, admin.effectiveProxy(proxy))
}

// DiscoverCookieAccounts 解析粘贴的 Cookie，返回其中各会话登录 AI Studio 的账户
func (admin *runtimeAdmin) DiscoverCookieAccounts(ctx context.Context, input api.CookieImportInput) ([]api.CookieBrowser, error) {
	state, err := aistudio.ParseCookieText(input.Cookies)
	if err != nil {
		return nil, &adminOperationError{status: http.StatusBadRequest, code: "invalid_cookies", message: err.Error()}
	}
	effectiveProxy := admin.effectiveProxy(input.Proxy)
	accounts, err := chromeauth.DiscoverCookieAccounts(ctx, &state, effectiveProxy)
	if errors.Is(err, chromeauth.ErrSignedOut) {
		return nil, &adminOperationError{status: http.StatusBadRequest, code: "signed_out", message: err.Error()}
	}
	if err != nil {
		admin.requests.log("auth", "ERROR", "识别 Cookie 中的账户失败", "error", err)
		return nil, invalidAccount(err)
	}
	return cookieAccountEntries(api.CookieBrowser{DeviceBound: state.DeviceBoundSession()}, accounts, admin.pool.Status()), nil
}

// cookieAccountEntries 以 template 为模板为每个会话账户生成一项，无账户时仅返回 template
// 按账户池 statuses 标记已导入、需重新登录与服务受限状态，并补齐已知权益
func cookieAccountEntries(template api.CookieBrowser, accounts []chromeauth.CookieAccount, statuses []aistudio.AccountStatus) []api.CookieBrowser {
	if len(accounts) == 0 {
		return []api.CookieBrowser{template}
	}
	existing := make(map[string]aistudio.AccountStatus, len(statuses))
	for _, status := range statuses {
		existing[strings.ToLower(strings.TrimSpace(status.ID))] = status
	}
	entries := make([]api.CookieBrowser, len(accounts))
	for index, account := range accounts {
		entry := template
		entry.Email, entry.AuthUser, entry.Restricted, entry.BenefitTier = account.Email, account.AuthUser, account.Restricted, account.BenefitTier
		if status, imported := existing[account.Email]; imported {
			entry.Imported, entry.SignInRequired = true, status.State == aistudio.AccountAuthRequired
			if entry.BenefitTier == "" && status.BenefitTier != "" && status.BenefitTier != "Unknown" {
				entry.BenefitTier = status.BenefitTier
			}
			if status.State == aistudio.AccountRestricted && status.Message != "" {
				entry.Restricted = status.Message
			}
		}
		entries[index] = entry
	}
	return entries
}

// accountIDs 返回已导入且不需要重新登录的账户小写 ID 与其服务受限的原因，没有受限时原因为空
func (admin *runtimeAdmin) accountIDs() map[string]string {
	existing := make(map[string]string)
	for _, status := range admin.pool.Status() {
		if status.State == aistudio.AccountAuthRequired {
			continue
		}
		restricted := ""
		if status.State == aistudio.AccountRestricted {
			restricted = status.Message
		}
		existing[strings.ToLower(strings.TrimSpace(status.ID))] = restricted
	}
	return existing
}

// checkAccountAccess 在导入前校验账户未服务受限并探测 AI Studio 页面访问，返回页面登录邮箱
// Google 拒绝访问时返回说明错误；属 ErrServiceRestricted 时另将受限原因持久化到账户根目录
func (admin *runtimeAdmin) checkAccountAccess(ctx context.Context, email string, state *aistudio.StorageState, proxy string, authUser int) (string, error) {
	return admin.checkAccountAccessWith(email, nil, func() (string, error) {
		return admin.checkAccess(ctx, state, proxy, authUser)
	})
}

func (admin *runtimeAdmin) checkAccountAccessWith(email string, recordMu *sync.Mutex, run func() (string, error)) (string, error) {
	if restricted := admin.accountIDs()[strings.ToLower(email)]; restricted != "" {
		return "", accountRestricted(email, restricted)
	}
	signedIn, err := run()
	if denial := aistudio.RestrictionDenial(err); denial != nil {
		if !errors.Is(denial, camoufoxnative.ErrServiceRestricted) {
			return "", accountRestricted(email, denial.Error())
		}
		if recordMu != nil {
			recordMu.Lock()
			defer recordMu.Unlock()
		}
		return "", errors.Join(accountRestricted(email, denial.Error()), admin.store.RecordRestrictedImport(email, denial.Error()))
	}
	return signedIn, err
}

func accountRestricted(email string, reason string) error {
	return &adminOperationError{status: http.StatusForbidden, code: "account_restricted", message: fmt.Sprintf("%s 服务受限，未导入：%s", email, reason)}
}

// ImportChromeAccountBatch 在单次管理任务中复用一次账号发现、主密钥、出口环境与官网公共头，并发（最多 chromeauth.MaxImportConcurrency 路）导入所选 Chrome 账号
// 单个账户失败仅标记对应条目为 failed，其余账户照常完成并保存
func (admin *runtimeAdmin) ImportChromeAccountBatch(ctx context.Context, input api.ChromeImportInput, update func(index int, change func(*api.AccountTaskItem))) {
	failAll := func(err error) {
		code := apiErrorCode(err)
		msg := err.Error()
		for index := range input.AccountIDs {
			update(index, func(item *api.AccountTaskItem) {
				item.Step, item.Note = "", ""
				item.State, item.Code, item.Error = "failed", code, msg
			})
		}
	}
	if len(input.AccountIDs) == 0 {
		return
	}
	root, err := chromeauth.DefaultChromeRoot()
	if err != nil {
		failAll(err)
		return
	}
	accountProxy := strings.TrimSpace(input.Proxy)
	timezone, err := accountTimezone(input.Timezone)
	if err != nil {
		failAll(invalidAccount(err))
		return
	}
	effectiveProxy := admin.effectiveProxy(accountProxy)
	session, err := chromeauth.OpenSession(root)
	if err != nil {
		failAll(err)
		return
	}
	recorded, err := admin.store.RestrictedImports()
	if err != nil {
		failAll(err)
		return
	}
	existing := admin.accountIDs()
	environment := sync.OnceValue(admin.accountEnvironment(ctx, effectiveProxy, input.Locale, timezone))
	getVerifier := chromeauth.NewLazyVerifier(ctx, effectiveProxy)
	var group sync.WaitGroup
	jobs := make(chan int, len(input.AccountIDs))
	for index := range input.AccountIDs {
		jobs <- index
	}
	close(jobs)
	var saveMu sync.Mutex
	seen := make(map[string]struct{}, len(input.AccountIDs))
	for range min(chromeauth.MaxImportConcurrency, len(input.AccountIDs)) {
		group.Go(func() {
			for index := range jobs {
				if ctx.Err() != nil {
					return
				}
				startedAt := time.Now()
				accountID := input.AccountIDs[index]
				update(index, func(item *api.AccountTaskItem) {
					item.State = "running"
					item.Step = api.TaskStepReading
				})
				account, err := admin.importSingleChromeAccount(ctx, session, accountID, accountProxy, effectiveProxy, existing, recorded, environment, getVerifier, &saveMu, seen, func(step string) {
					update(index, func(item *api.AccountTaskItem) { item.Step = step })
				})
				if err != nil {
					admin.requests.logStage("auth", "ERROR", api.LogStage{Name: "账户导入", State: "failed"}, "账户导入失败", "duration", time.Since(startedAt), "error", err)
					code := apiErrorCode(err)
					update(index, func(item *api.AccountTaskItem) {
						item.Step, item.Note = "", ""
						item.State, item.Code, item.Error = "failed", code, err.Error()
					})
					continue
				}
				admin.requests.logStage(account.Label, "INFO", api.LogStage{Name: "账户导入", State: "completed"}, "Chrome 账户已导入", "duration", time.Since(startedAt))
				admin.emitAccountSaved(ctx, account.ID)
				update(index, func(item *api.AccountTaskItem) {
					item.Step, item.Note = "", ""
					item.State, item.Label = "done", account.Label
				})
			}
		})
	}
	group.Wait()
}

func apiErrorCode(err error) string {
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) {
		return coded.ErrorCode()
	}
	return ""
}

func (admin *runtimeAdmin) importSingleChromeAccount(
	ctx context.Context,
	session *chromeauth.Session,
	accountID string,
	accountProxy string,
	effectiveProxy string,
	existing map[string]string,
	recorded map[string]string,
	environment func() egress.Exit,
	getVerifier func() (*chromeauth.Verifier, error),
	saveMu *sync.Mutex,
	seen map[string]struct{},
	reportStep func(string),
) (api.AdminAccount, error) {
	if err := restrictedChromeSelection(session.Accounts(), []string{accountID}, existing, recorded); err != nil {
		return api.AdminAccount{}, err
	}
	selected, err := session.SelectAccounts(chromeauth.ImportOptions{AccountIDs: []string{accountID}})
	if err != nil {
		return api.AdminAccount{}, err
	}
	result, err := session.ImportAccount(ctx, effectiveProxy, selected[0])
	if err != nil {
		return api.AdminAccount{}, err
	}
	email := strings.ToLower(strings.TrimSpace(result.Email))
	saveMu.Lock()
	_, duplicate := seen[email]
	if !duplicate {
		seen[email] = struct{}{}
	}
	saveMu.Unlock()
	if duplicate {
		return api.AdminAccount{}, invalidAccount(fmt.Errorf("Chrome 账号重复: %s", email))
	}
	reportStep(api.TaskStepChecking)
	if _, err := aistudio.NewSigner().Authorization(result.State); err != nil {
		return api.AdminAccount{}, fmt.Errorf("认证状态无法用于 AI Studio: %w", err)
	}
	verifier, err := getVerifier()
	if err != nil {
		return api.AdminAccount{}, err
	}
	if _, err := admin.checkAccountAccessWith(email, saveMu, func() (string, error) {
		return verifier.CheckAccess(ctx, &result.State, 0)
	}); err != nil {
		return api.AdminAccount{}, err
	}
	exit := environment()
	accountConfig := aistudio.DefaultAccountConfig(email)
	accountConfig.Note = aistudio.TruncateAccountNote(result.DisplayName)
	accountConfig.Proxy = accountProxy
	accountConfig.Locale, accountConfig.Timezone = exit.Locale, exit.Timezone
	if err := accountConfig.Validate(); err != nil {
		return api.AdminAccount{}, invalidAccount(err)
	}
	reportStep(api.TaskStepSaving)
	saveMu.Lock()
	target, done := admin.accountCommit()
	account, err := target.upsertAccount(ctx, accountConfig.Label, accountConfig, result.State, "")
	done()
	saveMu.Unlock()
	if err != nil {
		return api.AdminAccount{}, err
	}
	return target.verifiedAccount(account)
}

// ImportAccountState 导入远程配对上传或 Cookie 导入的认证状态与 Camoufox 指纹
// 未给标签时以第 auth_user 个会话登录邮箱为标签；携带 RenewalToken 且账户已存在时返回 409 冲突
func (admin *runtimeAdmin) ImportAccountState(ctx context.Context, input api.AccountStateInput) (_ api.AdminAccount, err error) {
	startedAt := time.Now()
	label := strings.TrimSpace(input.Label)
	stage := admin.importStage(ctx, func() string { return label })
	defer func() {
		if err != nil {
			stage("ERROR", api.LogStage{State: "failed"}, "账户导入失败", "duration", time.Since(startedAt), "error", err)
		}
	}()
	timezone, err := accountTimezone(input.Timezone)
	if err != nil {
		return api.AdminAccount{}, invalidAccount(err)
	}
	environment := admin.accountEnvironment(ctx, admin.effectiveProxy(input.Proxy), input.Locale, timezone)
	stage("INFO", api.LogStage{Step: 1, Steps: 2}, "检查 AI Studio 访问")
	api.ReportTaskStep(ctx, api.TaskStepChecking)
	if label == "" {
		verification, err := chromeauth.VerifyAuthUser(ctx, &input.StorageState, admin.effectiveProxy(input.Proxy), input.AuthUser)
		if errors.Is(err, chromeauth.ErrSignedOut) {
			return api.AdminAccount{}, &adminOperationError{status: http.StatusBadRequest, code: "signed_out", message: err.Error()}
		}
		if denial := aistudio.RestrictionDenial(err); denial != nil {
			return api.AdminAccount{}, accountRestricted(fmt.Sprintf("u/%d", input.AuthUser), denial.Error())
		}
		if err != nil {
			return api.AdminAccount{}, invalidAccount(err)
		}
		label = strings.ToLower(verification.Email)
	}
	accountConfig := aistudio.DefaultAccountConfig(label)
	accountConfig.Note = aistudio.TruncateAccountNote(input.Note)
	accountConfig.AuthUser = input.AuthUser
	accountConfig.Proxy = strings.TrimSpace(input.Proxy)
	exit := environment()
	accountConfig.Locale, accountConfig.Timezone = exit.Locale, exit.Timezone
	if err := accountConfig.Validate(); err != nil {
		return api.AdminAccount{}, invalidAccount(err)
	}
	if err := input.StorageState.Validate(); err != nil {
		return api.AdminAccount{}, invalidAccount(err)
	}
	if _, err := aistudio.NewSigner().Authorization(input.StorageState); err != nil {
		return api.AdminAccount{}, invalidAccount(fmt.Errorf("认证状态无法用于 AI Studio: %w", err))
	}
	if input.RenewalToken == "" && input.StorageState.HasBoundSessionCookie() {
		input.StorageState.MarkDeviceBound()
	}
	email := accountConfig.Label
	if extension, exists, err := input.StorageState.AuthExtension(); err != nil {
		return api.AdminAccount{}, invalidAccount(err)
	} else if exists && strings.TrimSpace(extension.Source.Email) != "" {
		email = extension.Source.Email
	}
	signedIn, err := admin.checkAccountAccess(ctx, email, &input.StorageState, admin.effectiveProxy(input.Proxy), input.AuthUser)
	if err != nil {
		return api.AdminAccount{}, err
	}
	if !strings.EqualFold(signedIn, email) {
		return api.AdminAccount{}, invalidAccount(fmt.Errorf("登录邮箱与账户不一致: %s", signedIn))
	}
	fingerprintDirectory := ""
	if len(input.Fingerprint) != 0 {
		directory, err := os.MkdirTemp("", "aistudio2api-pairing-*")
		if err != nil {
			return api.AdminAccount{}, fmt.Errorf("创建配对指纹目录: %w", err)
		}
		defer os.RemoveAll(directory)
		if err := os.WriteFile(filepath.Join(directory, "camoufox-fingerprint.json"), input.Fingerprint, 0o600); err != nil {
			return api.AdminAccount{}, fmt.Errorf("写入配对指纹: %w", err)
		}
		fingerprintDirectory = directory
	}
	label = email
	stage("INFO", api.LogStage{Step: 2, Steps: 2}, "保存账户")
	api.ReportTaskStep(ctx, api.TaskStepSaving)
	target, done := admin.accountCommit()
	if existing := target.accountID(email); existing != "" && input.RenewalToken != "" {
		done()
		return api.AdminAccount{}, &adminOperationError{
			status: http.StatusConflict, code: "account_exists", message: "账户已存在: " + existing,
		}
	}
	account, err := target.upsertAccount(ctx, email, accountConfig, input.StorageState, fingerprintDirectory)
	if err == nil {
		if input.RenewalToken != "" {
			err = target.savePairingRenewal(account.ID, input.RenewalToken)
		} else {
			_ = removePairingRenewal(account.Directory)
		}
	}
	done()
	if err != nil {
		return api.AdminAccount{}, err
	}
	stage("INFO", api.LogStage{State: "completed"}, "认证状态账户已导入", "duration", time.Since(startedAt))
	imported, verifyErr := target.verifiedAccount(account)
	if verifyErr == nil {
		target.emitAccountSaved(ctx, imported.ID)
	}
	return imported, verifyErr
}

// importStage 返回写“账户导入”阶段日志的函数：账户任务中以正在处理的账户为来源，其余调用以 auth 为来源并在 accounts 非空时附上账户
func (admin *runtimeAdmin) importStage(ctx context.Context, accounts func() string) func(level string, stage api.LogStage, message string, attrs ...any) {
	source := cmp.Or(api.TaskLabel(ctx), "auth")
	return func(level string, stage api.LogStage, message string, attrs ...any) {
		stage.Name = "账户导入"
		if label := accounts(); source == "auth" && label != "" {
			attrs = append([]any{"account", label}, attrs...)
		}
		admin.requests.logStage(source, level, stage, message, attrs...)
	}
}

// syncedAccount 在后台同步账户模型目录并立即返回账户，新增、导入、登录与启用在提交结束后调用；同步期间账户显示同步阶段，模型与权益经管理事件推送到账户行
func (admin *runtimeAdmin) syncedAccount(account *aistudio.Account) (api.AdminAccount, error) {
	admin.cancelTransition(account.ID)
	admin.startTransition(account.ID, aistudio.AccountSyncing, func(ctx context.Context) {
		admin.syncAccountModelCatalog(ctx, account)
	})
	return admin.account(account.ID)
}

// upsertAccount 在 id 对应的账户已存在时就地更新其认证状态并保留运行态资源绑定（原备注为空时才填入默认备注），否则以 accountConfig 新增账户
func (admin *runtimeAdmin) upsertAccount(
	ctx context.Context,
	id string,
	accountConfig aistudio.AccountConfig,
	state aistudio.StorageState,
	fingerprintDirectory string,
) (*aistudio.Account, error) {
	if existing := admin.accountID(id); existing != "" {
		return admin.updateImportedAccount(ctx, existing, accountConfig.AuthUser, accountConfig.Note, state, fingerprintDirectory)
	}
	return admin.addAccount(accountConfig, state, fingerprintDirectory)
}

// accountID 返回与 id 不区分大小写相同的已有账户 ID，没有时为空
func (admin *runtimeAdmin) accountID(id string) string {
	for _, status := range admin.pool.Status() {
		if strings.EqualFold(status.ID, strings.TrimSpace(id)) {
			return status.ID
		}
	}
	return ""
}

// updateImportedAccount 就地替换已有账户的 Cookie、认证材料与会话序号并重置 Worker
// 保留 runtime-state.json 中的文件资源绑定与模型资格，仅在原备注为空时补填 defaultNote
func (admin *runtimeAdmin) updateImportedAccount(
	ctx context.Context,
	accountID string,
	authUser int,
	defaultNote string,
	state aistudio.StorageState,
	fingerprintDirectory string,
) (*aistudio.Account, error) {
	return admin.replaceLogin(ctx, accountID, authUser, defaultNote, state, fingerprintDirectory, func(account *aistudio.Account) error {
		return admin.pool.MarkReady(account.ID)
	})
}

// replaceLogin 停止账户的 Worker 后替换其登录状态、指纹与会话序号，publish 更新账户池中的状态与模型
func (admin *runtimeAdmin) replaceLogin(
	ctx context.Context,
	accountID string,
	authUser int,
	defaultNote string,
	state aistudio.StorageState,
	fingerprintDirectory string,
	publish func(*aistudio.Account) error,
) (*aistudio.Account, error) {
	lease, err := admin.acquireAccount(ctx, accountID)
	if err != nil {
		return nil, accountOperationError(err)
	}
	account := lease.Account()
	if err := admin.workers.Reset(account.ID); err != nil {
		return nil, errors.Join(err, lease.Release())
	}
	if err := replaceAccountState(lease, state, fingerprintDirectory); err != nil {
		return nil, errors.Join(err, lease.Release())
	}
	_ = removePairingRenewal(account.Directory)
	if err := setImportedAccountConfig(lease, authUser, defaultNote, admin.workers.prepareUpdate); err != nil {
		return nil, errors.Join(err, lease.Release())
	}
	if err := admin.service.changeModels(func() error {
		return publish(account)
	}); err != nil {
		return nil, errors.Join(err, lease.Release())
	}
	if err := lease.Release(); err != nil {
		return nil, err
	}
	return account, nil
}

func (admin *runtimeAdmin) addAccount(
	accountConfig aistudio.AccountConfig,
	state aistudio.StorageState,
	fingerprintDirectory string,
) (created *aistudio.Account, resultErr error) {
	account, publishLease, err := admin.store.Create(accountConfig, state)
	if errors.Is(err, aistudio.ErrAccountExists) {
		return nil, &adminOperationError{status: http.StatusConflict, code: "account_exists", message: err.Error()}
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if publishLease != nil {
			resultErr = errors.Join(resultErr, publishLease.Release())
		}
	}()
	if fingerprintDirectory != "" {
		if err := camoufoxnative.PersistAccountFingerprint(fingerprintDirectory, account.Directory); err != nil {
			return nil, errors.Join(err, admin.store.Delete(account))
		}
	}
	if strings.TrimSpace(account.Config.Proxy) == "" {
		account.SetPoolProxy(admin.proxies.Next())
	}
	if err := admin.workers.Add(account); err != nil {
		return nil, errors.Join(err, admin.store.Delete(account))
	}
	if err := admin.service.changeModels(func() error {
		return admin.pool.Add(account)
	}); err != nil {
		return nil, errors.Join(err, admin.workers.Remove(account.ID), admin.store.Delete(account))
	}
	if err := publishLease.Release(); err != nil {
		return nil, err
	}
	publishLease = nil
	if _, err := admin.proxies.Assign(); err != nil {
		return nil, err
	}
	return account, nil
}
