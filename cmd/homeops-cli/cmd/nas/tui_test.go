package nas

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func keyRune(r rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: r, Text: string(r)}
}

func keySpecial(code rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: code}
}

func sampleDashboardStatus() *nasStatus {
	gc := int64(1798600000)
	return &nasStatus{
		ConvergedCommit:       "ce622b3511112222333344445555666677778888",
		DeployedCommit:        "ce622b3511112222333344445555666677778888",
		LastGoodReconciler:    "ce622b3511112222333344445555666677778888",
		ConsecutiveFailedRuns: 0,
		LastDockerGC:          &gc,
		AppliedApps:           []string{"envoy", "radarr", "vmalert"},
		LiveApps: map[string]liveAppEntry{
			"envoy":   {State: "RUNNING", CustomApp: true, Version: "v1.40.2_custom"},
			"radarr":  {State: "RUNNING", CustomApp: true, Version: "7.2.0_custom"},
			"vmalert": {State: "RUNNING", CustomApp: true, Version: "v1.159.0_custom"},
		},
		Suspended: map[string]suspendedEntry{
			"vmalert": {At: 1798600000, Reason: "debug", Until: nil},
		},
		FailedDeploys: map[string]failedDeployEntry{
			"radarr": {At: 1798600000, Count: 2, Error: "health timeout", FP: "abc"},
		},
		RollbackFailed: map[string]int{},
	}
}

func TestStreamModelTracksProgressHighlightsAndCompletion(t *testing.T) {
	m := newStreamModel("Dry-run diff on nas01", 2)

	var next tea.Model = m
	next, _ = next.Update(streamLineMsg("2026-12-30T17:50:02-0500 envoy: in sync (RUNNING)"))
	next, _ = next.Update(streamLineMsg("2026-12-30T17:50:03-0500 radarr: compose differs at: services.radarr.image"))
	next, _ = next.Update(streamLineMsg("2026-12-30T17:50:04-0500 radarr: would deploy (dry-run)"))
	next, _ = next.Update(streamLineMsg("2026-12-30T17:50:04-0500 run: OK (2/2 converged) in 2 s (dry-run)"))

	sm := next.(streamModel)
	assert.Len(t, sm.doneApps, 2)
	assert.True(t, sm.doneApps["envoy"])
	assert.True(t, sm.doneApps["radarr"])
	assert.Contains(t, sm.summary, "run: OK")
	assert.GreaterOrEqual(t, len(sm.highlights), 3)

	view := sm.View().Content
	assert.Contains(t, view, "Dry-run diff on nas01")
	assert.Contains(t, view, "2/2 apps")

	next, cmd := sm.Update(streamDoneMsg{err: nil})
	sm = next.(streamModel)
	assert.True(t, sm.finished)
	assert.NotNil(t, cmd)
	assert.Equal(t, "", sm.View().Content)
}

