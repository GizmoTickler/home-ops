package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"

	"homeops-cli/cmd/bootstrap"
	"homeops-cli/cmd/cluster"
	"homeops-cli/cmd/completion"
	configcmd "homeops-cli/cmd/config"
	"homeops-cli/cmd/flatcar"
	"homeops-cli/cmd/kubernetes"
	"homeops-cli/cmd/nas"
	opvault "homeops-cli/cmd/opvault"
	"homeops-cli/cmd/talos"
	"homeops-cli/cmd/vm"
	"homeops-cli/cmd/volsync"
	"homeops-cli/cmd/workstation"
	"homeops-cli/internal/common"
	"homeops-cli/internal/config"
	"homeops-cli/internal/constants"
	"homeops-cli/internal/ui"

	"charm.land/fang/v2"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var (
	version        = "dev"
	commit         = "none"
	date           = "unknown"
	logLevel       string
	assumeYes      bool
	configPath     string
	chooseFn       = ui.Choose
	signalNotifyFn = signal.Notify
	// executeRootCmdFn runs the root command through fang, which provides
	// styled help pages, styled error output, and version plumbing on top of
	// cobra. fang prints errors itself, so runApp only maps to an exit code.
	executeRootCmdFn = func(cmd *cobra.Command) error {
		return fang.Execute(cmd.Context(), cmd,
			fang.WithVersion(fmt.Sprintf("%s (commit: %s, built: %s)", version, commit, date)),
		)
	}
	stderrWriter io.Writer = os.Stderr
)

func main() {
	sigChan := make(chan os.Signal, 1)
	if code := runApp(sigChan); code != 0 {
		os.Exit(code)
	}
}

func runApp(sigChan chan os.Signal) int {
	resolveBuildInfo()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	signalNotifyFn(sigChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigChan
		_, _ = fmt.Fprintln(stderrWriter, "\nReceived interrupt signal, shutting down...")
		cancel()
	}()

	rootCmd := newRootCommand(ctx)
	if err := executeRootCmdFn(rootCmd); err != nil {
		// fang already rendered the error; just map it to an exit code.
		return 1
	}

	return 0
}

func newRootCommand(ctx context.Context) *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   "homeops-cli",
		Short: "HomeOps Infrastructure Management CLI",
		Long: `A comprehensive CLI tool for managing home infrastructure including
Flatcar/kubeadm (and legacy Talos) clusters, Kubernetes applications,
VolSync backups, and more.

Configuration lives in homeops.yaml (cluster topology, hypervisors, and
secret-backend references) — run 'homeops-cli config init' to scaffold one
and 'homeops-cli config doctor' to validate your setup.

Environment:
  HOMEOPS_CONFIG          path to the config file (same as --config)
  HOMEOPS_NO_INTERACTIVE  set to 1 to disable interactive prompts (CI mode)`,
		Version: fmt.Sprintf("%s (commit: %s, built: %s)", version, commit, date),
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			// Set global log level from flag (if provided) before any command runs
			if logLevel != "" {
				common.SetGlobalLogLevel(logLevel)
			}
			ui.SetAssumeYes(assumeYes)
			// Record --config before any command loads the configuration.
			if configPath != "" {
				config.SetExplicitPath(configPath)
			}
			config.Get()
			if err := config.LoadError(); err != nil && config.IsExplicitLoadError(err) {
				return err
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := config.LoadError(); err != nil && config.IsExplicitLoadError(err) {
				return err
			}
			// Only launch the interactive menu on a real terminal; when stdin is
			// piped or redirected (scripts, CI), print help instead of blocking.
			if !stdinIsTerminal() || os.Getenv(constants.EnvHomeOpsNoInteract) == "1" {
				return cmd.Help()
			}
			return showInteractiveMenu(cmd)
		},
	}

	// Add global flags
	rootCmd.PersistentFlags().StringVar(&logLevel, "log-level", "", "Set log level (debug, info, warn, error)")
	rootCmd.PersistentFlags().BoolVarP(&assumeYes, "yes", "y", false, "Assume yes for all confirmation prompts (non-interactive)")
	rootCmd.PersistentFlags().StringVar(&configPath, "config", "", "Path to the homeops config file (default: ./homeops.yaml, <git root>/homeops.yaml, or ~/.config/homeops/config.yaml)")

	// Set global environment variables
	setEnvironment()

	// Add subcommands
	rootCmd.AddCommand(
		bootstrap.NewCommand(),
		completion.NewCommand(),
		cluster.NewCommand(),
		configcmd.NewCommand(),
		flatcar.NewCommand(),
		flatcar.NewFCOSCommand(),
		kubernetes.NewCommand(),
		nas.NewCommand(),
		talos.NewCommand(),
		vm.NewVMCommand(),
		opvault.NewCommand(),
		volsync.NewCommand(),
		workstation.NewCommand(),
		newSelfUpdateCommand(),
		newVersionCommand(),
	)

	// Enable completion for all commands
	rootCmd.CompletionOptions.DisableDefaultCmd = true

	// Set context on root command - subcommands can access via cmd.Context()
	rootCmd.SetContext(ctx)

	return rootCmd
}

