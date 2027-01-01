// Package diagnostics is the port of roblox-ts's src/Shared/diagnostics.ts: the catalogue of roblox-ts
// errors and warnings. Messages are byte-identical to roblox-ts's.
package diagnostics

import (
	"io"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/microsoft/typescript-go/internal/ast"
	"github.com/microsoft/typescript-go/internal/core"
	tsdiagnostics "github.com/microsoft/typescript-go/internal/diagnostics"
	"github.com/microsoft/typescript-go/internal/diagnosticwriter"
	"github.com/microsoft/typescript-go/internal/locale"
	"github.com/microsoft/typescript-go/internal/scanner"
)

// Source is the diagnostic source of every roblox-ts diagnostic. roblox-ts sets the code to
// " roblox-ts", which TypeScript prints as "error TS roblox-ts: ...".
const Source = "roblox-ts"

const repoURL = "https://github.com/roblox-ts/roblox-ts"

func suggestion(text string) string { return "Suggestion: " + Yellow(text) }

// issue is Shared/util/createGithubLink.ts.
func issue(id int) string {
	return "More information: " + Grey(repoURL+"/issues/"+itoa(id))
}

// DiagnosticFactory creates a diagnostic of one kind. Id is the roblox-ts diagnostic id.
type DiagnosticFactory struct {
	Id               int
	category         tsdiagnostics.Category
	messages         []string
	contextFormatter func(context ...any) []string
}

var nextId atomic.Int32

func diagnosticWithContext(category tsdiagnostics.Category, contextFormatter func(context ...any) []string, messages ...string) *DiagnosticFactory {
	return &DiagnosticFactory{
		Id:               int(nextId.Add(1) - 1),
		category:         category,
		messages:         messages,
		contextFormatter: contextFormatter,
	}
}

func diagnostic(category tsdiagnostics.Category, messages ...string) *DiagnosticFactory {
	return diagnosticWithContext(category, nil, messages...)
}

func errorFactory(messages ...string) *DiagnosticFactory {
	return diagnostic(tsdiagnostics.CategoryError, messages...)
}

func errorWithContext(contextFormatter func(context ...any) []string, messages ...string) *DiagnosticFactory {
	return diagnosticWithContext(tsdiagnostics.CategoryError, contextFormatter, messages...)
}

func warning(messages ...string) *DiagnosticFactory {
	return diagnostic(tsdiagnostics.CategoryWarning, messages...)
}

// joinMessages joins messages with "\n", skipping the `false` entries (empty strings here).
func joinMessages(messages []string) string {
	var parts []string
	for _, m := range messages {
		if m != "" {
			parts = append(parts, m)
		}
	}
	return strings.Join(parts, "\n")
}

func (f *DiagnosticFactory) messageText(context []any) string {
	messages := f.messages
	if f.contextFormatter != nil {
		messages = append(append([]string{}, messages...), f.contextFormatter(context...)...)
	}
	return joinMessages(messages)
}

// Create is calling the factory with a node: the diagnostic spans the node without its leading trivia.
func (f *DiagnosticFactory) Create(node *ast.Node, context ...any) *ast.Diagnostic {
	file := ast.GetSourceFileOfNode(node)
	start := scanner.GetTokenPosOfNode(node, file, false)
	return createDiagnosticWithLocation(f.Id, f.messageText(context), f.category, file, start, node.End()-start)
}

// CreateWithRange is calling the factory with a SourceFileWithTextRange. Like roblox-ts, the length is
// range.end (not end - pos), so the span usually runs past the range. See rangeDiagnosticLength.
func (f *DiagnosticFactory) CreateWithRange(file *ast.SourceFile, textRange core.TextRange, context ...any) *ast.Diagnostic {
	length := rangeDiagnosticLength(file, textRange)
	return createDiagnosticWithLocation(f.Id, f.messageText(context), f.category, file, textRange.Pos(), length)
}

// rangeDiagnosticLength is the byte length of roblox-ts's { start: range.pos, length: range.end } span, as
// TypeScript prints it. roblox-ts counts in UTF-16 code units, so the span ends range.end code units after
// range.pos. It can run past the end of the file, where TypeScript's code snippet stops, and it can end in
// the spaces or line break after a line's text, where TypeScript's squiggle stops at that text. The span is
// cut the same way, so typescript-go's snippet code stays within the text and prints the same.
func rangeDiagnosticLength(file *ast.SourceFile, textRange core.TextRange) int {
	if file == nil {
		return textRange.End() // no text to print or to cut the span to
	}
	text := file.Text()
	start := min(max(textRange.Pos(), 0), len(text))
	units := int(core.UTF16Len(text[:min(max(textRange.End(), 0), len(text))]))
	end := start
	for end < len(text) && units > 0 {
		r, size := utf8.DecodeRuneInString(text[end:])
		n := utf16.RuneLen(r)
		if n < 0 {
			n = 1 // invalid UTF-8 decodes to one U+FFFD
		}
		if n > units {
			break // the span ends inside a surrogate pair
		}
		units -= n
		end += size
	}
	// the line of end, trimmed like typescript-go's diagnosticwriter trims it
	lineStarts := file.ECMALineMap()
	line := scanner.ComputeLineOfPosition(lineStarts, end)
	lineStart, lineEnd := int(lineStarts[line]), len(text)
	if line+1 < len(lineStarts) {
		lineEnd = int(lineStarts[line+1])
	}
	textEnd := lineStart + len(strings.TrimRightFunc(text[lineStart:lineEnd], unicode.IsSpace))
	if end > textEnd {
		end = max(textEnd, start)
	}
	return end - start
}

