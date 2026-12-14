package runtime

import (
	"errors"
	"fmt"
	"io/fs"
	"syscall"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A structural refusal of a subbot child is IR_UNLOADABLE, a code no retry
// layer re-drives, reads as the untyped `message: cause` error it types, and
// keeps its cause for errors.Is.
func TestSubbotChildRefusal(t *testing.T) {
	cause := errors.New("the child workflow declares `worktree: none`")
	err := SubbotChildRefusal(`subbot "child.bot"`, cause)
	var re *RuntimeError
	if !errors.As(err, &re) || re.Code != store.FailureIRUnloadable {
		t.Fatalf("refusal = %#v, want a RuntimeError coded IR_UNLOADABLE", err)
	}
	if !retrypolicy.IsDeterministic(re.Code) {
		t.Fatalf("%s is not deterministic in pkg/retrypolicy: a retry layer would re-drive the refusal", re.Code)
	}
	if want := "[IR_UNLOADABLE] subbot \"child.bot\": the child workflow declares `worktree: none`"; err.Error() != want {
		t.Fatalf("refusal reads %q, want %q", err.Error(), want)
	}
	if !errors.Is(err, cause) {
		t.Fatal("the refusal dropped its cause from the chain")
	}
	if got := SubbotChildRefusal("subbot recursion too deep (>8)", nil).Error(); got != "[IR_UNLOADABLE] subbot recursion too deep (>8)" {
		t.Fatalf("a causeless refusal reads %q", got)
	}
}

// A refusal whose cause carries a transient OS error — a child file read
// while descriptors, memory or the filesystem are momentarily short — stays
// the untyped `message: cause` error the retry layers re-drive; an OS error
// the child's files answer the same on every attempt stays IR_UNLOADABLE.
func TestSubbotChildRefusal_TransientOSErrorStaysUntyped(t *testing.T) {
	for _, tc := range []struct {
		errno syscall.Errno
		typed bool
	}{
		{syscall.EMFILE, false}, {syscall.ENFILE, false}, {syscall.ENOMEM, false}, {syscall.EAGAIN, false},
		{syscall.EINTR, false}, {syscall.EIO, false}, {syscall.ESTALE, false},
		{syscall.ENOENT, true}, {syscall.EACCES, true}, {syscall.ENOTDIR, true}, {syscall.ELOOP, true},
	} {
		t.Run(tc.errno.Error(), func(t *testing.T) {
			// The chain the compile of a child file returns: the open's
			// *fs.PathError wrapped by the loader.
			cause := fmt.Errorf("cannot read file: %w", &fs.PathError{Op: "open", Path: "/w/child.bot", Err: tc.errno})
			err := SubbotChildRefusal(`compile child "child.bot"`, cause)
			var re *RuntimeError
			if typed := errors.As(err, &re); typed != tc.typed {
				t.Fatalf("refusal over %v = %#v, typed %v, want typed %v", tc.errno, err, typed, tc.typed)
			}
			if !errors.Is(err, tc.errno) {
				t.Fatalf("the refusal dropped %v from its chain", tc.errno)
			}
			want := `compile child "child.bot": cannot read file: open /w/child.bot: ` + tc.errno.Error()
			if tc.typed {
				want = "[IR_UNLOADABLE] " + want
			}
			if err.Error() != want {
				t.Fatalf("refusal reads %q, want %q", err.Error(), want)
			}
		})
	}
}

// A cause that carries an OS error in its text alone — a read error the DSL
// loader flattened into a diagnostic — is read by its errno text: a
// transient one stays untyped, one the child's files answer the same on
// every attempt stays IR_UNLOADABLE.
func TestSubbotChildRefusal_FlattenedOSErrorIsReadByItsText(t *testing.T) {
	for _, tc := range []struct {
		errno syscall.Errno
		typed bool
	}{
		{syscall.EMFILE, false}, {syscall.ENFILE, false}, {syscall.ENOMEM, false}, {syscall.EAGAIN, false},
		{syscall.EINTR, false}, {syscall.EIO, false}, {syscall.ESTALE, false},
		{syscall.EACCES, true}, {syscall.ENOENT, true},
	} {
		t.Run(tc.errno.Error(), func(t *testing.T) {
			for _, text := range []string{
				fmt.Sprintf(`parse error: /w/main.bot:1:1: error [E046]: import "lib/helper.bot": cannot read lib/helper.bot: open /w/lib/helper.bot: %v`, tc.errno),
				fmt.Sprintf(`parse error: /w/main.bot:1:1: error [E046]: import "lib/helper.bot": cannot read lib/helper.bot: open /w/lib/helper.bot: %v — Create the fragment under the bot's lib/ directory`, tc.errno),
				fmt.Sprintf(`compile error: error [C055]: prompt "sys": include "notes.md": open /w/notes.md: %v`, tc.errno),
				fmt.Sprintf(`compile error: error [C055]: prompt "sys": include "a.md": open /w/a.md: %v; include "b.md": nested deeper than 8 levels`, tc.errno),
				fmt.Sprintf("parse error: cannot read lib/a.bot: open /w/lib/a.bot: %v\nsecond diagnostic", tc.errno),
				// A path an author ended with a space: the read error still
				// prints `op <path>: <errno>`.
				fmt.Sprintf(`parse error: /w/main.bot:1:1: error [E046]: cannot read lib/notes : open /w/lib/notes : %v`, tc.errno),
				fmt.Sprintf(`compile error: error [C055]: prompt "sys": include "notes ": open /w/notes : %v`, tc.errno),
			} {
				err := SubbotChildRefusal(`compile child "main.bot"`, errors.New(text))
				var re *RuntimeError
				if typed := errors.As(err, &re); typed != tc.typed {
					t.Fatalf("refusal over a flattened %v (%q) = %#v, typed %v, want typed %v", tc.errno, text, err, typed, tc.typed)
				}
			}
		})
	}
}

// The text is read where a formatted read error puts the errno words, after
// `: `: a structural refusal whose diagnostic names those words elsewhere —
// here, as a prompt the child references — stays IR_UNLOADABLE.
func TestSubbotChildRefusal_ErrnoWordsOutsideAReadErrorStayTyped(t *testing.T) {
	cause := errors.New(`compile error: error [C003]: node "start" property "system" references unknown prompt "too many open files"`)
	err := SubbotChildRefusal(`compile child "main.bot"`, cause)
	var re *RuntimeError
	if !errors.As(err, &re) || re.Code != store.FailureIRUnloadable {
		t.Fatalf("refusal = %#v, want a RuntimeError coded IR_UNLOADABLE", err)
	}
}

// An author's words that merely spell a transient errno — a prompt include
// or a fragment named after one, absent (ENOENT, the same on every attempt)
// — leave the refusal IR_UNLOADABLE: the errno text is read only where a
// read error prints it, closing the text or one of its segments, never
// inside a name that goes on.
func TestSubbotChildRefusal_ErrnoWordsInAnAuthoredNameStayTyped(t *testing.T) {
	for _, errno := range transientOSErrnos {
		for _, tc := range []struct{ name, cause string }{
			{"include with an extension", fmt.Sprintf(`compile error: error [C055]: prompt "sys": include "notes: %[1]v.md": lstat /w/notes: %[1]v.md: no such file or directory`, errno)},
			{"include without an extension", fmt.Sprintf(`compile error: error [C055]: prompt "sys": include "notes: %[1]v": lstat /w/notes: %[1]v: no such file or directory`, errno)},
			{"name going on in parentheses", fmt.Sprintf(`compile error: error [C055]: prompt "sys": include "notes: %[1]v (copy).md": lstat /w/notes: %[1]v (copy).md: no such file or directory`, errno)},
			{"quoted name", fmt.Sprintf(`compile error: error [C003]: node "start" property "system" references unknown prompt "x: %v"`, errno)},
			{"fragment", fmt.Sprintf(`parse error: /w/main.bot:1:1: error [E046]: import "lib/x: %[1]v.bot": no such fragment (lib/x: %[1]v.bot)`, errno)},
		} {
			t.Run(errno.Error()+"/"+tc.name, func(t *testing.T) {
				err := SubbotChildRefusal(`compile child "main.bot"`, errors.New(tc.cause))
				var re *RuntimeError
				if !errors.As(err, &re) || re.Code != store.FailureIRUnloadable {
					t.Fatalf("refusal = %#v, want a RuntimeError coded IR_UNLOADABLE", err)
				}
			})
		}
	}
}
