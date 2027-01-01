package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Watcher watches s3 and downloads/restarts the corresponding
// services when new artifacts are detected.

const (
	maxArtifactSizeBytes = 256 << 20 // 256 MiB
	s3RequestTimeout     = 30 * time.Second
	restartTimeout       = 30 * time.Second
	defaultWatcherPath   = "/usr/local/bin/watcher"
)

var (
	artifactBucket string = "ekotlikoff-codebuild"
	localPath      string = "/home/ekotlikoff/bin"
	allowedUnits          = map[string]bool{
		"watcher":             true,
		"emmettkotlikoff.com": true,
		"chessengine":         true,
	}
	services []*Service = []*Service{
		newService("watcher", []Artifact{newArtifactAt("watcher", "emmettkotlikoff/", watcherBinPath(), 0750)}),
		newService("emmettkotlikoff.com", []Artifact{
			newArtifactWithMode("website", "emmettkotlikoff/", 0755),
			newArtifactWithMode("gochessclient.wasm", "emmettkotlikoff/", 0644),
			newArtifactWithMode("gopokerclient.wasm", "emmettkotlikoff/", 0644),
		}),
		newService("chessengine", []Artifact{newArtifactWithMode("chess_engine", "rustchess/", 0755)}),
	}
	watchInterval int = 60
)

func watchIntervalSeconds() int {
	if raw := os.Getenv("WATCH_INTERVAL_SECONDS"); raw != "" {
		var parsed int
		if _, err := fmt.Sscanf(raw, "%d", &parsed); err == nil && parsed > 0 {
			return parsed
		}
	}
	return watchInterval
}

func watcherBinPath() string {
	if p := os.Getenv("WATCHER_BIN_PATH"); p != "" && filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return defaultWatcherPath
}

