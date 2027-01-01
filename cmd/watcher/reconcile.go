package main

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
)

//go:embed hostconfig/*
var hostConfigFS embed.FS

type HostReconciler struct {
	SystemdDir        string
	CronFile          string
	BinDir            string
	GofitDir          string
	WatcherBinPath    string
	LegacyWatcherPath string
	LetsEncryptDirs   []string
	CurrentExe        string
	SkipChown         bool
	DaemonReload      func() error
	RestartUnit       func(string) error
}

func newDefaultHostReconciler() *HostReconciler {
	exe, _ := os.Executable()
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return &HostReconciler{
		SystemdDir:        "/etc/systemd/system",
		CronFile:          "/etc/cron.d/emmettkotlikoff-certbot",
		BinDir:            localPath,
		GofitDir:          "/home/ekotlikoff/.gofit",
		WatcherBinPath:    watcherBinPath(),
		LegacyWatcherPath: filepath.Join(localPath, "watcher"),
		LetsEncryptDirs:   []string{"/etc/letsencrypt/live", "/etc/letsencrypt/archive"},
		CurrentExe:        exe,
		DaemonReload:      systemctlDaemonReload,
		RestartUnit:       restartSystemdUnit,
	}
}

func systemctlDaemonReload() error {
	ctx, cancel := context.WithTimeout(context.Background(), restartTimeout)
	defer cancel()
	return exec.CommandContext(ctx, systemctlBinary(), "daemon-reload").Run()
}

func lookupUIDGID(username, groupname string) (int, int, error) {
	u, err := user.Lookup(username)
	if err != nil {
		return 0, 0, err
	}
	g, err := user.LookupGroup(groupname)
	if err != nil {
		return 0, 0, err
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return 0, 0, err
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		return 0, 0, err
	}
	return uid, gid, nil
}

func lookupGID(groupname string) (int, error) {
	g, err := user.LookupGroup(groupname)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(g.Gid)
}

