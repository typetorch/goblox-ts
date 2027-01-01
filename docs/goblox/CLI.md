# The goblox CLI

`goblox` is a drop-in replacement for `rbxtsc` (roblox-ts 3.0.0). It takes the same flags, reads the same
tsconfig.json and `rbxts` options, writes the same `out/` and include folder, prints diagnostics in the same
format and exits with the same codes. `typetorch build` (typetorch/cli#36) uses it automatically when it is
installed.

## Packages

| npm package | What it is |
| --- | --- |
| `goblox` | The primary package (unscoped). Its `bin` is `goblox`. It installs the right platform package through `optionalDependencies`. |
| `@typetorch/goblox` | An alias that depends on `goblox` and declares the same `bin`, so `node_modules/.bin/goblox` exists with Bun and npm whichever one you install. |
| `@typetorch/goblox-<os>-<arch>` | The native binary for one platform: `win32-x64`, `win32-arm64`, `darwin-x64`, `darwin-arm64`, `linux-x64` and `linux-arm64`. Each has `os` and `cpu` fields, so only one is installed. |

The binary is called `goblox` (`goblox.exe` on Windows) in every package.

```sh
bun add -d goblox   # or: npm i -D goblox
```

### How typetorch finds goblox

From TypeTorch/cli `src/compiler.ts`. The first match wins:

1. `TYPETORCH_COMPILER`, or `"compiler"` in typetorch.json (`"goblox"` or `"rbxtsc"`).
2. goblox, if `node_modules/.bin/goblox` exists (`goblox.exe` or `goblox.cmd` on Windows).
3. Otherwise rbxtsc.

The version in the build cache key comes from `node_modules/goblox/package.json` (or `@typetorch/goblox`'s).
Failing that, it is the first line of `goblox --version`.

## Invocation

```
goblox [build] [flags]     build the project (the default command, like `rbxtsc` / `rbxtsc build`)
goblox watch [flags]       same as `goblox build -w`
goblox check [flags]       type check only, with timings (benchmarking, not part of the rbxtsc contract)
goblox -v | --version      goblox 0.1.0 (roblox-ts 3.0.0 compatible, typescript 7.1.0)
goblox -h | --help         flags
```

Flags are parsed like yargs parses them for rbxtsc: values follow either `=` or a space (`--type=game`,
`--type game`), booleans also take `--flag false` and `--no-flag`, `--kebab-case` names work, and a string
flag without a value is the empty string. One difference: a single dash name that is a whole flag
(`-verbose`) is that flag, where yargs reads the letters `-v -e -r ...`. `build` has to be the first argument.

### What typetorch runs

- **`typetorch build`** runs `bun run goblox`. If the package.json `build` script ends in goblox, it runs
  `bun run build` instead. It adds `-p .typetorch/<channel>.tsconfig.json` when it generated a prod
  tsconfig, and passes no other flags.
  - The environment includes `TYPETORCH_DEBUG_MACROS=0|1`. The built-in `@typetorch/transformer` reads it:
    `0` strips `$print`/`$warn`/`$dbg`.
  - It also sets `TYPETORCH_SKIP_BUILD_INFO=1` and `TYPETORCH_CHANNEL`. Those are for the repo's own scripts;
    goblox ignores them.
- **`typetorch serve`** runs the game's `watch` script, or `bun run rbxtsc -w` when there is none. To use
  goblox there, set `"watch": "goblox -w"`. serve parses the TypeScript watch status lines (see Watch mode
  below), and goblox prints them identically.
- **`typetorch doctor`** warns when tsconfig lists JS plugins that goblox will skip.

### Flags

Every `rbxtsc build` flag is accepted. Only flags given on the command line override the tsconfig's `rbxts`
options, as in roblox-ts.

| Flag | rbxtsc | goblox |
| --- | --- | --- |
| `-p`, `--project <path>` | tsconfig.json, or a folder at or below the one that has it | same |
| `-w`, `--watch` | watch mode | same (see Watch mode) |
| `--usePolling` | chokidar polling | turns off the OS's change events; goblox then only polls (see Watch mode) |
| `--verbose` | verbose logs | same, plus a `<step> ( <n> ms )` line for every build step (parse tsconfig, create program, project outputs, rojo, transformers, type check, transform and render, write, copy) |
| `--noInclude` | don't copy the runtime library | same |
| `--logTruthyChanges` | log truthiness differences | same |
| `--writeOnlyChanged` | (hidden) write only outputs whose content changed | same; on by default in watch mode |
| `--writeTransformedFiles` | (hidden) write the plugin-transformed TypeScript | same |
| `--optimizedLoops` | (hidden) | same |
| `--type game\|model\|package` | override the project type | same, including the "Invalid values" error |
| `-i`, `--includePath <dir>` | runtime library folder | same |
| `--rojo <file>` | Rojo project file | same |
| `--allowCommentDirectives` | (hidden) allow `@ts-ignore` | same |
| `--noIncremental` | no | goblox only: compile every file, ignoring what the last build left |
| `--emitFirst` | no | goblox only, watch mode only: errors don't block the emit (see Watch mode) |
| `--luau` | `.luau` extension | same |
| `--stripComments` | no | goblox only: leave comments out of the output, except the compiler header and `//!` directives at the top of a file. Also `"stripComments": true` under `rbxts` in tsconfig.json. Unlike `removeComments`, it keeps incremental builds |
| `--logTruncatedPaths` | not in roblox-ts 3.0.0 | accepted and ignored (goblox never truncates paths) |
| `--checkers <n>` | – | goblox only: type checker count. Default: 4 with 8 or more threads, otherwise min(4, physical cores). Physical cores are read on Linux and macOS; elsewhere half the threads are assumed. `GOMAXPROCS` counts as the thread count |
| `--timing` | – | goblox only: print `Build time:` on stderr |
| `--noHandoff` | – | goblox only: build in this process even when a `goblox -w` of the project is running (see Build handoff). Also `GOBLOX_NO_HANDOFF=1`. On a watcher: don't take builds |
| `--hibernateAfter <duration>` | – | goblox only, watch mode only: drop the in-memory state after this long without a build (default `1h`, `0` = never; see Watch mode) |

### Output and exit codes

- Diagnostics are written to stdout through `ts.createDiagnosticReporter(ts.sys, true)`. That means the
  colored, pretty format with source context, always colored, as in rbxtsc. roblox-ts errors print as
  `error TS roblox-ts: <message>`, and their messages are byte-identical.
- **0**: the build had no error diagnostics. Warnings don't change the exit code.
- **1**: one of the following.
  - An error diagnostic (TypeScript or roblox-ts).
  - A CLI or project error, such as `Unable to find tsconfig.json!`, or a Rojo project file that can't be read.
  - A flag check that yargs would fail, printed on stdout as yargs prints it: `Unknown argument: x`, `Invalid
    values:` for `--type`, and `Missing dependent arguments:` for `--usePolling` without `--watch`.
  - An internal error.
- When a file's transform panics (an unported construct), the file gets an error diagnostic, the panic is
  printed on stderr as `goblox: <file>: <panic>`, and the exit code is 1. As in roblox-ts, nothing is written
  when there are errors.
- `--version` prints a single line, `goblox <version> (roblox-ts 3.0.0 compatible, typescript <version>)`.
  rbxtsc prints only its version number. typetorch takes the first line.

`go run ./cmd/goblox-fixtures -oracle <oracle> -cli` compares both compilers on these invocations: exit code,
stdout, stderr and every file written. It is byte-for-byte, except for these intentional differences, where only
the exit code is compared:

- `--version`, `--help` and `--verbose` print goblox's own text (see above).
- The header of a compiled file is `-- goblox, a roblox-ts fork. goblox v<version>, roblox-ts v3.0.0`. The harness puts
  roblox-ts's header back before it compares output files.
- A tsconfig.json that isn't valid JSON is reported by typescript-go's parser, which can pick another code than
  TypeScript 5.9's (TS1005 for TS1136).
- A Rojo project file that isn't valid JSON gets the same `Unable to read Rojo project` error, but the text after
  `SyntaxError:` is Go's, not V8's.
- Project references are not built: rbxtsc's `ProjectGraph.ts` builds each referenced project first, goblox reports
  TS6305 until their outputs exist. Build them with their own `goblox -p <project>` first.

The contents of a `.d.ts.map` aren't compared, as typescript-go's source map generator picks other mappings. See
[CONFORMANCE.md](CONFORMANCE.md) for the results.

### Watch mode

roblox-ts watches the rootDir/rootDirs with chokidar and rebuilds only the changed files. goblox polls file
modification times every 250 ms, but only of what the last build read:

- the rootDir/rootDirs, without `node_modules`, `.git` and the build's own outputs (outDir, declarationDir and
  the include folder)
- the tsconfig and every config it extends or references
- the Rojo project file and the project files it nests (outside `node_modules`). Without a Rojo project file, it
  watches for a new `default.project.json`
- `typetorch.json`, and `package.json` with the lockfiles (`bun.lock`, `bun.lockb`, `package-lock.json`,
  `yarn.lock`, `pnpm-lock.yaml`) in the project's folder and every folder above it
- the program's files outside rootDir that aren't in `node_modules`, such as a `typings` folder in `include`

Other folders next to the tsconfig (`.claude`, `.typetorch`, docs, assets) aren't walked. A new file outside
rootDir that `include` would match is picked up by the next rebuild, not by the watcher. A build that fails
before it reads everything (a broken tsconfig) keeps watching what the last build read. Without a tsconfig, it
watches for a `tsconfig.json` in the folders the build looked in. It waits 100 ms for changes to settle and then
compiles the files the changes can reach (see Incremental builds).

- Polling needs no file watcher dependency. fsnotify would be a new direct module requirement in go.mod.
- A poll compares with the last snapshot in place. On Linux it reads the folders with getdents and fstatat,
  so it allocates almost nothing (700 files: 1.6–2.2 ms and 12 KB per poll on a 2-core laptop).
- The GC uses the build's GOGC (400) only while a build runs. Between builds it uses Go's default (100), and the
  build's garbage is handed back to the OS once the incremental state is saved. GOGC or GOMEMLIMIT in the
  environment leave the GC settings alone.
- `--lowMemory` (or `GOBLOX_LOW_MEMORY=1`, goblox only) checks projects of 150 or more files in waves of 200
  with a fresh checker each, drops ASTs it no longer needs in one-shot builds, and keeps GOGC at 50, also
  between watch builds. It sets no fixed memory limit, so peak memory scales with the project: about 270 MB for
  a 400-file game, 1.3 GB for 4,000 files. GOGC or GOMEMLIMIT in the environment leave the GC settings alone.
- Files whose modification time and size did not change are not read, parsed or bound again: the watcher
  keeps them between rebuilds, like `tsc -w` (gnome-game: create program 138 ms → ~47 ms per rebuild).
- The first build uses the cache file of the last one-shot or watch build, and every build writes it, when the
  tsconfig has `incremental`. Without it, the state stays in memory and the first build is a full one.
- `--writeOnlyChanged` is on by default in watch mode, so Rojo sees only outputs whose content changed.
  `--writeOnlyChanged=false` turns it off.
- `--emitFirst` (goblox only, watch mode only) doesn't let errors block the emit. Files without errors are written,
  a file with errors keeps its last output, and the errors are reported after the writes. The affected files are
  still type-checked first, because the transform needs the checker's results (import elision), so this saves the
  wait for you to fix an unrelated error, not the check. Without the flag, errors block the emit, as in roblox-ts.

The status lines are `ts.createWatchStatusReporter(ts.sys, true)`'s (time in grey, en-US locale format,
followed by a blank line):

