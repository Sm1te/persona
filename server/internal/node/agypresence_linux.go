package node

import "github.com/nwverse/persona/server/internal/node/agentexec/agy/panebind"

// agyProcLocksPath is the Linux kernel lock table inspected by agyPresenceLockState; tests may override it.
var agyProcLocksPath = panebind.DefaultProcLocksPath

// agyPresenceLockState tests presence/<conversation>.lock without taking flock via /proc/locks (#14561).
func agyPresenceLockState(path string) agyLockState {
	return panebind.PresenceLockStateAt(path, agyProcLocksPath)
}

// agyPresenceLockStates is agyPresenceLockState for each of paths, reading /proc/locks once.
func agyPresenceLockStates(paths []string) []agyLockState {
	return panebind.PresenceLockStatesAt(paths, agyProcLocksPath)
}
