package main

import (
	"path/filepath"
	"strings"
	"unicode"
)

type commentSyntax int

const (
	syntaxNone commentSyntax = iota
	syntaxCStyle
	syntaxGo
	syntaxJSTS
	syntaxCSS
	syntaxSCSS
	syntaxPython
	syntaxShellHash
	syntaxHTML
	syntaxSQL
)

func detectCommentSyntax(filePath string) commentSyntax {
	base := strings.ToLower(filepath.Base(filePath))
	if base == "dockerfile" || base == "makefile" || strings.HasPrefix(base, "dockerfile.") {
		return syntaxShellHash
	}

	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".go":
		return syntaxGo
	case ".js", ".mjs", ".cjs", ".ts", ".mts", ".cts", ".jsx", ".tsx":
		return syntaxJSTS
	case ".c", ".h", ".cc", ".cpp", ".cxx", ".hpp", ".hh",
		".java", ".rs", ".cs", ".swift", ".kt", ".kts", ".dart", ".scala",
		".glsl", ".vert", ".frag", ".wgsl", ".hlsl", ".proto", ".jsonc":
		return syntaxCStyle
	case ".css":
		return syntaxCSS
	case ".scss", ".less":
		return syntaxSCSS
	case ".py", ".pyw", ".pyi":
		return syntaxPython
	case ".sh", ".bash", ".zsh", ".ksh", ".rb", ".pl", ".r",
		".yaml", ".yml", ".toml", ".ps1", ".psm1", ".tf", ".hcl":
		return syntaxShellHash
	case ".html", ".htm", ".svelte", ".vue", ".xml", ".svg", ".xhtml":
		return syntaxHTML
	case ".sql":
		return syntaxSQL
	default:
		return syntaxNone
	}
}

// stripCodeComments removes human-readable comments from source code according to
// the file extension while safely preserving strings, URLs, regex literals,
// shebangs, and compiler directives (e.g. //go:build, //go:embed, #cgo).
func stripCodeComments(filePath string, src string) string {
	syntax := detectCommentSyntax(filePath)
	if syntax == syntaxNone || src == "" {
		return src
	}

	switch syntax {
	case syntaxGo:
		return stripCStyleComments(src, cStyleOpts{allowBacktickRaw: true, preserveGoDirectives: true})
	case syntaxJSTS:
		return stripCStyleComments(src, cStyleOpts{allowBacktickTemplate: true, allowRegexLiteral: true, preserveTSDirectives: true})
	case syntaxCStyle:
		return stripCStyleComments(src, cStyleOpts{})
	case syntaxCSS:
		return stripCStyleComments(src, cStyleOpts{blockOnly: true, preserveCSSURL: true})
	case syntaxSCSS:
		return stripCStyleComments(src, cStyleOpts{preserveCSSURL: true})
	case syntaxPython:
		return stripPythonComments(src)
	case syntaxShellHash:
		return stripHashComments(src)
	case syntaxHTML:
		return stripHTMLComments(src)
	case syntaxSQL:
		return stripSQLComments(src)
	default:
		return src
	}
}

type cStyleOpts struct {
	blockOnly             bool
	allowBacktickRaw      bool
	allowBacktickTemplate bool
	allowRegexLiteral     bool
	preserveGoDirectives  bool
	preserveTSDirectives  bool
	preserveCSSURL        bool
}

func isPreservedLineDirective(comment string, opts cStyleOpts) bool {
	if opts.preserveGoDirectives {
		if strings.HasPrefix(comment, "//go:") || strings.HasPrefix(comment, "// +build") || strings.HasPrefix(comment, "//+build") {
			return true
		}
	}
	if opts.preserveTSDirectives {
		if strings.HasPrefix(comment, "/// <reference") || strings.HasPrefix(comment, "///<reference") {
			return true
		}
	}
	return false
}

func isPreservedBlockDirective(comment string, opts cStyleOpts) bool {
	if opts.preserveGoDirectives && strings.Contains(comment, "#cgo") {
		return true
	}
	return false
}

var regexPrecedingKeywords = map[string]bool{
	"return": true, "case": true, "throw": true, "in": true, "of": true,
	"typeof": true, "void": true, "delete": true, "new": true,
	"yield": true, "await": true, "else": true, "do": true,
}

