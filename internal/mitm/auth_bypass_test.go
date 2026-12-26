package mitm

import (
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
