#!/usr/bin/env bash
# Repoint iterion's container image namespace from ghcr.io/socialgouv to ghcr.io/iterion-cloud across
# the tracked tree.
#
# The namespace ghcr.io/socialgouv belongs to an organisation that is not iterion's: a default, an
# example or a runbook naming it would pull whatever that namespace serves. iterion's images publish
# under the owner of the repository that builds them (ghcr.io/iterion-cloud); until they are there, a
# pull of a repointed reference fails closed.
#
# Idempotent: running it on an already repointed tree changes nothing. Branches that predate the
# repoint replay it during their rebase, like scripts/org-move/rename-module.sh.
#
# Scope: every tracked regular text file except
# - the files listed, each with its reason, in scripts/org-move/repoint-ghcr.exclude: the live-proof
#   observation and the files that name the old namespace on purpose. The guard
#   internal/sweep/publishedtree/ghcr_namespace_test.go reads the same list, so the two cannot
#   disagree on what stays;
# - the generated changelogs, CHANGELOG.md (release-it) and what `task changelog:gen` writes
#   (CHANGELOG.md, docs/changelog/vN.md, docs/changelog/archive/vN.md), out by a fixed rule the
#   guard shares (the list's header says why): never written, never judged. Anything else under
#   docs/changelog/ is hand-written and in scope;
# - vendor/ (third-party code), which this script never writes: the final check still judges it,
#   like the guard does, and reports a hit there.
# - The namespace is replaced only when no name character follows it: ghcr.io/socialgouv-x is another
#   name, left for a human, and the final check reports it.
# - The host and the owner match in any case, a registry port (ghcr.io:443) is kept, and the
#   regular-expression spellings (ghcr\.io, ghcr\\.io) keep their escaping. The replacement always
#   writes iterion-cloud: a GHCR reference is lowercase.
# - A Markdown line (*.md) that names the old namespace on purpose carries <!-- repoint-ghcr:keep -->
#   and is left as it is. The marker means nothing in any other file.
#
# A file holding a NUL byte anywhere is binary: it is never rewritten, only reported.
#
# After the rewrite, an independent check scans every tracked regular file outside the list and the
# generated changelogs, vendor/ and binaries included, decoded as UTF-8, with its own wider pattern:
# ghcr, io (with an optional port) and socialgouv separated by one to four non-word characters, in any case, followed by anything but
# a word character. So ghcr.io/socialgouv-x is reported, whatever x is: a reference that means "a
# namespace next to the old one" is rewritten by hand. It then runs gofmt -l over every tracked Go
# file in scope that names the new namespace.
#
# Exit status:
#   0  no line in scope names the old namespace afterwards, and every Go file naming the new one is
#      gofmt-clean;
#   1  some line still does (a neighbouring name, an unrepointable spelling, a binary file, vendor/):
#      the files are listed;
#   2  a tool failed (git, perl, gofmt, mktemp), the directory is not in a git work tree, or the
#      exclusion list is unreadable or malformed: the result is unknown;
#   3  gofmt could not format a rewritten Go file, or a Go file naming the new namespace is not
#      gofmt-clean: fix it, run gofmt -w on it and re-run.
set -euo pipefail

# PCRE in a UTF-8 locale skips a line that holds a byte that is not valid UTF-8.
export LC_ALL=C
# A global pathspec mode would change what the exclusions mean: literal or noglob would let vendor/
# through, and a combination of two modes makes git fatal.
unset GIT_LITERAL_PATHSPECS GIT_GLOB_PATHSPECS GIT_NOGLOB_PATHSPECS GIT_ICASE_PATHSPECS

# Groups 1-4 keep the host, the dot's escaping (none, one or two backslashes), the TLD and the port.
pattern='((?i:ghcr))((?:\\){0,2}\.)((?i:io))((?::[0-9]+)?)/(?i:socialgouv)(?![A-Za-z0-9_-])'
# shellcheck disable=SC2016 # perl's capture groups, expanded by perl, not by the shell
replacement='${1}${2}${3}${4}/iterion-cloud'
# The final check's own, wider pattern.
# The name ends where an ASCII word character does not follow; the case-insensitive match never
# folds a long s or a Kelvin sign into that character class.
judge='ghcr\W{1,4}io(?::[0-9]+)?\W{1,4}socialgouv(?!(?-i:[A-Za-z0-9_]))'
# The generated changelogs, out by the fixed rule.
export REPOINT_GENERATED='^(?:CHANGELOG\.md|docs/changelog/(?:archive/)?v[0-9]+\.md)\z'
export REPOINT_KEEP='<!-- repoint-ghcr:keep -->'
exclude_list='scripts/org-move/repoint-ghcr.exclude'
never_written=('vendor/')