func canPrecedeJSRegex(out string) bool {
	trimmed := strings.TrimRightFunc(out, unicode.IsSpace)
	if trimmed == "" {
		return true
	}
	last := trimmed[len(trimmed)-1]
	switch last {
	case '(', '[', '{', ',', ';', ':', '=', '!', '&', '|', '?', '+', '-', '*', '%', '^', '~', '<', '>':
		return true
	}
	// Check if previous token is a keyword like `return`, `case`, `typeof`, etc.
	if isIdentChar(last) {
		end := len(trimmed)
		start := end
		for start > 0 && isIdentChar(trimmed[start-1]) {
			start--
		}
		word := trimmed[start:end]
		return regexPrecedingKeywords[word]
	}
	return false
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
}

func stripCStyleComments(src string, opts cStyleOpts) string {
	var out strings.Builder
	out.Grow(len(src))

	n := len(src)
	i := 0
	lineStartOut := 0
	lineHadCode := false
	lineHadComment := false

	// Preserve shebang on line 1 (e.g. #!/usr/bin/env node)
	if strings.HasPrefix(src, "#!") {
		nl := strings.IndexByte(src, '\n')
		if nl < 0 {
			return src
		}
		out.WriteString(src[:nl+1])
		i = nl + 1
		lineStartOut = out.Len()
	}

	flushLineBreak := func(nl string) {
		if lineHadComment && !lineHadCode {
			// Comment-only line: drop indentation and newline so we don't leave blank lines
			cur := out.String()
			out.Reset()
			out.WriteString(cur[:lineStartOut])
		} else {
			if lineHadComment {
				cur := out.String()
				trimmed := strings.TrimRight(cur[lineStartOut:], " \t")
				out.Reset()
				out.WriteString(cur[:lineStartOut])
				out.WriteString(trimmed)
			}
			out.WriteString(nl)
		}
		lineStartOut = out.Len()
		lineHadCode = false
		lineHadComment = false
	}

	for i < n {
		ch := src[i]

		// Handle newlines
		if ch == '\r' && i+1 < n && src[i+1] == '\n' {
			flushLineBreak("\r\n")
			i += 2
			continue
		}
		if ch == '\n' {
			flushLineBreak("\n")
			i++
			continue
		}

		// Preserve unquoted CSS url(...) tokens (e.g. url(https://example.com/a.png))
		if opts.preserveCSSURL && (ch == 'u' || ch == 'U') && i+4 <= n && strings.EqualFold(src[i:i+4], "url(") {
			if i == 0 || !isIdentChar(src[i-1]) {
				lineHadCode = true
				out.WriteString(src[i : i+4])
				i += 4
				for i < n && src[i] != ')' {
					c := src[i]
					if c == '"' || c == '\'' {
						quote := c
						out.WriteByte(c)
						i++
						for i < n {
							out.WriteByte(src[i])
							if src[i] == '\\' && i+1 < n {
								i++
								out.WriteByte(src[i])
							} else if src[i] == quote {
								i++
								break
							}
							i++
						}
						continue
					}
					out.WriteByte(c)
					i++
				}
				if i < n && src[i] == ')' {
					out.WriteByte(')')
					i++
				}
				continue
			}
		}

		// Double-quoted or single-quoted strings
		if ch == '"' || ch == '\'' {
			lineHadCode = true
			quote := ch
			out.WriteByte(ch)
			i++
			for i < n {
				c := src[i]
				out.WriteByte(c)
				if c == '\\' && i+1 < n {
					i++
					out.WriteByte(src[i])
				} else if c == quote {
					i++
					break
				} else if c == '\n' {
					lineStartOut = out.Len()
					lineHadCode = true
					lineHadComment = false
				}
				i++
			}
			continue
		}

		// Go raw strings or JS/TS template literals
		if ch == '`' && (opts.allowBacktickRaw || opts.allowBacktickTemplate) {
			lineHadCode = true
			out.WriteByte(ch)
			i++
			for i < n {
				c := src[i]
				out.WriteByte(c)
				if opts.allowBacktickTemplate && c == '\\' && i+1 < n {
					i++
					out.WriteByte(src[i])
				} else if c == '`' {
					i++
					break
				} else if c == '\n' {
					lineStartOut = out.Len()
					lineHadCode = true
					lineHadComment = false
				}
				i++
			}
			continue
		}

		// Line comment: // ...
		if !opts.blockOnly && ch == '/' && i+1 < n && src[i+1] == '/' {
			end := i + 2
			for end < n && src[end] != '\n' && src[end] != '\r' {
				end++
			}
			commentText := src[i:end]
			if isPreservedLineDirective(commentText, opts) {
				lineHadCode = true
				out.WriteString(commentText)
			} else {
				lineHadComment = true
			}
			i = end
			continue
		}

		// Block comment: /* ... */
		if ch == '/' && i+1 < n && src[i+1] == '*' {
			end := strings.Index(src[i+2:], "*/")
			if end < 0 {
				end = n
			} else {
				end = i + 2 + end + 2
			}
			commentText := src[i:end]
			if isPreservedBlockDirective(commentText, opts) {
				lineHadCode = true
				out.WriteString(commentText)
			} else {
				lineHadComment = true
				// If a single-line block comment sits between two tokens (e.g. int/*x*/y), insert a space
				if !strings.Contains(commentText, "\n") && lineHadCode && end < n && isIdentChar(src[end]) {
					cur := out.String()
					if len(cur) > 0 && isIdentChar(cur[len(cur)-1]) {
						out.WriteByte(' ')
					}
				}
			}
			i = end
			continue
		}

		// JS/TS regex literal: /pattern/flags
		if opts.allowRegexLiteral && ch == '/' && canPrecedeJSRegex(out.String()) {
			lineHadCode = true
			out.WriteByte(ch)
			i++
			inClass := false
			for i < n {
				c := src[i]
				if c == '\n' || c == '\r' {
					break
				}
				out.WriteByte(c)
				if c == '\\' && i+1 < n && src[i+1] != '\n' && src[i+1] != '\r' {
					i++
					out.WriteByte(src[i])
				} else if c == '[' {
					inClass = true
				} else if c == ']' {
					inClass = false
				} else if c == '/' && !inClass {
					i++
					for i < n && ((src[i] >= 'a' && src[i] <= 'z') || (src[i] >= 'A' && src[i] <= 'Z')) {
						out.WriteByte(src[i])
						i++
					}
					break
				}
				i++
			}
			continue
		}

		if ch != ' ' && ch != '\t' {
			lineHadCode = true
		}
		out.WriteByte(ch)
		i++
	}

	// Final line cleanup (no trailing newline)
	if lineHadComment && !lineHadCode {
		cur := out.String()
		out.Reset()
		out.WriteString(cur[:lineStartOut])
	} else if lineHadComment {
		cur := out.String()
		trimmed := strings.TrimRight(cur[lineStartOut:], " \t")
		out.Reset()
		out.WriteString(cur[:lineStartOut])
		out.WriteString(trimmed)
	}

	return out.String()
}

