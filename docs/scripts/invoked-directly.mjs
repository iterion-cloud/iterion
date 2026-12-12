// invokedDirectly reports whether the module at moduleUrl (its
// `import.meta.url`) is the script node was asked to run, rather than a module
// another one imports.
//
// Through the REAL path of argv[1]: `import.meta.url` is already resolved, so
// comparing it to an unresolved argv[1] left a publish-blocking gate that
// printed nothing and exited 0 when it was invoked through a symlinked path.
// `existsSync` first because `realpathSync` THROWS on a path that is not
// there, and this runs at module load — a throw here would kill the importer,
// which is how the gates are read by their own tests.
//
// One residue, deliberately not chased: under `--preserve-symlinks-main`
// node leaves `import.meta.url` unresolved, the two sides disagree again and
// the gate does not run. Nothing in this repository sets that flag.
import { existsSync, realpathSync } from 'node:fs'
import { pathToFileURL } from 'node:url'

export function invokedDirectly(moduleUrl) {
  const script = process.argv[1]
  return !!script && existsSync(script) && moduleUrl === pathToFileURL(realpathSync(script)).href
}
