//go:build !windows

package api

import "syscall"

const refused = syscall.ECONNREFUSED