// createDiagnosticWithLocation is Shared/util/createDiagnosticWithLocation.ts. The roblox-ts id is
// stored as the diagnostic's code (see GetDiagnosticId).
func createDiagnosticWithLocation(id int, messageText string, category tsdiagnostics.Category, file *ast.SourceFile, start int, length int) *ast.Diagnostic {
	d := ast.NewDiagnosticFromSerialized(file, core.NewTextRange(start, start+length), int32(id), category, "", nil, nil, nil, false, false, false)
	return d.SetExternalData(Source, messageText)
}

// CreateTextDiagnostic is Shared/util/createTextDiagnostic.ts: a diagnostic without a location.
func CreateTextDiagnostic(messageText string, category tsdiagnostics.Category) *ast.Diagnostic {
	d := ast.NewDiagnosticFromSerialized(nil, core.NewTextRange(-1, -1), -1, category, "", nil, nil, nil, false, false, false)
	return d.SetExternalData(Source, messageText)
}

func diagnosticText(category tsdiagnostics.Category, messages ...string) *ast.Diagnostic {
	return CreateTextDiagnostic(joinMessages(messages), category)
}

func errorText(messages ...string) *ast.Diagnostic {
	return diagnosticText(tsdiagnostics.CategoryError, messages...)
}

func warningText(messages ...string) *ast.Diagnostic {
	return diagnosticText(tsdiagnostics.CategoryWarning, messages...)
}

// WriteWithColorAndContext is ts.formatDiagnosticsWithColorAndContext for one diagnostic. roblox-ts sets
// the code to the string " roblox-ts", which TypeScript prints as "TS roblox-ts: ". The code of a goblox
// diagnostic holds the roblox-ts id, and diagnosticwriter would print it as "roblox-ts<id>: ".
func WriteWithColorAndContext(output io.Writer, d *ast.Diagnostic, formatOpts *diagnosticwriter.FormattingOptions) {
	wrapped := sourceFileDiagnostic{diagnosticwriter.WrapASTDiagnostic(d)}
	base := formatWithRelated(wrapped, nil, formatOpts)
	text := base
	if IsRobloxTsDiagnostic(d) {
		// the location before the code is colored too, so it can't contain this grey escape sequence
		written := "\x1b[90m " + Source + strconv.Itoa(int(d.Code())) + ": "
		text = strings.Replace(text, written, "\x1b[90m TS "+Source+": ", 1)
	}
	_, _ = io.WriteString(output, text)
	// TypeScript ends every diagnostic with a new line, typescript-go only the ones with a file
	if d.File() == nil {
		_, _ = io.WriteString(output, formatOpts.NewLine)
	}
	// TypeScript prints a related message under its code, typescript-go next to its location
	related := wrapped.RelatedInformation()
	for _, r := range related {
		entry := strings.TrimPrefix(formatWithRelated(wrapped, []diagnosticwriter.Diagnostic{relatedWithoutMessage{r}}, formatOpts), base)
		entry = strings.TrimSuffix(strings.Replace(entry, " - "+relatedMessageMark, "", 1), formatOpts.NewLine)
		if r.File() != nil {
			_, _ = io.WriteString(output, entry)
		}
		_, _ = io.WriteString(output, formatOpts.NewLine+"    "+diagnosticwriter.FlattenDiagnosticMessage(r, formatOpts.NewLine, formatOpts.Locale))
	}
	if len(related) > 0 {
		_, _ = io.WriteString(output, formatOpts.NewLine)
	}
}

const relatedMessageMark = "\x00related\x00"

// sourceFileDiagnostic prints against the diagnostic's source file when it has no content mapper, so its
// original text is its text. For a diagnostic with a Source, such as every roblox-ts diagnostic,
// diagnosticwriter would otherwise compute the line starts of the whole file again at each File() call,
// several times per diagnostic.
type sourceFileDiagnostic struct {
	*diagnosticwriter.ASTDiagnostic
}

func (d sourceFileDiagnostic) File() diagnosticwriter.FileLike {
	if file := d.Diagnostic.File(); file != nil && file.ContentMapper() == "" {
		return file
	}
	return d.ASTDiagnostic.File()
}

func (d sourceFileDiagnostic) RelatedInformation() []diagnosticwriter.Diagnostic {
	related := d.Diagnostic.RelatedInformation()
	result := make([]diagnosticwriter.Diagnostic, len(related))
	for i, r := range related {
		result[i] = sourceFileDiagnostic{diagnosticwriter.WrapASTDiagnostic(r)}
	}
	return result
}

// withRelated is a diagnostic with other related information.
type withRelated struct {
	diagnosticwriter.Diagnostic
	related []diagnosticwriter.Diagnostic
}

func (d withRelated) RelatedInformation() []diagnosticwriter.Diagnostic { return d.related }

// relatedWithoutMessage prints relatedMessageMark as its message.
type relatedWithoutMessage struct{ diagnosticwriter.Diagnostic }

func (relatedWithoutMessage) Localize(locale.Locale) string { return relatedMessageMark }

func (relatedWithoutMessage) MessageChain() []diagnosticwriter.Diagnostic { return nil }

func formatWithRelated(d diagnosticwriter.Diagnostic, related []diagnosticwriter.Diagnostic, formatOpts *diagnosticwriter.FormattingOptions) string {
	var buffer strings.Builder
	diagnosticwriter.FormatDiagnosticWithColorAndContext(&buffer, withRelated{d, related}, formatOpts)
	return buffer.String()
}

// IsRobloxTsDiagnostic reports whether d was created by this package.
func IsRobloxTsDiagnostic(d *ast.Diagnostic) bool { return d.Source() == Source }

// GetDiagnosticId returns the roblox-ts id of a diagnostic created by a DiagnosticFactory.
func GetDiagnosticId(d *ast.Diagnostic) int { return int(d.Code()) }
