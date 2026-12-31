package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestHostReconcilerIdempotentAndMigratesWatcher(t *testing.T) {
	root := t.TempDir()
	systemdDir := filepath.Join(root, "systemd")
	cronFile := filepath.Join(root, "cron.d", "emmettkotlikoff-certbot")
	binDir := filepath.Join(root, "home", "bin")
	gofitDir := filepath.Join(root, "home", ".gofit")
	usrLocalBin := filepath.Join(root, "usr", "local", "bin")
	leLive := filepath.Join(root, "letsencrypt", "live", "emmettkotlikoff.com")

	if err := os.MkdirAll(binDir, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(leLive, 0755); err != nil {
		t.Fatal(err)
	}

	// Seed legacy watcher, website, wasm, and overly permissive TLS key
	legacyWatcher := filepath.Join(binDir, "watcher")
	if err := os.WriteFile(legacyWatcher, []byte("watcher-elf"), 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "website"), []byte("web-elf"), 0705); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "gochessclient.wasm"), []byte("wasm"), 0755); err != nil {
		t.Fatal(err)
	}
	privKey := filepath.Join(leLive, "privkey.pem")
	if err := os.WriteFile(privKey, []byte("key"), 0750); err != nil {
		t.Fatal(err)
	}

	reloads := 0
	var restarted []string
	newWatcherPath := filepath.Join(usrLocalBin, "watcher")

	rec := &HostReconciler{
		SystemdDir:        systemdDir,
		CronFile:          cronFile,
		BinDir:            binDir,
		GofitDir:          gofitDir,
		WatcherBinPath:    newWatcherPath,
		LegacyWatcherPath: legacyWatcher,
		LetsEncryptDirs:   []string{filepath.Join(root, "letsencrypt", "live")},
		CurrentExe:        legacyWatcher,
		SkipChown:         true,
		DaemonReload: func() error {
			reloads++
			return nil
		},
		RestartUnit: func(name string) error {
			restarted = append(restarted, name)
			return nil
		},
	}

	// First run: migrates watcher, writes units/cron, fixes perms, reloads and restarts services
	if err := rec.Reconcile(); err != nil {
		t.Fatalf("first Reconcile failed: %v", err)
	}
	if reloads != 1 {
		t.Errorf("expected 1 daemon-reload, got %d", reloads)
	}
	wantRestarts := []string{"chessengine", "emmettkotlikoff.com", "watcher"}
	if !reflect.DeepEqual(restarted, wantRestarts) {
		t.Errorf("expected restarts %v, got %v", wantRestarts, restarted)
	}

	// Legacy watcher removed, new watcher installed with 0750
	if _, err := os.Stat(legacyWatcher); !os.IsNotExist(err) {
		t.Errorf("expected legacy watcher to be removed")
	}
	info, err := os.Stat(newWatcherPath)
	if err != nil {
		t.Fatalf("expected new watcher at %s: %v", newWatcherPath, err)
	}
	if info.Mode().Perm() != 0750 {
		t.Errorf("expected watcher perm 0750, got %o", info.Mode().Perm())
	}

	// Check wasm mode 0644, website mode 0755, privkey mode 0640, gofit mode 0700
	if fi, _ := os.Stat(filepath.Join(binDir, "gochessclient.wasm")); fi.Mode().Perm() != 0644 {
		t.Errorf("expected wasm 0644, got %o", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(filepath.Join(binDir, "website")); fi.Mode().Perm() != 0755 {
		t.Errorf("expected website 0755, got %o", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(privKey); fi.Mode().Perm() != 0640 {
		t.Errorf("expected privkey 0640, got %o", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(gofitDir); fi.Mode().Perm() != 0700 {
		t.Errorf("expected gofit dir 0700, got %o", fi.Mode().Perm())
	}
	if _, err := os.Stat(cronFile); err != nil {
		t.Errorf("expected cron file to exist: %v", err)
	}

	// Second run (now running from newWatcherPath): must be a complete no-op!
	rec.CurrentExe = newWatcherPath
	reloads = 0
	restarted = nil
	if err := rec.Reconcile(); err != nil {
		t.Fatalf("second Reconcile failed: %v", err)
	}
	if reloads != 0 || len(restarted) != 0 {
		t.Errorf("expected idempotent no-op on second run, got reloads=%d restarted=%v", reloads, restarted)
	}
}
