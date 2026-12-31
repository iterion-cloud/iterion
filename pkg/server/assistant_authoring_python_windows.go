//go:build windows

package server

import (
	"os/exec"

	"github.com/iterion-cloud/iterion/pkg/internal/proc"
)

func configureAuthoringPythonCommand(cmd *exec.Cmd) {
	proc.SetWaitDelay(cmd, authoringPythonDrainBound)
}