// Subset of the S3 client interface to make mocking easier
type S3HeadAndGetObjectAPI interface {
	HeadObject(ctx context.Context, params *s3.HeadObjectInput,
		optFns ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	GetObject(ctx context.Context, params *s3.GetObjectInput,
		optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

type Watcher struct {
	S3Client S3HeadAndGetObjectAPI
	Services []*Service
	LMCache  Cacher
	Copier   Copier
}

func newWatcher() Watcher {
	ctx, cancel := context.WithTimeout(context.Background(), s3RequestTimeout)
	defer cancel()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-2"))
	if err != nil {
		log.Fatal(err)
	}
	client := s3.NewFromConfig(cfg)
	return Watcher{
		S3Client: client, Services: services, LMCache: LMCache{}, Copier: FCopier{},
	}
}

type Copier interface {
	Copy(Artifact, io.Reader) error
}

type FCopier struct{}

// Copy writes the artifact to a temporary file in the destination directory,
// enforces least-privilege permissions, and atomically replaces the target path.
// Writing to a unique temp file prevents symlink-following overwrites and avoids
// leaving a service without a binary if the download fails mid-stream.
func (FCopier) Copy(a Artifact, r io.Reader) error {
	destDir := filepath.Dir(a.LocalPath)
	if err := ensureNotSymlink(destDir); err != nil {
		return fmt.Errorf("Copy: destination directory check failed: %w", err)
	}

	tmpFile, err := os.CreateTemp(destDir, ".tmp-"+filepath.Base(a.LocalPath)+"-*")
	if err != nil {
		log.Printf("Copy: create temp file: %v\n", err)
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	limited := io.LimitReader(r, maxArtifactSizeBytes+1)
	written, err := io.Copy(tmpFile, limited)
	if err != nil {
		_ = tmpFile.Close()
		log.Printf("Copy: %v\n", err)
		return err
	}
	if written > maxArtifactSizeBytes {
		_ = tmpFile.Close()
		return fmt.Errorf("Copy: artifact %s exceeds max size of %d bytes", a.S3Path, maxArtifactSizeBytes)
	}

	mode := a.FileMode
	if mode == 0 {
		mode = 0755
	}
	if err := tmpFile.Chmod(mode); err != nil {
		_ = tmpFile.Close()
		log.Printf("Copy: chmod: %v\n", err)
		return err
	}
	if os.Geteuid() == 0 {
		if filepath.Clean(a.LocalPath) == filepath.Clean(watcherBinPath()) {
			_ = tmpFile.Chown(0, 0)
		} else if _, gid, err := lookupUIDGID("ekotlikoff", "ekotlikoff"); err == nil {
			_ = tmpFile.Chown(0, gid)
		}
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		log.Printf("Copy: sync: %v\n", err)
		return err
	}
	if err := tmpFile.Close(); err != nil {
		log.Printf("Copy: close: %v\n", err)
		return err
	}

	if err := os.Rename(tmpPath, a.LocalPath); err != nil {
		log.Printf("Copy: rename: %v\n", err)
		return err
	}
	cleanup = false
	return nil
}

func ensureNotSymlink(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return nil
}

type Cacher interface {
	get(Artifact) (*time.Time, error)
	set(Artifact, *time.Time) error
}

type LMCache struct{}

func (LMCache) get(a Artifact) (*time.Time, error) {
	if err := os.MkdirAll(filepath.Dir(a.LastModifiedFile), 0700); err != nil {
		return nil, err
	}
	t := &time.Time{}
	b, err := os.ReadFile(a.LastModifiedFile)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, t); err != nil {
		return nil, err
	}
	return t, nil
}

func (LMCache) set(a Artifact, t *time.Time) error {
	dir := filepath.Dir(a.LastModifiedFile)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, ".mtime-*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(b); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmpFile.Chmod(0600); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, a.LastModifiedFile)
}

type Service struct {
	Name      string
	Artifacts []Artifact
	Restart   func() error
}

func systemctlBinary() string {
	for _, candidate := range []string{"/usr/bin/systemctl", "/bin/systemctl"} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return "/usr/bin/systemctl"
}

func restartSystemdUnit(name string) error {
	if !allowedUnits[name] {
		return fmt.Errorf("restart denied for unknown service %q", name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), restartTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, systemctlBinary(), "restart", name)
	return cmd.Run()
}

func newService(name string, artifacts []Artifact) *Service {
	restart := func() error {
		return restartSystemdUnit(name)
	}
	return &Service{
		Name:      name,
		Artifacts: artifacts,
		Restart:   restart,
	}
}

type Artifact struct {
	LastModifiedFile string
	S3Path           string
	LocalPath        string
	FileMode         os.FileMode
}

func newArtifact(name, s3Path string) Artifact {
	return newArtifactWithMode(name, s3Path, 0755)
}

func newArtifactWithMode(name, s3Path string, mode os.FileMode) Artifact {
	return newArtifactAt(name, s3Path, filepath.Join(localPath, name), mode)
}

func newArtifactAt(name, s3Path, destPath string, mode os.FileMode) Artifact {
	return Artifact{
		LastModifiedFile: fmt.Sprintf("/var/lib/%s/mtime", name),
		S3Path:           filepath.Join(s3Path, name),
		LocalPath:        destPath,
		FileMode:         mode,
	}
}

func main() {
	reconcileOnly := flag.Bool("reconcile-only", false, "reconcile host systemd units, permissions, and cron then exit")
	once := flag.Bool("once", false, "check S3 artifacts once and exit")
	flag.Parse()

	if *reconcileOnly {
		if err := newDefaultHostReconciler().Reconcile(); err != nil {
			log.Fatalf("host reconciliation failed: %v", err)
		}
		return
	}

	if os.Geteuid() == 0 && os.Getenv("SKIP_HOST_RECONCILE") != "true" {
		if err := newDefaultHostReconciler().Reconcile(); err != nil {
			log.Printf("startup host reconciliation warning: %v\n", err)
		}
	}

	watcher := newWatcher()
	if *once {
		watcher.checkForNewVersions()
		return
	}

	interval := watchIntervalSeconds()
	ticker := time.NewTicker(time.Duration(interval) * time.Second)
	quit := make(chan struct{})
	for {
		select {
		case <-ticker.C:
			watcher.checkForNewVersions()
		case <-quit:
			ticker.Stop()
			return
		}
	}
}

func (w Watcher) checkForNewVersions() {
	// Get modified ts via HeadObject, compare to cached ts
	// If ts is newer then atomically copy to correct location and restart
	for _, service := range w.Services {
		var anyModified, anyFailed bool
		for _, a := range service.Artifacts {
			lastModified, err := w.headArtifact(a.S3Path)
			if err != nil {
				log.Printf("headArtifact error for service=%s artifact=%s: %v\n", service.Name, a.S3Path, err)
				anyFailed = true
				continue
			}
			currentT, err := w.LMCache.get(a)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Printf("cache get error for artifact=%s: %v\n", a.S3Path, err)
			}
			if currentT == nil || !(*lastModified).Equal(*currentT) {
				log.Printf("lastModified changed to %s for service=%s artifact=%s\n",
					lastModified.Format(time.Stamp), service.Name, a.S3Path)
				if err := w.copyArtifact(a, a.S3Path); err == nil {
					if setErr := w.LMCache.set(a, lastModified); setErr != nil {
						log.Printf("cache set error for artifact=%s: %v\n", a.S3Path, setErr)
					}
					anyModified = true
				} else {
					log.Printf("failed to update artifact %v for service %v: %v\n",
						a.LocalPath, service.Name, err)
					anyFailed = true
				}
			}
		}
		if anyModified && !anyFailed {
			log.Printf("restarting service=%s\n", service.Name)
			if err := service.Restart(); err != nil {
				log.Printf("restart error: %v\n", err)
			}
		} else if anyModified && anyFailed {
			log.Printf("skipping restart for service=%s because one or more artifacts failed to update\n", service.Name)
		}
	}
}

func (w Watcher) headArtifact(key string) (*time.Time, error) {
	ctx, cancel := context.WithTimeout(context.Background(), s3RequestTimeout)
	defer cancel()
	out, err := w.S3Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(artifactBucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, fmt.Errorf("headArtifact: %w", err)
	}
	if out.LastModified == nil {
		return nil, fmt.Errorf("headArtifact: object %s missing LastModified", key)
	}
	return out.LastModified, nil
}

func (w Watcher) copyArtifact(artifact Artifact, key string) error {
	log.Printf("fetching %s\n", artifact.S3Path)
	ctx, cancel := context.WithTimeout(context.Background(), s3RequestTimeout)
	defer cancel()
	resp, err := w.S3Client.GetObject(ctx,
		&s3.GetObjectInput{
			Bucket: &artifactBucket,
			Key:    &key,
		},
	)
	if err != nil {
		log.Printf("copyArtifact: %v\n", err)
		return err
	}
	defer resp.Body.Close()
	return w.Copier.Copy(artifact, resp.Body)
}

