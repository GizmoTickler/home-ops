// Package nas implements the `homeops-cli nas` command group for managing
// TrueNAS (nas01) GitOps custom apps and the nas01 reconciler from a
// workstation over SSH (plus local artifact compilation via compile.py).
package nas

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"homeops-cli/internal/common"
	"homeops-cli/internal/config"
	"homeops-cli/internal/ui"
)

const (
	remoteReconciler = "/mnt/flashstor/secure-scripts/apps-gitops/home-ops/truenas/reconciler/reconcile.py"
	remoteLauncher   = "/mnt/flashstor/secure-scripts/apps-gitops/launcher.py"
	remoteLogFile    = "/mnt/flashstor/secure-scripts/apps-gitops/state/reconcile.log"
	defaultSSHPort   = "22"
	defaultSSHUser   = "truenas_admin"
	defaultNASHost   = "nas01"
	envNASHost       = "HOMEOPS_NAS_HOST"
)

// targetOpts captures SSH target settings shared across `homeops-cli nas` subcommands.
type targetOpts struct {
	Host   string
	User   string
	SSHKey string
	Port   string
}

// sshRunSpec describes a remote SSH execution (capture or stream, with optional stdin).
type sshRunSpec struct {
	Target  targetOpts
	Command string
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	Timeout time.Duration
}

// Swappable hooks for unit testing.
var (
	runSSHFn       = defaultRunSSH
	runLocalFn     = defaultRunLocal
	findRepoRootFn = findRepoRoot
	spinWithFuncFn = ui.SpinWithFunc
	filterPromptFn = ui.Filter
	choosePromptFn = ui.Choose
	inputPromptFn  = ui.Input
	confirmFn      = ui.Confirm
)

// NewCommand creates the `homeops-cli nas` command group.
func NewCommand() *cobra.Command {
	var opts targetOpts

	cmd := &cobra.Command{
		Use:   "nas",
		Short: "Manage TrueNAS (nas01) GitOps apps and reconciler",
		Long: `Inspect, diff, reconcile, suspend, resume, tail logs, run Docker GC,
launch the live Bubbletea dashboard, and compile TrueNAS (nas01) GitOps manifests.`,
	}

	cmd.PersistentFlags().StringVar(&opts.Host, "host", "", "TrueNAS SSH host or IP (default: homeops.yaml truenas.spice_host, $HOMEOPS_NAS_HOST, or nas01)")
	cmd.PersistentFlags().StringVar(&opts.User, "user", "", "TrueNAS SSH user (default: homeops.yaml truenas.ssh_user or truenas_admin)")
	cmd.PersistentFlags().StringVar(&opts.SSHKey, "ssh-key", "", "Path to SSH private key (default: homeops.yaml truenas/etcd ssh_key or ambient ssh config)")
	cmd.PersistentFlags().StringVar(&opts.Port, "port", defaultSSHPort, "TrueNAS SSH port")

	cmd.AddCommand(
		newDashboardCommand(&opts),
		newStatusCommand(&opts),
		newDiffCommand(&opts),
		newApplyCommand(&opts),
		newLogsCommand(&opts),
		newSuspendCommand(&opts),
		newResumeCommand(&opts),
		newGCCommand(&opts),
		newCompileCommand(),
	)

	return cmd
}

func resolveTarget(in targetOpts) targetOpts {
	cfg := config.Get()
	out := in
	if out.Host == "" {
		out.Host = os.Getenv(envNASHost)
	}
	if out.Host == "" && cfg != nil {
		out.Host = cfg.Hypervisors.TrueNAS.SpiceHost
	}
	if out.Host == "" {
		out.Host = defaultNASHost
	}
	if out.User == "" && cfg != nil {
		out.User = cfg.Hypervisors.TrueNAS.SSHUser
	}
	if out.User == "" {
		out.User = defaultSSHUser
	}
	if out.SSHKey == "" && cfg != nil {
		out.SSHKey = cfg.Hypervisors.TrueNAS.SSHKey
		if out.SSHKey == "" {
			out.SSHKey = cfg.State.EtcdBackup.Upload.SSHKey
		}
	}
	if out.SSHKey != "" {
		expanded := expandTilde(out.SSHKey)
		if _, err := os.Stat(expanded); err == nil {
			out.SSHKey = expanded
		} else if in.SSHKey == "" {
			// Fall back cleanly to ~/.ssh/config / ssh-agent when default path isn't present on this machine.
			out.SSHKey = ""
		} else {
			out.SSHKey = expanded
		}
	}
	if out.Port == "" {
		out.Port = defaultSSHPort
	}
	return out
}