func TestDashboardModelNavigationFilterActionsAndConfirm(t *testing.T) {
	origSSH := runSSHFn
	t.Cleanup(func() { runSSHFn = origSSH })

	var ranCommands []string
	runSSHFn = func(_ context.Context, spec sshRunSpec) (string, error) {
		ranCommands = append(ranCommands, spec.Command)
		if spec.Stdout != nil {
			_, _ = io.WriteString(spec.Stdout, "envoy: in sync (RUNNING)\n")
		}
		return "", nil
	}

	m := newDashboardModel(context.Background(), targetOpts{Host: "nas01", User: "truenas_admin", Port: "22"})
	var cur tea.Model = m

	// Window resize + status load
	cur, _ = cur.Update(tea.WindowSizeMsg{Width: 110, Height: 30})
	cur, _ = cur.Update(dashStatusMsg{st: sampleDashboardStatus()})
	dm := cur.(dashboardModel)
	require.False(t, dm.loading)
	require.Len(t, dm.filtered, 3)
	assert.Equal(t, "envoy", dm.filtered[dm.cursor].Name)
	assert.True(t, dm.View().AltScreen)
	assert.Contains(t, dm.View().Content, "CIRCUIT OPEN")
	assert.Contains(t, dm.View().Content, "SUSPENDED")

	// Move down to radarr
	cur, _ = cur.Update(keyRune('j'))
	dm = cur.(dashboardModel)
	assert.Equal(t, "radarr", dm.filtered[dm.cursor].Name)

	// Open filter mode and filter to "vm" -> vmalert
	cur, _ = cur.Update(keyRune('/'))
	dm = cur.(dashboardModel)
	assert.Equal(t, modeFilter, dm.mode)
	cur, _ = cur.Update(keyRune('v'))
	cur, _ = cur.Update(keyRune('m'))
	cur, _ = cur.Update(keySpecial(tea.KeyEnter))
	dm = cur.(dashboardModel)
	assert.Equal(t, modeList, dm.mode)
	require.Len(t, dm.filtered, 1)
	assert.Equal(t, "vmalert", dm.filtered[0].Name)

	// Press 's' on already-suspended vmalert -> triggers immediate --resume
	cur, cmd := cur.Update(keyRune('s'))
	require.NotNil(t, cmd)
	dm = cur.(dashboardModel)
	assert.True(t, dm.loading)
	// Execute returned batch command's action msg directly via dashActionMsg
	cur, _ = cur.Update(dashActionMsg{title: "Resume: vmalert", output: "vmalert: resumed", reload: false})
	dm = cur.(dashboardModel)
	assert.Equal(t, modeOutput, dm.mode)
	assert.Contains(t, dm.View().Content, "Resume: vmalert")

	// Esc closes output drawer back to list; Esc clears filter
	cur, _ = cur.Update(keySpecial(tea.KeyEscape))
	dm = cur.(dashboardModel)
	assert.Equal(t, modeList, dm.mode)
	cur, _ = cur.Update(keySpecial(tea.KeyEscape))
	dm = cur.(dashboardModel)
	assert.Len(t, dm.filtered, 3)

	// Press 'a' on envoy -> asks y/n confirmation; 'y' executes remote launcher
	cur, _ = cur.Update(keyRune('a'))
	dm = cur.(dashboardModel)
	assert.Equal(t, modeConfirm, dm.mode)
	assert.Contains(t, dm.confirmPrompt, "Reconcile/apply envoy")
	cur, cmd = cur.Update(keyRune('y'))
	dm = cur.(dashboardModel)
	assert.Equal(t, modeList, dm.mode)
	assert.True(t, dm.loading)
	require.NotNil(t, cmd)

	// Press 'q' while loading quits cleanly
	_, quitCmd := cur.Update(keyRune('q'))
	assert.NotNil(t, quitCmd)
}

func TestDashboardCommandNonTTYFallback(t *testing.T) {
	origSSH := runSSHFn
	origInt := isInteractiveFn
	t.Cleanup(func() {
		runSSHFn = origSSH
		isInteractiveFn = origInt
	})

	isInteractiveFn = func() bool { return false }
	runSSHFn = func(_ context.Context, _ sshRunSpec) (string, error) {
		return `{"applied_apps":["envoy"],"live_apps":{"envoy":{"state":"RUNNING","custom_app":true,"version":"v1.40.2"}}}`, nil
	}

	cmd := NewCommand()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"dashboard", "--host", "nas01"})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, buf.String(), "envoy")
	assert.Contains(t, buf.String(), "RUNNING")
}

