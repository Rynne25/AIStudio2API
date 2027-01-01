package aistudio

import (
	"slices"
	"testing"
)

func TestUnusableAccounts(t *testing.T) {
	accounts := []*Account{
		{ID: "ready", Config: AccountConfig{Label: "ready", Enabled: true}, State: AccountReady},
		{ID: "disabled", Config: AccountConfig{Label: "disabled", Enabled: false}, State: AccountReady},
		{ID: "auth", Config: AccountConfig{Label: "auth", Enabled: true}, State: AccountAuthRequired},
		{ID: "restricted", Config: AccountConfig{Label: "restricted", Enabled: true}, State: AccountRestricted},
		{ID: "cooldown", Config: AccountConfig{Label: "cooldown", Enabled: true}, State: AccountCooldown},
		{ID: "unavailable", Config: AccountConfig{Label: "unavailable", Enabled: true}, State: AccountUnavailable},
	}
	pool := NewAccountPool(accounts, 1)

	got := pool.UnusableAccounts([]string{"restricted", "missing", "ready", "auth", "cooldown", "disabled", "unavailable"})
	want := []string{"restricted", "auth", "disabled"}
	if !slices.Equal(got, want) {
		t.Fatalf("UnusableAccounts() = %v, want %v", got, want)
	}

	if got := pool.UnusableAccounts([]string{"ready", "cooldown", "missing"}); len(got) != 0 {
		t.Fatalf("UnusableAccounts(all usable) = %v, want empty", got)
	}
}