func expandTilde(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

func buildSSHArgs(t targetOpts) []string {
	args := []string{
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "NumberOfPasswordPrompts=0",
		"-p", t.Port,
	}
	if t.SSHKey != "" {
		args = append(args, "-i", t.SSHKey, "-o", "IdentitiesOnly=yes")
	}
	return append(args, fmt.Sprintf("%s@%s", t.User, t.Host))
}

func defaultRunSSH(ctx context.Context, spec sshRunSpec) (string, error) {
	runCtx := ctx
	if runCtx == nil {
		runCtx = context.Background()
	}
	if spec.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(runCtx, spec.Timeout)
		defer cancel()
	}
	args := append(buildSSHArgs(spec.Target), spec.Command)
	// #nosec G204 -- ssh binary with explicit argument vector
	c := exec.CommandContext(runCtx, "ssh", args...)
	c.Stdin = spec.Stdin

	var outBuf, errBuf bytes.Buffer
	if spec.Stdout != nil {
		c.Stdout = spec.Stdout
	} else {
		c.Stdout = &outBuf
	}
	if spec.Stderr != nil {
		c.Stderr = spec.Stderr
	} else {
		c.Stderr = &errBuf
	}

	if err := c.Run(); err != nil {
		if spec.Stderr != nil {
			return outBuf.String(), fmt.Errorf("ssh %s: %w", spec.Target.Host, err)
		}
		detail := strings.TrimSpace(errBuf.String())
		if detail != "" {
			return outBuf.String(), fmt.Errorf("ssh %s: %w: %s", spec.Target.Host, err, detail)
		}
		return outBuf.String(), fmt.Errorf("ssh %s: %w", spec.Target.Host, err)
	}
	return outBuf.String(), nil
}

func defaultRunLocal(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
	runCtx := ctx
	if runCtx == nil {
		runCtx = context.Background()
	}
	// #nosec G204 -- caller passes explicit binary and argument list
	c := exec.CommandContext(runCtx, name, args...)
	c.Stdout = stdout
	c.Stderr = stderr
	return c.Run()
}

func findRepoRoot() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir := cwd
	for {
		if st, err := os.Stat(filepath.Join(dir, "truenas", "apps")); err == nil && st.IsDir() {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not locate truenas/apps/ above %s", cwd)
		}
		dir = parent
	}
}

