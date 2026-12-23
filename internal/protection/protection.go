// Package protection changes only the installed file. It never requests elevation.
package protection

import "vrcvh/internal/api"

func unavailable() error {
	return api.Err(409, "protection_unavailable", "Cannot enforce or verify file protection with the current permissions and filesystem.")
}

func rollbackFailed() error {
	return api.Err(409, "protection_unavailable", "File protection rollback failed. Check file permissions before continuing.")
}
