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

// runSSHFn executes a remote SSH command. Swappable in tests.
var runSSHFn = defaultRunSSH

// runLocalFn executes a local command (e.g. python3 compile.py). Swappable in tests.
var runLocalFn = defaultRunLocal

// findRepoRootFn locates the git repository root containing truenas/. Swappable in tests.
var findRepoRootFn = findRepoRoot

// NewCommand creates the `homeops-cli nas` command group.
func NewCommand() *cobra.Command {
	var opts targetOpts

	cmd := &cobra.Command{
		Use:   "nas",
		Short: "Manage TrueNAS (nas01) GitOps apps and reconciler",
		Long: `Inspect, diff, reconcile, suspend, resume, tail logs, run Docker GC, and
compile TrueNAS (nas01) custom-app GitOps manifests from your workstation.`,
	}

	cmd.PersistentFlags().StringVar(&opts.Host, "host", "", "TrueNAS SSH host or IP (default: homeops.yaml truenas.spice_host, $HOMEOPS_NAS_HOST, or nas01)")
	cmd.PersistentFlags().StringVar(&opts.User, "user", "", "TrueNAS SSH user (default: homeops.yaml truenas.ssh_user or truenas_admin)")
	cmd.PersistentFlags().StringVar(&opts.SSHKey, "ssh-key", "", "Path to SSH private key (default: homeops.yaml truenas/etcd ssh_key or ambient ssh config)")
	cmd.PersistentFlags().StringVar(&opts.Port, "port", defaultSSHPort, "TrueNAS SSH port")

	cmd.AddCommand(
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

func newStatusCommand(opts *targetOpts) *cobra.Command {
	var rawJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show nas01 reconciler status, commits, and live app states",
		RunE: func(cmd *cobra.Command, _ []string) error {
			target := resolveTarget(*opts)
			remote := fmt.Sprintf("sudo -n python3 %s --status", common.ShellQuote(remoteReconciler))
			out, err := runSSHFn(cmd.Context(), sshRunSpec{
				Target:  target,
				Command: remote,
				Timeout: 60 * time.Second,
			})
			if err != nil {
				return err
			}
			// TrueNAS SSH login banner may precede JSON; locate the opening '{'.
			idx := strings.IndexByte(out, '{')
			if idx < 0 {
				return fmt.Errorf("unexpected status output from %s (no JSON object found)", target.Host)
			}
			payload := strings.TrimSpace(out[idx:])
			if rawJSON {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), payload)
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
	_, _ = fmt.Fprintf(w, "Converged: %s  Deployed: %s  LKG: %s  Failed streak: %d  Last GC: %s\n\n",
		shortSHA(st.ConvergedCommit), shortSHA(st.DeployedCommit), shortSHA(st.LastGoodReconciler),
		st.ConsecutiveFailedRuns, gcStr)

	appliedSet := make(map[string]bool, len(st.AppliedApps))
	nameSet := make(map[string]bool, len(st.AppliedApps)+len(st.LiveApps))
	for _, a := range st.AppliedApps {
		appliedSet[a] = true
		nameSet[a] = true
	}
	for a := range st.LiveApps {
		if !strings.HasPrefix(a, "_") {
			nameSet[a] = true
		}
	}
	names := make([]string, 0, len(nameSet))
	for n := range nameSet {
		names = append(names, n)
	}
	sort.Strings(names)

	rows := make([][]string, 0, len(names))
	for _, n := range names {
		live, ok := st.LiveApps[n]
		state := "ABSENT"
		ver := "-"
		if ok {
			state = live.State
			if live.Version != "" {
				ver = live.Version
			}
		}
		var flags []string
		if !appliedSet[n] && ok {
			flags = append(flags, "UNMANAGED")
		}
		if s, ok := st.Suspended[n]; ok {
			if s.Until != nil {
				flags = append(flags, fmt.Sprintf("SUSPENDED until %s", time.Unix(*s.Until, 0).UTC().Format("15:04Z")))
			} else {
				flags = append(flags, "SUSPENDED (indefinite)")
			}
		}
		if f, ok := st.FailedDeploys[n]; ok {
			flags = append(flags, fmt.Sprintf("CIRCUIT OPEN (%dx: %s)", f.Count, truncate(f.Error, 48)))
		}
		if st.RollbackFailed[n] > 0 {
			flags = append(flags, "ROLLBACK FAILED")
		}
		flagStr := "ok"
		if len(flags) > 0 {
			flagStr = strings.Join(flags, "; ")
		}
		rows = append(rows, []string{n, state, ver, flagStr})
	}
	_, err := fmt.Fprintln(w, ui.Table([]string{"APP", "STATE", "VERSION", "STATUS"}, rows))
	return err
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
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
			_, err := runSSHFn(cmd.Context(), sshRunSpec{
				Target:  target,
				Command: joinShell(remoteArgs),
				Stdout:  cmd.OutOrStdout(),
				Stderr:  cmd.ErrOrStderr(),
				Timeout: 10 * time.Minute,
			})
			return err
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
	_, err = runSSHFn(cmd.Context(), sshRunSpec{
		Target:  target,
		Command: remote,
		Stdin:   bytes.NewReader(archive),
		Stdout:  cmd.OutOrStdout(),
		Stderr:  cmd.ErrOrStderr(),
		Timeout: 10 * time.Minute,
	})
	return err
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
			_, err := runSSHFn(cmd.Context(), sshRunSpec{
				Target:  target,
				Command: joinShell(remoteArgs),
				Stdout:  cmd.OutOrStdout(),
				Stderr:  cmd.ErrOrStderr(),
				Timeout: 20 * time.Minute,
			})
			return err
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
	cmd := &cobra.Command{
		Use:   "logs [app]",
		Short: "Tail reconciler logs (default) or an app's Docker container logs on nas01",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := resolveTarget(*opts)
			var remote string
			if len(args) == 0 {
				tailArgs := []string{"sudo", "-n", "tail", "-n", fmt.Sprintf("%d", lines)}
				if follow {
					tailArgs = append(tailArgs, "-f")
				}
				tailArgs = append(tailArgs, remoteLogFile)
				remote = joinShell(tailArgs)
			} else {
				app := args[0]
				svc := service
				if svc == "" {
					svc = app
				}
				// Find running/exited container matching ix-<app>-<svc> or first container in project ix-<app>
				fFlag := ""
				if follow {
					fFlag = " -f"
				}
				remote = fmt.Sprintf(
					`cid=$(sudo -n docker ps -aq --filter %s --filter %s | head -n1); [ -n "$cid" ] || cid=$(sudo -n docker ps -aq --filter %s | head -n1); [ -n "$cid" ] || { echo "no container found for app %s" >&2; exit 1; }; sudo -n docker logs --tail %d%s "$cid"`,
					common.ShellQuote("label=com.docker.compose.project=ix-"+app),
					common.ShellQuote("label=com.docker.compose.service="+svc),
					common.ShellQuote("label=com.docker.compose.project=ix-"+app),
					app,
					lines,
					fFlag,
				)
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
	return cmd
}

// ---- suspend / resume ------------------------------------------------------

func newSuspendCommand(opts *targetOpts) *cobra.Command {
	var duration string
	var reason string
	cmd := &cobra.Command{
		Use:   "suspend <app>",
		Short: "Temporarily pause reconciliation for an app on nas01",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := resolveTarget(*opts)
			remoteArgs := []string{
				"sudo", "-n", "python3", remoteReconciler,
				"--suspend", args[0],
				"--for", duration,
				"--reason", reason,
			}
			_, err := runSSHFn(cmd.Context(), sshRunSpec{
				Target:  target,
				Command: joinShell(remoteArgs),
				Stdout:  cmd.OutOrStdout(),
				Stderr:  cmd.ErrOrStderr(),
				Timeout: 2 * time.Minute,
			})
			return err
		},
	}
	cmd.Flags().StringVar(&duration, "for", "2h", "Pause duration (e.g. 30m, 2h, 1d, or indefinite)")
	cmd.Flags().StringVar(&reason, "reason", "manual pause", "Reason recorded in reconciler state")
	return cmd
}

func newResumeCommand(opts *targetOpts) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "resume <app>",
		Short: "Resume reconciliation (and clear any open circuit breaker) for an app on nas01",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := resolveTarget(*opts)
			remoteArgs := []string{"sudo", "-n", "python3", remoteReconciler, "--resume", args[0]}
			_, err := runSSHFn(cmd.Context(), sshRunSpec{
				Target:  target,
				Command: joinShell(remoteArgs),
				Stdout:  cmd.OutOrStdout(),
				Stderr:  cmd.ErrOrStderr(),
				Timeout: 2 * time.Minute,
			})
			return err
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
			remoteArgs := []string{"sudo", "-n", "python3", remoteReconciler, "--gc"}
			if dryRun {
				remoteArgs = append(remoteArgs, "--dry-run")
			}
			_, err := runSSHFn(cmd.Context(), sshRunSpec{
				Target:  target,
				Command: joinShell(remoteArgs),
				Stdout:  cmd.OutOrStdout(),
				Stderr:  cmd.ErrOrStderr(),
				Timeout: 10 * time.Minute,
			})
			return err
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
			pyArgs := append([]string{script, "--root", root}, args...)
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