func stripPythonComments(src string) string {
	var out strings.Builder
	out.Grow(len(src))

	n := len(src)
	i := 0
	lineNum := 1
	lineStartOut := 0
	lineHadCode := false
	lineHadComment := false

	flushLineBreak := func(nl string) {
		if lineHadComment && !lineHadCode {
			cur := out.String()
			out.Reset()
			out.WriteString(cur[:lineStartOut])
		} else {
			if lineHadComment {
				cur := out.String()
				trimmed := strings.TrimRight(cur[lineStartOut:], " \t")
				out.Reset()
				out.WriteString(cur[:lineStartOut])
				out.WriteString(trimmed)
			}
			out.WriteString(nl)
		}
		lineStartOut = out.Len()
		lineHadCode = false
		lineHadComment = false
		lineNum++
	}

	for i < n {
		ch := src[i]

		if ch == '\r' && i+1 < n && src[i+1] == '\n' {
			flushLineBreak("\r\n")
			i += 2
			continue
		}
		if ch == '\n' {
			flushLineBreak("\n")
			i++
			continue
		}

		// Triple-quoted strings ("""...""" or '''...''')
		if (ch == '"' || ch == '\'') && i+2 < n && src[i+1] == ch && src[i+2] == ch {
			delim := src[i : i+3]
			end := i + 3
			for end < n {
				if src[end] == '\\' && end+1 < n {
					end += 2
					continue
				}
				if end+2 < n && src[end:end+3] == delim {
					end += 3
					break
				}
				end++
			}
			// Check if this is a standalone docstring (nothing before it on this line, and only whitespace/comment/newline after)
			isStandaloneDocstring := !lineHadCode
			if isStandaloneDocstring {
				j := end
				for j < n && (src[j] == ' ' || src[j] == '\t') {
					j++
				}
				if j < n && src[j] != '\n' && src[j] != '\r' && src[j] != '#' {
					isStandaloneDocstring = false
				}
			}

			if isStandaloneDocstring {
				// Count lines skipped and mark lineHadComment so the whole docstring line(s) disappear cleanly
				lineNum += strings.Count(src[i:end], "\n")
				lineHadComment = true
				i = end
				continue
			}

			lineHadCode = true
			segment := src[i:end]
			out.WriteString(segment)
			if strings.Contains(segment, "\n") {
				lineNum += strings.Count(segment, "\n")
				lineStartOut = out.Len()
				lineHadCode = true
				lineHadComment = false
			}
			i = end
			continue
		}

		// Single or double quoted string
		if ch == '"' || ch == '\'' {
			lineHadCode = true
			quote := ch
			out.WriteByte(ch)
			i++
			for i < n {
				c := src[i]
				out.WriteByte(c)
				if c == '\\' && i+1 < n {
					i++
					out.WriteByte(src[i])
				} else if c == quote || c == '\n' {
					if c == quote {
						i++
					}
					break
				}
				i++
			}
			continue
		}

		// Hash comment
		if ch == '#' {
			end := i + 1
			for end < n && src[end] != '\n' && src[end] != '\r' {
				end++
			}
			commentText := src[i:end]
			// Preserve shebang on line 1 and encoding cookie on lines 1-2
			if (lineNum == 1 && strings.HasPrefix(commentText, "#!")) ||
				(lineNum <= 2 && strings.Contains(commentText, "coding")) {
				lineHadCode = true
				out.WriteString(commentText)
			} else {
				lineHadComment = true
			}
			i = end
			continue
		}

		if ch != ' ' && ch != '\t' {
			lineHadCode = true
		}
		out.WriteByte(ch)
		i++
	}

	if lineHadComment && !lineHadCode {
		cur := out.String()
		out.Reset()
		out.WriteString(cur[:lineStartOut])
	} else if lineHadComment {
		cur := out.String()
		trimmed := strings.TrimRight(cur[lineStartOut:], " \t")
		out.Reset()
		out.WriteString(cur[:lineStartOut])
		out.WriteString(trimmed)
	}

	return out.String()
}

