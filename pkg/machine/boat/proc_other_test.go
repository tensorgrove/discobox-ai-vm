//go:build !linux

package boat

import "os/exec"

// The fake's guests are linux processes of this host, so newFakeAPI skips
// elsewhere and none of these runs.

func ownGroup(*exec.Cmd) {}

func killGroup(*exec.Cmd) {}

func endedBy(*exec.Cmd) string { return "" }
