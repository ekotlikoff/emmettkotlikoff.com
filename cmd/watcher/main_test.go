package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

/*

1. get metadata of s3 object
2. compare metadata against cache
3. either update cache and run function or noop

*/
var testArtifact = newArtifact("test_artifact", "s3_path/")
var testArtifact2 = newArtifact("test_artifact2", "s3_path/")
var mockServices = []*Service{newMockService("emmettkotlikoff.com", []Artifact{testArtifact, testArtifact2})}
var artifactTSMap map[Artifact]*time.Time = map[Artifact]*time.Time{
	testArtifact:  nil,
	testArtifact2: nil,
}
var restartShouldError, copyShouldError bool
var restarts, copies int

func newMockService(name string, artifacts []Artifact) *Service {
	restart := func() error {
		if restartShouldError {
			return fmt.Errorf("test restart error")
		}
		restarts++
		return nil
	}
	return &Service{
		Name:      name,
		Artifacts: artifacts,
		Restart:   restart,
	}
}

type MockCache struct{}

func (MockCache) get(artifact Artifact) (*time.Time, error) {
	return artifactTSMap[artifact], nil
}

func (MockCache) set(artifact Artifact, time *time.Time) error {
	artifactTSMap[artifact] = time
	return nil
}

type MockS3Client struct {
	t      *time.Time
	err    bool
	getErr bool
}

func (c MockS3Client) ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if c.err {
		return nil, fmt.Errorf("test error")
	}
	key := aws.ToString(params.Prefix)
	o := s3.ListObjectsV2Output{
		Contents: []types.Object{{LastModified: c.t, Key: &key}},
	}
	return &o, nil
}

func (c MockS3Client) GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if c.err || c.getErr {
		return nil, fmt.Errorf("test error")
	}
	o := s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader(""))}
	return &o, nil
}

type MockCopier struct{}

func (MockCopier) Copy(a Artifact, r io.Reader) error {
	if copyShouldError {
		return fmt.Errorf("test copy error")
	}
	copies++
	return nil
}

func newTestWatcher(mc MockS3Client) Watcher {
	return Watcher{
		S3Client: mc, Services: mockServices,
		LMCache: MockCache{}, Copier: MockCopier{},
	}
}

func TestWatcher(t *testing.T) {
	now := time.Now()
	oneHourAgo := now.Add(time.Duration(-1) * time.Hour)
	tests := []struct {
		name               string
		cachedLastModified *time.Time
		remoteLastModified *time.Time
		s3Error            bool
		s3GetError         bool
		wantRestarts       []int
		wantCopies         []int
	}{
		{"TestNoRestart", &now, &now, false, false, []int{0}, []int{0}},
		{"TestRestart", &oneHourAgo, &now, false, false, []int{1, 0}, []int{2, 0}},
		{"TestRestartFromNil", nil, &now, false, false, []int{1, 0}, []int{2, 0}},
		{"TestListErrorNoCrash", &oneHourAgo, &now, true, false, []int{0}, []int{0}},
		{"TestGetObjectErrorNoPanic", &oneHourAgo, &now, false, true, []int{0}, []int{0}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for k := range artifactTSMap {
				artifactTSMap[k] = tc.cachedLastModified
			}
			mc := MockS3Client{t: tc.remoteLastModified, err: tc.s3Error, getErr: tc.s3GetError}
			w := newTestWatcher(mc)
			for i, wantRestart := range tc.wantRestarts {
				t.Run(strconv.Itoa(i), func(t *testing.T) {
					restarts, copies = 0, 0
					w.checkForNewVersions()
					if restarts != wantRestart || copies != tc.wantCopies[i] {
						t.Errorf("expected: restart=%v copies=%v, got restart=%v copies=%v",
							wantRestart, tc.wantCopies[i], restarts, copies)
					}
				})
			}
		})
	}
}

func TestFCopierAtomicAndSymlinkSafe(t *testing.T) {
	tmpDir := t.TempDir()
	victimFile := filepath.Join(tmpDir, "victim")
	if err := os.WriteFile(victimFile, []byte("original"), 0600); err != nil {
		t.Fatalf("write victim: %v", err)
	}

	destDir := filepath.Join(tmpDir, "bin")
	if err := os.Mkdir(destDir, 0755); err != nil {
		t.Fatalf("mkdir destDir: %v", err)
	}
	targetPath := filepath.Join(destDir, "gochessclient.wasm")
	if err := os.Symlink(victimFile, targetPath); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	a := newArtifactAt("gochessclient.wasm", "emmettkotlikoff/", targetPath, 0644)
	if err := (FCopier{}).Copy(a, strings.NewReader("new-binary-data")); err != nil {
		t.Fatalf("Copy failed: %v", err)
	}

	// Victim file must remain untouched (symlink was replaced atomically, not followed)
	victimData, err := os.ReadFile(victimFile)
	if err != nil {
		t.Fatalf("read victim: %v", err)
	}
	if string(victimData) != "original" {
		t.Fatalf("symlink was followed! victim contents=%q", string(victimData))
	}

	// Target file should now be a regular file with 0644 mode
	info, err := os.Lstat(targetPath)
	if err != nil {
		t.Fatalf("lstat target: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("target is still a symlink")
	}
	if info.Mode().Perm() != 0644 {
		t.Errorf("expected mode 0644, got %o", info.Mode().Perm())
	}

	// Destination directory that is itself a symlink must be rejected
	symlinkDir := filepath.Join(tmpDir, "symlink_bin")
	if err := os.Symlink(destDir, symlinkDir); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	badArtifact := newArtifactAt("website", "emmettkotlikoff/", filepath.Join(symlinkDir, "website"), 0755)
	if err := (FCopier{}).Copy(badArtifact, strings.NewReader("data")); err == nil {
		t.Errorf("expected Copy to reject symlink destination directory")
	}
}

func TestLMCachePermissions(t *testing.T) {
	tmpDir := t.TempDir()
	cacheDir := filepath.Join(tmpDir, "cache")
	mtimeFile := filepath.Join(cacheDir, "mtime")
	a := Artifact{LastModifiedFile: mtimeFile}

	now := time.Now().UTC().Truncate(time.Second)
	if err := (LMCache{}).set(a, &now); err != nil {
		t.Fatalf("cache set failed: %v", err)
	}
	dirInfo, err := os.Stat(cacheDir)
	if err != nil {
		t.Fatalf("stat cacheDir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0700 {
		t.Errorf("expected cache dir mode 0700, got %o", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(mtimeFile)
	if err != nil {
		t.Fatalf("stat mtimeFile: %v", err)
	}
	if fileInfo.Mode().Perm() != 0600 {
		t.Errorf("expected mtime file mode 0600, got %o", fileInfo.Mode().Perm())
	}

	got, err := (LMCache{}).get(a)
	if err != nil {
		t.Fatalf("cache get failed: %v", err)
	}
	if !got.Equal(now) {
		t.Errorf("expected %v, got %v", now, got)
	}
}

func TestRestartSystemdUnitAllowlist(t *testing.T) {
	if err := restartSystemdUnit("evil.service"); err == nil {
		t.Errorf("expected unknown unit to be denied")
	}
}

