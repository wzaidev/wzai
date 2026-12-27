//go:build windows

package agent

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWindowsTaskkillFallbackKillsProcessTree(t *testing.T) {
	transport, selfFile, childFile, _ := startACPHelperTransport(t, "spawn", nil)
	selfPID := waitPIDFile(t, selfFile)
	childPID := waitPIDFile(t, childFile)
	require.True(t, processAlive(selfPID))
	require.True(t, processAlive(childPID))

	runTaskkillFallback(selfPID, 2*time.Second)
	waitProcessesDead(t, 3*time.Second, selfPID, childPID)
	require.NoError(t, transport.Close())
}
