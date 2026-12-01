package deviceplatform

import (
	"context"
	_ "embed"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	installer "github.com/ClaraCora/CPanelde"
)

//go:embed fetch-upgrade.sh
var fetchUpgradeScript string

const (
	upgradeLogDir  = "/var/log/corade"
	upgradeLogPath = "/var/log/corade/upgrade.log"
)

type upgradeInitSystem string

const (
	upgradeSystemd upgradeInitSystem = "systemd"
	upgradeOpenRC  upgradeInitSystem = "openrc"
)

func scheduleAgentUpgrade(ctx context.Context, taskID, targetVersion, statePath, panelURL string) error {
	unitSuffix := sanitizeUnitSuffix(taskID)
	if unitSuffix == "" {
		return fmt.Errorf("invalid upgrade task id %q", taskID)
	}
	targetVersion = strings.TrimSpace(targetVersion)
	if err := validateUpgradeVersion(targetVersion); err != nil {
		return err
	}

	initSystem, err := detectUpgradeInitSystem()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(upgradeLogDir, 0o750); err != nil {
		return fmt.Errorf("create upgrade log directory: %w", err)
	}

	scheduleCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command := buildUpgradeCommand(scheduleCtx, initSystem, unitSuffix, targetVersion, taskID, upgradeResultPath(statePath), panelURL)
	command.WaitDelay = 2 * time.Second
	if output, commandErr := command.CombinedOutput(); commandErr != nil {
		if scheduleCtx.Err() != nil {
			return scheduleCtx.Err()
		}
		return fmt.Errorf("schedule Agent upgrade with %s: %w: %s", initSystem, commandErr, strings.TrimSpace(string(output)))
	}
	return nil
}

func detectUpgradeInitSystem() (upgradeInitSystem, error) {
	if _, err := os.Stat("/run/systemd/system"); err == nil {
		if _, lookupErr := exec.LookPath("systemd-run"); lookupErr == nil {
			return upgradeSystemd, nil
		}
	}
	if _, err := exec.LookPath("rc-service"); err == nil {
		return upgradeOpenRC, nil
	}
	return "", fmt.Errorf("no supported service manager found for Agent upgrade")
}

func buildUpgradeCommand(ctx context.Context, initSystem upgradeInitSystem, unitSuffix, version, taskID, resultPath, panelURL string) *exec.Cmd {
	deadline := strconv.FormatInt(time.Now().Add(30*time.Minute).Unix(), 10)
	script := "export CORADE_DOWNLOAD_DEADLINE=" + deadline + "; " + buildUpgradeScript(version, taskID, resultPath, panelURL)
	label := "corade-upgrade:" + taskID
	if initSystem == upgradeSystemd {
		// Transient service commands expand dollars before /bin/sh receives them.
		script = strings.ReplaceAll(script, "$", "$$")
		return exec.CommandContext(ctx, "systemd-run",
			"--unit=corade-agent-upgrade-"+unitSuffix,
			"--description=Upgrade Corade Agent",
			"--property=Type=oneshot",
			"--collect",
			"--no-block",
			"--property=StandardOutput=append:"+upgradeLogPath,
			"--property=StandardError=append:"+upgradeLogPath,
			"/bin/sh", "-c", script, label,
		)
	}

	// OpenRC has no transient-unit equivalent. nohup detaches the upgrade from
	// the Agent so rc-service can stop and replace the running binary safely.
	detached := "nohup /bin/sh -c " + shellQuote("sleep 2; "+script) + " " + shellQuote(label) + " >>" + shellQuote(upgradeLogPath) + " 2>&1 </dev/null &"
	return exec.CommandContext(ctx, "/bin/sh", "-c", detached)
}

