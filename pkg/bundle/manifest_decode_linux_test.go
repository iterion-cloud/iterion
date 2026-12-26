//go:build linux

package bundle

import (
	"errors"
	"syscall"
	"testing"
)

func TestOpenDir_ManifestReadFailureIsNotADecodeFailure(t *testing.T) {
	requireProcSelfMemEIO(t)
	dir := probedBundle(t)
	eioManifest(t, dir)
	_, err := OpenDir(dir)
	var decode *ManifestDecodeError
	if !errors.Is(err, syscall.EIO) || errors.As(err, &decode) {
		t.Fatalf("OpenDir error = %v, want EIO without a manifest decode verdict", err)
	}
}
