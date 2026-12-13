package authflow

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// ageAuthorization rewrites the pending record so it was created d ago.
func ageAuthorization(t *testing.T, dir string, d time.Duration) {
	t.Helper()
	path := filepath.Join(dir, "oauth-pending.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rec["created_at"] = now.Add(-d).Format(time.RFC3339Nano)
	rec["expires_at"] = now.Add(-d + 15*time.Minute).Format(time.RFC3339Nano)
	raw, _ = json.Marshal(rec)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
