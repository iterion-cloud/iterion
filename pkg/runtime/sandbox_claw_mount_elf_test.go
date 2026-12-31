package runtime

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
)

// clawWorkflow declares one claw node, so the claw binary mount is wanted.
func clawWorkflow() *ir.Workflow {
	return &ir.Workflow{Nodes: map[string]ir.Node{
		"implement": &ir.AgentNode{
			BaseNode:  ir.BaseNode{ID: "implement"},
			LLMFields: ir.LLMFields{Backend: "claw"},
		},
	}}
}

// hostBinaryWith writes an executable host iterion binary holding content and
// points ITERION_BIN at it.
func hostBinaryWith(t *testing.T, content []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "iterion")
	if err := os.WriteFile(p, content, 0o755); err != nil {
		t.Fatalf("write host iterion binary: %v", err)
	}
	t.Setenv("ITERION_BIN", p)
	return p
}

// A host iterion binary the Linux container cannot exec is not bind-mounted
// over the image's own /usr/local/bin/iterion: a Windows PE file (an
// ITERION_BIN naming iterion.exe resolves on a Windows host) or a macOS Mach-O
// would replace a working in-image binary with one every claw node dies on.
// The skip is not silent: one warning names the path and the reason. An ELF
// file is mounted whatever the host OS (a darwin operator points ITERION_BIN at
// a Linux build so the host mounts it).
//
// Mutation seen red: addClawBinaryMount's CheckEngineBinaryMountable gate
// removed — the PE, Mach-O and short rows get the mount and no warning.
func TestAddClawBinaryMount_MountsOnlyAnELFHostBinary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content []byte
		mount   bool
		reason  string
	}{
		{name: "ELF", content: []byte("\x7fELF\x02\x01\x01\x00stub"), mount: true},
		{name: "Windows PE", content: []byte("MZ\x90\x00\x03\x00\x00\x00stub"), reason: "not an ELF executable"},
		{name: "Mach-O", content: []byte("\xcf\xfa\xed\xfe\x0c\x00\x00\x01stub"), reason: "not an ELF executable"},
		{name: "shorter than the header", content: []byte("\x7fE"), reason: "shorter than the 4-byte ELF header"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := hostBinaryWith(t, tc.content)
			var logs bytes.Buffer
			spec := &sandbox.Spec{}
			addClawBinaryMount(spec, containsClawNode(clawWorkflow(), nil), iterlog.New(iterlog.LevelWarn, &logs))

			if got := hasIterionBinaryMount(spec.Mounts); got != tc.mount {
				t.Fatalf("mounted = %v (mounts %v), want %v", got, spec.Mounts, tc.mount)
			}
			if tc.mount {
				if !strings.Contains(spec.Mounts[0], "source="+bin+",target="+sandbox.EngineBinaryContainerPath+",") {
					t.Errorf("mount %q does not bind %s at %s", spec.Mounts[0], bin, sandbox.EngineBinaryContainerPath)
				}
				if logs.Len() != 0 {
					t.Errorf("a mounted ELF binary logs nothing, got %q", logs.String())
				}
				return
			}
			out := logs.String()
			if strings.Count(out, "does not mount the host iterion binary") != 1 || !strings.Contains(out, bin) || !strings.Contains(out, tc.reason) {
				t.Errorf("want one warning naming %s and %q, got %q", bin, tc.reason, out)
			}
		})
	}
}

// A host binary that cannot be read is skipped and reported the same way.
func TestAddClawBinaryMount_ReportsAnUnreadableHostBinary(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	bin := hostBinaryWith(t, []byte("\x7fELF\x02\x01\x01\x00stub"))
	if err := os.Chmod(bin, 0o111); err != nil { // executable, unreadable
		t.Fatal(err)
	}
	var logs bytes.Buffer
	spec := &sandbox.Spec{}
	addClawBinaryMount(spec, containsClawNode(clawWorkflow(), nil), iterlog.New(iterlog.LevelWarn, &logs))
	if hasIterionBinaryMount(spec.Mounts) {
		t.Fatalf("mounts = %v: an unreadable host binary is not mounted", spec.Mounts)
	}
	if out := logs.String(); !strings.Contains(out, "does not mount the host iterion binary") || !strings.Contains(out, "read "+bin) {
		t.Errorf("want one warning naming the read failure of %s, got %q", bin, out)
	}
}

func TestCheckEngineBinaryMountable_ReportsAReadError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "iterion")
	err := CheckEngineBinaryMountable(missing)
	if err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("CheckEngineBinaryMountable(missing) = %v, want an error naming %s", err, missing)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error %v does not carry the read failure", err)
	}
}
