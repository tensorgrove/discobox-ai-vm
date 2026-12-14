//go:build !linux

package e2b

import "os/exec"

// The fake's guests run on linux alone (startedVM).
func ownSession(*exec.Cmd) {}
func killSession(int)      {}
