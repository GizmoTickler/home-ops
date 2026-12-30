package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"homeops-cli/internal/config"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewRootCommandAndEnvironment(t *testing.T) {
	t.Setenv("MINIJINJA_CONFIG_FILE", "")
	cmd := newRootCommand(context.Background())

	assert.Equal(t, "homeops-cli", cmd.Use)
	assert.True(t, cmd.CompletionOptions.DisableDefaultCmd)
	assert.Equal(t, context.Background(), cmd.Context())
	assert.NotNil(t, cmd.VersionTemplate())

	minijinjaConfig := os.Getenv("MINIJINJA_CONFIG_FILE")
	require.NotEmpty(t, minijinjaConfig)
	assert.True(t, filepath.IsAbs(minijinjaConfig))

	subcommands := map[string]bool{}
	for _, subcmd := range cmd.Commands() {
		subcommands[subcmd.Name()] = true
	}
	assert.True(t, subcommands["bootstrap"])
	assert.True(t, subcommands["completion"])
	assert.True(t, subcommands["k8s"])
	assert.True(t, subcommands["nas"])
	assert.True(t, subcommands["talos"])
	assert.True(t, subcommands["volsync"])
	assert.True(t, subcommands["workstation"])
}

// menuSeq builds a chooseFn that yields each selection once, then returns
// "Back" forever. Submenus loop until the user picks Back, so a fake that
// returns a fixed leaf would spin; this drains the meaningful selections and
// then exits cleanly.
func menuSeq(selections ...string) func(string, []string) (string, error) {
	var idx int
	return func(prompt string, options []string) (string, error) {
		if idx < len(selections) {
			s := selections[idx]
			idx++
			return s, nil
		}
		return "Back - Return to main menu", nil
	}
}

func TestShowInteractiveMenu(t *testing.T) {
	originalChoose := chooseFn
	t.Cleanup(func() { chooseFn = originalChoose })

	t.Run("exit immediately", func(t *testing.T) {
		chooseFn = func(prompt string, options []string) (string, error) {
			assert.Contains(t, prompt, "Select a command")
			return "Exit - Exit the application", nil
		}
		require.NoError(t, showInteractiveMenu(&cobra.Command{Use: "homeops-cli"}))
	})

	t.Run("runs leaf command then exits", func(t *testing.T) {
		var chooseCalls int
		var ran bool
		chooseFn = func(prompt string, options []string) (string, error) {
			chooseCalls++
			if chooseCalls == 1 {
				return "workstation - Setup workstation tools", nil
			}
			return "Exit - Exit the application", nil
		}

		rootCmd := &cobra.Command{Use: "homeops-cli"}
		rootCmd.AddCommand(&cobra.Command{
			Use: "workstation",
			RunE: func(cmd *cobra.Command, args []string) error {
				ran = true
				return nil
			},
		})

		require.NoError(t, showInteractiveMenu(rootCmd))
		assert.True(t, ran)
	})

	t.Run("unknown selection falls back to help", func(t *testing.T) {
		chooseFn = func(prompt string, options []string) (string, error) {
			return "mystery command", nil
		}

		var helped bool
		rootCmd := &cobra.Command{Use: "homeops-cli"}
		rootCmd.SetHelpFunc(func(cmd *cobra.Command, args []string) {
			helped = true
		})

		require.NoError(t, showInteractiveMenu(rootCmd))
		assert.True(t, helped)
	})

	t.Run("cancel exits cleanly", func(t *testing.T) {
		chooseFn = func(prompt string, options []string) (string, error) {
			return "", errors.New("cancelled")
		}
		require.NoError(t, showInteractiveMenu(&cobra.Command{Use: "homeops-cli"}))
	})
}