```
[12:52:20 AM] Starting compilation in watch mode...
[12:52:21 AM] File change detected. Starting incremental compilation...
src/bad.ts:1:7 - error TS2322: Type 'number' is not assignable to type 'string'.
[12:52:22 AM] Found 1 error. Watching for file changes.
```

A build that fails before compiling, such as a broken rojo project, counts as 1 error, and watching
continues. In rbxtsc that kills the watcher. When the `-p` path doesn't exist, goblox exits with 1.

goblox also asks the OS to report changes to the watched paths (fanotify or inotify on Linux, FSEvents on
macOS, ReadDirectoryChangesW on Windows, typescript-go's `internal/fswatch`), and looks at once when one
arrives, settling for 30 ms instead of 100 ms. The events only wake it: what changed is still decided by the
poll's comparison, so a missed or spurious event can't change a build. With the OS events working the poll
runs once a second as a net; when they can't be set up, or a watch ends, it polls every 250 ms as before.
`--usePolling` turns the OS events off.

After `--hibernateAfter` without a build (default `1h`, `0` = never; goblox only), the watcher drops what it
keeps in memory between builds, the parsed files and the incremental state, and keeps polling. It prints
`Idle for 1h0m0s: dropped the in-memory state until the next change.` The next change, or a handed-off build,
starts from the cache file as a new process would (a full build when the tsconfig has no `incremental`).

### Build handoff

A one-shot `goblox build` of a project that a `goblox -w` is watching runs on the watcher: the watcher already
has the parsed and bound files and the incremental state in memory (gnome-game, 406 files: no change 250 →
~175 ms, a leaf edit 410 → ~275 ms). The two only need to run as the same user; typetorch isn't involved.

- Every watcher listens on a local socket named after its tsconfig's path (case-folded on case-insensitive file
  systems): `goblox-<uid>/<hash>.sock` in `$XDG_RUNTIME_DIR`, or in `$TMPDIR` without it (owner-only), and
  `%TEMP%\goblox\<hash>.sock` on Windows. A second watcher of the project doesn't listen. A socket left by a
  watcher that was killed is removed by the next one.