if ! root=$(git rev-parse --show-toplevel); then
	echo "repoint-ghcr: not inside a git work tree (git rev-parse failed)" >&2
	exit 2
fi
cd "$root"

# Each entry is a file path, a TAB and its reason, read exactly as the guard reads it: no blank
# around the path, no leading dash, a reason that is not blank, no directory, no generated changelog.
skip_files=()
if [ ! -r "$exclude_list" ]; then
	echo "repoint-ghcr: cannot read the exclusion list $exclude_list" >&2
	exit 2
fi
while IFS= read -r entry || [ -n "$entry" ]; do
	case "$entry" in '' | '#'*) continue ;; esac
	path=${entry%%$'\t'*}
	reason=${entry#*$'\t'}
	if [ "$path" = "$entry" ] || [ -z "${reason//[[:space:]]/}" ]; then
		echo "repoint-ghcr: $exclude_list: entry '$entry' is not path<TAB>reason" >&2
		exit 2
	fi
	case "$path" in
	'' | [[:space:]]* | *[[:space:]] | -*)
		echo "repoint-ghcr: $exclude_list: entry '$path' is not a plain repository path" >&2
		exit 2
		;;
	*/)
		echo "repoint-ghcr: $exclude_list: entry $path is a directory; list the files that name the old namespace" >&2
		exit 2
		;;
	esac
	if [[ "$path" =~ ^(CHANGELOG\.md|docs/changelog/(archive/)?v[0-9]+\.md)$ ]]; then
		echo "repoint-ghcr: $exclude_list: entry $path is a generated changelog, out by the fixed rule" >&2
		exit 2
	fi
	skip_files+=("$path")
done < "$exclude_list"
exclude=(':!CHANGELOG.md')
for d in "${never_written[@]}"; do exclude+=(":!${d}**"); done
for f in "${skip_files[@]}"; do exclude+=(":!${f}"); done

if ! work=$(mktemp -d "${TMPDIR:-/tmp}/repoint-ghcr.XXXXXX"); then
	echo "repoint-ghcr: mktemp could not create a scratch directory under ${TMPDIR:-/tmp}" >&2
	exit 2
fi
trap 'rm -f -- "$work/listing" "$work/text" "$work/tracked" "$work/newgo" "$work/unformatted"; rmdir -- "$work"' EXIT

# List the text files naming the old namespace. git grep reads the regular files of the index only,
# never a symlink, which a rewrite in place would turn into a plain file. It exits 1 when nothing
# matches; anything above is a failure of git, not an empty result. The names come out NUL-separated
# and reach perl as arguments, never as pathspecs.
rc=0
git --no-pager grep --no-color -z -l -I -P "$pattern" -- "${exclude[@]}" > "$work/listing" || rc=$?
if [ "$rc" -gt 1 ]; then
	echo "repoint-ghcr: git grep failed (exit $rc)" >&2
	exit 2
fi

# Keep the files with a line to rewrite: not binary (git grep -I looks for a NUL in the first 8000
# bytes only), not a generated changelog, and not a Markdown file whose every match sits on a kept
# line.
if ! REPOINT_PATTERN="$pattern" perl -e '
	use strict;
	use warnings;
	my $pattern = qr/$ENV{REPOINT_PATTERN}/;
	my $generated = qr/$ENV{REPOINT_GENERATED}/;
	my $keep = $ENV{REPOINT_KEEP};
	local $/ = "\0";
	while (my $path = <STDIN>) {
		chomp $path;
		next if $path =~ $generated;
		open(my $fh, "<:raw", $path) or die "repoint-ghcr: cannot read $path: $!\n";
		my $body = do { local $/; <$fh> };
		close $fh;
		next unless defined $body && index($body, "\0") < 0;
		my $md = $path =~ /\.md\z/;
		for my $line (split /\n/, $body) {
			next if $md && index($line, $keep) >= 0;
			if ($line =~ $pattern) {
				print "$path\0";
				last;
			}
		}
	}
' < "$work/listing" > "$work/text"; then
	echo "repoint-ghcr: perl could not sort the listing" >&2
	exit 2
fi

mapfile -d '' files < "$work/text"