// stdinIsTerminal reports whether stdin is attached to a terminal (vs a pipe
// or redirect), so interactive prompts are only offered where a user can type.
func stdinIsTerminal() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

func showInteractiveMenu(rootCmd *cobra.Command) error {
	if err := config.LoadError(); err != nil && config.IsExplicitLoadError(err) {
		return err
	}
	ui.PrintBanner(fmt.Sprintf("homeops %s — clusters, VMs, and secrets from one CLI", version))
	for {
		// Build the menu from the live command tree so it never drifts from the
		// registered subcommands. Skip hidden + non-interactive helpers.
		var labels []string
		for _, c := range rootCmd.Commands() {
			if c.Hidden || c.Name() == "completion" || c.Name() == "help" {
				continue
			}
			if menuUnsupportedCommands[c.CommandPath()] {
				continue
			}
			label := c.Name()
			if c.Short != "" {
				label += " - " + c.Short
			}
			labels = append(labels, label)
		}
		labels = append(labels, "Exit - Exit the application")

		selected, err := chooseFn("Select a command to run:", labels)
		if err != nil {
			// User cancelled (Ctrl+C) - exit cleanly
			return nil
		}
		if strings.HasPrefix(selected, "Exit") {
			return nil
		}

		// Resolve the command name = the token before " - " (label format above).
		cmdName := selected
		if i := strings.Index(selected, " - "); i >= 0 {
			cmdName = selected[:i]
		}
		var target *cobra.Command
		for _, c := range rootCmd.Commands() {
			if c.Name() == cmdName {
				target = c
				break
			}
		}
		if target == nil {
			return rootCmd.Help()
		}

		switch {
		case target.HasSubCommands():
			if err := showSubcommandMenu(target); err != nil {
				return err
			}
		case target.RunE != nil:
			// A failing command must not tear down the whole menu session;
			// surface the error and loop back to the main menu.
			if err := runMenuCommand(target); err != nil {
				printMenuCommandError(err)
			}
		case target.Run != nil:
			target.Run(target, []string{})
		default:
			_ = target.Help()
		}
	}
}

// printMenuCommandError shows a command's error in the interactive menu without
// terminating the session. User cancellations (Ctrl+C) are silent.
func printMenuCommandError(err error) {
	if err == nil || ui.IsCancellation(err) {
		return
	}
	_, _ = fmt.Fprintf(stderrWriter, "\nError: %s\n\n", err.Error())
}

func showSubcommandMenu(cmd *cobra.Command) error {
	for {
		// Build list of subcommands
		var subcommands []string
		for _, subcmd := range cmd.Commands() {
			if subcmd.Hidden {
				continue
			}
			if menuUnsupportedCommands[subcmd.CommandPath()] {
				continue
			}
			subcommands = append(subcommands, fmt.Sprintf("%s - %s", subcmd.Name(), subcmd.Short))
		}
		subcommands = appendSyntheticMenuSubcommands(cmd, subcommands)

		if len(subcommands) == 0 {
			return cmd.Help()
		}

		// Add Back option
		subcommands = append(subcommands, "Back - Return to main menu")

		selected, err := chooseFn(fmt.Sprintf("Select a %s subcommand:", cmd.Name()), subcommands)
		if err != nil {
			// User cancelled (Ctrl+C) - exit cleanly
			return nil
		}

		// Check for Back option
		if strings.HasPrefix(selected, "Back") {
			return nil // Return to main menu
		}

		// Extract subcommand name from selection (everything before " - ")
		parts := strings.SplitN(selected, " - ", 2)
		if len(parts) == 0 {
			return cmd.Help()
		}
		subcmdName := parts[0]

		// Find and execute the selected subcommand
		for _, subcmd := range cmd.Commands() {
			if subcmd.Name() == subcmdName {
				// If this subcommand has its own subcommands, show another menu
				if subcmd.HasSubCommands() {
					if err := showSubcommandMenu(subcmd); err != nil {
						return err
					}
					continue // Return to this menu after subcommand menu returns
				}
				// Run the leaf, then loop back to THIS submenu (not the main
				// menu) so navigation stays where the user is. Errors are shown
				// but never end the session.
				if subcmd.RunE != nil {
					if err := runMenuCommand(subcmd); err != nil {
						printMenuCommandError(err)
					}
					break
				}
				if subcmd.Run != nil {
					subcmd.Run(subcmd, []string{})
					break
				}
				_ = subcmd.Help()
				break
			}
		}
	}
}

func appendSyntheticMenuSubcommands(cmd *cobra.Command, subcommands []string) []string {
	if cmd == nil {
		return subcommands
	}
	if cmd.CommandPath() != "homeops-cli vm" {
		return subcommands
	}
	for _, subcmd := range cmd.Commands() {
		if subcmd.Name() == "list-all" {
			return append(subcommands, fmt.Sprintf("%s - %s", subcmd.Name(), subcmd.Short))
		}
	}
	return subcommands
}