- The build is handed off only when the watcher would build exactly what this process would: the same goblox
  executable, tsconfig, working folder, flags (except `--verbose`, `--timing` and `--writeOnlyChanged`, which
  don't change the outputs), colors, and `GOBLOX_*`, `TYPETORCH_*` and `TS_GO_*` variables. With plugins linked
  in (the typetorch build), `--verbose` builds aren't handed off: the plugins' logs go to the watcher's console.
- The watcher runs it between its own builds, and reads every file it would reuse to compare it with the disk,
  so a change that kept the size and modification time is still seen. The client prints what the build printed,
  on stdout and stderr, and exits with its code. The watcher prints one status line,
  `Build requested by goblox build.`
- Everything else builds in this process, as without a watcher: no watcher answering within 200 ms, other
  options, a watcher that goes away mid-build, a plugin that printed during the build (the watcher then drops
  its incremental state, so this build compiles every file), `--cpuprofile` or `--memprofile`, `--noHandoff` or
  `GOBLOX_NO_HANDOFF=1`. The client prints nothing until the build is over, so nothing is printed twice.
- Outputs are written to a temporary file next to them and renamed, so a build that stops halfway leaves no
  partial file.

### Incremental builds and tsbuildinfo

roblox-ts writes `tsBuildInfoFile` and recompiles the changed files plus their direct importers. goblox recompiles
the changed files plus the importers of files whose d.ts signature changed, using typescript-go's own incremental engine
(`internal/roblox/project/incremental.go`). It leaves the tsbuildinfo path itself alone, and keeps its state in
`<tsBuildInfoFile minus extension>.goblox.tsbuildinfo` (`out/tsconfig.goblox.tsbuildinfo`). This needs `incremental` or
`composite` in the tsconfig, like tsc. `--noIncremental` (goblox only) compiles every file and doesn't touch the cache.
With tsconfig `plugins`, the plugins' printed texts are not in the cache file but in
`node_modules/.cache/goblox/<cache>/`, one file per text named by its hash, out of what Rojo syncs. A build reads only the
ones it reuses. A missing or corrupt one prints its file again. Texts no build refers to are deleted once they outnumber
the live ones two to one. Without `node_modules`, the texts stay in the cache file.

**What is compiled.** A file is compiled again when its text changed, when the d.ts signature of something it depends on
changed (transitively, through importers), when a global-scope file changed, when its last build reported a roblox-ts
warning for it, or when its output in `out/` is missing or isn't what goblox wrote. So a comment or a function body in
`shared/net.ts` compiles one file, not its 183 importers. There are two states: the original program decides
which files the tsconfig `plugins` run on, because their output depends on types, and the program of the plugins' output
decides what is checked and transformed. The other files reuse their printed text and their output.

**Plugin warnings.** A warning a tsconfig plugin reports on the file it runs on is saved with that file's printed text
and reported again, at the same position and in the same order, by every build that reuses the text (the no-change
check and the small-edit path included). It is computed again whenever the plugins run on its file again, which is
whenever the printed text would be: the file changed, or the d.ts signature of something it depends on changed. So
fixing the warning, or editing a type it depends on, updates it, and a warning in one file doesn't make every build a
full one. A plugin diagnostic that can't be saved this way (an error, a warning on another file than the one the plugin
ran on, or one with related information) saves no state, so the next build compiles the same files again.

