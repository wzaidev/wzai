package computer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/maibot/maibot/internal/accounts"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
)

func newSandboxTestEnv(t *testing.T) (*accounts.Service, *db.Agent, *db.User, config.ComputerConfig, *Service) {
	t.Helper()
	t.Setenv("WZAI_SECRET_KEY", "")
	keyDir := t.TempDir()
	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "sandbox-test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	acc, err := accounts.New(gdb, keyDir)
	require.NoError(t, err)
	root, err := acc.RootUser()
	require.NoError(t, err)
	agent, err := acc.CreateAgent(root.ID, "SandboxAgent", "", nil)
	require.NoError(t, err)
	cfg := config.DefaultComputerConfig()
	cfg.Enabled = true
	cfg.WorkDir = t.TempDir()
	cfg.SaveState = true
	svc := New(cfg)
	require.NoError(t, svc.Start(context.Background()))
	t.Cleanup(func() { _ = svc.Stop(context.Background()) })
	return acc, agent, root, cfg, svc
}

func TestSandboxManagerSSHTargetRunCommandReadFileAndDisableClose(t *testing.T) {
	acc, agent, root, cfg, localSvc := newSandboxTestEnv(t)
	key, pub := newSSHTestKey(t, "")
	remoteRoot := filepath.Join(t.TempDir(), "work")
	srv := newFakeSSHServer(t, remoteRoot, fakeSSHServerOptions{authorizedKey: pub})
	require.NoError(t, os.WriteFile(filepath.Join(remoteRoot, "hello.txt"), []byte("line1\nline2\n"), 0o644))

	enabled := true
	created, err := acc.CreateSandbox(agent.ID, root, accounts.SandboxInput{
		Name: "prod", Host: srv.host(), Port: srv.port(), User: srv.user, AuthType: "key",
		PrivateKey: string(key), WorkingDir: srv.remoteRoot,
		HostKeyFingerprint: ssh.FingerprintSHA256(srv.publicKey),
		AllowNetwork:       true, Enabled: &enabled,
	})
	require.NoError(t, err)

	mgr := NewSandboxManager(acc, agent.ID, NewLocalExecutor(localSvc), cfg, nil)
	require.NoError(t, mgr.Refresh(context.Background()))
	assert.ElementsMatch(t, []string{"prod"}, mgr.Targets())
	assert.Equal(t, "prod", mgr.DefaultTarget())
	multi := mgr.Multi()

	// run_command through the SSH target selected by tool target arg.
	res, err := multi.RunCommand(WithTarget(context.Background(), "prod"), "echo hello", 5*time.Second)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, 0, res.ExitCode)
	assert.Equal(t, "hello\n", res.Stdout)

	// read_file through the same selected target.
	fileRes, err := multi.ReadFile(WithTarget(context.Background(), "prod"), FileReadRequest{Path: "hello.txt", Offset: 1, Limit: 10})
	require.NoError(t, err)
	assert.Contains(t, fileRes["content"], "line1")

	// Unknown target is rejected, never falls back to local.
	_, err = multi.RunCommand(WithTarget(context.Background(), "missing"), "echo x", time.Second)
	require.Error(t, err)

	// Disabling the target closes its executor on refresh and falls back local.
	disabled := false
	_, err = acc.UpdateSandbox(agent.ID, created.ID, root, accounts.SandboxPatch{Enabled: &disabled})
	require.NoError(t, err)
	require.NoError(t, mgr.Refresh(context.Background()))
	assert.Empty(t, mgr.Targets())
	require.Eventually(t, func() bool { return srv.connectionCount() == 0 }, 3*time.Second, 20*time.Millisecond,
		"disabling an SSH target must close its executor/connection")
	require.NoError(t, mgr.Close())
}

