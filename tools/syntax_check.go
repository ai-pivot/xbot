package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"path/filepath"
	"strings"
)

const maxSyntaxDiagnostics = 5

// CheckFileSyntax performs fast, zero-dependency, in-process syntax validation
// for supported file extensions (.go and .json).
// Returns an empty string when the file is syntactically valid or unsupported.
func CheckFileSyntax(path string, content []byte) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go":
		return checkGoSyntax(path, content)
	case ".json":
		return checkJSONSyntax(path, content)
	default:
		return ""
	}
}

func checkGoSyntax(path string, content []byte) string {
	fset := token.NewFileSet()
	_, err := parser.ParseFile(fset, path, content, parser.AllErrors)
	if err == nil {
		return ""
	}

	var errList scanner.ErrorList
	if !errors.As(err, &errList) {
		return err.Error()
	}

	limit := len(errList)
	if limit > maxSyntaxDiagnostics {
		limit = maxSyntaxDiagnostics
	}

	lines := make([]string, 0, limit+1)
	for i := 0; i < limit; i++ {
		e := errList[i]
		if e.Pos.IsValid() {
			filename := e.Pos.Filename
			if filename == "" {
				filename = path
			}
			lines = append(lines, fmt.Sprintf("%s:%d:%d: %s", filename, e.Pos.Line, e.Pos.Column, e.Msg))
		} else {
			lines = append(lines, e.Error())
		}
	}
	if len(errList) > maxSyntaxDiagnostics {
		lines = append(lines, fmt.Sprintf("... (%d more syntax error(s))", len(errList)-maxSyntaxDiagnostics))
	}
	return strings.Join(lines, "\n")
}

func checkJSONSyntax(path string, content []byte) string {
	var v any
	err := json.Unmarshal(content, &v)
	if err == nil {
		return ""
	}

	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		line, col := byteOffsetToLineCol(content, syntaxErr.Offset)
		return fmt.Sprintf("%s:%d:%d: %s", path, line, col, syntaxErr.Error())
	}
	return fmt.Sprintf("%s: %s", path, err.Error())
}

// byteOffsetToLineCol converts a 1-based byte offset (as reported by
// encoding/json.SyntaxError.Offset) into 1-based line and column numbers.
func byteOffsetToLineCol(content []byte, offset int64) (line, col int) {
	line, col = 1, 1
	if offset <= 1 || len(content) == 0 {
		return line, col
	}

	// SyntaxError.Offset is the number of bytes read up to and including the
	// offending byte, so the offending byte index is offset-1.
	limit := int(offset - 1)
	if limit > len(content) {
		limit = len(content)
	}
	for i := 0; i < limit; i++ {
		if content[i] == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return line, col
}

// appendSyntaxDiag appends instant syntax diagnostics to a tool summary when
// CheckFileSyntax reports any errors.
func appendSyntaxDiag(summary, path string, content []byte) string {
	if diag := CheckFileSyntax(path, content); diag != "" {
		return summary + "\n\n⚠️ Instant syntax check:\n" + diag
	}
	return summary
}