func listLocalApps(repoRoot string) []string {
	appsDir := filepath.Join(repoRoot, "truenas", "apps")
	entries, err := os.ReadDir(appsDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(appsDir, e.Name(), "compose.yaml")); err == nil {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// ---- status ----------------------------------------------------------------

type nasStatus struct {
	ConvergedCommit       string                       `json:"converged_commit"`
	DeployedCommit        string                       `json:"deployed_commit"`
	LastGoodReconciler    string                       `json:"last_good_reconciler"`
	ConsecutiveFailedRuns int                          `json:"consecutive_failed_runs"`
	LastDockerGC          *int64                       `json:"last_docker_gc"`
	Suspended             map[string]suspendedEntry    `json:"suspended"`
	FailedDeploys         map[string]failedDeployEntry `json:"failed_deploys"`
	RollbackFailed        map[string]int               `json:"rollback_failed"`
	AppliedApps           []string                     `json:"applied_apps"`
	LiveApps              map[string]liveAppEntry      `json:"live_apps"`
}

type suspendedEntry struct {
	Until  *int64 `json:"until"`
	Reason string `json:"reason"`
	At     int64  `json:"at"`
}

type failedDeployEntry struct {
	FP    string `json:"fp"`
	At    int64  `json:"at"`
	Count int    `json:"count"`
	Error string `json:"error"`
}

type liveAppEntry struct {
	State     string `json:"state"`
	CustomApp bool   `json:"custom_app"`
	Version   string `json:"version"`
}

func fetchNASStatusRaw(ctx context.Context, target targetOpts) (string, error) {
	remote := fmt.Sprintf("sudo -n python3 %s --status", common.ShellQuote(remoteReconciler))
	out, err := runSSHFn(ctx, sshRunSpec{
		Target:  target,
		Command: remote,
		Timeout: 60 * time.Second,
	})
	if err != nil {
		return "", err
	}
	// TrueNAS SSH login banner may precede JSON; locate the opening '{'.
	idx := strings.IndexByte(out, '{')
	if idx < 0 {
		return "", fmt.Errorf("unexpected status output from %s (no JSON object found)", target.Host)
	}
	return strings.TrimSpace(out[idx:]), nil
}

func fetchNASStatus(ctx context.Context, target targetOpts) (*nasStatus, error) {
	payload, err := fetchNASStatusRaw(ctx, target)
	if err != nil {
		return nil, err
	}
	var st nasStatus
	if err := json.Unmarshal([]byte(payload), &st); err != nil {
		return nil, fmt.Errorf("parse nas status JSON: %w", err)
	}
	return &st, nil
}

func fetchAppNamesWithSpinner(ctx context.Context, target targetOpts) (*nasStatus, []string, error) {
	var st *nasStatus
	err := spinWithFuncFn(fmt.Sprintf("Fetching apps from %s...", target.Host), func() error {
		var fetchErr error
		st, fetchErr = fetchNASStatus(ctx, target)
		return fetchErr
	})
	if err != nil {
		return nil, nil, err
	}
	rows := buildDashRows(st)
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		names = append(names, r.Name)
	}
	return st, names, nil
}

func newStatusCommand(opts *targetOpts) *cobra.Command {
	var rawJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show nas01 reconciler status, commits, and live app states",
		RunE: func(cmd *cobra.Command, _ []string) error {
			target := resolveTarget(*opts)
			var payload string
			if rawJSON {
				var err error
				payload, err = fetchNASStatusRaw(cmd.Context(), target)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), payload)
				return err
			}
			err := spinWithFuncFn(fmt.Sprintf("Fetching reconciler status from %s...", target.Host), func() error {
				var fetchErr error
				payload, fetchErr = fetchNASStatusRaw(cmd.Context(), target)
				return fetchErr
			})
			if err != nil {
				return err
			}
			var st nasStatus
			if err := json.Unmarshal([]byte(payload), &st); err != nil {
				return fmt.Errorf("parse nas status JSON: %w", err)
			}
			return renderStatus(cmd.OutOrStdout(), &st)
		},
	}
	cmd.Flags().BoolVar(&rawJSON, "json", false, "Output raw JSON status")
	return cmd
}

func shortSHA(s string) string {
	if len(s) > 10 {
		return s[:10]
	}
	if s == "" {
		return "-"
	}
	return s
}

func renderStatus(w io.Writer, st *nasStatus) error {
	gcStr := "never"
	if st.LastDockerGC != nil && *st.LastDockerGC > 0 {
		gcStr = time.Unix(*st.LastDockerGC, 0).UTC().Format("2006-01-02 15:04Z")
	}
	summaryLine := fmt.Sprintf("Converged: %s  Deployed: %s  LKG: %s  Failed streak: %d  Last GC: %s",
		shortSHA(st.ConvergedCommit), shortSHA(st.DeployedCommit), shortSHA(st.LastGoodReconciler),
		st.ConsecutiveFailedRuns, gcStr)
	if box := ui.InfoBox("nas01 TrueNAS GitOps", summaryLine); box != "" {
		_, _ = fmt.Fprintln(w, box)
	} else {
		_, _ = fmt.Fprintln(w, summaryLine)
		_, _ = fmt.Fprintln(w)
	}

	dashRows := buildDashRows(st)
	rows := make([][]string, 0, len(dashRows))
	for _, r := range dashRows {
		rows = append(rows, []string{r.Name, r.State, r.Version, r.Status})
	}
	_, err := fmt.Fprintln(w, ui.Table([]string{"APP", "STATE", "VERSION", "STATUS"}, rows))
	return err
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	return s[:maxLen-3] + "..."
}

