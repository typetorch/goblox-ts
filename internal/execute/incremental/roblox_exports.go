package incremental

// The part of the incremental engine goblox's build uses (internal/roblox/project/incremental.go). tsc asks
// a Program for its semantic diagnostics; goblox computes its own (it checks a rebound proxy program and adds
// its own diagnostics), so it only asks which files have no cached result and reports back which are clean.

import (
	"context"
	"fmt"
	"sync"

	"github.com/microsoft/typescript-go/internal/ast"
	"github.com/microsoft/typescript-go/internal/checker"
	"github.com/microsoft/typescript-go/internal/compiler"
	"github.com/microsoft/typescript-go/internal/core"
	"github.com/microsoft/typescript-go/internal/json"
	"github.com/microsoft/typescript-go/internal/printer"
	"github.com/microsoft/typescript-go/internal/tsoptions"
	"github.com/microsoft/typescript-go/internal/tspath"
)

// SetSignatureSalt adds text to the d.ts signature of a file. Use it for what a file's dependents can see
// but its d.ts does not say (decorators). It must be set before the signatures are computed.
func (p *Program) SetSignatureSalt(salt func(file *ast.SourceFile) string) {
	p.signatureSalt = salt
}

// CollectAffectedFiles compares the d.ts signatures of the changed files and forgets the clean state of
// every file a change can reach. Afterwards IsClean is false for the files that need processing.
func (p *Program) CollectAffectedFiles(ctx context.Context) {
	collectAllAffectedFiles(ctx, p)
}

// IsClean reports whether the file has a cached result: it did not change, nothing it depends on changed
// shape, and it was marked clean by an earlier build.
func (p *Program) IsClean(file *ast.SourceFile) bool {
	_, ok := p.snapshot.semanticDiagnosticsPerFile.Load(file.Path())
	return ok
}

// MarkClean records that the file was processed without any diagnostic.
func (p *Program) MarkClean(file *ast.SourceFile) {
	p.snapshot.semanticDiagnosticsPerFile.Store(file.Path(), &DiagnosticsOrBuildInfoDiagnosticsWithFileName{})
}

// MarkNotClean makes the next build process the file again.
func (p *Program) MarkNotClean(file *ast.SourceFile) {
	p.snapshot.semanticDiagnosticsPerFile.Delete(file.Path())
}

// computeDtsSignatureWithChecker computes the salted .d.ts signature of file using an already-acquired
// checker and reusable writer.
func (p *Program) computeDtsSignatureWithChecker(c *checker.Checker, file *ast.SourceFile, writer printer.EmitTextWriter) string {
	if tspath.FileExtensionIs(file.FileName(), tspath.ExtensionJson) {
		return ""
	}
	var signature string
	done := p.beginNestedEmit()
	defer done()
	p.program.EmitBuilderSignatureWithChecker(c, file, writer, func(fileName string, text string, data *compiler.WriteFileData) error {
		if !tspath.IsDeclarationFileName(fileName) {
			panic("File extension for signature expected to be dts, got : " + fileName)
		}
		signature = p.snapshot.computeSignatureWithDiagnostics(file, text, data)
		return nil
	})
	if p.signatureSalt != nil && signature != "" {
		if salt := p.signatureSalt(file); salt != "" {
			signature = p.snapshot.computeHash(signature + "\x00" + salt)
		}
	}
	return signature
}

// NeedsSignature reports whether file has dependents and still uses its version as its signature.
func (p *Program) NeedsSignature(file *ast.SourceFile) bool {
	if file.IsDeclarationFile {
		return false
	}
	info, ok := p.snapshot.fileInfos.Load(file.Path())
	if !ok || (info.signature != info.version && info.signature != "") {
		return false
	}
	for range p.snapshot.referencedMap.getReferencedBy(file.Path()) {
		return true
	}
	return false
}

// ComputeSignatureWithChecker computes and stores file's .d.ts signature using its already-locked checker
// (while expressionTypeCache is warm) if file has dependents and still needs a signature.
func (p *Program) ComputeSignatureWithChecker(c *checker.Checker, file *ast.SourceFile, writer printer.EmitTextWriter) {
	if !p.NeedsSignature(file) {
		return
	}
	info, ok := p.snapshot.fileInfos.Load(file.Path())
	if !ok {
		return
	}
	if signature := p.computeDtsSignatureWithChecker(c, file, writer); signature != "" {
		info.signature = signature
	}
}