// Reconcile idempotently applies host-level security hardening: binary placement,
// ownership/permissions, TLS private key permissions, certbot cron, and systemd units.
func (r *HostReconciler) Reconcile() error {
	var ekUID, ekGID, certGID int
	haveEkIDs := false
	haveCertGID := false
	if !r.SkipChown {
		if uid, gid, err := lookupUIDGID("ekotlikoff", "ekotlikoff"); err == nil {
			ekUID, ekGID, haveEkIDs = uid, gid, true
		} else {
			log.Printf("reconcile: skipping ekotlikoff chown (%v)\n", err)
		}
		if gid, err := lookupGID("emmettkotlikoff_cert"); err == nil {
			certGID, haveCertGID = gid, true
		} else {
			log.Printf("reconcile: skipping emmettkotlikoff_cert chgrp (%v)\n", err)
		}
	}

	// 1. Migrate running watcher binary to root-owned WatcherBinPath if needed.
	migratedWatcher := false
	if r.CurrentExe != "" && r.WatcherBinPath != "" && filepath.Clean(r.CurrentExe) != filepath.Clean(r.WatcherBinPath) {
		if err := r.copySelfToTarget(); err != nil {
			return fmt.Errorf("reconcile: migrate watcher binary: %w", err)
		}
		migratedWatcher = true
		log.Printf("reconcile: installed watcher binary to %s\n", r.WatcherBinPath)
	}
	if _, err := os.Lstat(r.WatcherBinPath); err == nil {
		_ = os.Chmod(r.WatcherBinPath, 0750)
		if !r.SkipChown {
			_ = os.Chown(r.WatcherBinPath, 0, 0)
		}
	}

	// 2. Harden /home/ekotlikoff/bin (root:ekotlikoff 0755) and .gofit (ekotlikoff:ekotlikoff 0700).
	if r.BinDir != "" {
		if err := os.MkdirAll(r.BinDir, 0755); err != nil {
			return fmt.Errorf("reconcile: mkdir %s: %w", r.BinDir, err)
		}
		_ = os.Chmod(r.BinDir, 0755)
		if haveEkIDs {
			_ = os.Chown(r.BinDir, 0, ekGID)
		}
		artifactModes := map[string]os.FileMode{
			"website":            0755,
			"chess_engine":       0755,
			"gochessclient.wasm": 0644,
			"gopokerclient.wasm": 0644,
		}
		for name, mode := range artifactModes {
			p := filepath.Join(r.BinDir, name)
			if info, err := os.Lstat(p); err == nil && info.Mode().IsRegular() {
				_ = os.Chmod(p, mode)
				if haveEkIDs {
					_ = os.Chown(p, 0, ekGID)
				}
			}
		}
	}
	if r.GofitDir != "" {
		if err := os.MkdirAll(r.GofitDir, 0700); err != nil {
			return fmt.Errorf("reconcile: mkdir %s: %w", r.GofitDir, err)
		}
		_ = os.Chmod(r.GofitDir, 0700)
		if haveEkIDs {
			_ = os.Chown(r.GofitDir, ekUID, ekGID)
		}
	}

	// 3. Tighten Let's Encrypt certificate/key permissions (dirs 0750, files 0640).
	for _, leDir := range r.LetsEncryptDirs {
		if _, err := os.Stat(leDir); errors.Is(err, os.ErrNotExist) {
			continue
		}
		_ = filepath.WalkDir(leDir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			info, err := os.Lstat(p)
			if err != nil || info.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			if haveCertGID {
				_ = os.Chown(p, -1, certGID)
			}
			if info.IsDir() {
				_ = os.Chmod(p, 0750)
			} else if info.Mode().IsRegular() {
				_ = os.Chmod(p, 0640)
			}
			return nil
		})
	}

	// 4. Reconcile /etc/cron.d/emmettkotlikoff-certbot.
	if r.CronFile != "" {
		cronContent, err := hostConfigFS.ReadFile("hostconfig/emmettkotlikoff-certbot.cron")
		if err != nil {
			return fmt.Errorf("reconcile: read embedded cron: %w", err)
		}
		changed, err := writeFileAtomicallyIfChanged(r.CronFile, cronContent, 0644, !r.SkipChown)
		if err != nil {
			return fmt.Errorf("reconcile: write cron %s: %w", r.CronFile, err)
		}
		if changed {
			log.Printf("reconcile: updated %s\n", r.CronFile)
		}
	}

	// 5. Reconcile systemd unit files.
	unitSpecs := []struct {
		unitName string
		embedKey string
	}{
		{"chessengine", "hostconfig/chessengine.service"},
		{"emmettkotlikoff.com", "hostconfig/emmettkotlikoff.com.service"},
		{"watcher", "hostconfig/watcher.service"},
	}

	changedUnits := map[string]bool{}
	anyUnitChanged := false
	for _, spec := range unitSpecs {
		content, err := hostConfigFS.ReadFile(spec.embedKey)
		if err != nil {
			return fmt.Errorf("reconcile: read embedded %s: %w", spec.embedKey, err)
		}
		dest := filepath.Join(r.SystemdDir, spec.unitName+".service")
		changed, err := writeFileAtomicallyIfChanged(dest, content, 0644, !r.SkipChown)
		if err != nil {
			return fmt.Errorf("reconcile: write unit %s: %w", dest, err)
		}
		if changed {
			log.Printf("reconcile: updated %s\n", dest)
			changedUnits[spec.unitName] = true
			anyUnitChanged = true
		}
	}

	if anyUnitChanged || migratedWatcher {
		if r.DaemonReload != nil {
			if err := r.DaemonReload(); err != nil {
				return fmt.Errorf("reconcile: daemon-reload: %w", err)
			}
		}
		for _, svc := range []string{"chessengine", "emmettkotlikoff.com"} {
			if changedUnits[svc] && r.RestartUnit != nil {
				log.Printf("reconcile: restarting %s after unit update\n", svc)
				if err := r.RestartUnit(svc); err != nil {
					log.Printf("reconcile: restart %s error: %v\n", svc, err)
				}
			}
		}
		// Remove legacy watcher binary from /home/ekotlikoff/bin once the new root-owned unit is loaded.
		if r.LegacyWatcherPath != "" && filepath.Clean(r.LegacyWatcherPath) != filepath.Clean(r.WatcherBinPath) {
			if _, err := os.Stat(r.WatcherBinPath); err == nil {
				if err := os.Remove(r.LegacyWatcherPath); err == nil {
					log.Printf("reconcile: removed legacy watcher binary %s\n", r.LegacyWatcherPath)
				}
			}
		}
		// Restart watcher last so systemd transitions to /usr/local/bin/watcher cleanly.
		if (changedUnits["watcher"] || migratedWatcher) && r.RestartUnit != nil {
			log.Printf("reconcile: restarting watcher after unit/path update\n")
			if err := r.RestartUnit("watcher"); err != nil {
				log.Printf("reconcile: restart watcher error: %v\n", err)
			}
		}
	}

	return nil
}

func (r *HostReconciler) copySelfToTarget() error {
	src, err := os.Open(r.CurrentExe)
	if err != nil {
		return err
	}
	defer src.Close()
	if err := os.MkdirAll(filepath.Dir(r.WatcherBinPath), 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(r.WatcherBinPath), ".tmp-watcher-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := io.Copy(tmp, io.LimitReader(src, maxArtifactSizeBytes)); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0750); err != nil {
		_ = tmp.Close()
		return err
	}
	if !r.SkipChown {
		_ = tmp.Chown(0, 0)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, r.WatcherBinPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func writeFileAtomicallyIfChanged(dest string, content []byte, mode os.FileMode, chownRoot bool) (bool, error) {
	if existing, err := os.ReadFile(dest); err == nil && bytes.Equal(existing, content) {
		_ = os.Chmod(dest, mode)
		if chownRoot {
			_ = os.Chown(dest, 0, 0)
		}
		return false, nil
	}
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(dest)+"-*")
	if err != nil {
		return false, err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if chownRoot {
		_ = tmp.Chown(0, 0)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return false, err
	}
	cleanup = false
	return true, nil
}