func TestSandboxManagerMultiAgentIsolationPriorityAndDelete(t *testing.T) {
	acc, agentA, root, cfg, localSvc := newSandboxTestEnv(t)
	agentB, err := acc.CreateAgent(root.ID, "AgentB", "", map[string]any{"sandbox_target": "prod"})
	require.NoError(t, err)
	_, err = acc.UpdateAgent(agentA.ID, root, accounts.AgentPatch{Config: map[string]any{"default_sandbox": "prod"}})
	require.NoError(t, err)

	key, pub := newSSHTestKey(t, "")
	mkTarget := func(agentID uint, name string) *fakeSSHServer {
		rootDir := filepath.Join(t.TempDir(), fmt.Sprintf("%d-%s", agentID, name))
		srv := newFakeSSHServer(t, rootDir, fakeSSHServerOptions{authorizedKey: pub})
		enabled := true
		_, cerr := acc.CreateSandbox(agentID, root, accounts.SandboxInput{
			Name: name, Host: srv.host(), Port: srv.port(), User: srv.user, AuthType: "key",
			PrivateKey: string(key), WorkingDir: srv.remoteRoot,
			HostKeyFingerprint: ssh.FingerprintSHA256(srv.publicKey), Enabled: &enabled,
		})
		require.NoError(t, cerr)
		return srv
	}
	_ = mkTarget(agentA.ID, "prod")
	_ = mkTarget(agentB.ID, "prod")
	_ = mkTarget(agentA.ID, "backup")

	mgr := NewSandboxManager(acc, agentA.ID, NewLocalExecutor(localSvc), cfg, nil)
	require.NoError(t, mgr.Refresh(context.Background()))
	assert.ElementsMatch(t, []string{"prod", "backup"}, mgr.AgentTargets(agentA.ID))
	assert.ElementsMatch(t, []string{"prod"}, mgr.AgentTargets(agentB.ID))
	assert.Equal(t, "prod", mgr.AgentDefaultTarget(agentA.ID))
	assert.Equal(t, "prod", mgr.AgentDefaultTarget(agentB.ID))

	// Same target name "prod" resolves to each agent's own executor.
	resA, err := mgr.Multi().RunCommand(WithAgentID(context.Background(), agentA.ID), "echo A", 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "A\n", resA.Stdout)
	resB, err := mgr.Multi().RunCommand(WithAgentID(context.Background(), agentB.ID), "echo B", 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "B\n", resB.Stdout)

	// Group target on A wins over A default; explicit target wins over group.
	groupA := WithGroupTarget(WithAgentID(context.Background(), agentA.ID), "backup")
	res, err := mgr.Multi().RunCommand(groupA, "echo backup", 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "backup\n", res.Stdout)
	res, err = mgr.Multi().RunCommand(WithTarget(groupA, "prod"), "echo explicit", 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "explicit\n", res.Stdout)

	// A target that only exists on A fails closed for B (never cross-agent).
	_, err = mgr.Multi().RunCommand(WithGroupTarget(WithAgentID(context.Background(), agentB.ID), "backup"), "echo x", 2*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "backup")
	_, err = mgr.Multi().RunCommand(WithTarget(WithAgentID(context.Background(), agentB.ID), "backup"), "echo x", 2*time.Second)
	require.Error(t, err)

	// Legacy AgentID==0 context uses the primary agent's default table.
	res, err = mgr.Multi().RunCommand(context.Background(), "echo primary", 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "primary\n", res.Stdout)

	// Deleting agent B drops its table; its explicit target now fails closed.
	require.NoError(t, acc.DeleteAgent(agentB.ID, root))
	require.NoError(t, mgr.Refresh(context.Background()))
	assert.Empty(t, mgr.AgentTargets(agentB.ID))
	_, err = mgr.Multi().RunCommand(WithTarget(WithAgentID(context.Background(), agentB.ID), "prod"), "echo x", 2*time.Second)
	require.Error(t, err)
	// Agent A remains usable.
	res, err = mgr.Multi().RunCommand(WithAgentID(context.Background(), agentA.ID), "echo still", 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "still\n", res.Stdout)
	require.NoError(t, mgr.Close())
}

func TestSandboxManagerMultipleTargetsDefaultArgAndDelete(t *testing.T) {
	acc, agent, root, cfg, localSvc := newSandboxTestEnv(t)
	key, pub := newSSHTestKey(t, "")

	mkTarget := func(name string) (*fakeSSHServer, *db.SandboxTarget) {
		rootDir := filepath.Join(t.TempDir(), name)
		srv := newFakeSSHServer(t, rootDir, fakeSSHServerOptions{authorizedKey: pub})
		enabled := true
		row, err := acc.CreateSandbox(agent.ID, root, accounts.SandboxInput{
			Name: name, Host: srv.host(), Port: srv.port(), User: srv.user, AuthType: "key",
			PrivateKey: string(key), WorkingDir: srv.remoteRoot,
			HostKeyFingerprint: ssh.FingerprintSHA256(srv.publicKey), Enabled: &enabled,
		})
		require.NoError(t, err)
		var stored db.SandboxTarget
		require.NoError(t, acc.DB().First(&stored, row.ID).Error)
		return srv, &stored
	}
	srvA, rowA := mkTarget("alpha")
	srvB, _ := mkTarget("beta")

	mgr := NewSandboxManager(acc, agent.ID, NewLocalExecutor(localSvc), cfg, nil)
	require.NoError(t, mgr.Refresh(context.Background()))
	assert.ElementsMatch(t, []string{"alpha", "beta"}, mgr.Targets())
	// Multiple targets without default -> fail closed.
	_, err := mgr.Multi().RunCommand(context.Background(), "echo hi", time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sandbox_target")

	// Configure agent default target -> that one is selected by default.
	_, err = acc.UpdateAgent(agent.ID, root, accounts.AgentPatch{Config: map[string]any{"sandbox_target": "beta"}})
	require.NoError(t, err)
	require.NoError(t, mgr.Refresh(context.Background()))
	assert.Equal(t, "beta", mgr.DefaultTarget())
	res, err := mgr.Multi().RunCommand(context.Background(), "echo beta", time.Second)
	require.NoError(t, err)
	assert.Equal(t, "beta\n", res.Stdout)

	// Explicit tool arg overrides default.
	res, err = mgr.Multi().RunCommand(WithTarget(context.Background(), "alpha"), "echo alpha", time.Second)
	require.NoError(t, err)
	assert.Equal(t, "alpha\n", res.Stdout)

	// Delete alpha -> its executor/connection closes; beta stays available.
	require.NoError(t, acc.DeleteSandbox(agent.ID, rowA.ID, root))
	require.NoError(t, mgr.Refresh(context.Background()))
	assert.ElementsMatch(t, []string{"beta"}, mgr.Targets())
	require.Eventually(t, func() bool { return srvA.connectionCount() == 0 }, 3*time.Second, 20*time.Millisecond)
	res, err = mgr.Multi().RunCommand(context.Background(), "echo still", time.Second)
	require.NoError(t, err)
	assert.Equal(t, "still\n", res.Stdout)
	require.NoError(t, mgr.Close())
	require.Eventually(t, func() bool { return srvB.connectionCount() == 0 }, 3*time.Second, 20*time.Millisecond)
}