// ---- diff ------------------------------------------------------------------

func newDiffCommand(opts *targetOpts) *cobra.Command {
	var local bool
	var noPull bool
	cmd := &cobra.Command{
		Use:   "diff [app...]",
		Short: "Dry-run the nas01 reconciler (optionally against your uncommitted local truenas/ tree)",
		RunE: func(cmd *cobra.Command, args []string) error {
			target := resolveTarget(*opts)
			if local {
				return runLocalDiff(cmd, target, args)
			}
			remoteArgs := []string{"sudo", "-n", "python3", remoteReconciler, "--dry-run"}
			if noPull {
				remoteArgs = append(remoteArgs, "--no-pull")
			}
			for _, app := range args {
				remoteArgs = append(remoteArgs, "--app", app)
			}
			expected := len(args)
			if expected == 0 {
				if root, err := findRepoRootFn(); err == nil {
					expected = len(listLocalApps(root))
				}
			}
			title := fmt.Sprintf("Dry-run diff on %s", target.Host)
			if len(args) > 0 {
				title += fmt.Sprintf(" (%s)", strings.Join(args, ", "))
			}
			return runStreamCommand(cmd.Context(), title, expected, sshRunSpec{
				Target:  target,
				Command: joinShell(remoteArgs),
				Timeout: 10 * time.Minute,
			}, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	cmd.Flags().BoolVar(&local, "local", false, "Stream local uncommitted truenas/ tree to nas01 for live dry-run & preflight")
	cmd.Flags().BoolVar(&noPull, "no-pull", false, "Skip git fetch on nas01 (compare checked-out commit)")
	return cmd
}

func runLocalDiff(cmd *cobra.Command, target targetOpts, apps []string) error {
	root, err := findRepoRootFn()
	if err != nil {
		return err
	}
	archive, err := packTruenasTarGz(root)
	if err != nil {
		return fmt.Errorf("pack local truenas/: %w", err)
	}
	var appFlags strings.Builder
	for _, app := range apps {
		appFlags.WriteString(" --app ")
		appFlags.WriteString(common.ShellQuote(app))
	}
	remote := fmt.Sprintf(
		`d=$(mktemp -d /var/tmp/homeops-nas-diff.XXXXXX) && trap 'rm -rf "$d"' EXIT && tar -xzf - -C "$d" && sudo -n env PYTHONDONTWRITEBYTECODE=1 python3 "$d/truenas/reconciler/reconcile.py" --dry-run --no-pull --checkout "$d"%s`,
		appFlags.String(),
	)
	expected := len(apps)
	if expected == 0 {
		expected = len(listLocalApps(root))
	}
	title := fmt.Sprintf("Local dry-run diff on %s", target.Host)
	if len(apps) > 0 {
		title += fmt.Sprintf(" (%s)", strings.Join(apps, ", "))
	}
	return runStreamCommand(cmd.Context(), title, expected, sshRunSpec{
		Target:  target,
		Command: remote,
		Stdin:   bytes.NewReader(archive),
		Timeout: 10 * time.Minute,
	}, cmd.OutOrStdout(), cmd.ErrOrStderr())
}

func packTruenasTarGz(repoRoot string) ([]byte, error) {
	truenasDir := filepath.Join(repoRoot, "truenas")
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	err := filepath.WalkDir(truenasDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			base := d.Name()
			if base == "__pycache__" || base == ".pytest_cache" || rel == "truenas/reconciler/tests" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".pyc") || !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = rel
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		f, err := os.Open(path) // #nosec G304 -- walking repo truenas/ tree
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, f)
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if err != nil {
		_ = tw.Close()
		_ = gw.Close()
		return nil, err
	}
	if err := tw.Close(); err != nil {
		_ = gw.Close()
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ---- apply / reconcile -----------------------------------------------------

func newApplyCommand(opts *targetOpts) *cobra.Command {
	var force bool
	var noCIGate bool
	var noPull bool
	cmd := &cobra.Command{
		Use:     "apply [app...]",
		Aliases: []string{"reconcile"},
		Short:   "Trigger a live reconcile on nas01 (all apps or specific app(s))",
		RunE: func(cmd *cobra.Command, args []string) error {
			target := resolveTarget(*opts)
			if (force || noCIGate) && isInteractiveFn() {
				var warnings []string
				if force {
					warnings = append(warnings, "--force (bypasses rollback circuit breaker)")
				}
				if noCIGate {
					warnings = append(warnings, "--no-ci-gate (deploys unchecked branch tip)")
				}
				ok, err := confirmFn(fmt.Sprintf("Proceed with %s on %s?", strings.Join(warnings, " + "), target.Host), false)
				if err != nil {
					if ui.IsCancellation(err) {
						return nil
					}
					return err
				}
				if !ok {
					return nil
				}
			}
			remoteArgs := []string{"sudo", "-n", "python3", remoteLauncher, "--wait-lock", "300", "--if-locked", "fail"}
			if force {
				remoteArgs = append(remoteArgs, "--force")
			}
			if noCIGate {
				remoteArgs = append(remoteArgs, "--no-ci-gate")
			}
			if noPull {
				remoteArgs = append(remoteArgs, "--no-pull")
			}
			for _, app := range args {
				remoteArgs = append(remoteArgs, "--app", app)
			}
			expected := len(args)
			if expected == 0 {
				if root, err := findRepoRootFn(); err == nil {
					expected = len(listLocalApps(root))
				}
			}
			title := fmt.Sprintf("Reconciling %s", target.Host)
			if len(args) > 0 {
				title += fmt.Sprintf(" (%s)", strings.Join(args, ", "))
			}
			return runStreamCommand(cmd.Context(), title, expected, sshRunSpec{
				Target:  target,
				Command: joinShell(remoteArgs),
				Timeout: 20 * time.Minute,
			}, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Bypass rollback circuit breaker")
	cmd.Flags().BoolVar(&noCIGate, "no-ci-gate", false, "Emergency: deploy main tip without CI gate")
	cmd.Flags().BoolVar(&noPull, "no-pull", false, "Skip git fetch before reconciling")
	return cmd
}

// ---- logs ------------------------------------------------------------------

func newLogsCommand(opts *targetOpts) *cobra.Command {
	var lines int
	var follow bool
	var service string
	var pick bool
	cmd := &cobra.Command{
		Use:   "logs [app]",
		Short: "Tail reconciler logs (default) or an app's Docker container logs on nas01",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := resolveTarget(*opts)
			app := ""
			if len(args) == 1 {
				app = args[0]
			} else if pick && isInteractiveFn() {
				_, names, err := fetchAppNamesWithSpinner(cmd.Context(), target)
				if err != nil {
					return err
				}
				choices := append([]string{"(reconciler log)"}, names...)
				sel, err := filterPromptFn("Select log source:", choices)
				if err != nil {
					if ui.IsCancellation(err) {
						return nil
					}
					return err
				}
				if sel != "(reconciler log)" {
					app = sel
				}
			}
			var remote string
			if app == "" {
				tailArgs := []string{"sudo", "-n", "tail", "-n", fmt.Sprintf("%d", lines)}
				if follow {
					tailArgs = append(tailArgs, "-f")
				}
				tailArgs = append(tailArgs, remoteLogFile)
				remote = joinShell(tailArgs)
			} else {
				remote = buildContainerLogsCmd(app, service, lines, follow)
			}
			timeout := 2 * time.Minute
			if follow {
				timeout = 0
			}
			_, err := runSSHFn(cmd.Context(), sshRunSpec{
				Target:  target,
				Command: remote,
				Stdout:  cmd.OutOrStdout(),
				Stderr:  cmd.ErrOrStderr(),
				Timeout: timeout,
			})
			return err
		},
	}
	cmd.Flags().IntVarP(&lines, "lines", "n", 100, "Number of trailing log lines to show")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Stream logs continuously")
	cmd.Flags().StringVarP(&service, "service", "s", "", "Specific compose service name within the app")
	cmd.Flags().BoolVarP(&pick, "pick", "p", false, "Interactively pick the log source (reconciler or app)")
	return cmd
}

// ---- suspend / resume ------------------------------------------------------

func newSuspendCommand(opts *targetOpts) *cobra.Command {
	var duration string
	var reason string
	cmd := &cobra.Command{
		Use:   "suspend [app]",
		Short: "Temporarily pause reconciliation for an app on nas01",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := resolveTarget(*opts)
			app := ""
			if len(args) == 1 {
				app = args[0]
			} else {
				if !isInteractiveFn() {
					return fmt.Errorf("app name is required in non-interactive mode: homeops-cli nas suspend <app>")
				}
				_, names, err := fetchAppNamesWithSpinner(cmd.Context(), target)
				if err != nil {
					return err
				}
				if len(names) == 0 {
					return fmt.Errorf("no apps found on %s", target.Host)
				}
				app, err = filterPromptFn("Select app to suspend:", names)
				if err != nil {
					if ui.IsCancellation(err) {
						return nil
					}
					return err
				}
				if !cmd.Flags().Changed("for") {
					durChoice, err := choosePromptFn("Suspend duration:", []string{"30m", "2h", "6h", "24h", "indefinite"})
					if err != nil {
						if ui.IsCancellation(err) {
							return nil
						}
						return err
					}
					duration = durChoice
				}
				if !cmd.Flags().Changed("reason") {
					rIn, err := inputPromptFn("Reason for suspend:", reason)
					if err != nil {
						if ui.IsCancellation(err) {
							return nil
						}
						return err
					}
					if rIn != "" {
						reason = rIn
					}
				}
			}

			remoteArgs := []string{
				"sudo", "-n", "python3", remoteReconciler,
				"--suspend", app,
				"--for", duration,
				"--reason", reason,
			}
			var out string
			err := spinWithFuncFn(fmt.Sprintf("Suspending %s (%s) on %s...", app, duration, target.Host), func() error {
				var runErr error
				out, runErr = runSSHFn(cmd.Context(), sshRunSpec{
					Target:  target,
					Command: joinShell(remoteArgs),
					Timeout: 2 * time.Minute,
				})
				return runErr
			})
			if err != nil {
				return err
			}
			if box := ui.SuccessBox("Suspended "+app, fmt.Sprintf("Duration: %s  Reason: %s", duration, reason)); box != "" {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), box)
				return nil
			}
			if trimmed := strings.TrimSpace(out); trimmed != "" {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), trimmed)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&duration, "for", "2h", "Pause duration (e.g. 30m, 2h, 1d, or indefinite)")
	cmd.Flags().StringVar(&reason, "reason", "manual pause", "Reason recorded in reconciler state")
	return cmd
}

func newResumeCommand(opts *targetOpts) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "resume [app]",
		Short: "Resume reconciliation (and clear any open circuit breaker) for an app on nas01",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := resolveTarget(*opts)
			app := ""
			if len(args) == 1 {
				app = args[0]
			} else {
				if !isInteractiveFn() {
					return fmt.Errorf("app name is required in non-interactive mode: homeops-cli nas resume <app>")
				}
				st, names, err := fetchAppNamesWithSpinner(cmd.Context(), target)
				if err != nil {
					return err
				}
				// Surface suspended / circuit-open apps first for one-keystroke resumption.
				var prioritized, rest []string
				for _, n := range names {
					if _, isSusp := st.Suspended[n]; isSusp {
						prioritized = append(prioritized, n+" (suspended)")
					} else if _, isOpen := st.FailedDeploys[n]; isOpen {
						prioritized = append(prioritized, n+" (circuit open)")
					} else {
						rest = append(rest, n)
					}
				}
				choices := append(prioritized, rest...)
				if len(choices) == 0 {
					return fmt.Errorf("no apps found on %s", target.Host)
				}
				sel, err := filterPromptFn("Select app to resume:", choices)
				if err != nil {
					if ui.IsCancellation(err) {
						return nil
					}
					return err
				}
				app = strings.Fields(sel)[0]
			}

			remoteArgs := []string{"sudo", "-n", "python3", remoteReconciler, "--resume", app}
			var out string
			err := spinWithFuncFn(fmt.Sprintf("Resuming %s on %s...", app, target.Host), func() error {
				var runErr error
				out, runErr = runSSHFn(cmd.Context(), sshRunSpec{
					Target:  target,
					Command: joinShell(remoteArgs),
					Timeout: 2 * time.Minute,
				})
				return runErr
			})
			if err != nil {
				return err
			}
			if box := ui.SuccessBox("Resumed "+app, "Suspension & circuit breaker cleared"); box != "" {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), box)
				return nil
			}
			if trimmed := strings.TrimSpace(out); trimmed != "" {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), trimmed)
			}
			return nil
		},
	}
	return cmd
}