func stripHashComments(src string) string {
	var out strings.Builder
	out.Grow(len(src))

	n := len(src)
	i := 0
	lineNum := 1
	lineStartOut := 0
	lineHadCode := false
	lineHadComment := false

	flushLineBreak := func(nl string) {
		if lineHadComment && !lineHadCode {
			cur := out.String()
			out.Reset()
			out.WriteString(cur[:lineStartOut])
		} else {
			if lineHadComment {
				cur := out.String()
				trimmed := strings.TrimRight(cur[lineStartOut:], " \t")
				out.Reset()
				out.WriteString(cur[:lineStartOut])
				out.WriteString(trimmed)
			}
			out.WriteString(nl)
		}
		lineStartOut = out.Len()
		lineHadCode = false
		lineHadComment = false
		lineNum++
	}

	for i < n {
		ch := src[i]

		if ch == '\r' && i+1 < n && src[i+1] == '\n' {
			flushLineBreak("\r\n")
			i += 2
			continue
		}
		if ch == '\n' {
			flushLineBreak("\n")
			i++
			continue
		}

		if ch == '"' || ch == '\'' {
			lineHadCode = true
			quote := ch
			out.WriteByte(ch)
			i++
			for i < n {
				c := src[i]
				out.WriteByte(c)
				if quote == '"' && c == '\\' && i+1 < n {
					i++
					out.WriteByte(src[i])
				} else if c == quote {
					i++
					break
				} else if c == '\n' {
					lineNum++
					lineStartOut = out.Len()
					lineHadCode = true
					lineHadComment = false
				}
				i++
			}
			continue
		}

		if ch == '#' {
			// In shell/YAML/TOML, '#' only starts a comment at line start or after whitespace/separator
			// (not inside $#, ${#var}, http://host#anchor, color#123, etc.)
			canStartComment := !lineHadCode
			if !canStartComment && i > 0 {
				prev := src[i-1]
				if prev == ' ' || prev == '\t' || prev == ';' {
					canStartComment = true
				}
			}
			if canStartComment {
				end := i + 1
				for end < n && src[end] != '\n' && src[end] != '\r' {
					end++
				}
				commentText := src[i:end]
				if lineNum == 1 && strings.HasPrefix(commentText, "#!") {
					lineHadCode = true
					out.WriteString(commentText)
				} else {
					lineHadComment = true
				}
				i = end
				continue
			}
		}

		if ch != ' ' && ch != '\t' {
			lineHadCode = true
		}
		out.WriteByte(ch)
		i++
	}

	if lineHadComment && !lineHadCode {
		cur := out.String()
		out.Reset()
		out.WriteString(cur[:lineStartOut])
	} else if lineHadComment {
		cur := out.String()
		trimmed := strings.TrimRight(cur[lineStartOut:], " \t")
		out.Reset()
		out.WriteString(cur[:lineStartOut])
		out.WriteString(trimmed)
	}

	return out.String()
}

