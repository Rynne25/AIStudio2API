package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	syncpkg "github.com/Mag1cFall/AIStudio2API/internal/sync"
)

type skipSyncNotifyKey struct{}

func withSkipSyncNotify(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipSyncNotifyKey{}, true)
}

func shouldSkipSyncNotify(ctx context.Context) bool {
	skip, _ := ctx.Value(skipSyncNotifyKey{}).(bool)
	return skip
}

type syncController struct {
	manager *runtimeManager
	engine  *syncpkg.Engine
}

func newSyncController(manager *runtimeManager) (*syncController, error) {
	ctrl := &syncController{manager: manager}
	cfgPath := filepath.Join("runtime", "sync", "config.json")
	eng, err := syncpkg.NewEngine(cfgPath, ctrl)
	if err != nil {
		return nil, err
	}
	ctrl.engine = eng
	return ctrl, nil
}

func (c *syncController) Start(ctx context.Context) {
	if c != nil && c.engine != nil {
		c.engine.Start(ctx)
	}
}

func (c *syncController) Stop() {
	if c != nil && c.engine != nil {
		c.engine.Stop()
	}
}

func (c *syncController) NotifyAccountSaved(accountID string) {
	if c != nil && c.engine != nil {
		c.engine.NotifyAccountSaved(accountID)
	}
}

func (c *syncController) Status(context.Context) syncpkg.Status {
	return c.engine.Status()
}

func (c *syncController) UpdateConfig(_ context.Context, update syncpkg.ConfigUpdate) (syncpkg.Status, error) {
	return c.engine.UpdateConfig(update)
}

func (c *syncController) PullNow(ctx context.Context) (syncpkg.PullResult, error) {
	return c.engine.PullNow(ctx)
}

func (c *syncController) PushAll(ctx context.Context) (syncpkg.PushResult, error) {
	return c.engine.PushAll(ctx)
}

func (c *syncController) ListAccountSnapshots(context.Context) ([]syncpkg.AccountSnapshot, error) {
	current, done := c.manager.generation()
	defer done()
	admin, ok := current.admin.(*runtimeAdmin)
	if !ok {
		return nil, nil
	}
	statuses := admin.pool.AdminStatus()
	snapshots := make([]syncpkg.AccountSnapshot, 0, len(statuses))
	for _, st := range statuses {
		state, _, stateOK := admin.pool.StorageStateSnapshot(st.ID)
		if !stateOK || len(state.Cookies) == 0 {
			continue
		}
		snapshots = append(snapshots, syncpkg.AccountSnapshot{
			ID:            st.ID,
			Email:         st.Label,
			Note:          st.Note,
			Locale:        st.Locale,
			Timezone:      st.Timezone,
			Enabled:       st.Enabled,
			State:         string(st.State),
			Cookies:       state.Cookies,
			AuthExtension: exportableAuthExtension(state),
		})
	}
	return snapshots, nil
}

func (c *syncController) GetAccountSnapshot(_ context.Context, accountID string) (syncpkg.AccountSnapshot, bool, error) {
	current, done := c.manager.generation()
	defer done()
	admin, ok := current.admin.(*runtimeAdmin)
	if !ok {
		return syncpkg.AccountSnapshot{}, false, nil
	}
	st, exists := admin.pool.AdminAccountStatus(accountID)
	if !exists {
		return syncpkg.AccountSnapshot{}, false, nil
	}
	state, _, stateOK := admin.pool.StorageStateSnapshot(st.ID)
	if !stateOK || len(state.Cookies) == 0 {
		return syncpkg.AccountSnapshot{}, false, nil
	}
	return syncpkg.AccountSnapshot{
		ID:            st.ID,
		Email:         st.Label,
		Note:          st.Note,
		Locale:        st.Locale,
		Timezone:      st.Timezone,
		Enabled:       st.Enabled,
		State:         string(st.State),
		Cookies:       state.Cookies,
		AuthExtension: exportableAuthExtension(state),
	}, true, nil
}

func (c *syncController) AccountExists(_ context.Context, email string) bool {
	target := strings.ToLower(strings.TrimSpace(email))
	if target == "" {
		return false
	}
	current, done := c.manager.generation()
	defer done()
	admin, ok := current.admin.(*runtimeAdmin)
	if !ok {
		return false
	}
	for _, st := range admin.pool.Status() {
		if strings.EqualFold(st.ID, target) || strings.EqualFold(st.Label, target) {
			return true
		}
	}
	if admin.store != nil {
		for _, failure := range admin.store.Failures() {
			if strings.EqualFold(failure.ID, target) {
				return true
			}
		}
	}
	return false
}

func (c *syncController) ImportRemoteAccount(ctx context.Context, input syncpkg.RemoteImportInput) error {
	if c.AccountExists(ctx, input.Email) {
		return nil
	}
	rawCookies, err := json.Marshal(input.Cookies)
	if err != nil {
		return err
	}
	state, err := aistudio.ParseCookieText(string(rawCookies))
	if err != nil {
		return err
	}
	if ext := syncpkg.SanitizeAuthExtensionForSync(input.AuthExtension); ext != nil {
		state.SetAuthExtension(*ext)
	}
	_, err = c.manager.ImportAccountState(withSkipSyncNotify(ctx), api.AccountStateInput{
		Label:        input.Email,
		Note:         input.Note,
		Locale:       input.Locale,
		Timezone:     input.Timezone,
		AuthUser:     0,
		StorageState: state,
	})
	return err
}

func exportableAuthExtension(state aistudio.StorageState) *aistudio.AuthExtension {
	ext, exists, err := state.AuthExtension()
	if err != nil || !exists {
		return nil
	}
	return syncpkg.SanitizeAuthExtensionForSync(&ext)
}

func (c *syncController) Log(level string, message string, attrs ...any) {
	if c.manager != nil && c.manager.requests != nil {
		c.manager.requests.log("sync", level, message, attrs...)
	}
}

var _ api.SyncAdmin = (*syncController)(nil)
var _ syncpkg.Backend = (*syncController)(nil)
