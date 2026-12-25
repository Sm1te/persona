//go:build !linux

package node

import "github.com/nwverse/persona/server/internal/node/agentexec/agy/panebind"

func agyPresenceLockState(path string) agyLockState {
	return panebind.PresenceLockState(path)
}

func agyPresenceLockStates(paths []string) []agyLockState {
	return panebind.PresenceLockStates(paths)
}
