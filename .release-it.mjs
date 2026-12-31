import { HEADER, writerOpts } from './scripts/changelog-writer.mjs'

// JS rather than JSON because the conventionalcommits preset requires
// `commitPartial` to be a function — a Handlebars template string is rejected.
//
// release-it proposes the version and writes the files — the bump,
// CHANGELOG.md, and what the hooks below write — and nothing else (ADR-187),
// in .github/workflows/version.yml's untrusted prepare job.
// scripts/ci/releaseflow, in the trusted publish job, accepts the version
// only within its bounds, takes the new CHANGELOG section's text alone and
// derives the release commit itself — the bump, the chart, the section,
// main's floors aligner and corpus re-pin — and leaves it on a branch of its
// own, where CI, or the operator, signs the one that lands and its tag. The
// workflow also passes --no-git.commit --no-git.tag --no-git.push
// --no-github.release on the command line, so a release/vN line's older copy
// of this file cannot push either.
export default {
  git: {
    // The tag release-it reads the latest version from; releaseflow writes
    // the new one. Release tags only — vX.Y.Z, no prerelease: without the
    // match, a `vscode-ext` tag on the tip is taken as the last release and
    // release-it writes nothing (the release-it harness of
    // scripts/ci/releaseflow pins it).
    tagName: 'v${version}',
    tagMatch: 'v[0-9]*.[0-9]*.[0-9]*',
    tagExclude: '*[-]*',
    commit: false,
    tag: false,
    push: false
  },
  npm: {
    publish: false
  },
  github: {
    release: false
  },
  hooks: {
    'after:bump': ['bash scripts/sync-chart-version.sh', 'bash scripts/build.sh'],
    // The floors aligner runs in the one slot where package.json is bumped
    // AND CHANGELOG.md is written: it rewrites the syntax-floor pins the cut
    // claims — which the release commit carries as the release flow
    // derives them with main's aligner — and refuses, aborting the release
    // before that commit, a pin shape it cannot realign or a floor whose
    // word the notes just rendered do not carry (#1154). The git plugin's
    // beforeRelease stages nothing once commit is false; the hook fires all
    // the same (scripts/ci/releaseflow's release-it harness runs it). At
    // after:bump the conventional-changelog plugin has not written the infile
    // yet, so the aligner would judge notes that do not exist on disk.
    //
    // The corpus reading runs second, over the same staging slot: last,
    // after every other writer of the slot, so it pins the bytes the commit
    // ships. --cut re-pins the whole corpus, the golden's periodic re-pin,
    // and aborts on a reading that moved on unchanged content: an
    // unattended commit never pins a reader change nobody reviewed.
    'before:git:beforeRelease': ['go run ./cmd/release-floors --apply', 'go run ./cmd/corpus-reading --cut']
  },
  plugins: {
    '@release-it/conventional-changelog': {
      preset: 'conventionalcommits',
      // Prepended to CHANGELOG.md in the release commit itself (the API
      // commit carries every tracked file the working tree changed), so the
      // file cannot drift from the tags, and the GitHub Release's body is its
      // newest section. Older majors are re-split by `task changelog:gen`.
      infile: 'CHANGELOG.md',
      header: HEADER,
      writerOpts
    }
  }
}