func stripSQLComments(src string) string {
	var out strings.Builder
	out.Grow(len(src))

	n := len(src)
	i := 0
	lineStartOut := 0
	lineHadCode := false
	lineHadComment := false

	flushLineBreak := func(nl string) {
		if lineHadComment && !lineHadCode {
			cur := out.String()
			out.Reset()
			out.WriteString(cur[:lineStartOut])
		} else {
			if lineHadComment {
				cur := out.String()
				trimmed := strings.TrimRight(cur[lineStartOut:], " \t")
				out.Reset()
				out.WriteString(cur[:lineStartOut])
				out.WriteString(trimmed)
			}
			out.WriteString(nl)
		}
		lineStartOut = out.Len()
		lineHadCode = false
		lineHadComment = false
	}

	for i < n {
		ch := src[i]
		if ch == '\r' && i+1 < n && src[i+1] == '\n' {
			flushLineBreak("\r\n")
			i += 2
			continue
		}
		if ch == '\n' {
			flushLineBreak("\n")
			i++
			continue
		}
		if ch == '\'' || ch == '"' {
			lineHadCode = true
			quote := ch
			out.WriteByte(ch)
			i++
			for i < n {
				c := src[i]
				out.WriteByte(c)
				if c == quote {
					if i+1 < n && src[i+1] == quote {
						i++
						out.WriteByte(src[i])
					} else {
						i++
						break
					}
				}
				i++
			}
			continue
		}
		if ch == '-' && i+1 < n && src[i+1] == '-' {
			end := i + 2
			for end < n && src[end] != '\n' && src[end] != '\r' {
				end++
			}
			lineHadComment = true
			i = end
			continue
		}
		if ch == '/' && i+1 < n && src[i+1] == '*' {
			end := strings.Index(src[i+2:], "*/")
			if end < 0 {
				end = n
			} else {
				end = i + 2 + end + 2
			}
			lineHadComment = true
			i = end
			continue
		}
		if ch != ' ' && ch != '\t' {
			lineHadCode = true
		}
		out.WriteByte(ch)
		i++
	}

	if lineHadComment && !lineHadCode {
		cur := out.String()
		out.Reset()
		out.WriteString(cur[:lineStartOut])
	} else if lineHadComment {
		cur := out.String()
		trimmed := strings.TrimRight(cur[lineStartOut:], " \t")
		out.Reset()
		out.WriteString(cur[:lineStartOut])
		out.WriteString(trimmed)
	}

	return out.String()
}

