package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strings"
)

type outlineSymbol struct {
	StartLine int
	EndLine   int
	Kind      string
	Signature string
}

const maxOutlineSymbols = 150

// buildFileOutline returns a compact, line-numbered structural table of contents
// for Go, Python, JS/TS/Svelte, Rust/C-family, Markdown, JSON, YAML/TOML, and generic text.
func buildFileOutline(path string, content string) string {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	totalLines := len(lines)
	ext := strings.ToLower(filepath.Ext(path))

	var symbols []outlineSymbol
	switch ext {
	case ".go":
		symbols = outlineGo(content)
	case ".py":
		symbols = outlinePython(lines)
	case ".js", ".mjs", ".cjs", ".jsx", ".ts", ".mts", ".cts", ".tsx", ".svelte", ".vue":
		symbols = outlineBraceLang(lines, jsTsPatterns)
	case ".rs", ".java", ".cs", ".c", ".h", ".cc", ".cpp", ".hpp":
		symbols = outlineBraceLang(lines, cFamilyPatterns)
	case ".md", ".mdx":
		symbols = outlineMarkdown(lines)
	case ".json":
		symbols = outlineJSON(content, lines)
	case ".yml", ".yaml", ".toml":
		symbols = outlineConfig(lines)
	default:
		symbols = outlineBraceLang(lines, genericPatterns)
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Outline for %s (%d lines):\n", filepath.ToSlash(path), totalLines))
	if len(symbols) == 0 {
		sb.WriteString("(no top-level symbols detected; use read_file to inspect lines directly)\n")
		return sb.String()
	}

	limit := len(symbols)
	truncated := false
	if limit > maxOutlineSymbols {
		limit = maxOutlineSymbols
		truncated = true
	}
	for _, sym := range symbols[:limit] {
		lineSpan := fmt.Sprintf("L%d", sym.StartLine)
		if sym.EndLine > sym.StartLine {
			lineSpan = fmt.Sprintf("L%d-%d", sym.StartLine, sym.EndLine)
		}
		if sym.Kind != "" {
			sb.WriteString(fmt.Sprintf("%-12s %-10s %s\n", lineSpan, sym.Kind, sym.Signature))
		} else {
			sb.WriteString(fmt.Sprintf("%-12s %s\n", lineSpan, sym.Signature))
		}
	}
	if truncated {
		sb.WriteString(fmt.Sprintf("... (%d more symbols omitted; use read_file or grep_search to narrow down)\n", len(symbols)-maxOutlineSymbols))
	}
	return sb.String()
}

func outlineGo(content string) []outlineSymbol {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", content, 0)
	if err != nil && file == nil {
		return nil
	}
	var out []outlineSymbol
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			start := fset.Position(d.Pos()).Line
			end := fset.Position(d.End()).Line
			recv := ""
			if d.Recv != nil && len(d.Recv.List) > 0 {
				recv = "(" + exprToShortString(d.Recv.List[0].Type) + ") "
			}
			out = append(out, outlineSymbol{
				StartLine: start,
				EndLine:   end,
				Kind:      "func",
				Signature: recv + d.Name.Name + "()",
			})
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				kind := "type"
				switch ts.Type.(type) {
				case *ast.StructType:
					kind = "struct"
				case *ast.InterfaceType:
					kind = "interface"
				}
				out = append(out, outlineSymbol{
					StartLine: fset.Position(ts.Pos()).Line,
					EndLine:   fset.Position(ts.End()).Line,
					Kind:      kind,
					Signature: ts.Name.Name,
				})
			}
		}
	}
	return out
}

func exprToShortString(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return "*" + exprToShortString(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.IndexExpr:
		return exprToShortString(e.X)
	default:
		return "T"
	}
}

var pyDeclRe = regexp.MustCompile(`^([ \t]*)(async\s+def|def|class)\s+([A-Za-z_][A-Za-z0-9_]*)\s*(\([^)]*\))?`)