func TestShowSubcommandMenu(t *testing.T) {
	originalChoose := chooseFn
	t.Cleanup(func() { chooseFn = originalChoose })

	t.Run("back exits submenu", func(t *testing.T) {
		chooseFn = func(prompt string, options []string) (string, error) {
			assert.Contains(t, prompt, "Select a talos subcommand")
			return "Back - Return to main menu", nil
		}

		cmd := &cobra.Command{Use: "talos"}
		cmd.AddCommand(&cobra.Command{Use: "status", Short: "status"})
		require.NoError(t, showSubcommandMenu(cmd))
	})

	t.Run("runs subcommand", func(t *testing.T) {
		var ran bool
		chooseFn = menuSeq("status - Show status")

		cmd := &cobra.Command{Use: "talos"}
		cmd.AddCommand(&cobra.Command{
			Use:   "status",
			Short: "Show status",
			RunE: func(cmd *cobra.Command, args []string) error {
				ran = true
				return nil
			},
		})

		require.NoError(t, showSubcommandMenu(cmd))
		assert.True(t, ran)
	})

	t.Run("nested submenu returns to parent", func(t *testing.T) {
		// Select the cluster subgroup, then its status leaf; menuSeq then
		// returns Back to exit the cluster submenu and again to exit talos.
		var ran bool
		chooseFn = menuSeq("cluster - Cluster operations", "status - Show status")

		cmd := &cobra.Command{Use: "talos"}
		clusterCmd := &cobra.Command{Use: "cluster", Short: "Cluster operations"}
		clusterCmd.AddCommand(&cobra.Command{
			Use:   "status",
			Short: "Show status",
			Run: func(cmd *cobra.Command, args []string) {
				ran = true
			},
		})
		cmd.AddCommand(clusterCmd)

		require.NoError(t, showSubcommandMenu(cmd))
		assert.True(t, ran)
	})

	t.Run("no visible subcommands shows help", func(t *testing.T) {
		chooseFn = func(prompt string, options []string) (string, error) {
			return "", nil
		}

		var helped bool
		cmd := &cobra.Command{Use: "talos"}
		cmd.AddCommand(&cobra.Command{Use: "hidden", Hidden: true})
		cmd.SetHelpFunc(func(cmd *cobra.Command, args []string) {
			helped = true
		})

		require.NoError(t, showSubcommandMenu(cmd))
		assert.True(t, helped)
	})
}

func TestRunApp(t *testing.T) {
	originalNotify := signalNotifyFn
	originalExecute := executeRootCmdFn
	originalStderr := stderrWriter
	t.Cleanup(func() {
		signalNotifyFn = originalNotify
		executeRootCmdFn = originalExecute
		stderrWriter = originalStderr
	})

	t.Run("success and signal cancels context", func(t *testing.T) {
		var stderr bytes.Buffer
		stderrWriter = &stderr
		signalNotifyFn = func(c chan<- os.Signal, sig ...os.Signal) {}
		sigChan := make(chan os.Signal, 1)
		executeRootCmdFn = func(cmd *cobra.Command) error {
			go func() {
				time.Sleep(10 * time.Millisecond)
				sigChan <- os.Interrupt
			}()
			select {
			case <-cmd.Context().Done():
				return nil
			case <-time.After(time.Second):
				t.Fatal("expected command context to be cancelled")
				return nil
			}
		}

		code := runApp(sigChan)
		assert.Equal(t, 0, code)
		assert.Contains(t, stderr.String(), "Received interrupt signal")
	})

	t.Run("execute error returns non-zero exit code", func(t *testing.T) {
		// fang renders the error itself; runApp only maps it to an exit code.
		signalNotifyFn = func(c chan<- os.Signal, sig ...os.Signal) {}
		executeRootCmdFn = func(cmd *cobra.Command) error {
			return errors.New("boom")
		}

		code := runApp(make(chan os.Signal, 1))
		assert.Equal(t, 1, code)
	})
}

func TestMenuGuardsPositionalCommands(t *testing.T) {
	originalChoose, originalInput := chooseFn, menuArgsInputFn
	t.Cleanup(func() { chooseFn, menuArgsInputFn = originalChoose, originalInput })

	t.Run("required-arg command prompts for the arguments", func(t *testing.T) {
		chooseFn = menuSeq("get - Get an item")
		menuArgsInputFn = func(prompt, placeholder string) (string, error) {
			assert.Contains(t, prompt, "get <item>")
			return "talosdeploy", nil
		}
		var got []string
		cmd := &cobra.Command{Use: "op"}
		cmd.AddCommand(&cobra.Command{
			Use:   "get <item>",
			Short: "Get an item",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				got = args
				return nil
			},
		})
		require.NoError(t, showSubcommandMenu(cmd))
		assert.Equal(t, []string{"talosdeploy"}, got)
	})

	t.Run("empty prompt answer shows help instead of panicking", func(t *testing.T) {
		chooseFn = menuSeq("get - Get an item")
		menuArgsInputFn = func(string, string) (string, error) { return "  ", nil }
		cmd := &cobra.Command{Use: "op"}
		cmd.AddCommand(&cobra.Command{
			Use:   "get <item>",
			Short: "Get an item",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return fmt.Errorf("touched %s", args[0]) // would panic pre-guard
			},
		})
		require.NoError(t, showSubcommandMenu(cmd))
	})

	t.Run("wrong arg count from prompt shows help", func(t *testing.T) {
		chooseFn = menuSeq("get - Get an item")
		menuArgsInputFn = func(string, string) (string, error) { return "one two", nil }
		ran := false
		cmd := &cobra.Command{Use: "op"}
		cmd.AddCommand(&cobra.Command{
			Use:   "get <item>",
			Short: "Get an item",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				ran = true
				return nil
			},
		})
		require.NoError(t, showSubcommandMenu(cmd))
		assert.False(t, ran)
	})

	t.Run("optional-arg command still runs", func(t *testing.T) {
		var got []string
		chooseFn = menuSeq("ip - Show IPs")
		cmd := &cobra.Command{Use: "vm"}
		cmd.AddCommand(&cobra.Command{
			Use:   "ip [name]",
			Short: "Show IPs",
			Args:  cobra.MaximumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				got = args
				return nil
			},
		})
		require.NoError(t, showSubcommandMenu(cmd))
		assert.Empty(t, got)
	})

	t.Run("flag-driven command is redirected to help", func(t *testing.T) {
		var ran bool
		chooseFn = menuSeq("suspend - Suspend")
		cmd := &cobra.Command{Use: "homeops-cli"}
		volsyncCmd := &cobra.Command{Use: "volsync"}
		sub := &cobra.Command{
			Use:   "suspend [name]",
			Short: "Suspend",
			RunE: func(cmd *cobra.Command, args []string) error {
				ran = true
				return nil
			},
		}
		sub.Flags().Bool("all", false, "all")
		volsyncCmd.AddCommand(sub)
		cmd.AddCommand(volsyncCmd)
		require.NoError(t, showSubcommandMenu(volsyncCmd))
		assert.False(t, ran)
	})
}

