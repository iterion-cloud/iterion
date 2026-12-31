package server

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/dsl/parser"
	"github.com/iterion-cloud/iterion/pkg/sandbox/imageclass"
	"github.com/iterion-cloud/iterion/pkg/sandbox/imagepolicy"
)

// refuseBundleSandboxImages holds a bot bundle's workflow-level
// `sandbox: { image: … }` and `build:` to the operator's sandbox image
// policy at the WRITE, so an image the runner would refuse at start
// (pkg/runtime's admitSandboxImagePolicy) is refused where its author sees
// the field. Every `.bot` file of the bundle is read, fragments included: a
// parse is pure, and a workflow the compiler would refuse launches nothing.
//
// A stock class (`image: sec`) is the binary's own release and is not
// judged; a templated or `${…}`-expanded reference is judged as written —
// what it expands to is chosen by something other than the reviewed text.
// Node-level sandbox blocks are not judged: the runtime does not honour them
// (every node runs in the workflow's sandbox).
func (s *Server) refuseBundleSandboxImages(files map[string]string) error {
	policy, err := s.sandboxImagePolicy()
	if err != nil {
		return err
	}
	if !policy.Armed() {
		return nil
	}
	paths := make([]string, 0, len(files))
	for path := range files {
		if strings.HasSuffix(strings.ToLower(path), ".bot") {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	for _, path := range paths {
		pr, err := parser.Parse(path, files[path])
		if err != nil || pr == nil || pr.File == nil {
			// The compile oracle beside this check answers an unreadable
			// file; nothing launches from it.
			continue
		}
		for _, wf := range pr.File.Workflows {
			if wf == nil || wf.Sandbox == nil {
				continue
			}
			sb := wf.Sandbox
			if sb.Build != nil {
				if err := policy.CheckBuild(fmt.Sprintf("%s: workflow %s sandbox.build", path, wf.Name)); err != nil {
					return err
				}
			}
			image := strings.TrimSpace(sb.Image)
			if image == "" || (imageclass.LooksLikeClassName(image) && imageclass.Known(image)) {
				continue
			}
			if err := policy.Check(fmt.Sprintf("%s: workflow %s sandbox.image", path, wf.Name), image); err != nil {
				return err
			}
		}
	}
	return nil
}

// isSandboxImageRefusal reports whether err is the image policy's refusal.
func isSandboxImageRefusal(err error) bool {
	var refusal *imagepolicy.Refusal
	return errors.As(err, &refusal)
}