gofiles=()
if [ "${#files[@]}" -gt 0 ]; then
	# shellcheck disable=SC2016 # perl's variables, expanded by perl, not by the shell
	if ! printf '%s\0' "${files[@]}" | xargs -0 perl -Mwarnings=FATAL,inplace -pi -e '
		BEGIN { $keep = $ENV{REPOINT_KEEP} }
		s#'"${pattern}"'#'"${replacement}"'#g unless $ARGV =~ /\.md\z/ && index($_, $keep) >= 0;
	' --; then
		echo "repoint-ghcr: perl could not rewrite the files" >&2
		exit 2
	fi
	# A longer string can move the alignment gofmt keeps in a composite literal.
	mapfile -d '' gofiles < <(printf '%s\0' "${files[@]}" | grep -z '\.go$' || true)
	if [ "${#gofiles[@]}" -gt 0 ]; then
		rc=0
		printf '%s\0' "${gofiles[@]}" | xargs -0 gofmt -w -- || rc=$?
		if [ "$rc" -eq 123 ]; then
			echo "repoint-ghcr: gofmt could not format the Go files above; fix them and re-run" >&2
			exit 3
		elif [ "$rc" -ne 0 ]; then
			echo "repoint-ghcr: gofmt did not run (xargs exit $rc)" >&2
			exit 2
		fi
	fi
fi

# The final check shares nothing with the search above: its own listing of the tracked files, its own
# pattern, and it reads every byte, binary files and vendor/ included.
if ! git ls-files -z > "$work/tracked"; then
	echo "repoint-ghcr: git ls-files failed (final check)" >&2
	exit 2
fi
rc=0
REPOINT_JUDGE="$judge" perl -e '
	use strict;
	use warnings;
	use Encode qw(decode);
	my %skip = map { $_ => 1 } @ARGV;
	# Unicode case folding (the long s folds onto s) with ASCII word characters, as the guard reads.
	my $judge = qr/$ENV{REPOINT_JUDGE}/ia;
	my $generated = qr/$ENV{REPOINT_GENERATED}/;
	my $keep = $ENV{REPOINT_KEEP};
	my @hits;
	local $/ = "\0";
	while (my $path = <STDIN>) {
		chomp $path;
		next if $skip{$path} || $path =~ $generated;
		# Regular files of the working tree only: a symlink or a submodule is not text this script
		# owns, and a tracked file absent from the tree cannot name anything. Any other failure to
		# look is a failure, never a clean verdict.
		unless (lstat $path) {
			next if $!{ENOENT};
			die "repoint-ghcr: cannot lstat $path: $!\n";
		}
		next unless -f _;
		open(my $fh, "<:raw", $path) or die "repoint-ghcr: cannot read $path: $!\n";
		my $raw = do { local $/; <$fh> };
		close $fh;
		$raw = "" unless defined $raw;
		my $binary = index($raw, "\0") >= 0;
		# Invalid bytes become U+FFFD: the check still reads the rest of the file.
		my $body = decode("UTF-8", $raw);
		my $md = $path =~ /\.md\z/;
		for my $line (split /\n/, $body) {
			next if $md && index($line, $keep) >= 0;
			if ($line =~ $judge) {
				push @hits, $binary ? "$path (binary)" : $path;
				last;
			}
		}
	}
	if (@hits) {
		print STDERR "repoint-ghcr: " . scalar(@hits) . " files still name the old namespace:\n";
		print STDERR "  $_\n" for @hits;
		exit 1;
	}
' -- "${skip_files[@]}" < "$work/tracked" || rc=$?
if [ "$rc" -eq 1 ]; then
	exit 1
elif [ "$rc" -ne 0 ]; then
	echo "repoint-ghcr: the final check failed (perl exit $rc)" >&2
	exit 2
fi

# A run that stopped before gofmt leaves the rewrite in place: the next run finds nothing to repoint,
# so it judges the Go files by what they name now.
rc=0
git --no-pager grep --no-color -z -l -I -i -F 'ghcr.io/iterion-cloud' -- '*.go' "${exclude[@]}" > "$work/newgo" || rc=$?
if [ "$rc" -gt 1 ]; then
	echo "repoint-ghcr: git grep failed (exit $rc, gofmt check)" >&2
	exit 2
fi
rc=0
xargs -0r gofmt -l -- < "$work/newgo" > "$work/unformatted" || rc=$?
if [ "$rc" -ne 0 ] && [ "$rc" -ne 123 ]; then
	echo "repoint-ghcr: gofmt did not run (xargs exit $rc, gofmt check)" >&2
	exit 2
fi
if [ "$rc" -eq 123 ] || [ -s "$work/unformatted" ]; then
	echo "repoint-ghcr: Go files naming the new namespace are not gofmt-clean; fix them, run gofmt -w on them and re-run:" >&2
	sed 's/^/  /' "$work/unformatted" >&2
	exit 3
fi

if [ "${#files[@]}" -eq 0 ]; then
	echo "repoint-ghcr: nothing to repoint"
else
	echo "repoint-ghcr: ${#files[@]} files rewritten (${#gofiles[@]} Go files reformatted)"
fi
