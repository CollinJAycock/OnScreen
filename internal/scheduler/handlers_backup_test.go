package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestBackupHandlerValidatesInputs(t *testing.T) {
	ctx := context.Background()

	// No DATABASE_URL.
	h := NewBackupHandler("")
	if _, err := h.Run(ctx, json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected error when DATABASE_URL empty")
	}

	// Bad JSON.
	h = NewBackupHandler("postgres://x")
	if _, err := h.Run(ctx, json.RawMessage(`{not json`)); err == nil {
		t.Fatal("expected JSON parse error")
	}

	// Missing output_dir.
	if _, err := h.Run(ctx, json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected error when output_dir missing")
	}
}

func TestRotateBackupsKeepsNewest(t *testing.T) {
	dir := t.TempDir()
	names := []string{
		"onscreen-backup-20260101-000000.dump",
		"onscreen-backup-20260102-000000.dump",
		"onscreen-backup-20260103-000000.dump",
		"onscreen-backup-20260104-000000.dump",
		"onscreen-backup-20260105-000000.dump",
		"unrelated-file.txt", // should not be touched
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}

	removed := rotateBackups(dir, 2)
	if removed != 3 {
		t.Fatalf("expected 3 removed, got %d", removed)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	sort.Strings(got)
	want := []string{
		"onscreen-backup-20260104-000000.dump",
		"onscreen-backup-20260105-000000.dump",
		"subdir",
		"unrelated-file.txt",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("after rotate got %v, want %v", got, want)
	}
}

func TestRotateBackupsNoOpWhenUnderRetain(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{
		"onscreen-backup-20260101-000000.dump",
		"onscreen-backup-20260102-000000.dump",
	} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if removed := rotateBackups(dir, 5); removed != 0 {
		t.Fatalf("expected 0 removed, got %d", removed)
	}
}

func TestRotateBackupsMissingDirReturnsZero(t *testing.T) {
	if got := rotateBackups(filepath.Join(t.TempDir(), "nope"), 3); got != 0 {
		t.Fatalf("expected 0 from missing dir, got %d", got)
	}
}

func TestRotateBackupsExactRetainCount(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{
		"onscreen-backup-20260101-000000.dump",
		"onscreen-backup-20260102-000000.dump",
		"onscreen-backup-20260103-000000.dump",
	} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := rotateBackups(dir, 3); got != 0 {
		t.Fatalf("exact match should remove nothing, got %d", got)
	}
}

func TestRotateBackupsIgnoresUnrelatedFiles(t *testing.T) {
	dir := t.TempDir()
	files := []string{
		"onscreen-backup-20260101-000000.dump",
		"onscreen-backup-20260102-000000.dump",
		"not-a-backup.dump",            // wrong prefix
		"onscreen-backup-20260103.sql", // wrong suffix
		"onscreen-backup-xyz.dump",     // wrong prefix pattern? actually starts with the prefix
	}
	for _, n := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// retain=1 — should leave the newest onscreen-backup-*.dump file plus
	// all unrelated files untouched.
	rotateBackups(dir, 1)

	entries, _ := os.ReadDir(dir)
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name()] = true
	}
	if !names["not-a-backup.dump"] || !names["onscreen-backup-20260103.sql"] {
		t.Fatalf("rotate touched unrelated files: %v", names)
	}
}

// The Backup handler should treat a nil rawCfg identically to an empty one —
// both must fail validation since output_dir is required.
func TestBackupHandlerNilConfigRequiresOutputDir(t *testing.T) {
	h := NewBackupHandler("postgres://x")
	if _, err := h.Run(context.Background(), nil); err == nil {
		t.Fatal("expected error when output_dir missing (nil cfg)")
	}
}

// output_dir must be absolute or rooted. The rooted task-form default
// ("/var/backups/onscreen") is valid on Windows too — it means the current
// drive — so it must resolve, not fail every scheduled run.
func TestResolveBackupDir(t *testing.T) {
	for _, dir := range []string{"/var/backups/onscreen", filepath.Join(t.TempDir(), "b")} {
		got, err := resolveBackupDir(dir, nil)
		if err != nil || !filepath.IsAbs(got) {
			t.Errorf("resolveBackupDir(%q) = %q, %v; want an absolute path", dir, got, err)
		}
	}
	for _, dir := range []string{"backups", "./backups", "../backups"} {
		if _, err := resolveBackupDir(dir, nil); err == nil {
			t.Errorf("relative %q accepted", dir)
		}
	}
}

// A dump holds every credential hash on the server. A network share (or a
// device path that reaches one) is refused unless the operator listed it in
// BACKUP_ALLOWED_DIRS: on Windows a UNC output_dir makes the service account
// write the dump to, and authenticate against, any SMB host.
func TestResolveBackupDirRefusesNetworkPaths(t *testing.T) {
	for _, dir := range []string{
		`\\attacker.example\share`,
		`//attacker.example/share`,
		`\\?\UNC\attacker.example\share`,
		`\\?\C:\backups`,
		`\\.\C:\backups`,
		`\??\UNC\attacker.example\share`,
		`/??/UNC/attacker.example/share`,
	} {
		_, err := resolveBackupDir(dir, nil)
		if err == nil || !strings.Contains(err.Error(), "BACKUP_ALLOWED_DIRS") {
			t.Errorf("resolveBackupDir(%q) err = %v; want a refusal naming BACKUP_ALLOWED_DIRS", dir, err)
		}
	}

	allowed := []string{"//nas.lan/backups"}
	for _, dir := range []string{"//nas.lan/backups", "//nas.lan/backups/onscreen"} {
		if _, err := resolveBackupDir(dir, allowed); err != nil {
			t.Errorf("allow-listed %q refused: %v", dir, err)
		}
	}
	for _, dir := range []string{"//attacker.example/share", "//nas.lan/backups2", "//nas.lan/other"} {
		if _, err := resolveBackupDir(dir, allowed); err == nil {
			t.Errorf("%q accepted with only %v allow-listed", dir, allowed)
		}
	}

	// A local directory needs no allow-list entry, with or without one set.
	local := filepath.Join(t.TempDir(), "b")
	if _, err := resolveBackupDir(local, allowed); err != nil {
		t.Errorf("local %q refused: %v", local, err)
	}
}

// An existing task whose output_dir is now refused fails its run with the
// reason, and the admin API rejects such a config up front.
func TestBackupHandlerRefusesNetworkOutputDir(t *testing.T) {
	h := NewBackupHandler("postgres://x")
	cfg := json.RawMessage(`{"output_dir":"\\\\attacker.example\\share"}`)
	if _, err := h.Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "BACKUP_ALLOWED_DIRS") {
		t.Fatalf("Run err = %v; want the network-path refusal", err)
	}
	if err := h.ValidateConfig(cfg); err == nil {
		t.Fatal("ValidateConfig accepted a UNC output_dir")
	}
	if err := h.ValidateConfig(json.RawMessage(`{"output_dir":"/var/backups/onscreen","retain_count":7}`)); err != nil {
		t.Fatalf("ValidateConfig refused the default: %v", err)
	}
	h = NewBackupHandler("postgres://x").WithAllowedDirs([]string{`\\attacker.example\share`, "//attacker.example/share"})
	if err := h.ValidateConfig(cfg); err != nil {
		t.Fatalf("ValidateConfig refused an allow-listed share: %v", err)
	}
}
