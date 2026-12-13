//go:build !unix

package pullsync

import "os/exec"

func configureAnkerCLICommand(cmd *exec.Cmd) {}
