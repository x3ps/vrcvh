// Package systemd provides the same units for manual and CLI installation.
package systemd

import _ "embed"

//go:embed vrcvh.service
var System string

//go:embed user/vrcvh.service
var User string