func outlinePython(lines []string) []outlineSymbol {
	type pending struct {
		idx    int
		indent int
	}
	var out []outlineSymbol
	var stack []pending

	for i, raw := range lines {
		lineNum := i + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " \t"))
		for len(stack) > 0 && indent <= stack[len(stack)-1].indent {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			out[top.idx].EndLine = findPrevNonBlankLine(lines, i-1) + 1
		}
		if m := pyDeclRe.FindStringSubmatch(raw); m != nil {
			kind := m[2]
			name := m[3]
			sig := name
			if m[4] != "" {
				sig += m[4]
			} else if kind != "class" {
				sig += "()"
			}
			prefix := ""
			if indent > 0 {
				prefix = "  "
			}
			out = append(out, outlineSymbol{
				StartLine: lineNum,
				EndLine:   lineNum,
				Kind:      kind,
				Signature: prefix + sig,
			})
			stack = append(stack, pending{idx: len(out) - 1, indent: indent})
		}
	}
	lastLine := findPrevNonBlankLine(lines, len(lines)-1) + 1
	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if lastLine >= out[top.idx].StartLine {
			out[top.idx].EndLine = lastLine
		}
	}
	return out
}

func findPrevNonBlankLine(lines []string, idx int) int {
	for idx > 0 && strings.TrimSpace(lines[idx]) == "" {
		idx--
	}
	if idx < 0 {
		return 0
	}
	return idx
}

type declPattern struct {
	re   *regexp.Regexp
	kind string
}

var jsTsPatterns = []declPattern{
	{re: regexp.MustCompile(`^\s*(?:export\s+(?:default\s+)?)?(?:abstract\s+)?class\s+([A-Za-z_$][A-Za-z0-9_$]*)`), kind: "class"},
	{re: regexp.MustCompile(`^\s*(?:export\s+)?interface\s+([A-Za-z_$][A-Za-z0-9_$]*)`), kind: "interface"},
	{re: regexp.MustCompile(`^\s*(?:export\s+)?type\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*=`), kind: "type"},
	{re: regexp.MustCompile(`^\s*(?:export\s+)?enum\s+([A-Za-z_$][A-Za-z0-9_$]*)`), kind: "enum"},
	{re: regexp.MustCompile(`^\s*(?:export\s+(?:default\s+)?)?(?:async\s+)?function\*?\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*\(`), kind: "function"},
	{re: regexp.MustCompile(`^\s*(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*=\s*(?:async\s*)?(?:\([^)]*\)|[A-Za-z_$][A-Za-z0-9_$]*)\s*=>`), kind: "function"},
	{re: regexp.MustCompile(`^\s*(?:public\s+|private\s+|protected\s+|static\s+|async\s+|get\s+|set\s+)*([A-Za-z_$][A-Za-z0-9_$]*)\s*\([^;]*\)\s*(?::\s*[^\{]+)?\{`), kind: "method"},
}

var cFamilyPatterns = []declPattern{
	{re: regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?fn\s+([A-Za-z_][A-Za-z0-9_]*)`), kind: "fn"},
	{re: regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?struct\s+([A-Za-z_][A-Za-z0-9_]*)`), kind: "struct"},
	{re: regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?enum\s+([A-Za-z_][A-Za-z0-9_]*)`), kind: "enum"},
	{re: regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?trait\s+([A-Za-z_][A-Za-z0-9_]*)`), kind: "trait"},
	{re: regexp.MustCompile(`^\s*impl(?:<[^>]*>)?\s+([A-Za-z0-9_:<> ]+?)\s*\{`), kind: "impl"},
	{re: regexp.MustCompile(`^\s*(?:public\s+|private\s+|protected\s+|abstract\s+|final\s+|static\s+)*(?:class|interface)\s+([A-Za-z_][A-Za-z0-9_]*)`), kind: "class"},
}

