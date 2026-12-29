package mitm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCustomModelCRUD(t *testing.T) {
	dir := t.TempDir()
	gw, err := NewGateway(Config{Dir: dir, ListenAddr: "127.0.0.1:0"}, nil, nil)
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}

	// Empty initially.
	snap := gw.ModelsSnapshot()
	if len(snap.CustomModels) != 0 {
		t.Fatalf("expected 0 models, got %d", len(snap.CustomModels))
	}

	// Add with defaults auto-filled.
	snap, err = gw.UpsertCustomModel(CustomModel{
		TargetModel:      "gemini-4-neon",
		SupportsImages:   true,
		SupportsThinking: true,
		Enabled:          true,
	})
	if err != nil {
		t.Fatalf("UpsertCustomModel add: %v", err)
	}
	if len(snap.CustomModels) != 1 {
		t.Fatalf("expected 1 model, got %d", len(snap.CustomModels))
	}
	got := snap.CustomModels[0]
	if got.ID != "as-gemini-4-neon" {
		t.Fatalf("unexpected ID: %q", got.ID)
	}
	if got.TargetModel != "aistudio2api/gemini-4-neon" {
		t.Fatalf("unexpected TargetModel: %q", got.TargetModel)
	}
	if got.TagTitle != "AIStudio" {
		t.Fatalf("unexpected TagTitle: %q", got.TagTitle)
	}
	if len(got.ThinkingLevels) != 3 || got.ThinkingBudget != 24576 {
		t.Fatalf("unexpected thinking defaults: %+v", got)
	}

	// Toggle disabled (replace existing case-insensitively).
	got.ID = "AS-GEMINI-4-NEON"
	got.Enabled = false
	snap, err = gw.UpsertCustomModel(got)
	if err != nil {
		t.Fatalf("UpsertCustomModel update: %v", err)
	}
	if len(snap.CustomModels) != 1 || snap.CustomModels[0].Enabled {
		t.Fatalf("expected 1 disabled model, got %+v", snap.CustomModels)
	}

	// Verify file persisted cleanly.
	if _, err := os.Stat(filepath.Join(dir, customModelsFileName)); err != nil {
		t.Fatalf("custom-models.json missing: %v", err)
	}

	// Delete missing returns error.
	if _, err := gw.DeleteCustomModel("missing-id"); err == nil {
		t.Fatalf("expected error deleting missing model")
	}

	// Delete existing succeeds.
	snap, err = gw.DeleteCustomModel("as-gemini-4-neon")
	if err != nil {
		t.Fatalf("DeleteCustomModel: %v", err)
	}
	if len(snap.CustomModels) != 0 {
		t.Fatalf("expected 0 models after delete, got %d", len(snap.CustomModels))
	}
}

func TestEnsureDefaultCustomModelsOnlySeedsWhenMissing(t *testing.T) {
	dir := t.TempDir()
	seeded, err := EnsureDefaultCustomModels(dir)
	if err != nil {
		t.Fatalf("EnsureDefaultCustomModels initial: %v", err)
	}
	if !seeded {
		t.Fatalf("expected initial seed to write custom-models.json")
	}

	r, err := NewModelResolver(dir)
	if err != nil {
		t.Fatalf("NewModelResolver: %v", err)
	}
	snap := r.ModelsSnapshot()
	if len(snap.CustomModels) != len(DefaultCustomModels()) {
		t.Fatalf("expected %d default models, got %d", len(DefaultCustomModels()), len(snap.CustomModels))
	}

	enabledCount := 0
	for _, m := range snap.CustomModels {
		if m.Enabled {
			enabledCount++
		}
	}
	if enabledCount != 5 {
		t.Fatalf("expected 5 enabled default models, got %d", enabledCount)
	}

	// Second call must not overwrite existing user customization.
	customPath := filepath.Join(dir, customModelsFileName)
	if err := os.WriteFile(customPath, []byte(`{"antigravity":[]}`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	seeded, err = EnsureDefaultCustomModels(dir)
	if err != nil {
		t.Fatalf("EnsureDefaultCustomModels second: %v", err)
	}
	if seeded {
		t.Fatalf("expected second call not to overwrite existing custom-models.json")
	}
}