// ---- gc --------------------------------------------------------------------

func newGCCommand(opts *targetOpts) *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "gc",
		Short: "Run Docker unused-image and anonymous-volume garbage collection on nas01",
		RunE: func(cmd *cobra.Command, _ []string) error {
			target := resolveTarget(*opts)
			if !dryRun && isInteractiveFn() {
				ok, err := confirmFn(fmt.Sprintf("Prune unused old Docker images and anonymous volumes on %s?", target.Host), true)
				if err != nil {
					if ui.IsCancellation(err) {
						return nil
					}
					return err
				}
				if !ok {
					return nil
				}
			}
			remoteArgs := []string{"sudo", "-n", "python3", remoteReconciler, "--gc"}
			if dryRun {
				remoteArgs = append(remoteArgs, "--dry-run")
			}
			title := fmt.Sprintf("Docker GC on %s", target.Host)
			if dryRun {
				title += " (dry-run)"
			}
			return runStreamCommand(cmd.Context(), title, 0, sshRunSpec{
				Target:  target,
				Command: joinShell(remoteArgs),
				Timeout: 10 * time.Minute,
			}, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Report images/volumes that would be pruned without deleting")
	return cmd
}

// ---- compile ---------------------------------------------------------------

func newCompileCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "compile [envoy|gatus|east-west|aliases|compose|all] [app]",
		Short: "Inspect compiled Envoy, Gatus, East-West, or defaulted Compose artifacts locally",
		Args:  cobra.RangeArgs(0, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			root, err := findRepoRootFn()
			if err != nil {
				return err
			}
			script := filepath.Join(root, "truenas", "reconciler", "compile.py")
			if _, err := os.Stat(script); err != nil {
				return fmt.Errorf("compiler script not found at %s: %w", script, err)
			}

			resolvedArgs := append([]string(nil), args...)
			if len(resolvedArgs) == 0 && isInteractiveFn() {
				sel, err := choosePromptFn("Select compiled artifact to inspect:", []string{
					"all", "envoy", "gatus", "east-west", "aliases", "compose",
				})
				if err != nil {
					if ui.IsCancellation(err) {
						return nil
					}
					return err
				}
				resolvedArgs = append(resolvedArgs, sel)
			}
			if len(resolvedArgs) == 1 && resolvedArgs[0] == "compose" && isInteractiveFn() {
				apps := listLocalApps(root)
				if len(apps) > 0 {
					appSel, err := filterPromptFn("Select app compose to render:", apps)
					if err != nil {
						if ui.IsCancellation(err) {
							return nil
						}
						return err
					}
					resolvedArgs = append(resolvedArgs, appSel)
				}
			}

			pyArgs := append([]string{script, "--root", root}, resolvedArgs...)
			if err := runLocalFn(cmd.Context(), "python3", pyArgs, cmd.OutOrStdout(), cmd.ErrOrStderr()); err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) {
					return fmt.Errorf("compile.py failed (exit %d)", exitErr.ExitCode())
				}
				return err
			}
			return nil
		},
	}
	return cmd
}

func joinShell(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = common.ShellQuote(a)
	}
	return strings.Join(quoted, " ")
}