func buildUpgradeScript(targetVersion, taskID, resultPath, panelURL string) string {
	installer := signedUpgradeInstaller(targetVersion, panelURL)
	if taskID == "" || resultPath == "" {
		return installer
	}
	// The installer stops and restarts this Agent. The detached shell therefore
	// records its terminal result on disk so either the current process (failure)
	// or the replacement process (success) can report it to CPanel.
	resultErrorPath := upgradeErrorPath(resultPath)
	marker := shellQuote(resultPath + "." + taskID + ".pid")
	return "umask 077; mkdir -p " + shellQuote(upgradeLogDir) + " 2>/dev/null || true; " +
		"printf '%s\n' " + shellQuote("Corade Agent upgrade started: task="+taskID+" target="+targetVersion) + "; " +
		"rm -f " + shellQuote(resultPath) + " " + shellQuote(resultErrorPath) + "; " +
		"printf '%s\\n' \"$$\" >" + marker + " || exit 125; " +
		"output_file=$(mktemp) || { printf '%s failed 125\n' " + shellQuote(taskID) + " >" + shellQuote(resultPath) + " 2>/dev/null || true; printf '%s' 'could not create upgrade output file' >" + shellQuote(resultErrorPath) + " 2>/dev/null || true; exit 125; }; trap 'rm -f \"$output_file\"' EXIT; " +
		"result_status=succeeded; result_code=0; if /bin/sh -c " + shellQuote(installer) + " >\"$output_file\" 2>&1; then :; else result_code=$?; result_status=failed; fi; " +
		"if grep -Fq " + shellQuote("switching to the panel's signed CPP package") + " \"$output_file\"; then printf '%s\\n' " + shellQuote("Switched to the panel's signed CPP package: target="+targetVersion) + "; fi; " +
		"grep -E '^Panel package resumed at byte [0-9]+$' \"$output_file\" || :; " +
		"printf '%s %s (%s)\\n' " + shellQuote("Agent upgrade "+taskID) + " \"$result_status\" \"$result_code\"; " +
		"if [ \"$result_status\" = failed ]; then " +
		"message_tmp=" + shellQuote(resultErrorPath) + ".$$; " +
		"tail -c 1800 \"$output_file\" 2>/dev/null | tr '\\r\\n' ' ' >\"$message_tmp\" || true; " +
		"if [ ! -s \"$message_tmp\" ]; then printf '%s' \"upgrade installer exited with status $result_code without diagnostic output\" >\"$message_tmp\"; fi; " +
		"mv \"$message_tmp\" " + shellQuote(resultErrorPath) + " 2>/dev/null || { cat \"$message_tmp\" >" + shellQuote(resultErrorPath) + " 2>/dev/null || true; rm -f \"$message_tmp\"; }; " +
		"fi; result_tmp=" + shellQuote(resultPath) + ".$$; " +
		"printf '%s %s %s\\n' " + shellQuote(taskID) + " \"$result_status\" \"$result_code\" >\"$result_tmp\"; " +
		"mv \"$result_tmp\" " + shellQuote(resultPath) + " 2>/dev/null || { cat \"$result_tmp\" >" + shellQuote(resultPath) + " 2>/dev/null || true; rm -f \"$result_tmp\"; }; rm -f " + marker + "; exit \"$result_code\""
}

// Upgrade versions become shell arguments in a detached command. Keep the
// accepted alphabet deliberately narrow so a server-side value can never
// inject another command into the installer.
func validateUpgradeVersion(version string) error {
	if len(version) > 128 || !regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:\+[a-zA-Z0-9._-]+)?$`).MatchString(version) {
		return fmt.Errorf("invalid upgrade target version")
	}
	return nil
}

func signedUpgradeInstaller(version, panelURL string) string {
	if validateUpgradeVersion(version) != nil {
		return "echo 'an exact signed release version is required' >&2; exit 1"
	}
	// Only the local instance configuration can supply the mirror. Keep HTTP
	// loopback controllers usable for their existing GitHub-only upgrades.
	endpoint, err := url.Parse(strings.TrimSpace(panelURL))
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery || strings.Contains(panelURL, "#") {
		panelURL = ""
	} else {
		panelURL = strings.TrimRight(endpoint.String(), "/")
	}
	return installer.PanelArchiveDownloader() + "set -- " + shellQuote(version) + " " + shellQuote(panelURL) + "\n" + fetchUpgradeScript
}

func shellQuote(value string) string {
	// validateUpgradeVersion currently excludes single quotes. Keep this helper
	// general so the command construction remains safe if the validator grows.
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func sanitizeUnitSuffix(value string) string {
	var result strings.Builder
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') || char == '_' || char == '-' {
			result.WriteRune(char)
		}
	}
	return result.String()
}
