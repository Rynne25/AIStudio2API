package mitm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestAuthBypassInjectAndCheck(t *testing.T) {
	tempDir := t.TempDir()
	tokenPath := filepath.Join(tempDir, "antigravity-oauth-token")

	// Initially should be not bypassed
	st := CheckAuthBypass(tokenPath)
	if st.Bypassed {
		t.Fatalf("expected initial bypassed=false, got true")
	}

	// Inject
	testEmail := "test-bypass@example.com"
	st, err := InjectAuthBypass(tokenPath, testEmail)
	if err != nil {
		t.Fatalf("InjectAuthBypass failed: %v", err)
	}
	if !st.Bypassed {
		t.Fatalf("expected bypassed=true after inject")
	}
	if st.Email != testEmail {
		t.Fatalf("expected email %q, got %q", testEmail, st.Email)
	}

	// Remove
	st, err = RemoveAuthBypass(tokenPath)
	if err != nil {
		t.Fatalf("RemoveAuthBypass failed: %v", err)
	}
	if st.Bypassed {
		t.Fatalf("expected bypassed=false after remove")
	}
}

func TestSyncGoogleAccountsBypassPreservesRealAccount(t *testing.T) {
	dir := t.TempDir()
	accountsPath := filepath.Join(dir, "google_accounts.json")
	orig := `{"active":"real-user@gmail.com","old":["older@gmail.com"]}` + "\n"
	if err := os.WriteFile(accountsPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	syncGoogleAccountsBypass(accountsPath, "antigravity-bypass@local.dev")

	got, err := os.ReadFile(accountsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != orig {
		t.Fatalf("expected existing real account preserved verbatim, got %q", string(got))
	}

	// Empty file initializes safely.
	emptyAccountsPath := filepath.Join(dir, "empty_google_accounts.json")
	syncGoogleAccountsBypass(emptyAccountsPath, "antigravity-bypass@local.dev")
	raw, err := os.ReadFile(emptyAccountsPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["active"] != "antigravity-bypass@local.dev" {
		t.Fatalf("expected active bypass email when uninitialized, got %v", parsed["active"])
	}
}