// menuArgsInputFn prompts for a command's positional arguments. Swappable
// for tests.
var menuArgsInputFn = ui.Input

// runMenuCommand executes a leaf command selected from the interactive menu.
// The menu bypasses cobra's argument parsing, so validate first: a command
// that requires positionals gets an input prompt for them (and its usage when
// the prompt is left empty) instead of panicking on args[0].
func runMenuCommand(cmd *cobra.Command) error {
	if requiresFlagDrivenInvocation(cmd) {
		fmt.Printf("%s requires flags or structured options that the interactive menu cannot safely collect yet.\n\n", cmd.CommandPath())
		return cmd.Help()
	}
	args := []string{}
	if err := cmd.ValidateArgs(args); err != nil {
		raw, inputErr := menuArgsInputFn(fmt.Sprintf("Arguments for '%s':", cmd.Use), "")
		if inputErr != nil && ui.IsCancellation(inputErr) {
			return nil // user cancelled the prompt — back to the menu
		}
		if inputErr != nil || strings.TrimSpace(raw) == "" {
			fmt.Printf("%s needs arguments (%v) — run it directly:\n\n", cmd.CommandPath(), err)
			return cmd.Help()
		}
		args = strings.Fields(raw)
		if err := cmd.ValidateArgs(args); err != nil {
			fmt.Printf("%s: %v\n\n", cmd.CommandPath(), err)
			return cmd.Help()
		}
	}
	return cmd.RunE(cmd, args)
}

func requiresFlagDrivenInvocation(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	if menuUnsupportedCommands[cmd.CommandPath()] {
		return true
	}
	flags := cmd.Flags()
	requiredFlags := false
	flags.VisitAll(func(flag *pflag.Flag) {
		if requiredFlags {
			return
		}
		if flag.Annotations != nil {
			if _, ok := flag.Annotations[cobra.BashCompOneRequiredFlag]; ok {
				requiredFlags = true
			}
		}
	})
	return requiredFlags
}

var menuUnsupportedCommands = map[string]bool{
	"homeops-cli k8s force-sync-externalsecret": true,
	"homeops-cli k8s suspend":                   true,
	"homeops-cli k8s resume":                    true,
	"homeops-cli nas suspend":                   true,
	"homeops-cli nas resume":                    true,
	"homeops-cli op move":                       true,
	"homeops-cli op duplicate":                  true,
	"homeops-cli op create":                     true,
	"homeops-cli op edit":                       true,
	"homeops-cli volsync suspend":               true,
	"homeops-cli volsync resume":                true,
}

// resolveBuildInfo fills version/commit/date from the Go toolchain's
// embedded VCS metadata when the Makefile ldflags didn't stamp them (plain
// `go build` / `go install` still gets a real commit and build time).
func resolveBuildInfo() {
	if info, ok := debug.ReadBuildInfo(); ok {
		applyBuildInfo(info)
	}
}

func applyBuildInfo(info *debug.BuildInfo) {
	if version == "dev" && info.Main.Version != "" && info.Main.Version != "(devel)" {
		version = info.Main.Version
	}
	dirty := false
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			if commit == "none" && len(setting.Value) >= 8 {
				commit = setting.Value[:8]
			}
		case "vcs.time":
			if date == "unknown" {
				date = setting.Value
			}
		case "vcs.modified":
			dirty = setting.Value == "true"
		}
	}
	if dirty && commit != "none" {
		commit += "-dirty"
	}
	if version == "dev" && commit != "none" {
		version = "dev (" + commit + ")"
	}
}

// newVersionCommand exposes the build info as `homeops-cli version` so
// scripts don't have to parse --help output.
func newVersionCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version, commit, and build date",
		Run: func(cmd *cobra.Command, args []string) {
			ui.PrintBanner("")
			fmt.Printf("homeops-cli %s\ncommit: %s\nbuilt:  %s\n", version, commit, date)
		},
	}
}

func setEnvironment() {
	// Set default environment variables if not already set
	// KUBECONFIG and TALOSCONFIG should use global environment variables

	// Convert relative path to absolute for MINIJINJA_CONFIG_FILE
	minijinjaConfig := "./.minijinja.toml"
	if absPath, err := filepath.Abs(minijinjaConfig); err == nil {
		minijinjaConfig = absPath
	}

	envDefaults := map[string]string{
		constants.EnvMiniJinjaConfig: minijinjaConfig,
	}

	for key, defaultValue := range envDefaults {
		if os.Getenv(key) == "" {
			if err := os.Setenv(key, defaultValue); err != nil {
				// Log the error but continue execution
				// Note: We can't use logger here as it may not be initialized yet
				fmt.Fprintf(os.Stderr, "Warning: failed to set environment variable %s: %v\n", key, err)
			}
		}
	}
}
