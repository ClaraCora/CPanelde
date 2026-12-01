package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ClaraCora/CPanelde/internal/releaseverify"
)

func TestResolveDownloadURLUsesCPPComponentTags(t *testing.T) {
	cases := []struct {
		name    string
		version string
		want    string
	}{
		{name: "latest", version: "latest", want: "https://github.com/ClaraCora/CPP/releases/download/corade-latest/corade-linux-amd64"},
		{name: "semantic version", version: "v2.0.3", want: "https://github.com/ClaraCora/CPP/releases/download/corade-v2.0.3/corade-linux-amd64"},
		{name: "component tag", version: "corade-v2.0.3", want: "https://github.com/ClaraCora/CPP/releases/download/corade-v2.0.3/corade-linux-amd64"},
		{name: "signed build version", version: "v2.0.3+abc123", want: "https://github.com/ClaraCora/CPP/releases/download/corade-v2.0.3/corade-linux-amd64"},
		{name: "component build version", version: "corade-v2.0.3+abc123", want: "https://github.com/ClaraCora/CPP/releases/download/corade-v2.0.3/corade-linux-amd64"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := resolveDownloadURL("corade-linux-amd64", testCase.version); got != testCase.want {
				t.Fatalf("resolveDownloadURL() = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestExecutableBackupAndRestore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "corade")
	backup := path + ".bak"
	previous := bytes.Repeat([]byte("original"), 1<<17)
	if err := os.WriteFile(path, previous, 0700); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(path, backup); err != nil {
		t.Fatal(err)
	}
	// A read error after creating the temporary file must preserve the last copy.
	if err := copyFile(dir, backup); err == nil {
		t.Fatal("copying a directory succeeded")
	}
	if matches, err := filepath.Glob(filepath.Join(dir, ".corade-backup-*")); err != nil || len(matches) != 0 {
		t.Fatalf("unexpected backup files %v, %v", matches, err)
	}
	if err := os.WriteFile(path, []byte("candidate"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := restoreExecutable(path, backup, true); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, previous) {
		t.Fatal("restored executable differs", err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0700 {
		t.Fatal("restored permissions differ", err)
	}
	if err := os.WriteFile(backup, []byte("older backup"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := restoreExecutable(path, backup, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("restored a stale executable", err)
	}
	if data, err := os.ReadFile(backup); err != nil || string(data) != "older backup" {
		t.Fatal("changed an unrelated backup", err)
	}
}

func TestConfiguredHealthPort(t *testing.T) {
	for _, tc := range []struct {
		config string
		port   int
		bad    bool
	}{
		{"health_port: 4123\n", 4123, false},
		{"instances: [{health_port: 0}, {health_port: 4123}]\nhealth_port: 4444\n", 0, false},
		{"instances: [{health_port: 4123}, {health_port: 4444}]\n", 4123, false},
		{"health_port: [\n", 0, true},
		{"health_port: 65536\n", 0, true},
	} {
		path := filepath.Join(t.TempDir(), "config.yml")
		if err := os.WriteFile(path, []byte(tc.config), 0600); err != nil {
			t.Fatal(err)
		}
		port, err := configuredHealthPort(path)
		if port != tc.port || (err != nil) != tc.bad {
			t.Errorf("config %q: port %d, error %v", tc.config, port, err)
		}
	}
}

func TestLegacyBindingPreservesRunningConfiguration(t *testing.T) {
	for _, original := range []string{
		"control: {mode: device-platform, machine_id: mch_1}\n",
		"standalone: {enabled: true}\n",
		"instances: [{control: {url: https://panel.example}}]\n",
		"instances: [\n",
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yml")
		if err := os.WriteFile(path, []byte(original), 0600); err != nil {
			t.Fatal(err)
		}
		err := runConfigInit([]string{"--mode", "node", "--panel-url", "https://panel.example", "--node-id", "1", "--config", path})
		if err == nil {
			t.Fatal("accepted incompatible existing configuration")
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != original {
			t.Fatalf("changed original configuration, error %v", err)
		}
	}
}

func TestDeviceInstallMetadataKeepsPersistentIdentity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	original := "id: persisted-id\ncontrol: {mode: device-platform, url: 'https://panel.example/?private=example', machine_id: mch_1}\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := loadWritableRootConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	metaPath := filepath.Join(dir, "install-meta.json")
	if err := writeInstallMetaVersioned(metaPath, root, "test", ""); err != nil {
		t.Fatal(err)
	}
	meta, err := loadInstallMeta(metaPath)
	if err != nil || len(meta.Instances) != 1 {
		t.Fatal("missing device instance", err)
	}
	row := meta.Instances[0]
	if row.ID != "persisted-id" || meta.LatestInstanceID != row.ID || row.Mode != "device-platform" ||
		row.DeviceID != "mch_1" || row.PanelURL != "https://panel.example/" {
		t.Fatalf("unexpected device metadata: %+v", row)
	}
}

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDownloadVerifiedArtifactUsesSelectedManifest(t *testing.T) {
	const artifact = "corade-linux-arm64"
	const version = "v2.0.12+test"
	content := "candidate"
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	http.DefaultTransport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != resolveDownloadURL(artifact, version) {
			t.Fatalf("unexpected metadata or artifact request: %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(content)), Header: make(http.Header)}, nil
	})
	manifest := releaseverify.Manifest{artifact: sha256.Sum256([]byte(content))}
	dest := filepath.Join(t.TempDir(), "staged")
	if err := downloadVerifiedArtifact(manifest, artifact, version, dest); err != nil {
		t.Fatal(err)
	}
	content = "different release"
	if err := downloadVerifiedArtifact(manifest, artifact, version, dest); err == nil {
		t.Fatal("accepted an artifact from a different release")
	}
}

func TestOnlineUpgradeVersionGuard(t *testing.T) {
	for _, tc := range []struct {
		current, target string
		allowed         bool
	}{
		{"v2.0.14+build", "v2.0.14", true}, {"v2.0.14", "v2.0.15", true},
		{"v2.0.15", "v2.0.14+build", false}, {"v3.0.0-rc.1", "v2.0.14", false},
		{"v2.0.14-rc.1", "v2.0.14", true}, {"unknown", "v2.0.14", false},
	} {
		path := filepath.Join(t.TempDir(), "corade")
		if err := os.WriteFile(path, []byte("#!/bin/sh\necho '"+tc.current+" (built fixture)'\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if ok := checkInstalledUpgradeVersion(path, tc.target) == nil; ok != tc.allowed {
			t.Errorf("%s -> %s allowed=%v", tc.current, tc.target, ok)
		}
	}
}