func TestRootCommandHonorsExplicitConfigErrors(t *testing.T) {
	config.ResetForTesting()
	t.Cleanup(config.ResetForTesting)
	t.Setenv(config.EnvConfigFile, "/definitely/missing/homeops.yaml")
	originalExplicit := configPath
	t.Cleanup(func() { configPath = originalExplicit })

	cmd := newRootCommand(context.Background())
	err := cmd.PersistentPreRunE(cmd, nil)
	require.Error(t, err)
	assert.True(t, config.IsExplicitLoadError(err))
}

func TestRootConfigFlagWinsAfterCommandTreeConstruction(t *testing.T) {
	config.ResetForTesting()
	t.Cleanup(config.ResetForTesting)
	origConfigPath := configPath
	t.Cleanup(func() { configPath = origConfigPath })
	configPath = ""

	tempCWD := t.TempDir()
	t.Chdir(tempCWD)
	fixturePath := writeRootConfigFixture(t, t.TempDir(), "fixture-cluster", "fixture.k8s.test")

	cmd := newRootCommand(context.Background())
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{
		"flatcar", "gen-kubeadm",
		"--node", "k8s-0",
		"--mode", "init",
		"--config", fixturePath,
	})

	require.NoError(t, cmd.Execute())
	out := buf.String()
	assert.Contains(t, out, "clusterName: fixture-cluster")
	assert.Contains(t, out, `- "fixture.k8s.test"`)
	assert.Equal(t, fixturePath, config.Get().Source)
}

func writeRootConfigFixture(t *testing.T, dir, clusterName, endpoint string) string {
	t.Helper()
	path := filepath.Join(dir, "homeops.yaml")
	content := strings.Join([]string{
		"cluster:",
		"  name: " + clusterName,
		"  endpoint: " + endpoint,
		"hypervisors:",
		"  proxmox:",
		"    snippets_dir: /fixture/snippets",
		"",
	}, "\n")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestApplyBuildInfoFallsBackToVCS(t *testing.T) {
	origVersion, origCommit, origDate := version, commit, date
	t.Cleanup(func() { version, commit, date = origVersion, origCommit, origDate })

	t.Run("unstamped build picks up VCS metadata", func(t *testing.T) {
		version, commit, date = "dev", "none", "unknown"
		applyBuildInfo(&debug.BuildInfo{
			Main: debug.Module{Version: "(devel)"},
			Settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: "15522fe1deadbeef"},
				{Key: "vcs.time", Value: "2026-06-12T18:00:00Z"},
				{Key: "vcs.modified", Value: "true"},
			},
		})
		assert.Equal(t, "15522fe1-dirty", commit)
		assert.Equal(t, "2026-06-12T18:00:00Z", date)
		assert.Equal(t, "dev (15522fe1-dirty)", version)
	})

	t.Run("ldflags stamping wins", func(t *testing.T) {
		version, commit, date = "2026.6.0", "abc12345", "2026-06-12"
		applyBuildInfo(&debug.BuildInfo{
			Settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: "ffff0000ffff0000"},
				{Key: "vcs.time", Value: "1970-01-01T00:00:00Z"},
			},
		})
		assert.Equal(t, "2026.6.0", version)
		assert.Equal(t, "abc12345", commit)
		assert.Equal(t, "2026-06-12", date)
	})
}