var genericPatterns = []declPattern{
	{re: regexp.MustCompile(`^\s*(?:export\s+)?(?:class|struct|interface|enum|trait)\s+([A-Za-z_][A-Za-z0-9_]*)`), kind: "type"},
	{re: regexp.MustCompile(`^\s*(?:export\s+)?(?:async\s+)?(?:function|func|fn|def|sub|proc)\s+([A-Za-z_][A-Za-z0-9_]*)`), kind: "func"},
}

var skipMethodNames = map[string]bool{
	"if": true, "for": true, "while": true, "switch": true, "catch": true, "else": true, "return": true,
}

func outlineBraceLang(lines []string, patterns []declPattern) []outlineSymbol {
	type pending struct {
		idx        int
		closeDepth int
	}
	var out []outlineSymbol
	var stack []pending
	depth := 0

	for i, raw := range lines {
		lineNum := i + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/*") || strings.HasPrefix(trimmed, "*") {
			continue
		}

		openBraces := strings.Count(raw, "{")
		closeBraces := strings.Count(raw, "}")

		for _, pat := range patterns {
			if m := pat.re.FindStringSubmatch(raw); m != nil {
				name := strings.TrimSpace(m[1])
				if pat.kind == "method" && skipMethodNames[name] {
					break
				}
				sig := name
				if pat.kind == "function" || pat.kind == "method" || pat.kind == "fn" || pat.kind == "func" {
					sig += "()"
				}
				out = append(out, outlineSymbol{
					StartLine: lineNum,
					EndLine:   lineNum,
					Kind:      pat.kind,
					Signature: sig,
				})
				if openBraces > closeBraces {
					stack = append(stack, pending{idx: len(out) - 1, closeDepth: depth})
				}
				break
			}
		}

		depth += openBraces - closeBraces
		if depth < 0 {
			depth = 0
		}
		for len(stack) > 0 && depth <= stack[len(stack)-1].closeDepth {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			out[top.idx].EndLine = lineNum
		}
	}
	return out
}

var mdHeadingRe = regexp.MustCompile(`^(#{1,4})\s+(.+)$`)

func outlineMarkdown(lines []string) []outlineSymbol {
	var out []outlineSymbol
	inCode := false
	for i, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "```") {
			inCode = !inCode
			continue
		}
		if inCode {
			continue
		}
		if m := mdHeadingRe.FindStringSubmatch(trimmed); m != nil {
			out = append(out, outlineSymbol{
				StartLine: i + 1,
				Kind:      m[1],
				Signature: strings.TrimSpace(m[2]),
			})
		}
	}
	return out
}

func outlineJSON(content string, lines []string) []outlineSymbol {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(content), &parsed); err != nil {
		return nil
	}
	var out []outlineSymbol
	keyRe := regexp.MustCompile(`^\s*"([^"]+)"\s*:`)
	depth := 0
	for i, raw := range lines {
		if depth == 1 {
			if m := keyRe.FindStringSubmatch(raw); m != nil {
				out = append(out, outlineSymbol{
					StartLine: i + 1,
					Kind:      "key",
					Signature: m[1],
				})
			}
		}
		depth += strings.Count(raw, "{") - strings.Count(raw, "}")
	}
	return out
}

var tomlSectionRe = regexp.MustCompile(`^\[([^\]]+)\]\s*$`)
var yamlTopKeyRe = regexp.MustCompile(`^([A-Za-z0-9_.-]+)\s*:`)

func outlineConfig(lines []string) []outlineSymbol {
	var out []outlineSymbol
	for i, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if m := tomlSectionRe.FindStringSubmatch(trimmed); m != nil {
			out = append(out, outlineSymbol{StartLine: i + 1, Kind: "section", Signature: m[1]})
		} else if m := yamlTopKeyRe.FindStringSubmatch(raw); m != nil {
			out = append(out, outlineSymbol{StartLine: i + 1, Kind: "key", Signature: m[1]})
		}
	}
	return out
}
