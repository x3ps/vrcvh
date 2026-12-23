//go:build !linux && !windows

package service

import (
	"context"
	"errors"
)

func manage(context.Context, string, bool, string, string) (string, error) {
	return "", errors.New("service management requires Linux with systemd or Windows; run vrcvh serve instead")
}
