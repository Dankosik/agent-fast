//go:build !unix

package edit

import "os/exec"

func configureVerifyCmd(cmd *exec.Cmd) {
	cmd.WaitDelay = verifyWaitDelay
}
