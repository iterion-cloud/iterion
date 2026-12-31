package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// pushFilter is a workflow's `on.push`, with GitHub's filter semantics.
type pushFilter struct {
	Branches       []string `yaml:"branches"`
	BranchesIgnore []string `yaml:"branches-ignore"`
	Tags           []string `yaml:"tags"`
	TagsIgnore     []string `yaml:"tags-ignore"`
	Paths          []string `yaml:"paths"`
	PathsIgnore    []string `yaml:"paths-ignore"`
}

// triggers is what this program reads of a workflow's `on:`.
type triggers struct {
	Push     *pushFilter
	Dispatch bool
	// DispatchInputs are the workflow_dispatch inputs it declares — a
	// GitHub workflow's, never an iterion run's launch inputs.
	DispatchInputs map[string]bool
	// DispatchRequired are the declared inputs a dispatch must send:
	// required, with no default.
	DispatchRequired map[string]bool
}

// parseTriggers reads `on:` in each of its three shapes: a string, a list or
// a map.
func parseTriggers(src []byte) (triggers, error) {
	var doc struct {
		On yaml.Node `yaml:"on"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(src))
	if err := dec.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return triggers{}, err
	}
	// A second document is one GitHub may read and this program would not:
	// refused, never guessed past.
	var more yaml.Node
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return triggers{}, fmt.Errorf("a second YAML document follows the workflow (%v)", err)
	}
	var t triggers
	on := doc.On
	switch on.Kind {
	case 0:
		return t, nil
	case yaml.ScalarNode:
		return named(t, on.Value), nil
	case yaml.SequenceNode:
		for _, n := range on.Content {
			t = named(t, n.Value)
		}
		return t, nil
	case yaml.MappingNode:
	default:
		return triggers{}, fmt.Errorf("`on:` is neither a string, a list nor a map")
	}
	for i := 0; i+1 < len(on.Content); i += 2 {
		key, value := on.Content[i].Value, on.Content[i+1]
		switch key {
		case "push":
			t.Push = &pushFilter{}
			if value.Kind == yaml.MappingNode {
				if err := value.Decode(t.Push); err != nil {
					return triggers{}, fmt.Errorf("on.push: %w", err)
				}
			}
		case "workflow_dispatch":
			t.Dispatch = true
			var d struct {
				Declared map[string]yaml.Node `yaml:"inputs"`
			}
			if value.Kind == yaml.MappingNode {
				if err := value.Decode(&d); err != nil {
					return triggers{}, fmt.Errorf("on.workflow_dispatch: %w", err)
				}
			}
			t.DispatchInputs, t.DispatchRequired = map[string]bool{}, map[string]bool{}
			for name, n := range d.Declared {
				t.DispatchInputs[name] = true
				var fields map[string]yaml.Node
				if n.Kind == yaml.MappingNode {
					if err := n.Decode(&fields); err != nil {
						return triggers{}, fmt.Errorf("on.workflow_dispatch.inputs.%s: %w", name, err)
					}
				}
				var required bool
				if n, ok := fields["required"]; ok {
					if err := n.Decode(&required); err != nil {
						return triggers{}, fmt.Errorf("on.workflow_dispatch.inputs.%s.required: %w", name, err)
					}
				}
				if _, hasDefault := fields["default"]; required && !hasDefault {
					t.DispatchRequired[name] = true
				}
			}
		}
	}
	return t, nil
}

func named(t triggers, event string) triggers {
	switch event {
	case "push":
		t.Push = &pushFilter{}
	case "workflow_dispatch":
		t.Dispatch, t.DispatchInputs = true, map[string]bool{}
	}
	return t
}

// hasRefFilter reports whether the push filter names branches or tags at
// all: with neither, a push of any branch or tag runs it.
func (f *pushFilter) hasRefFilter() bool {
	return len(f.Branches)+len(f.BranchesIgnore)+len(f.Tags)+len(f.TagsIgnore) > 0
}

// startsForTag reports whether pushing the tag runs the workflow. Path
// filters are not evaluated for tag pushes.
func (f *pushFilter) startsForTag(tag string) (bool, error) {
	switch {
	case !f.hasRefFilter():
		return true, nil
	case len(f.Tags) > 0:
		return matchList(f.Tags, tag)
	case len(f.TagsIgnore) > 0:
		ignored, err := matchList(f.TagsIgnore, tag)
		return !ignored, err
	}
	return false, nil
}

// startsForBranch reports whether a push of changed onto branch runs the
// workflow.
func (f *pushFilter) startsForBranch(branch string, changed []string) (bool, error) {
	switch {
	case !f.hasRefFilter():
	case len(f.Branches) > 0:
		ok, err := matchList(f.Branches, branch)
		if err != nil || !ok {
			return false, err
		}
	case len(f.BranchesIgnore) > 0:
		ignored, err := matchList(f.BranchesIgnore, branch)
		if err != nil || ignored {
			return false, err
		}
	default:
		return false, nil
	}
	switch {
	case len(f.Paths) > 0:
		for _, p := range changed {
			ok, err := matchList(f.Paths, p)
			if err != nil || ok {
				return ok, err
			}
		}
		return false, nil
	case len(f.PathsIgnore) > 0:
		for _, p := range changed {
			ignored, err := matchList(f.PathsIgnore, p)
			if err != nil {
				return false, err
			}
			if !ignored {
				return true, nil
			}
		}
		return false, nil
	}
	return true, nil
}

// matchList applies a filter list in order: a `!pattern` excludes what the
// patterns before it matched, and the last pattern that matches decides.
func matchList(patterns []string, name string) (bool, error) {
	matched := false
	for _, p := range patterns {
		negated := strings.HasPrefix(p, "!")
		re, err := filterPattern(strings.TrimPrefix(p, "!"))
		if err != nil {
			return false, err
		}
		if re.MatchString(name) {
			matched = !negated
		}
	}
	return matched, nil
}

// filterPattern compiles one GitHub filter pattern: `*` matches within a
// path segment, `**` across segments, `?` and `+` make the character before
// them optional or repeated, `[…]` is a character class, `\` escapes.
func filterPattern(p string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case strings.HasPrefix(p[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(p[i:], "**"):
			b.WriteString(".*")
			i++
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?' || c == '+':
			b.WriteByte(c)
		case c == '[':
			j := strings.IndexByte(p[i:], ']')
			if j < 0 {
				return nil, fmt.Errorf("filter pattern %q: unclosed [", p)
			}
			b.WriteString(p[i : i+j+1])
			i += j
		case c == '\\' && i+1 < len(p):
			i++
			b.WriteString(regexp.QuoteMeta(string(p[i])))
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, fmt.Errorf("filter pattern %q: %w", p, err)
	}
	return re, nil
}