// ComputeMissingSignatures computes the d.ts signature of every file that has dependents and still uses its
// version as its signature. Without it the first edit of a file looks like a change of its shape, because a
// new signature never equals a version. Dependents of nothing don't need one: no file is invalidated by them.
// Files are grouped by their assigned checker so each goroutine holds one checker exclusively with a reused
// writer and per-file expressionTypeCache.
func (p *Program) ComputeMissingSignatures(ctx context.Context) {
	type group struct {
		files []*ast.SourceFile
	}
	var groups []*group
	byChecker := map[*checker.Checker]*group{}
	for _, file := range p.program.GetSourceFiles() {
		if !p.NeedsSignature(file) {
			continue
		}
		c, done := p.program.GetTypeCheckerForFile(ctx, file)
		done()
		g := byChecker[c]
		if g == nil {
			g = &group{}
			byChecker[c] = g
			groups = append(groups, g)
		}
		g.files = append(g.files, file)
	}
	if len(groups) == 0 {
		return
	}
	newLine := p.program.Options().NewLine.GetNewLineCharacter()
	runGroup := func(g *group) {
		c, done := p.program.GetTypeCheckerForFileExclusive(ctx, g.files[0])
		defer done()
		c.EnableExpressionTypeCache()
		defer c.DisableExpressionTypeCache()
		writer := printer.NewTextWriter(newLine, 0)
		for _, file := range g.files {
			c.ClearExpressionTypeCache()
			c.EnableExpressionTypeCache()
			p.ComputeSignatureWithChecker(c, file, writer)
		}
		c.ClearExpressionTypeCache()
		c.PruneFileTransientCaches()
	}
	if p.program.SingleThreaded() || len(groups) == 1 {
		for _, g := range groups {
			runGroup(g)
		}
		return
	}
	var wg sync.WaitGroup
	for _, g := range groups {
		wg.Go(func() { runGroup(g) })
	}
	wg.Wait()
}

// CopyIdenticalSignatures copies already-computed signatures from other into p for every file whose
// SourceFile pointer is identical in both programs and whose transitive import closure contains no
// file whose SourceFile pointer differs (e.g. no reprinted file).
func (p *Program) CopyIdenticalSignatures(other *Program) {
	if p == nil || other == nil {
		return
	}
	dirty := map[tspath.Path]bool{}
	var queue []tspath.Path
	for _, file := range p.program.GetSourceFiles() {
		if other.program.GetSourceFileByPath(file.Path()) != file {
			dirty[file.Path()] = true
			queue = append(queue, file.Path())
		}
	}
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		for ref := range p.snapshot.referencedMap.getReferencedBy(curr) {
			if !dirty[ref] {
				dirty[ref] = true
				queue = append(queue, ref)
			}
		}
	}
	for _, file := range p.program.GetSourceFiles() {
		if file.IsDeclarationFile || dirty[file.Path()] {
			continue
		}
		otherInfo, ok := other.snapshot.fileInfos.Load(file.Path())
		if !ok || otherInfo.signature == "" || otherInfo.signature == otherInfo.version {
			continue
		}
		if info, ok := p.snapshot.fileInfos.Load(file.Path()); ok && (info.signature == "" || info.signature == info.version) {
			info.signature = otherInfo.signature
		}
	}
}

// HasChangedFiles reports whether the state has files that changed since it was last checked, which SameFiles
// never calls the same.
func (p *Program) HasChangedFiles() bool {
	return p.snapshot.changedFilesSet.Size() != 0
}

// SameFiles reports whether program has exactly the files of this state, with the same text.
func (p *Program) SameFiles(program *compiler.Program) bool {
	files := program.GetSourceFiles()
	if p.snapshot.fileInfos.Size() != len(files) || p.snapshot.changedFilesSet.Size() != 0 {
		return false
	}
	same := make([]bool, len(files))
	wg := core.NewWorkGroup(program.SingleThreaded())
	for i, file := range files {
		wg.Queue(func() {
			info, ok := p.snapshot.fileInfos.Load(file.Path())
			same[i] = ok && info.version == p.snapshot.computeHash(file.Text())
		})
	}
	wg.RunAndWait()
	for _, ok := range same {
		if !ok {
			return false
		}
	}
	return true
}

// Detached is the state without the compiler program, so the old program's checkers can be collected.
func (p *Program) Detached() *Program {
	p.snapshot.allFilesExcludingDefaultLibraryFile = nil
	return &Program{snapshot: p.snapshot}
}

// MarshalState serializes the state in the .tsbuildinfo format. It needs the program, so call it before
// Detached. Paths are relative to buildInfoFileName.
func (p *Program) MarshalState(buildInfoFileName string) ([]byte, error) {
	buildInfo, err := snapshotToBuildInfo(p.snapshot, p.program, buildInfoFileName)
	if err != nil {
		return nil, err
	}
	return json.Marshal(buildInfo)
}

// UnmarshalState is the inverse of MarshalState. A state it cannot read is an error, never a partial state.
func UnmarshalState(data []byte, config *tsoptions.ParsedCommandLine, host compiler.CompilerHost) (program *Program, err error) {
	defer func() {
		if r := recover(); r != nil {
			program, err = nil, fmt.Errorf("corrupt incremental state: %v", r)
		}
	}()
	var buildInfo BuildInfo
	if err := json.Unmarshal(data, &buildInfo); err != nil {
		return nil, err
	}
	if !buildInfo.IsValidVersion() || !buildInfo.IsIncremental() {
		return nil, fmt.Errorf("unusable incremental state, version %q", buildInfo.Version)
	}
	return &Program{snapshot: buildInfoToSnapshot(&buildInfo, config, host)}, nil
}
