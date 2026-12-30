package nas

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStatusRendersTableAndJSON(t *testing.T) {
	origSSH := runSSHFn
	t.Cleanup(func() { runSSHFn = origSSH })

	sample := `Welcome to TrueNAS
{
  "applied_apps": ["envoy", "radarr", "vmalert"],
  "consecutive_failed_runs": 1,
  "converged_commit": "a6def6c34e9916d5da1e9fb98410c1ee3a94843e",
  "deployed_commit": "a6def6c34e9916d5da1e9fb98410c1ee3a94843e",
  "failed_deploys": {"radarr": {"at": 1798600000, "count": 2, "error": "health probe timeout", "fp": "abc"}},
  "last_docker_gc": 1798600000,
  "last_good_reconciler": "40abf85e11112222333344445555666677778888",
  "live_apps": {
    "envoy": {"custom_app": true, "state": "RUNNING", "version": "v1.40.2_custom"},
    "radarr": {"custom_app": true, "state": "RUNNING", "version": "7.2.0_custom"},
    "stray": {"custom_app": true, "state": "STOPPED", "version": "1.0"},
    "vmalert": {"custom_app": true, "state": "RUNNING", "version": "v1.159.0_custom"}
  },
  "rollback_failed": {},
  "suspended": {"vmalert": {"at": 1798600000, "reason": "debug", "until": null}}
}`
	var seen sshRunSpec
	runSSHFn = func(_ context.Context, spec sshRunSpec) (string, error) {
		seen = spec
		return sample, nil
	}

	cmd := NewCommand()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"status", "--host", "192.168.120.10"})
	require.NoError(t, cmd.Execute())

	assert.Equal(t, "192.168.120.10", seen.Target.Host)
	assert.Contains(t, seen.Command, "--status")
	out := buf.String()
	assert.Contains(t, out, "a6def6c34e")
	assert.Contains(t, out, "CIRCUIT OPEN (2x: health probe timeout)")
	assert.Contains(t, out, "SUSPENDED (indefinite)")
	assert.Contains(t, out, "UNMANAGED")

	// --json passes raw payload cleanly
	buf.Reset()
	cmd = NewCommand()
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"status", "--json", "--host", "192.168.120.10"})
	require.NoError(t, cmd.Execute())
	assert.True(t, strings.HasPrefix(strings.TrimSpace(buf.String()), "{"))
}

func TestDiffRemoteAndLocalPack(t *testing.T) {
	origSSH := runSSHFn
	origRoot := findRepoRootFn
	t.Cleanup(func() {
		runSSHFn = origSSH
		findRepoRootFn = origRoot
	})

	// 1. Remote diff
	var seen sshRunSpec
	runSSHFn = func(_ context.Context, spec sshRunSpec) (string, error) {
		seen = spec
		if spec.Stdout != nil {
			_, _ = io.WriteString(spec.Stdout, "radarr: in sync\n")
		}
		return "", nil
	}

	cmd := NewCommand()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"diff", "radarr", "--no-pull", "--host", "nas01"})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, seen.Command, "--dry-run")
	assert.Contains(t, seen.Command, "--no-pull")
	assert.Contains(t, seen.Command, "--app")
	assert.Contains(t, seen.Command, "radarr")
	assert.Contains(t, buf.String(), "radarr: in sync")

	// 2. Local diff streams a valid tar.gz excluding __pycache__ & tests
	tmp := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tmp, "truenas", "apps", "demo"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "truenas", "apps", "demo", "compose.yaml"), []byte("services: {}\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(tmp, "truenas", "reconciler", "__pycache__"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "truenas", "reconciler", "__pycache__", "x.pyc"), []byte("junk"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(tmp, "truenas", "reconciler", "tests"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "truenas", "reconciler", "tests", "t.py"), []byte("pass"), 0o644))

	findRepoRootFn = func() (string, error) { return tmp, nil }
	var stdinBytes []byte
	runSSHFn = func(_ context.Context, spec sshRunSpec) (string, error) {
		seen = spec
		var err error
		stdinBytes, err = io.ReadAll(spec.Stdin)
		require.NoError(t, err)
		return "", nil
	}

	cmd = NewCommand()
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"diff", "--local", "demo", "--host", "nas01"})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, seen.Command, "--checkout")
	assert.Contains(t, seen.Command, "PYTHONDONTWRITEBYTECODE=1")
	assert.Contains(t, seen.Command, "demo")

	gr, err := gzip.NewReader(bytes.NewReader(stdinBytes))
	require.NoError(t, err)
	tr := tar.NewReader(gr)
	var entries []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		entries = append(entries, hdr.Name)
	}
	assert.Equal(t, []string{"truenas/apps/demo/compose.yaml"}, entries)
}

func TestApplySuspendResumeGCAndLogs(t *testing.T) {
	origSSH := runSSHFn
	t.Cleanup(func() { runSSHFn = origSSH })

	var commands []string
	runSSHFn = func(_ context.Context, spec sshRunSpec) (string, error) {
		commands = append(commands, spec.Command)
		return "", nil
	}

	cases := [][]string{
		{"apply", "envoy", "--force", "--no-ci-gate", "--host", "nas01"},
		{"reconcile", "--no-pull", "--host", "nas01"},
		{"suspend", "radarr", "--for", "4h", "--reason", "testing", "--host", "nas01"},
		{"resume", "radarr", "--host", "nas01"},
		{"gc", "--dry-run", "--host", "nas01"},
		{"logs", "-n", "50", "--host", "nas01"},
		{"logs", "envoy", "-n", "25", "-s", "envoy", "--host", "nas01"},
	}
	for _, argv := range cases {
		cmd := NewCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(argv)
		require.NoError(t, cmd.Execute(), "args=%v", argv)
	}

	require.Len(t, commands, len(cases))
	assert.Contains(t, commands[0], remoteLauncher)
	assert.Contains(t, commands[0], "--force")
	assert.Contains(t, commands[0], "--no-ci-gate")
	assert.Contains(t, commands[0], "envoy")
	assert.Contains(t, commands[1], "--no-pull")
	assert.Contains(t, commands[2], "--suspend")
	assert.Contains(t, commands[2], "4h")
	assert.Contains(t, commands[3], "--resume")
	assert.Contains(t, commands[4], "--gc")
	assert.Contains(t, commands[4], "--dry-run")
	assert.Contains(t, commands[5], remoteLogFile)
	assert.Contains(t, commands[6], "docker logs --tail 25")
}

func TestCompileInvokesLocalScript(t *testing.T) {
	origLocal := runLocalFn
	origRoot := findRepoRootFn
	t.Cleanup(func() {
		runLocalFn = origLocal
		findRepoRootFn = origRoot
	})

	tmp := t.TempDir()
	script := filepath.Join(tmp, "truenas", "reconciler", "compile.py")
	require.NoError(t, os.MkdirAll(filepath.Dir(script), 0o755))
	require.NoError(t, os.WriteFile(script, []byte("#!/usr/bin/env python3\n"), 0o755))
	findRepoRootFn = func() (string, error) { return tmp, nil }

	var gotName string
	var gotArgs []string
	runLocalFn = func(_ context.Context, name string, args []string, stdout, _ io.Writer) error {
		gotName = name
		gotArgs = args
		_, _ = io.WriteString(stdout, "ok\n")
		return nil
	}

	cmd := NewCommand()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"compile", "envoy"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "python3", gotName)
	assert.Equal(t, []string{script, "--root", tmp, "envoy"}, gotArgs)
	assert.Equal(t, "ok\n", buf.String())
}