**Nothing changed.** A `goblox build` (not watch mode) decides that nothing changed before it creates the program, so it
doesn't read or parse anything. It compares what the last good build saved: the cache key, the tsconfig's root files, the
hash of every file of the program (`@rbxts/types` included), the `package.json` files between those in `node_modules`
and their `node_modules` folder, the type root folders' entries, and the hashes of the outputs. It then copies the
assets and removes stale outputs as any build does. When any of them differ, the build creates the program as before.
The build skips this check when the project has a declaration asset with `baseUrl` or `paths`, or an asset whose name
roblox-ts warns about.

**Errors.** A build with an error writes nothing and changes no state, so the next build compares with the same last good
build, compiles the same files and reports the same errors until they are fixed, also in files you didn't edit.

**Full builds.** Everything is compiled again when any of these changed: goblox (version, revision, and the
executable's Go build ID, whose last part is a hash of the whole executable; without a build ID, a hash of the file),
the compiler options, tsconfig and what it extends, the CLI options, `package.json` and lockfiles from the project up
to the root, the Rojo project (and `*.project.json` files copied to the output), the plugin entries, `typetorch.json`,
`TYPETORCH_DEBUG_MACROS`. Also when the Rojo resolvers answer differently. A missing, corrupt or old cache file means a
full build, never an error.

What counts as a change: goblox copied or installed elsewhere, or with a new date, is the same goblox. tsconfig and
the configs it extends may change whitespace and comments; `package.json`, the Rojo project and `typetorch.json` may
change whitespace only (their readers don't allow comments). Anything else in them is a change, also the order of
keys, how a number or string is written, or a trailing comma; so is any edit of a file one of these can't be sure
about (a byte order mark, non-ASCII whitespace, single quotes, an unclosed string or comment). Lockfiles and
`*.project.json` files copied to the output count byte for byte. These always compile everything: `--logTruthyChanges`,
`--writeTransformedFiles`, and the `removeComments` and `assumeChangesOnlyAffectDirectDependencies` compiler options.
With `declaration`, a compiled file's `.d.ts` (and `.d.ts.map`) is emitted again with its Luau and checked like it: a
missing or edited declaration output compiles its file again. With tsconfig `plugins`, rbxtsc reports positions in the
printed text, so a roblox-ts diagnostic (a warning too) in a file the plugins didn't print makes goblox print those files
(up to 64) and compile the same files again, still incrementally (from a new program when the first attempt dropped
syntax trees to save memory), and that build saves its state as usual. It falls back to a full compile of that build,
which saves no state, when more files need printing or when the file isn't one of the compiled files.

**Output.** The result is byte-identical to a clean build, apart from volatile macros: `$git()`, `$compileTime()` and UUID
user macros keep the value of the build that last compiled their file, as in rbxtsc. Delete the cache file, or use
`--noIncremental`, to refresh all of them. A generated file that changes each time (`shared/build.ts` in typetorch
projects) is compiled each time, and its importers only when its types change.

typetorch's build cache restores `out/` and then runs goblox; the cache file is restored with it. If the outputs don't
match what it says, those files are compiled again. typetorch adds `compiler goblox <version>` to the cache key, so
switching compilers never reuses the other compiler's state.

### tsconfig `plugins`

goblox can't run JavaScript transformers. Plugins are Go packages registered with
`goblox.RegisterPlugin(name, factory)`, where `name` is the npm package of the JS transformer they port (see
PLUGINS.md).

- **`@typetorch/transformer`** maps to the built-in Go port (`github.com/typetorch/transformer/go`). It gets
  the tsconfig entry's options, like the JS plugin. If the binary was built without the port, this is an
  error: building without the transformer would emit calls to macros that don't exist.
- **Any other `transform` entry** (`rbxts-transform-debug`, `rbxts-transformer-flamework`, ...) gets one
  warning per process (not one per watch rebuild), `goblox skips the tsconfig plugin "<name>": ...`, and is
  skipped. To keep such plugins, set `"compiler": "rbxtsc"` in typetorch.json.
- Entries without `transform`, which are language service plugins, are ignored, as in tsc.

## Linking @typetorch/transformer into the release binary

Today the port is linked only by `-tags typetorch` in a go.work that has both modules. The import lives in
`cmd/goblox/plugins_typetorch.go.in`, which you copy to `plugins_typetorch.go` first (don't commit the copy):
`go mod tidy` reads every file whatever its build tags, and the transformer isn't a required module.
`-tags typetorch` without the copy doesn't compile, so it can't silently build a binary with no transformer.

```sh
go work init ./goblox-ts ./typetorch-transformer/go
cp goblox-ts/cmd/goblox/plugins_typetorch.go.in goblox-ts/cmd/goblox/plugins_typetorch.go
go build -tags typetorch -o goblox ./goblox-ts/cmd/goblox
```

A plain `go build ./cmd/goblox` in goblox-ts has no transformer. Every gnome-game build needs it, because 87
files use `$print`/`$warn`. The release binary must therefore always link it. There are three ways to do
that.

### A. Release CI builds in a go.work (recommended now: no go.mod change in either repo)

The release workflow checks out `typetorch/goblox-ts` and `typetorch/transformer` side by side.

- It pins the transformer to a tag (`v0.3.x`), recorded in the workflow.
- It runs `go work init ./goblox-ts ./transformer/go`, copies `plugins_typetorch.go.in` to
  `plugins_typetorch.go`, then for each platform:
  `GOOS=… GOARCH=… go build -tags typetorch -trimpath -ldflags "-s -w -X main.version=$NPM_VERSION"`.
- It packs each binary into `@typetorch/goblox-<os>-<arch>`.

Notes:
- In workspace mode, the transformer's `replace github.com/microsoft/typescript-go => ../../goblox-ts` is
  ignored and the workspace's goblox-ts is used. This is exactly the setup that produced the gnome-game numbers.
- The build tag stays: contributors who build without the transformer checkout still get a working goblox.
- `--version` could append `+typetorch <tag>`.

Cost:
- `go install github.com/microsoft/typescript-go/cmd/goblox` does not give you the plugin. This is fine,
  since goblox ships through npm.
- The CI needs read access to both repos.

### B. goblox-ts requires the transformer module (needs go.mod changes: ask first)

- Add `require github.com/typetorch/transformer/go v0.3.x` to goblox-ts's go.mod and go.sum.
- Drop the build tag from `plugins_typetorch.go`.

The module cycle (goblox-ts → transformer → typescript-go) is legal. In goblox-ts the main module is
typescript-go itself, so the transformer's own requirement on `github.com/microsoft/typescript-go v0.0.0`
(and its replace) is ignored.

Costs:
- The transformer must be published as a Go module. That means `go/vX.Y.Z` tags in typetorch/transformer, or
  GOPRIVATE plus auth if the repo is private.
- goblox-ts's go.mod (an upstream file) gets a non-upstream requirement. Every upstream merge has to keep it.
- A transformer change needs a tag and a go.mod bump in goblox-ts before a release sees it.

### C. A separate release module (largest change)

- Make the CLI importable: move `cmd/goblox`'s body into `pkg/goblox/cli` with `func Main(args []string) int`.
- Add a tiny `main` module, e.g. `typetorch/transformer/cmd/goblox`, that imports both and calls `cli.Main`.

Costs:
- This needs a go.mod for the new module, plus `replace` for the fork, since its module path is
  `github.com/microsoft/typescript-go`.
- The binary is no longer built from goblox-ts.

**Proposal:** A for the first releases. It works today, it is what was benchmarked, and it touches no go.mod.
B only if `go install` with the plugin becomes a requirement, and only after the user approves the go.mod
change in both repos.

### npm packaging (for the release workflow)

- **Platform packages:** each `@typetorch/goblox-<os>-<arch>` has `bin/goblox[.exe]`, plus `os`/`cpu` in its
  package.json.
- **`goblox`:**
  - `optionalDependencies` on all six platform packages, at the same version.
  - `"bin": { "goblox": "bin/goblox.js" }`, a shim that resolves the installed platform package and runs its
    binary with inherited stdio, forwarding the exit code and signals.
  - A `postinstall` may replace the shim with the binary to skip Node startup, as esbuild does. The shim has
    to stay as the fallback for `--ignore-scripts`.
- **`@typetorch/goblox`:** `"dependencies": { "goblox": "<same version>" }` and the same `bin` (a one-line
  shim that requires `goblox/bin/goblox.js`). Bun links bins only for direct dependencies, so the alias needs
  its own.