func TestInteractiveSuspendResumeCompileAndConfirmGuards(t *testing.T) {
	origSSH := runSSHFn
	origLocal := runLocalFn
	origRoot := findRepoRootFn
	origInt := isInteractiveFn
	origSpin := spinWithFuncFn
	origFilter := filterPromptFn
	origChoose := choosePromptFn
	origInput := inputPromptFn
	origConfirm := confirmFn
	t.Cleanup(func() {
		runSSHFn = origSSH
		runLocalFn = origLocal
		findRepoRootFn = origRoot
		isInteractiveFn = origInt
		spinWithFuncFn = origSpin
		filterPromptFn = origFilter
		choosePromptFn = origChoose
		inputPromptFn = origInput
		confirmFn = origConfirm
	})

	isInteractiveFn = func() bool { return true }
	spinWithFuncFn = func(_ string, fn func() error) error { return fn() }

	statusJSON := `{"applied_apps":["envoy","radarr"],"live_apps":{"envoy":{"state":"RUNNING","custom_app":true},"radarr":{"state":"RUNNING","custom_app":true}},"suspended":{"radarr":{"at":1,"reason":"debug"}},"failed_deploys":{}}`
	var sshCmds []string
	runSSHFn = func(_ context.Context, spec sshRunSpec) (string, error) {
		sshCmds = append(sshCmds, spec.Command)
		if spec.Command != "" && bytes.Contains([]byte(spec.Command), []byte("--status")) {
			return statusJSON, nil
		}
		return "ok\n", nil
	}

	// 1. Interactive suspend with no args uses fuzzy Filter + Choose duration + Input reason
	filterPromptFn = func(prompt string, opts []string) (string, error) {
		assert.Contains(t, prompt, "suspend")
		assert.Contains(t, opts, "envoy")
		return "envoy", nil
	}
	choosePromptFn = func(prompt string, _ []string) (string, error) {
		assert.Contains(t, prompt, "duration")
		return "6h", nil
	}
	inputPromptFn = func(_ string, _ string) (string, error) { return "testing route", nil }

	cmd := NewCommand()
	cmd.SetOut(io.Discard)
	cmd.SetArgs([]string{"suspend", "--host", "nas01"})
	require.NoError(t, cmd.Execute())
	require.GreaterOrEqual(t, len(sshCmds), 2)
	assert.Contains(t, sshCmds[len(sshCmds)-1], "--suspend")
	assert.Contains(t, sshCmds[len(sshCmds)-1], "envoy")
	assert.Contains(t, sshCmds[len(sshCmds)-1], "6h")
	assert.Contains(t, sshCmds[len(sshCmds)-1], "testing route")

	// 2. Interactive resume surfaces suspended app first and strips "(suspended)" suffix
	filterPromptFn = func(prompt string, opts []string) (string, error) {
		assert.Contains(t, prompt, "resume")
		require.NotEmpty(t, opts)
		assert.Equal(t, "radarr (suspended)", opts[0])
		return opts[0], nil
	}
	cmd = NewCommand()
	cmd.SetOut(io.Discard)
	cmd.SetArgs([]string{"resume", "--host", "nas01"})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, sshCmds[len(sshCmds)-1], "--resume")
	assert.Contains(t, sshCmds[len(sshCmds)-1], "radarr")

	// 3. Interactive apply --force cancels cleanly when Confirm returns false
	beforeLen := len(sshCmds)
	confirmFn = func(msg string, _ bool) (bool, error) {
		assert.Contains(t, msg, "--force")
		return false, nil
	}
	cmd = NewCommand()
	cmd.SetOut(io.Discard)
	cmd.SetArgs([]string{"apply", "--force", "--host", "nas01"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, beforeLen, len(sshCmds))

	// 4. Interactive gc cancels cleanly when Confirm returns error/cancellation
	confirmFn = func(_ string, _ bool) (bool, error) { return false, errors.New("cancelled by user") }
	cmd = NewCommand()
	cmd.SetOut(io.Discard)
	cmd.SetArgs([]string{"gc", "--host", "nas01"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, beforeLen, len(sshCmds))

	// 5. Interactive compile with no args picks "compose" then picks "radarr"
	tmp := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tmp, "truenas", "reconciler"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "truenas", "reconciler", "compile.py"), []byte("#!/usr/bin/env python3\n"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(tmp, "truenas", "apps", "radarr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "truenas", "apps", "radarr", "compose.yaml"), []byte("services: {}\n"), 0o644))
	findRepoRootFn = func() (string, error) { return tmp, nil }

	choosePromptFn = func(_ string, _ []string) (string, error) { return "compose", nil }
	filterPromptFn = func(_ string, opts []string) (string, error) {
		assert.Equal(t, []string{"radarr"}, opts)
		return "radarr", nil
	}
	var gotArgs []string
	runLocalFn = func(_ context.Context, _ string, args []string, _ io.Writer, _ io.Writer) error {
		gotArgs = args
		return nil
	}
	cmd = NewCommand()
	cmd.SetOut(io.Discard)
	cmd.SetArgs([]string{"compile"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, []string{filepath.Join(tmp, "truenas", "reconciler", "compile.py"), "--root", tmp, "compose", "radarr"}, gotArgs)
}
