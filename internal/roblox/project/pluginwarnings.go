package project

// The plugins' warnings are part of a file's result, like its printed text: a file the plugins don't run on again
// reuses both. The plugins run on a file again when its text or the d.ts signature of something it depends on
// changed (pluginWork), which is what their warnings can depend on too. A warning the state can't describe (one
// reported for another file than the one the plugins were given, or anything but a plain warning) blocks the commit,
// so the next build runs the plugins on every file, as before.

import (
	"github.com/microsoft/typescript-go/internal/ast"
	"github.com/microsoft/typescript-go/internal/core"
	tsdiagnostics "github.com/microsoft/typescript-go/internal/diagnostics"
	"github.com/microsoft/typescript-go/internal/parser"
	"github.com/microsoft/typescript-go/internal/tspath"
	"github.com/microsoft/typescript-go/internal/vfs"
)

// savedWarning is a plugin's warning for the file of its incrementalFile.
type savedWarning struct {
	Pos    int    `json:"pos"`
	End    int    `json:"end"`
	Code   int32  `json:"code"`
	Source string `json:"source,omitzero"`
	Text   string `json:"text"`
}

// saveWarnings describes the diagnostics the plugins reported while they ran on file. ok is false when one of them
// isn't a plain warning in file itself.
func saveWarnings(file *ast.SourceFile, diagnostics []*ast.Diagnostic) (saved []savedWarning, ok bool) {
	for _, d := range diagnostics {
		if d.Category() != tsdiagnostics.CategoryWarning || d.File() != file || d.MessageText() == "" || d.MessageKey() != "" ||
			len(d.MessageArgs()) > 0 || len(d.MessageChain()) > 0 || len(d.RelatedInformation()) > 0 ||
			d.ReportsUnnecessary() || d.ReportsDeprecated() || d.SkippedOnNoEmit() || d.RepopulateInfo() != nil {
			return nil, false
		}
		saved = append(saved, savedWarning{Pos: d.Pos(), End: d.End(), Code: d.Code(), Source: d.Source(), Text: d.MessageText()})
	}
	return saved, true
}

// loadWarnings are the diagnostics of saveWarnings again, for file.
func loadWarnings(file *ast.SourceFile, saved []savedWarning) []*ast.Diagnostic {
	diagnostics := make([]*ast.Diagnostic, 0, len(saved))
	for _, w := range saved {
		d := ast.NewDiagnosticFromSerialized(file, core.NewTextRange(w.Pos, w.End), w.Code, tsdiagnostics.CategoryWarning, "", nil, nil, nil, false, false, false)
		diagnostics = append(diagnostics, d.SetExternalData(w.Source, w.Text))
	}
	return diagnostics
}

// savedWarningsWithoutProgram are the saved warnings of the files of a build without the program (tryUpToDate and the
// mini-build), except the ones in skip. Their texts are what the state saved, so each is parsed from disk for its
// positions.
func savedWarningsWithoutProgram(fs vfs.FS, files map[string]*incrementalFile, skip map[string]bool) (diagnostics []*ast.Diagnostic, ok bool) {
	for fileName, entry := range files {
		if entry == nil || len(entry.Warnings) == 0 || skip[fileName] {
			continue
		}
		text, found := fs.ReadFile(fileName)
		if !found {
			return nil, false
		}
		file := parser.ParseSourceFile(ast.SourceFileParseOptions{FileName: fileName, Path: tspath.Path(fileName)}, text, core.EnsureScriptKindFromFileName(fileName))
		diagnostics = append(diagnostics, loadWarnings(file, entry.Warnings)...)
	}
	return diagnostics, true
}
