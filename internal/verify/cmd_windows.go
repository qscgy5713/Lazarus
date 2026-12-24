//go:build windows

package verify

import (
	"os/exec"
	"time"
)

func prepareSubprocess(cmd *exec.Cmd) {
	cmd.WaitDelay = 5 * time.Second
}
