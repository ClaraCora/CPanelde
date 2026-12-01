package deviceplatform

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Exercise the detached shell and its result files without stopping a local
// service. The transfer and installed verifier stubs inject specific failures.
// The verifier's cryptography is exercised separately in internal/releaseverify.
func TestSignedUpgradeSourceSelection(t *testing.T) {
	const version = "v2.0.16+fixture"
	const panel = "https://sg1.example/subpath"
	dir := t.TempDir()
	write := func(name, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write("curl", `#!/bin/sh
set -eu
while [ "$#" -gt 1 ]; do
  case "$1" in -o) out=$2; shift ;; esac
  shift
done
case "$1" in
  https://github.com/ClaraCora/CPP/releases/download/corade-v2.0.16/*) src=github ;;
  https://sg1.example/subpath/ca/wj/releases/v2.0.16+fixture/*) src=panel ;;
  *) exit 3 ;;
esac
asset=${1##*/}
echo "$src $asset" >>"$TRACE"
if [ "$src:$asset" = github:release-manifest.sha256.sig ]; then
  case "$SCENARIO" in
    cert) exit 60 ;;
    timeout|cold|busy|redirect|both|badarchive|inner|rollback|panelcert) exit 28 ;;
  esac
fi
if [ "$src" = panel ]; then
  case "$SCENARIO" in
    redirect) printf '302'; exit 0 ;;
    both) exit 7 ;;
    panelcert) exit 60 ;;
    busy) printf '503'; exit 22 ;;
    cold) if [ ! -f "$TRACE.warm" ]; then touch "$TRACE.warm"; printf '503'; exit 22; fi ;;
  esac
fi
case "$asset" in
  corade-offline-linux.tar.gz) cp "$FIXTURES/bundle.tar.gz" "$out" ;;
  corade-install.sh) cp "$FIXTURES/primary-install" "$out" ;;
  agent-version.txt) if [ "$SCENARIO" = inner ]; then echo wrong >"$out"; else echo v2.0.16+fixture >"$out"; fi ;;
  *) printf sample >"$out" ;;
esac
printf 200
`)
	write("verifier", `#!/bin/sh
set -eu
test "$1" = verify-release && test "$9" = v2.0.16+fixture && test "$5" = "$7"
echo "verify $5" >>"$TRACE"
case "$SCENARIO:$5" in
  badsignature:agent-version.txt|wrongversion:agent-version.txt|baddigest:corade-install.sh|badarchive:corade-offline-linux.tar.gz)
    echo "verification rejected $5" >&2; exit 1 ;;
esac
`)
	write("primary-install", `#!/bin/sh
set -eu
test "$1 $2 $3" = 'upgrade --version v2.0.16+fixture'
test "$CORADE_CONTROL_URL" = https://sg1.example/subpath
echo 'apply github' >>"$TRACE"
[ "$SCENARIO" != installfail ] || { echo "primary install failed" >&2; exit 42; }
`)
	if err := os.MkdirAll(filepath.Join(dir, "corade-offline", "release"), 0700); err != nil {
		t.Fatal(err)
	}
	write("corade-offline/release/agent-version.txt", version+"\n")
	write("corade-offline/upgrade.sh", `#!/bin/sh
set -eu
test "$1" = --apply
echo 'apply panel' >>"$TRACE"
[ "$SCENARIO" != rollback ] || { echo "service health failed, rollback complete" >&2; exit 42; }
`)
	if out, err := exec.Command("tar", "-czf", filepath.Join(dir, "bundle.tar.gz"), "-C", dir, "corade-offline").CombinedOutput(); err != nil {
		t.Fatalf("create test package: %s: %v", out, err)
	}
	for _, tc := range []struct {
		scenario string
		wantCode int
		apply    string
		mirror   bool
		warmup   bool
	}{
		{"primary", 0, "github", false, false},
		{"installfail", 42, "github", false, false},
		{"timeout", 0, "panel", true, false},
		{"cold", 0, "panel", true, true},
		{"busy", 75, "", true, false},
		{"both", 75, "", true, false},
		{"badarchive", 1, "", true, false},
		{"inner", 1, "", true, false},
		{"rollback", 42, "panel", true, false},
		{"cert", 1, "", false, false},
		{"panelcert", 1, "", true, false},
		{"redirect", 1, "", true, false},
		{"badsignature", 1, "", false, false},
		{"wrongversion", 1, "", false, false},
		{"baddigest", 1, "", false, false},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			t.Parallel()
			run := t.TempDir()
			tracePath := filepath.Join(run, "trace")
			resultPath := filepath.Join(run, "result")
			// Replace only the root-owned verifier and log directory in this test.
			script := buildUpgradeScript(version, "task1", resultPath, panel)
			script = strings.ReplaceAll(script, "/usr/local/bin/coradectl", filepath.Join(dir, "verifier"))
			script = strings.ReplaceAll(script, upgradeLogDir, run)
			deadline := time.Now().Add(time.Minute)
			if tc.scenario == "busy" {
				deadline = time.Now().Add(3 * time.Second)
			}
			cmd := exec.Command("/bin/sh", "-c", script)
			cmd.Env = append(os.Environ(), "TMPDIR="+run, "FIXTURES="+dir, "PATH="+dir+":"+os.Getenv("PATH"),
				"TRACE="+tracePath, "SCENARIO="+tc.scenario, "CORADE_DOWNLOAD_DEADLINE="+strconv.FormatInt(deadline.Unix(), 10))
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.wantCode {
				t.Fatalf("installer: %v, want exit %d; log %s", err, tc.wantCode, out)
			}
			result, err := loadUpgradeResult(resultPath)
			if err != nil || result.TaskID != "task1" || result.Code != tc.wantCode ||
				(result.Status == "succeeded") != (tc.wantCode == 0) || (result.Message != "") != (tc.wantCode != 0) {
				t.Fatalf("task result: %+v, %v; log %s", result, err, out)
			}
			log, err := os.ReadFile(tracePath)
			if err != nil {
				t.Fatal(err)
			}
			trace := string(log)
			if strings.Contains(trace, "panel release-manifest.sha256") != tc.mirror ||
				strings.Contains(string(out), "Switched to the panel") != tc.mirror {
				t.Errorf("wrong source selection, trace=%s log=%s", trace, out)
			}
			wantCount := 0
			if tc.apply != "" {
				wantCount = 1
				verified := "verify corade-install.sh"
				if tc.apply == "panel" {
					verified = "verify corade-offline-linux.tar.gz"
				}
				if !strings.Contains(trace, verified+"\napply "+tc.apply+"\n") {
					t.Errorf("install did not immediately follow verification: %s", trace)
				}
			}
			if strings.Count(trace, "apply ") != wantCount {
				t.Errorf("unexpected number of installs: %s", trace)
			}
			if tc.warmup && strings.Count(trace, "panel release-manifest.sha256\n") != 2 {
				t.Errorf("cold panel never retried: %s", trace)
			}
		})
	}
}
