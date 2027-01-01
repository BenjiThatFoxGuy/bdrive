package cmd

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tgdrive/teldrive/internal/version"
)

// The upgrade scripts ship with the binary: nothing fetched at runtime is executed
// except a release that matches its published checksum.
//
//go:embed scripts/upgrade.sh scripts/upgrade.ps1
var upgradeScripts embed.FS

const (
	// Set by the Docker image, where the binary belongs to the image.
	containerEnv  = "BDRIVE_CONTAINER"
	watchtowerURL = "https://watchtower.nickfedor.com/latest/quickstart/"
	// The one binary kept for --rollback.
	previousSuffix = ".previous"
)

func NewUpdateCmd() *cobra.Command {
	var rollback bool
	cmd := &cobra.Command{
		Use:          "upgrade",
		Short:        "Upgrade BDrive",
		Long:         "Upgrade BDrive to the latest release. The replaced binary is kept for --rollback.",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if os.Getenv(containerEnv) != "" {
				return fmt.Errorf("upgrades are disabled in the Docker image: pull a newer image, or let Watchtower do it (%s)", watchtowerURL)
			}
			bin, err := executablePath()
			if err != nil {
				return err
			}
			if rollback {
				if err := rollbackBinary(bin); err != nil {
					return err
				}
				cmd.Println("Restored the previous binary. Database migrations are not undone.")
				cmd.Println("Restart BDrive to use it.")
				return nil
			}
			return runUpgradeScript(cmd, bin, version.Version)
		},
	}
	cmd.Flags().BoolVar(&rollback, "rollback", false, "swap back to the binary replaced by the last upgrade")
	return cmd
}

// executablePath follows symlinks so the real file is replaced, not the link.
func executablePath() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("find the running binary: %w", err)
	}
	return filepath.EvalSymlinks(path)
}

func runUpgradeScript(cmd *cobra.Command, bin, current string) error {
	name, shell := "upgrade.sh", []string{"sh"}
	if runtime.GOOS == "windows" {
		name, shell = "upgrade.ps1", []string{"powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File"}
	}
	script, err := upgradeScripts.ReadFile("scripts/" + name)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "bdrive-upgrade-script-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, script, 0o600); err != nil {
		return err
	}

	run := exec.CommandContext(cmd.Context(), shell[0], append(shell[1:], path)...)
	run.Env = append(scriptEnv(os.Environ(), runtime.GOOS),
		"BDRIVE_BIN="+bin,
		"BDRIVE_VERSION="+current,
		"BDRIVE_OS="+runtime.GOOS,
		"BDRIVE_ARCH="+runtime.GOARCH,
	)
	run.Stdout, run.Stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
	if err := run.Run(); err != nil {
		return fmt.Errorf("upgrade failed: %w", err)
	}
	return nil
}

// scriptEnv drops PSModulePath on Windows. PowerShell 7 hands its own down, and the
// Windows PowerShell we start then cannot load Get-FileHash or Expand-Archive.
func scriptEnv(env []string, goos string) []string {
	if goos != "windows" {
		return env
	}
	return slices.DeleteFunc(env, func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(name, "PSModulePath")
	})
}

// rollbackBinary swaps the binary with the kept one, so running it twice rolls forward
// again and there is never more than one spare on disk.
func rollbackBinary(bin string) error {
	previous, swap := bin+previousSuffix, bin+".rollback"
	if _, err := os.Stat(previous); errors.Is(err, fs.ErrNotExist) {
		return errors.New("there is no previous binary to roll back to")
	} else if err != nil {
		return err
	}
	if err := os.Rename(bin, swap); err != nil {
		return err
	}
	if err := os.Rename(previous, bin); err != nil {
		return errors.Join(err, os.Rename(swap, bin))
	}
	return os.Rename(swap, previous)
}