func toLowerASCII(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

func stripHTMLComments(src string) string {
	var out strings.Builder
	out.Grow(len(src))

	n := len(src)
	i := 0
	lineStartOut := 0
	lineHadCode := false
	lineHadComment := false

	flushLineBreak := func(nl string) {
		if lineHadComment && !lineHadCode {
			cur := out.String()
			out.Reset()
			out.WriteString(cur[:lineStartOut])
		} else {
			if lineHadComment {
				cur := out.String()
				trimmed := strings.TrimRight(cur[lineStartOut:], " \t")
				out.Reset()
				out.WriteString(cur[:lineStartOut])
				out.WriteString(trimmed)
			}
			out.WriteString(nl)
		}
		lineStartOut = out.Len()
		lineHadCode = false
		lineHadComment = false
	}

	lower := toLowerASCII(src)

	for i < n {
		ch := src[i]

		if ch == '\r' && i+1 < n && src[i+1] == '\n' {
			flushLineBreak("\r\n")
			i += 2
			continue
		}
		if ch == '\n' {
			flushLineBreak("\n")
			i++
			continue
		}

		// HTML comment: <!-- ... -->
		if strings.HasPrefix(src[i:], "<!--") {
			end := strings.Index(src[i+4:], "-->")
			if end < 0 {
				end = n
			} else {
				end = i + 4 + end + 3
			}
			lineHadComment = true
			i = end
			continue
		}

		// Embedded <script ...>...</script>
		if strings.HasPrefix(lower[i:], "<script") && (i+7 == n || lower[i+7] == '>' || lower[i+7] == ' ' || lower[i+7] == '\t' || lower[i+7] == '\n' || lower[i+7] == '\r') {
			tagEnd := strings.IndexByte(src[i:], '>')
			if tagEnd >= 0 {
				lineHadCode = true
				openTag := src[i : i+tagEnd+1]
				out.WriteString(openTag)
				bodyStart := i + tagEnd + 1
				closeIdx := strings.Index(lower[bodyStart:], "</script>")
				if closeIdx >= 0 {
					body := src[bodyStart : bodyStart+closeIdx]
					// Only strip JS comments inside non-JSON/importmap script blocks
					openLower := strings.ToLower(openTag)
					if strings.Contains(openLower, "importmap") || strings.Contains(openLower, "application/json") || strings.Contains(openLower, "application/ld+json") {
						out.WriteString(body)
					} else {
						out.WriteString(stripCStyleComments(body, cStyleOpts{allowBacktickTemplate: true, allowRegexLiteral: true, preserveTSDirectives: true}))
					}
					out.WriteString(src[bodyStart+closeIdx : bodyStart+closeIdx+9])
					i = bodyStart + closeIdx + 9
					lineStartOut = out.Len()
					lineHadCode = true
					lineHadComment = false
					continue
				}
			}
		}

		// Embedded <style ...>...</style>
		if strings.HasPrefix(lower[i:], "<style") && (i+6 == n || lower[i+6] == '>' || lower[i+6] == ' ' || lower[i+6] == '\t' || lower[i+6] == '\n' || lower[i+6] == '\r') {
			tagEnd := strings.IndexByte(src[i:], '>')
			if tagEnd >= 0 {
				lineHadCode = true
				out.WriteString(src[i : i+tagEnd+1])
				bodyStart := i + tagEnd + 1
				closeIdx := strings.Index(lower[bodyStart:], "</style>")
				if closeIdx >= 0 {
					body := src[bodyStart : bodyStart+closeIdx]
					out.WriteString(stripCStyleComments(body, cStyleOpts{blockOnly: true, preserveCSSURL: true}))
					out.WriteString(src[bodyStart+closeIdx : bodyStart+closeIdx+8])
					i = bodyStart + closeIdx + 8
					lineStartOut = out.Len()
					lineHadCode = true
					lineHadComment = false
					continue
				}
			}
		}

		if ch != ' ' && ch != '\t' {
			lineHadCode = true
		}
		out.WriteByte(ch)
		i++
	}

	if lineHadComment && !lineHadCode {
		cur := out.String()
		out.Reset()
		out.WriteString(cur[:lineStartOut])
	} else if lineHadComment {
		cur := out.String()
		trimmed := strings.TrimRight(cur[lineStartOut:], " \t")
		out.Reset()
		out.WriteString(cur[:lineStartOut])
		out.WriteString(trimmed)
	}

	return out.String()
}
