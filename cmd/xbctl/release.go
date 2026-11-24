package main

import (
	"errors"
	"flag"
	"os"
	"path/filepath"

	"github.com/ClaraCora/CPanelde/internal/releaseverify"
)

func runVerifyRelease(args []string) error {
	flags := flag.NewFlagSet("verify-release", flag.ContinueOnError)
	directory := flags.String("directory", "", "directory containing signed release metadata")
	artifact := flags.String("artifact", "", "signed asset name")
	file := flags.String("file", "", "downloaded asset path")
	version := flags.String("version", "", "required release version")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *directory == "" || *artifact == "" || *file == "" || flags.NArg() != 0 {
		return errors.New("verify-release requires --directory, --artifact and --file")
	}
	return releaseverify.VerifyArtifact(*directory, *artifact, *file, *version)
}

func downloadReleaseMetadata(directory, version string) (releaseverify.Manifest, string, error) {
	for _, item := range []struct {
		name  string
		limit int64
	}{
		{"release-manifest.sha256", 64 << 10},
		{"release-manifest.sha256.sig", 64},
		{"agent-version.txt", 256},
	} {
		if err := downloadFileBounded(resolveDownloadURL(item.name, version), filepath.Join(directory, item.name), item.limit); err != nil {
			return nil, "", err
		}
	}
	data, err := os.ReadFile(filepath.Join(directory, "release-manifest.sha256"))
	if err != nil {
		return nil, "", err
	}
	signature, err := os.ReadFile(filepath.Join(directory, "release-manifest.sha256.sig"))
	if err != nil {
		return nil, "", err
	}
	manifest, err := releaseverify.Verify(data, signature)
	if err != nil {
		return nil, "", err
	}
	resolved, err := manifest.VerifyVersion(filepath.Join(directory, "agent-version.txt"), version)
	if err != nil {
		return nil, "", err
	}
	return manifest, resolved, nil
}

func downloadVerifiedArtifact(manifest releaseverify.Manifest, artifact, version, destination string) error {
	// The caller owns this private staging directory and removes it on error.
	if err := downloadFile(resolveDownloadURL(artifact, version), destination); err != nil {
		return err
	}
	return manifest.VerifyFile(artifact, destination)
}
