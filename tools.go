package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	observedFilesMu sync.RWMutex
	observedFiles   = map[string][32]byte{}
)

func normalizeObservedPath(p string) string {
	clean := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		clean = strings.ToLower(clean)
	}
	return clean
}

func observeFile(targetPath string, data []byte) {
	sum := sha256.Sum256(data)
	observedFilesMu.Lock()
	observedFiles[normalizeObservedPath(targetPath)] = sum
	observedFilesMu.Unlock()
}

func checkFileObserved(targetPath string, data []byte) (observed bool, stale bool) {
	key := normalizeObservedPath(targetPath)
	observedFilesMu.RLock()
	prev, ok := observedFiles[key]
	observedFilesMu.RUnlock()
	if !ok {
		return false, false
	}
	if sha256.Sum256(data) != prev {
		return true, true
	}
	return true, false
}

var binaryExtensions = map[string]bool{
	".exe": true, ".dll": true, ".so": true, ".dylib": true, ".bin": true,
	".wasm": true, ".zip": true, ".tar": true, ".gz": true, ".7z": true,
	".rar": true, ".png": true, ".jpg": true, ".jpeg": true, ".gif": true,
	".ico": true, ".webp": true, ".pdf": true, ".mp3": true, ".mp4": true,
	".wav": true, ".ogg": true, ".db": true, ".sqlite": true, ".sqlite3": true,
	".obj": true, ".o": true, ".a": true, ".lib": true, ".pyc": true,
	".class": true, ".iso": true, ".ttf": true, ".woff": true, ".woff2": true,
}

var commonSkipDirs = map[string]bool{
	".git": true, "node_modules": true, "dist": true, "build": true,
	".agent": true, ".venv": true, "venv": true, "__pycache__": true,
}

func isBinary(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	if binaryExtensions[ext] {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	var buf [512]byte
	n, err := f.Read(buf[:])
	if err != nil && err != io.EOF {
		return false
	}
	return bytes.IndexByte(buf[:n], 0) != -1
}

func resolvePath(pathParam string, cwd string) string {
	cleanPath := strings.TrimSpace(pathParam)
	if cleanPath == "" || cleanPath == "." {
		if cwd != "" {
			return cwd
		}
		return "."
	}
	if !filepath.IsAbs(cleanPath) && cwd != "" {
		cleanPath = filepath.Join(cwd, cleanPath)
	}
	return filepath.Clean(cleanPath)
}

func isInsideDir(child string, parent string) bool {
	c := filepath.Clean(child)
	p := filepath.Clean(parent)

	if runtime.GOOS == "windows" {
		c = strings.ToLower(c)
		p = strings.ToLower(p)
	}

	rel, err := filepath.Rel(p, c)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

var dangerousSystemPatterns = []*regexp.Regexp{
	// Destructive file/dir commands targeting root, home, parent, or drive roots
	regexp.MustCompile(`(?i)\b(rm|rmdir|del|erase|rd)\s+.*?\s+(/|/\*|~|~/\*|\.\.|\.\./\*)([\s;&|]|$)`),
	regexp.MustCompile(`(?i)\b(rm|rmdir|del|erase|rd)\s+.*?\s+([a-zA-Z]:[\\/]\*?)([\s;&|]|$)`),
	// Output redirection to OS system dirs
	regexp.MustCompile(`(?i)(?:>>?)\s*(?:/etc/|[a-zA-Z]:\\Windows|/c/Windows|[a-zA-Z]:\\Program\s+Files|/c/Program\s+Files)`),
	// Direct cd or pushd to system root, drive root, home, or Windows root
	regexp.MustCompile(`(?i)\b(cd|pushd)\s+["']?(/|~|\\|[a-zA-Z]:[\\/]?)["']?([\s;&|]|$)`),
}

func validateShellSafety(cmdStr string) error {
	trimmed := strings.TrimSpace(cmdStr)
	if trimmed == "" {
		return fmt.Errorf("command parameter cannot be empty")
	}

	for _, re := range dangerousSystemPatterns {
		if re.MatchString(trimmed) {
			return fmt.Errorf("dangerous host command blocked: destructive or system-level path detected")
		}
	}

	return nil
}

const bashSandboxPrelude = `__WORKSPACE_ROOT="$(pwd -P)"
export __WORKSPACE_ROOT
if [ -d "${__WORKSPACE_ROOT}/lib" ]; then
    export PYTHONPATH="${__WORKSPACE_ROOT}/lib:${__WORKSPACE_ROOT}:${PYTHONPATH:-}"
else
    export PYTHONPATH="${__WORKSPACE_ROOT}:${PYTHONPATH:-}"
fi

cd() {
    builtin cd "$@" || return $?
    local target_dir
    target_dir="$(pwd -P)"
    case "${target_dir}" in
        "${__WORKSPACE_ROOT}"|"${__WORKSPACE_ROOT}"/*) ;;
        *)
            echo "Sandbox violation: Cannot navigate outside working directory (${__WORKSPACE_ROOT})" >&2
            builtin cd "${__WORKSPACE_ROOT}"
            return 1
            ;;
    esac
}
export -f cd

pushd() {
    builtin pushd "$@" || return $?
    local target_dir
    target_dir="$(pwd -P)"
    case "${target_dir}" in
        "${__WORKSPACE_ROOT}"|"${__WORKSPACE_ROOT}"/*) ;;
        *)
            echo "Sandbox violation: Cannot navigate outside working directory (${__WORKSPACE_ROOT})" >&2
            builtin cd "${__WORKSPACE_ROOT}"
            return 1
            ;;
    esac
}
export -f pushd

popd() {
    builtin popd "$@" || return $?
    local target_dir
    target_dir="$(pwd -P)"
    case "${target_dir}" in
        "${__WORKSPACE_ROOT}"|"${__WORKSPACE_ROOT}"/*) ;;
        *)
            echo "Sandbox violation: Cannot navigate outside working directory (${__WORKSPACE_ROOT})" >&2
            builtin cd "${__WORKSPACE_ROOT}"
            return 1
            ;;
    esac
}
export -f popd
`

const shellWindowsBashErrorTip = "[Shell Tip: Use Git Bash syntax with forward slashes (/) for paths. Use read_file, grep_search, and file_glob_search instead of cat/grep/find.]"

func shouldShowShellEnvTip(output string) bool {
	low := strings.ToLower(output)
	return strings.Contains(low, "command not found") ||
		strings.Contains(low, "is not recognized as an internal or external command") ||
		(strings.Contains(low, "no such file or directory") && !strings.Contains(low, "traceback"))
}

func pruneHeadTail(text string, maxChars, headChars, tailChars int) string {
	if len(text) <= maxChars || headChars+tailChars >= len(text) {
		return text
	}
	omitted := len(text) - headChars - tailChars
	return text[:headChars] + fmt.Sprintf("\n\n... [%d chars omitted from middle] ...\n\n", omitted) + text[len(text)-tailChars:]
}

func formatNumberedWindow(content string, startLine, endLine int) string {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) == 0 {
		return ""
	}
	if startLine < 1 {
		startLine = 1
	}
	if endLine > len(lines) {
		endLine = len(lines)
	}
	if endLine < startLine {
		return ""
	}
	var sb strings.Builder
	for i := startLine; i <= endLine; i++ {
		sb.WriteString(fmt.Sprintf("%d→%s\n", i, lines[i-1]))
	}
	return strings.TrimRight(sb.String(), "\n")
}

func wrapBashWithSandbox(cmdStr string) string {
	return bashSandboxPrelude + "\n" + cmdStr
}

func globToRegexp(pat string) *regexp.Regexp {
	pat = filepath.ToSlash(strings.TrimSpace(pat))
	if pat == "" || pat == "**" || pat == "*" {
		return nil
	}
	var sb strings.Builder
	sb.WriteString("(?i)^")
	i := 0
	n := len(pat)
	for i < n {
		if strings.HasPrefix(pat[i:], "/**/") {
			sb.WriteString("(?:/.+/|/)")
			i += 4
		} else if strings.HasPrefix(pat[i:], "/**") {
			sb.WriteString("(?:/.*)?")
			i += 3
		} else if strings.HasPrefix(pat[i:], "**/") {
			sb.WriteString("(?:^|.*/)")
			i += 3
		} else if strings.HasPrefix(pat[i:], "**") {
			sb.WriteString(".*")
			i += 2
		} else if pat[i] == '*' {
			sb.WriteString("[^/]*")
			i++
		} else if pat[i] == '?' {
			sb.WriteString("[^/]")
			i++
		} else {
			ch := pat[i]
			if strings.IndexByte(".+^$()[]{}|\\", ch) != -1 {
				sb.WriteByte('\\')
			}
			sb.WriteByte(ch)
			i++
		}
	}
	sb.WriteString("$")
	re, err := regexp.Compile(sb.String())
	if err != nil {
		return nil
	}
	return re
}

func matchGlob(name string, globPattern string) bool {
	if globPattern == "" || globPattern == "**" || globPattern == "*" {
		return true
	}
	normName := filepath.ToSlash(name)
	baseName := filepath.Base(normName)

	pats := strings.Split(globPattern, ",")
	for _, p := range pats {
		p = strings.TrimSpace(p)
		if p == "" || p == "**" || p == "*" {
			return true
		}
		if matched, err := filepath.Match(p, normName); err == nil && matched {
			return true
		}
		if matched, err := filepath.Match(p, baseName); err == nil && matched {
			return true
		}
		if re := globToRegexp(p); re != nil {
			if re.MatchString(normName) || re.MatchString(baseName) {
				return true
			}
		}
	}
	return false
}

const (
	// MaxEditChunkLines defines the maximum lines allowed in a single edit_file chunk
	MaxEditChunkLines = 200
	// MaxEditChunkBytes defines the maximum bytes allowed in a single edit_file chunk (16KB)
	MaxEditChunkBytes = 16384
)

func countEditLines(s string) int {
	if len(s) == 0 {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	if n == 0 {
		n = 1
	}
	return n
}

func normalizeToLF(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

func normalizeToCRLF(s string) string {
	return strings.ReplaceAll(normalizeToLF(s), "\n", "\r\n")
}

func findOccurrenceLines(content string, target string) []int {
	var lines []int
	idx := 0
	for {
		pos := strings.Index(content[idx:], target)
		if pos == -1 {
			break
		}
		matchPos := idx + pos
		lineNum := strings.Count(content[:matchPos], "\n") + 1
		lines = append(lines, lineNum)
		idx = matchPos + len(target)
		if len(lines) >= 8 {
			break
		}
	}
	return lines
}

func mapLinesToByteSpan(content string, cStartLine, cEndLine int) (int, int, bool) {
	curLine := 0
	startByte := -1
	endByte := len(content)

	for i := 0; i < len(content); i++ {
		if curLine == cStartLine && startByte == -1 {
			startByte = i
		}
		if curLine == cEndLine {
			endByte = i
			break
		}
		if content[i] == '\n' {
			curLine++
		}
	}
	if startByte != -1 {
		return startByte, endByte, true
	}
	return -1, -1, false
}

func mapInsertLineToOffset(content string, lineNum int) int {
	if lineNum <= 0 {
		return 0
	}
	curLine := 0
	for i := 0; i < len(content); i++ {
		if content[i] == '\n' {
			curLine++
			if curLine == lineNum {
				return i + 1
			}
		}
	}
	return len(content)
}

func alignIndentation(newText, fileContent string) string {
	if strings.Contains(fileContent, "\t") && !strings.Contains(newText, "\t") && strings.Contains(newText, "    ") {
		lines := strings.Split(newText, "\n")
		for i, line := range lines {
			indentLen := 0
			for indentLen < len(line) && line[indentLen] == ' ' {
				indentLen++
			}
			if indentLen >= 4 {
				tabs := strings.Repeat("\t", indentLen/4) + strings.Repeat(" ", indentLen%4)
				lines[i] = tabs + line[indentLen:]
			}
		}
		newText = strings.Join(lines, "\n")
	}
	return newText
}

func validateFileSyntax(path string, content string) error {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".go":
		fset := token.NewFileSet()
		_, err := parser.ParseFile(fset, filepath.Base(path), []byte(content), parser.AllErrors)
		if err != nil {
			return fmt.Errorf("Go parser syntax error: %v", err)
		}
	case ".json":
		var v interface{}
		if err := json.Unmarshal([]byte(content), &v); err != nil {
			return fmt.Errorf("JSON syntax error: %v", err)
		}
	case ".py":
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "python", "-c", "import ast, sys; ast.parse(sys.stdin.read())")
		hideConsoleWindow(cmd)
		cmd.Stdin = strings.NewReader(content)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			errStr := strings.TrimSpace(stderr.String())
			if errStr != "" {
				return fmt.Errorf("Python syntax error: %s", errStr)
			}
			return err
		}
	}
	return nil
}

type chunkMatch struct {
	start     int
	end       int
	matched   bool
	count     int
	startLine int
}

func locateEditChunk(content string, oldText string, filename string) (chunkMatch, string) {
	// 1. Direct exact match
	if strings.Count(content, oldText) == 1 {
		start := strings.Index(content, oldText)
		lineNum := strings.Count(content[:start], "\n") + 1
		return chunkMatch{start: start, end: start + len(oldText), matched: true, count: 1, startLine: lineNum}, ""
	}

	// 2. CRLF normalization
	crlfOld := normalizeToCRLF(oldText)
	if strings.Count(content, crlfOld) == 1 {
		start := strings.Index(content, crlfOld)
		lineNum := strings.Count(content[:start], "\n") + 1
		return chunkMatch{start: start, end: start + len(crlfOld), matched: true, count: 1, startLine: lineNum}, ""
	}

	// 3. LF normalization
	lfOld := normalizeToLF(oldText)
	if strings.Count(content, lfOld) == 1 {
		start := strings.Index(content, lfOld)
		lineNum := strings.Count(content[:start], "\n") + 1
		return chunkMatch{start: start, end: start + len(lfOld), matched: true, count: 1, startLine: lineNum}, ""
	}

	// If count was > 1 on exact matching:
	if cnt := strings.Count(content, oldText); cnt > 1 {
		lineList := findOccurrenceLines(content, oldText)
		return chunkMatch{count: cnt}, fmt.Sprintf("found %d occurrences of target text in %s at lines %v. Please provide start_line/end_line or more surrounding lines to make the chunk unique:\n%s", cnt, filename, lineList, oldText)
	}
	if cnt := strings.Count(content, crlfOld); cnt > 1 {
		lineList := findOccurrenceLines(content, crlfOld)
		return chunkMatch{count: cnt}, fmt.Sprintf("found %d occurrences of target text in %s at lines %v. Please provide start_line/end_line or more surrounding lines to make the chunk unique:\n%s", cnt, filename, lineList, oldText)
	}
	if cnt := strings.Count(content, lfOld); cnt > 1 {
		lineList := findOccurrenceLines(content, lfOld)
		return chunkMatch{count: cnt}, fmt.Sprintf("found %d occurrences of target text in %s at lines %v. Please provide start_line/end_line or more surrounding lines to make the chunk unique:\n%s", cnt, filename, lineList, oldText)
	}

	// 4. Line-trimmed / whitespace-tolerant matching (like git apply --ignore-whitespace)
	targetLines := strings.Split(lfOld, "\n")
	normContent := normalizeToLF(content)
	contentLines := strings.Split(normContent, "\n")

	// Helper to normalize lines by trimming whitespace, trailing comments, and trailing punctuation
	cleanLine := func(s string) string {
		s = strings.TrimSpace(s)
		if idx := strings.Index(s, "//"); idx != -1 {
			s = strings.TrimSpace(s[:idx])
		}
		s = strings.TrimRight(s, ",;")
		return s
	}

	// Helper to map line boundaries to byte offsets in original content
	mapLinesToChunk := func(cStartLine, cEndLine int) chunkMatch {
		curLine := 0
		startByte := -1
		endByte := len(content)

		for i := 0; i < len(content); i++ {
			if curLine == cStartLine && startByte == -1 {
				startByte = i
			}
			if curLine == cEndLine {
				endByte = i
				break
			}
			if content[i] == '\n' {
				curLine++
			}
		}
		if startByte != -1 {
			return chunkMatch{
				start:     startByte,
				end:       endByte,
				matched:   true,
				count:     1,
				startLine: cStartLine + 1,
			}
		}
		return chunkMatch{}
	}

	// Trim empty leading and trailing lines from target
	startT := 0
	for startT < len(targetLines) && strings.TrimSpace(targetLines[startT]) == "" {
		startT++
	}
	endT := len(targetLines)
	for endT > startT && strings.TrimSpace(targetLines[endT-1]) == "" {
		endT--
	}

	if startT < endT {
		trimmedTarget := targetLines[startT:endT]
		var matchLineStarts []int

		for cIdx := 0; cIdx <= len(contentLines)-len(trimmedTarget); cIdx++ {
			matches := true
			for tIdx := 0; tIdx < len(trimmedTarget); tIdx++ {
				if strings.TrimSpace(contentLines[cIdx+tIdx]) != strings.TrimSpace(trimmedTarget[tIdx]) {
					matches = false
					break
				}
			}
			if matches {
				matchLineStarts = append(matchLineStarts, cIdx)
			}
		}

		if len(matchLineStarts) == 1 {
			m := mapLinesToChunk(matchLineStarts[0], matchLineStarts[0]+len(trimmedTarget))
			if m.matched {
				return m, ""
			}
		} else if len(matchLineStarts) > 1 {
			var lineNums []int
			for _, s := range matchLineStarts {
				lineNums = append(lineNums, s+1)
			}
			return chunkMatch{count: len(matchLineStarts)}, fmt.Sprintf("found %d occurrences of target text with matching lines in %s at lines %v. Please provide start_line/end_line or more surrounding lines to make the chunk unique:\n%s", len(matchLineStarts), filename, lineNums, oldText)
		}

		// 4b. Comment & punctuation-tolerant matching (handles missing trailing commas, semicolons, inline comments)
		var cleanMatchStarts []int
		for cIdx := 0; cIdx <= len(contentLines)-len(trimmedTarget); cIdx++ {
			matches := true
			for tIdx := 0; tIdx < len(trimmedTarget); tIdx++ {
				if cleanLine(contentLines[cIdx+tIdx]) != cleanLine(trimmedTarget[tIdx]) {
					matches = false
					break
				}
			}
			if matches {
				cleanMatchStarts = append(cleanMatchStarts, cIdx)
			}
		}
		if len(cleanMatchStarts) == 1 {
			m := mapLinesToChunk(cleanMatchStarts[0], cleanMatchStarts[0]+len(trimmedTarget))
			if m.matched {
				return m, ""
			}
		} else if len(cleanMatchStarts) > 1 {
			var lineNums []int
			for _, s := range cleanMatchStarts {
				lineNums = append(lineNums, s+1)
			}
			return chunkMatch{count: len(cleanMatchStarts)}, fmt.Sprintf("found %d occurrences of target text with normalized lines in %s at lines %v. Please provide start_line/end_line or more surrounding lines to make the chunk unique:\n%s", len(cleanMatchStarts), filename, lineNums, oldText)
		}

		// 4c. Flexible Multi-line block matching (handles line-wrapping, extra/missing blank lines, split braces, and tab/space differences)
		var targetNonEmpty []string
		for _, tl := range trimmedTarget {
			cl := cleanLine(tl)
			if cl != "" {
				targetNonEmpty = append(targetNonEmpty, cl)
			}
		}

		if len(targetNonEmpty) >= 2 {
			firstAnchor := targetNonEmpty[0]
			firstSubstantialIdx := 0
			for i, t := range targetNonEmpty {
				if len(t) >= 4 {
					firstAnchor = t
					firstSubstantialIdx = i
					break
				}
			}

			lastAnchor := targetNonEmpty[len(targetNonEmpty)-1]
			lastSubstantialIdx := len(targetNonEmpty) - 1
			for i := len(targetNonEmpty) - 1; i >= 0; i-- {
				if len(targetNonEmpty[i]) >= 1 {
					lastAnchor = targetNonEmpty[i]
					lastSubstantialIdx = i
					break
				}
			}

			type candidateSpan struct {
				startLine int
				endLine   int
				sim       float64
			}
			var candidates []candidateSpan

			for cIdx := 0; cIdx < len(contentLines); cIdx++ {
				if cleanLine(contentLines[cIdx]) != firstAnchor {
					continue
				}
				cStart := cIdx - firstSubstantialIdx
				if cStart < 0 {
					cStart = 0
				}

				minEnd := cIdx + 1
				maxEnd := cStart + len(targetNonEmpty) + 12
				if maxEnd > len(contentLines) {
					maxEnd = len(contentLines)
				}

				for eIdx := minEnd; eIdx < maxEnd; eIdx++ {
					if cleanLine(contentLines[eIdx]) == lastAnchor {
						cEnd := eIdx + (len(targetNonEmpty) - 1 - lastSubstantialIdx)
						if cEnd >= len(contentLines) {
							cEnd = len(contentLines) - 1
						}

						var contentBlock []string
						for k := cStart; k <= cEnd; k++ {
							ck := cleanLine(contentLines[k])
							if ck != "" {
								contentBlock = append(contentBlock, ck)
							}
						}

						matchedCount := 0
						for _, tLine := range targetNonEmpty {
							for _, cLine := range contentBlock {
								if tLine == cLine || (len(tLine) >= 6 && strings.Contains(cLine, tLine)) || (len(cLine) >= 6 && strings.Contains(tLine, cLine)) {
									matchedCount++
									break
								}
							}
						}

						denom := len(targetNonEmpty)
						if len(contentBlock) > denom {
							denom = len(contentBlock)
						}
						sim := float64(matchedCount) / float64(denom)
						if sim >= 0.65 {
							candidates = append(candidates, candidateSpan{startLine: cStart, endLine: cEnd + 1, sim: sim})
						}
					}
				}
			}

			if len(candidates) == 1 {
				m := mapLinesToChunk(candidates[0].startLine, candidates[0].endLine)
				if m.matched {
					return m, ""
				}
			} else if len(candidates) > 1 {
				best := candidates[0]
				for _, c := range candidates[1:] {
					if c.sim > best.sim {
						best = c
					}
				}
				competing := 0
				for _, c := range candidates {
					if c.sim >= best.sim-0.08 && (c.startLine != best.startLine || c.endLine != best.endLine) {
						competing++
					}
				}
				if competing <= 1 && best.sim >= 0.75 {
					m := mapLinesToChunk(best.startLine, best.endLine)
					if m.matched {
						return m, ""
					}
				}
			}
		}

		// 4d. Single-line unique match (if model provided a single unique line without full surrounding block)
		if len(trimmedTarget) == 1 {
			singleLine := cleanLine(trimmedTarget[0])
			if len(singleLine) >= 8 {
				var singleMatchStarts []int
				for cIdx, cl := range contentLines {
					if cleanLine(cl) == singleLine {
						singleMatchStarts = append(singleMatchStarts, cIdx)
					}
				}
				if len(singleMatchStarts) == 1 {
					m := mapLinesToChunk(singleMatchStarts[0], singleMatchStarts[0]+1)
					if m.matched {
						return m, ""
					}
				}
			}
		}
	}

	// 5. Diagnostics: find nearest matching line range (Git/patch style)
	nearestLine := -1
	for _, l := range targetLines {
		trimmed := strings.TrimSpace(l)
		if len(trimmed) >= 4 {
			for idx, cl := range contentLines {
				if strings.Contains(strings.TrimSpace(cl), trimmed) || strings.Contains(trimmed, strings.TrimSpace(cl)) {
					nearestLine = idx + 1
					break
				}
			}
			if nearestLine != -1 {
				break
			}
		}
	}

	if nearestLine != -1 {
		startShow := nearestLine - 3
		if startShow < 1 {
			startShow = 1
		}
		endShow := nearestLine + 3
		if endShow > len(contentLines) {
			endShow = len(contentLines)
		}

		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("target text not found in %s. Nearest match found around line %d:\n", filename, nearestLine))
		sb.WriteString("--------------------------------------------------\n")
		for ln := startShow; ln <= endShow; ln++ {
			prefix := "  "
			if ln == nearestLine {
				prefix = "> "
			}
			sb.WriteString(fmt.Sprintf("%s%4d | %s\n", prefix, ln, contentLines[ln-1]))
		}
		sb.WriteString("--------------------------------------------------\n")
		sb.WriteString(fmt.Sprintf("Hint: File indentation or lines around line %d differ. Please check indentation or re-read with read_file(start_line=%d, end_line=%d).\n", nearestLine, startShow, endShow))
		sb.WriteString(fmt.Sprintf("[CRITICAL AGENT INSTRUCTION: DO NOT overwrite this file with write_file! Run read_file(start_line=%d, end_line=%d) first, then edit with the exact matching lines.]", startShow, endShow))
		return chunkMatch{}, sb.String()
	}

	return chunkMatch{}, fmt.Sprintf("target text not found in %s:\n%s", filename, oldText)
}

func toInt(v interface{}, defaultVal int) int {
	switch n := v.(type) {
	case int:
		return n
	case int32:
		return int(n)
	case int64:
		return int(n)
	case float64:
		return int(n)
	case float32:
		return int(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
	case string:
		if i, err := strconv.Atoi(n); err == nil {
			return i
		}
	}
	return defaultVal
}

func writeToolJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeToolPlainText(w http.ResponseWriter, text string) {
	writeToolJSON(w, map[string]string{
		"plain_text_response": text,
	})
}

func writeToolError(w http.ResponseWriter, errMsg string) {
	writeToolJSON(w, map[string]string{
		"error": errMsg,
	})
}

// GetToolsCatalog returns the full set of OpenAI-compatible tool specifications.
func GetToolsCatalog() []map[string]interface{} {
	return []map[string]interface{}{
		{
			"display_name": "Read file",
			"tool":         "read_file",
			"type":         "server",
			"permissions":  map[string]bool{"write": false},
			"uses_cwd":     true,
			"definition": map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name":        "read_file",
					"description": "Use read_file — not shell commands like cat, sed, head, or tail — to inspect text files. Optionally specify a 1-based line range. Each line is prefixed with its line number by default (append_loc: true).",
					"parameters": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"path":        map[string]string{"type": "string", "description": "Relative path to the file (e.g. 'rule/use_waitgroup_go.go'). Do not use full absolute paths."},
							"start_line":  map[string]string{"type": "integer", "description": "First line to read, 1-based (default: 1)"},
							"end_line":    map[string]string{"type": "integer", "description": "Last line to read, 1-based inclusive (default: end of file)"},
							"append_loc":  map[string]string{"type": "boolean", "description": "Prefix each line with its line number (default: true)"},
						},
						"required": []string{"path"},
					},
				},
			},
		},
		{
			"display_name": "File outline",
			"tool":         "file_outline",
			"type":         "server",
			"permissions":  map[string]bool{"write": false},
			"uses_cwd":     true,
			"definition": map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name":        "file_outline",
					"description": "Return a compact structural outline (classes, structs, functions, methods, headings, and exact line ranges) of any source or config file. Use this before read_file on large files to jump straight to the relevant lines.",
					"parameters": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"path": map[string]string{"type": "string", "description": "Relative path to the file to outline."},
						},
						"required": []string{"path"},
					},
				},
			},
		},
		{
			"display_name": "Write file",
			"tool":         "write_file",
			"type":         "server",
			"permissions":  map[string]bool{"write": true},
			"uses_cwd":     true,
			"definition": map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name":        "write_file",
					"description": "Create a new file with content. Cannot be used to overwrite existing files; for modifying existing files, you MUST use edit_file.",
					"parameters": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"path":    map[string]string{"type": "string", "description": "Relative path of the new file to create"},
							"content": map[string]string{"type": "string", "description": "Content to write to the new file"},
						},
						"required": []string{"path", "content"},
					},
				},
			},
		},
		{
			"display_name": "Edit file",
			"tool":         "edit_file",
			"type":         "server",
			"permissions":  map[string]bool{"write": true},
			"uses_cwd":     true,
			"definition": map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name":        "edit_file",
					"description": "Edit an existing UTF-8 text file by replacing literal text in small, focused chunks (under 200 lines). You MUST read_file first before editing.",
					"parameters": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"path":     map[string]string{"type": "string", "description": "Relative path to the file to edit"},
							"old_text": map[string]string{"type": "string", "description": "Exact literal text to find and replace (must appear uniquely in the file)"},
							"new_text": map[string]string{"type": "string", "description": "Exact replacement text"},
						},
						"required": []string{"path", "old_text", "new_text"},
					},
				},
			},
		},
		{
			"display_name": "File search",
			"tool":         "file_glob_search",
			"type":         "server",
			"permissions":  map[string]bool{"write": false},
			"uses_cwd":     true,
			"definition": map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name":        "file_glob_search",
					"description": "Recursively search for files matching a glob pattern under a directory. Automatically skips binary and common junk directories.",
					"parameters": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"path":      map[string]string{"type": "string", "description": "Base directory to search in. Use '.' for current repository root, or a relative directory path. Do not use full absolute paths."},
							"include":   map[string]string{"type": "string", "description": "Glob pattern for files to include (e.g. \"*.go\" or \"src/**/*.ts\"). Default: **"},
							"exclude":   map[string]string{"type": "string", "description": "Glob pattern for files to exclude"},
							"type":      map[string]string{"type": "string", "description": "Entry type: \"file\" (default), \"dir\" or \"all\""},
							"limit":     map[string]string{"type": "integer", "description": "Maximum number of results to return (default 100)"},
						},
						"required": []string{"path"},
					},
				},
			},
		},
		{
			"display_name": "Grep search",
			"tool":         "grep_search",
			"type":         "server",
			"permissions":  map[string]bool{"write": false},
			"uses_cwd":     true,
			"definition": map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name":        "grep_search",
					"description": "Search for a pattern in files under a path. Automatically skips binary files and common junk directories.",
					"parameters": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"path":                map[string]string{"type": "string", "description": "File or directory to search in. Use '.' for current repository root, or a relative directory path. Do not use full absolute paths."},
							"pattern":             map[string]string{"type": "string", "description": "Pattern to search for (regex unless literal is true)"},
							"include":             map[string]string{"type": "string", "description": "Glob pattern to filter files"},
							"exclude":             map[string]string{"type": "string", "description": "Glob pattern to exclude files"},
							"return_line_numbers": map[string]string{"type": "boolean", "description": "If true, include line numbers (default true)"},
							"literal":             map[string]string{"type": "boolean", "description": "Treat pattern as literal string instead of regex"},
							"ignore_case":         map[string]string{"type": "boolean", "description": "Case-insensitive search"},
						},
						"required": []string{"path", "pattern"},
					},
				},
			},
		},
		{
			"display_name": "Execute shell command",
			"tool":         "exec_shell_command",
			"type":         "server",
			"permissions":  map[string]bool{"write": true},
			"uses_cwd":     true,
			"definition": map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name":        "exec_shell_command",
					"description": "Execute a shell command on the host machine (Git Bash on Windows; use forward slashes /). Use this ONLY to run repo builds, tests, or git commands—NOT for searching files (use grep_search/file_glob_search), reading files (use read_file), or writing /tmp/ scratch scripts (run existing test suites like go test, pytest, or npm test directly).",
					"parameters": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"command": map[string]string{"type": "string", "description": "Shell command to execute. Use standard bash syntax and forward slashes (/) for paths."},
							"timeout": map[string]string{"type": "integer", "description": "Timeout in seconds (default 60)"},
						},
						"required": []string{"command"},
					},
				},
			},
		},
		{
			"display_name": "Get Runtime Info",
			"tool":         "get_info",
			"type":         "server",
			"permissions":  map[string]bool{"write": false},
			"uses_cwd":     true,
			"definition": map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name":        "get_info",
					"description": "Returns runtime environment info: OS, architecture, shell environment, and current working directory.",
					"parameters": map[string]interface{}{
						"type":       "object",
						"properties": map[string]interface{}{},
					},
				},
			},
		},
		{
			"display_name": "Record Experience",
			"tool":         "record_experience",
			"type":         "server",
			"permissions":  map[string]bool{"write": true},
			"uses_cwd":     true,
			"definition": map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name":        "record_experience",
					"description": "Record a durable, transferable lesson or skill learned from task execution into the workspace harness library (Harness^2 paradigm). The cue specifies the situation pattern, and lesson specifies the operation/rule.",
					"parameters": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"cue": map[string]string{
								"type":        "string",
								"description": "The shape of situation where this lesson applies (e.g. 'When compiling Go binaries on Windows')",
							},
							"lesson": map[string]string{
								"type":        "string",
								"description": "The transferable operation or rule to follow",
							},
							"evidence": map[string]string{
								"type":        "string",
								"description": "Why this was learned or what contrast proved it",
							},
							"category": map[string]string{
								"type":        "string",
								"description": "Category: environment, tool, codebase, or workflow",
							},
							"confidence": map[string]string{
								"type":        "string",
								"description": "Confidence level: high, medium, or low",
							},
						},
						"required": []string{"cue", "lesson"},
					},
				},
			},
		},
		{
			"display_name": "List Experiences",
			"tool":         "list_experiences",
			"type":         "server",
			"permissions":  map[string]bool{"write": false},
			"uses_cwd":     true,
			"definition": map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name":        "list_experiences",
					"description": "List all durable harness experiences, skills, and transferable lessons recorded for the current workspace.",
					"parameters": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"category": map[string]string{
								"type":        "string",
								"description": "Optional category filter (environment, tool, codebase, workflow)",
							},
						},
					},
				},
			},
		},
		{
			"display_name": "Todo list",
			"tool":         "todo_write",
			"type":         "server",
			"permissions":  map[string]bool{"write": false},
			"uses_cwd":     false,
			"definition": map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name":        "todo_write",
					"description": "Record and update a task checklist to plan multi-step work and track progress. Add one todo per concrete step before starting, keep at most one todo 'in_progress' at a time, and mark each todo 'completed' as soon as it is done.",
					"parameters": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"todos": map[string]interface{}{
								"type":        "array",
								"description": "Ordered list of todo items.",
								"items": map[string]interface{}{
									"type": "object",
									"properties": map[string]interface{}{
										"content": map[string]string{"type": "string", "description": "Short actionable task description"},
										"status": map[string]interface{}{
											"type":        "string",
											"enum":        []string{"pending", "in_progress", "completed"},
											"description": "Task status",
										},
									},
									"required": []string{"content", "status"},
								},
							},
						},
						"required": []string{"todos"},
					},
				},
			},
		},
	}
}

// ExecuteTool routes and runs all agent tools natively in pure Go.
func ExecuteTool(w http.ResponseWriter, r *http.Request, toolName string, params map[string]interface{}, stream bool) {
	var cwd string
	if r != nil && r.Header != nil {
		cwd = r.Header.Get("x-tool-cwd")
	}
	if cwd == "" {
		if c, ok := params["cwd"].(string); ok && c != "" {
			cwd = c
		}
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	resolvedCwd, err := filepath.Abs(filepath.Clean(cwd))
	if err != nil {
		resolvedCwd = filepath.Clean(cwd)
	}

	if fi, err := os.Stat(resolvedCwd); err != nil || !fi.IsDir() {
		writeToolError(w, fmt.Sprintf("Working directory does not exist or is not a directory: %s", resolvedCwd))
		return
	}

	switch toolName {
	case "get_info":
		switch runtime.GOOS {
		case "windows":
			writeToolPlainText(w, fmt.Sprintf("OS: Windows (%s/%s, native host with active GUI display session)\nShell: Git Bash (bash.exe on Windows - use standard bash syntax and forward slashes '/')\nCWD: %s", runtime.GOOS, runtime.GOARCH, resolvedCwd))
		case "darwin":
			writeToolPlainText(w, fmt.Sprintf("OS: macOS (%s/%s, native host with active GUI display session)\nShell: bash (standard POSIX/macOS shell)\nCWD: %s", runtime.GOOS, runtime.GOARCH, resolvedCwd))
		default:
			writeToolPlainText(w, fmt.Sprintf("OS: %s (%s/%s)\nShell: bash (standard POSIX shell)\nCWD: %s", runtime.GOOS, runtime.GOOS, runtime.GOARCH, resolvedCwd))
		}

	case "file_outline":
		pathParam, _ := params["path"].(string)
		pathParam = strings.TrimSpace(pathParam)
		if pathParam == "" {
			writeToolError(w, "path parameter is required and cannot be empty")
			return
		}
		targetPath := resolvePath(pathParam, resolvedCwd)
		if !isInsideDir(targetPath, resolvedCwd) {
			writeToolError(w, fmt.Sprintf("Sandbox violation: Path '%s' is outside working directory '%s'", pathParam, resolvedCwd))
			return
		}
		fi, err := os.Stat(targetPath)
		if err != nil {
			writeToolError(w, fmt.Sprintf("Failed to open file: %v", err))
			return
		}
		if fi.IsDir() {
			writeToolError(w, fmt.Sprintf("'%s' is a directory, not a file. Use file_glob_search to list directory contents.", filepath.ToSlash(pathParam)))
			return
		}
		if isBinary(targetPath) {
			writeToolError(w, fmt.Sprintf("Cannot outline binary file: %s", filepath.ToSlash(pathParam)))
			return
		}
		data, err := os.ReadFile(targetPath)
		if err != nil {
			writeToolError(w, fmt.Sprintf("Failed to read file: %v", err))
			return
		}
		writeToolPlainText(w, buildFileOutline(pathParam, string(data)))

	case "read_file":
		pathParam, _ := params["path"].(string)
		pathParam = strings.TrimSpace(pathParam)
		if pathParam == "" {
			writeToolError(w, "path parameter is required and cannot be empty")
			return
		}
		targetPath := resolvePath(pathParam, resolvedCwd)
		if !isInsideDir(targetPath, resolvedCwd) {
			writeToolError(w, fmt.Sprintf("Sandbox violation: Path '%s' is outside working directory '%s'", pathParam, resolvedCwd))
			return
		}
		fi, err := os.Stat(targetPath)
		if err != nil {
			writeToolError(w, fmt.Sprintf("Failed to open file: %v", err))
			return
		}
		if fi.IsDir() {
			writeToolError(w, fmt.Sprintf("'%s' is a directory, not a file. Use file_glob_search to list directory contents.", filepath.ToSlash(pathParam)))
			return
		}

		var respType string
		if r != nil && r.Header != nil {
			respType = r.Header.Get("x-resp-type")
		}
		if respType == "" {
			respType, _ = params["resp_type"].(string)
		}

		if respType == "base64" {
			data, err := os.ReadFile(targetPath)
			if err != nil {
				writeToolError(w, fmt.Sprintf("Failed to read file: %v", err))
				return
			}
			writeToolJSON(w, map[string]interface{}{
				"base64":     base64.StdEncoding.EncodeToString(data),
				"size_bytes": len(data),
			})
			return
		}

		if isBinary(targetPath) {
			ext := strings.ToLower(filepath.Ext(targetPath))
			if ext == ".png" || ext == ".jpg" || ext == ".jpeg" || ext == ".gif" || ext == ".webp" || ext == ".bmp" {
				writeToolError(w, fmt.Sprintf("Cannot read image '%s' as plain text. To inspect images, use the read_media tool.", filepath.Base(targetPath)))
			} else {
				writeToolError(w, fmt.Sprintf("Cannot read binary file as text: %s", filepath.Base(targetPath)))
			}
			return
		}

		f, err := os.Open(targetPath)
		if err != nil {
			writeToolError(w, fmt.Sprintf("Failed to open file: %v", err))
			return
		}
		defer f.Close()

		startLine := toInt(params["start_line"], 1)
		endLine := toInt(params["end_line"], -1)
		appendLoc := true
		if v, ok := params["append_loc"].(bool); ok {
			appendLoc = v
		}

		const maxReadLineChars = 2000
		const maxReadBytes = 48 * 1024
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		curLine := 0
		var sb strings.Builder
		truncatedByBytes := false
		for scanner.Scan() {
			curLine++
			if curLine < startLine {
				continue
			}
			if endLine > 0 && curLine > endLine {
				break
			}
			lineText := scanner.Text()
			if len(lineText) > maxReadLineChars {
				lineText = lineText[:maxReadLineChars] + "... [line truncated]"
			}
			var entry string
			if appendLoc {
				entry = fmt.Sprintf("%d→%s\n", curLine, lineText)
			} else {
				entry = lineText + "\n"
			}
			if sb.Len()+len(entry) > maxReadBytes && sb.Len() > 0 {
				truncatedByBytes = true
				sb.WriteString(fmt.Sprintf("\n[Output truncated at 48KB; call read_file(path=%q, start_line=%d) to continue]\n", filepath.ToSlash(pathParam), curLine))
				break
			}
			sb.WriteString(entry)
		}
		_ = truncatedByBytes
		if err := scanner.Err(); err != nil {
			writeToolError(w, fmt.Sprintf("Error reading file: %v", err))
			return
		}
		if fullData, err := os.ReadFile(targetPath); err == nil {
			observeFile(targetPath, fullData)
		}
		writeToolPlainText(w, sb.String())

	case "revert_file_delete":
		pathParam, _ := params["path"].(string)
		pathParam = strings.TrimSpace(pathParam)
		if pathParam == "" {
			writeToolError(w, "path parameter is required")
			return
		}
		targetPath := resolvePath(pathParam, resolvedCwd)
		if !isInsideDir(targetPath, resolvedCwd) {
			writeToolError(w, fmt.Sprintf("Sandbox violation: Path '%s' is outside working directory '%s'", pathParam, resolvedCwd))
			return
		}
		if err := os.Remove(targetPath); err != nil && !os.IsNotExist(err) {
			writeToolError(w, fmt.Sprintf("Failed to delete file: %v", err))
			return
		}
		observedFilesMu.Lock()
		delete(observedFiles, normalizeObservedPath(targetPath))
		observedFilesMu.Unlock()
		writeToolPlainText(w, fmt.Sprintf("Deleted %s", filepath.ToSlash(pathParam)))

	case "revert_file_restore":
		pathParam, _ := params["path"].(string)
		content, _ := params["content"].(string)
		pathParam = strings.TrimSpace(pathParam)
		if pathParam == "" {
			writeToolError(w, "path parameter is required")
			return
		}
		targetPath := resolvePath(pathParam, resolvedCwd)
		if !isInsideDir(targetPath, resolvedCwd) {
			writeToolError(w, fmt.Sprintf("Sandbox violation: Path '%s' is outside working directory '%s'", pathParam, resolvedCwd))
			return
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
			writeToolError(w, fmt.Sprintf("Failed to create parent directories: %v", err))
			return
		}
		if err := os.WriteFile(targetPath, []byte(content), 0644); err != nil {
			writeToolError(w, fmt.Sprintf("Failed to restore file: %v", err))
			return
		}
		observeFile(targetPath, []byte(content))
		writeToolPlainText(w, fmt.Sprintf("Restored %d bytes to %s", len(content), filepath.ToSlash(pathParam)))

	case "write_file":
		pathParam, _ := params["path"].(string)
		content, _ := params["content"].(string)
		if pathParam == "" {
			writeToolError(w, "path parameter is required")
			return
		}
		targetPath := resolvePath(pathParam, resolvedCwd)
		if !isInsideDir(targetPath, resolvedCwd) {
			writeToolError(w, fmt.Sprintf("Sandbox violation: Path '%s' is outside working directory '%s'", pathParam, resolvedCwd))
			return
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
			writeToolError(w, fmt.Sprintf("Failed to create parent directories: %v", err))
			return
		}

		// DSH-style Guardrail: Allow overwriting an existing file only if it was read (or created/edited) in this session and is not stale
		if existingData, err := os.ReadFile(targetPath); err == nil {
			if observed, stale := checkFileObserved(targetPath, existingData); !observed {
				writeToolError(w, fmt.Sprintf("Guardrail violation: Cannot overwrite existing file '%s' (%d bytes) without reading it first. Call read_file(path=\"%s\") first (or use edit_file).", filepath.ToSlash(pathParam), len(existingData), filepath.ToSlash(pathParam)))
				return
			} else if stale {
				writeToolError(w, fmt.Sprintf("Guardrail violation: File '%s' changed on disk since you last read it. Call read_file(path=\"%s\") to inspect the latest contents before overwriting.", filepath.ToSlash(pathParam), filepath.ToSlash(pathParam)))
				return
			}
		}

		if err := os.WriteFile(targetPath, []byte(content), 0644); err != nil {
			writeToolError(w, fmt.Sprintf("Failed to write file: %v", err))
			return
		}
		observeFile(targetPath, []byte(content))
		writeToolPlainText(w, fmt.Sprintf("Successfully wrote %d bytes to %s", len(content), filepath.ToSlash(pathParam)))

	case "edit_file":
		pathParam, _ := params["path"].(string)
		if pathParam == "" {
			writeToolError(w, "path parameter is required")
			return
		}
		targetPath := resolvePath(pathParam, resolvedCwd)
		if !isInsideDir(targetPath, resolvedCwd) {
			writeToolError(w, fmt.Sprintf("Sandbox violation: Path '%s' is outside working directory '%s'", pathParam, resolvedCwd))
			return
		}
		data, err := os.ReadFile(targetPath)
		if err != nil {
			writeToolError(w, fmt.Sprintf("Failed to read file for editing: %v", err))
			return
		}
		if observed, stale := checkFileObserved(targetPath, data); !observed {
			writeToolError(w, fmt.Sprintf("Guardrail violation: File '%s' has not been read in this session. You MUST call read_file(path=\"%s\") first before editing so you have the exact current lines.", filepath.ToSlash(pathParam), filepath.ToSlash(pathParam)))
			return
		} else if stale {
			writeToolError(w, fmt.Sprintf("Guardrail violation: File '%s' changed on disk since you last read it. Call read_file(path=\"%s\") to inspect the latest contents before editing.", filepath.ToSlash(pathParam), filepath.ToSlash(pathParam)))
			return
		}
		content := string(data)

		// Parse edits
		type editOp struct {
			oldText    string
			newText    string
			startLine  int
			endLine    int
			insertLine int // -1 if not set
		}

		var edits []editOp
		if rawEdits, ok := params["edits"].([]interface{}); ok {
			for _, item := range rawEdits {
				if m, ok := item.(map[string]interface{}); ok {
					ot, _ := m["old_text"].(string)
					if ot == "" {
						ot, _ = m["old_string"].(string)
					}
					if ot == "" {
						ot, _ = m["target"].(string)
					}
					nt, _ := m["new_text"].(string)
					if nt == "" {
						nt, _ = m["new_string"].(string)
					}
					if nt == "" {
						nt, _ = m["replacement"].(string)
					}
					sLine := toInt(m["start_line"], 0)
					eLine := toInt(m["end_line"], 0)
					iLine := toInt(m["insert_line"], -1)
					if iLine == -1 {
						iLine = toInt(m["line_number"], -1)
					}
					if ot != "" || nt != "" || iLine >= 0 || (sLine > 0 && eLine >= sLine) {
						edits = append(edits, editOp{
							oldText:    ot,
							newText:    nt,
							startLine:  sLine,
							endLine:    eLine,
							insertLine: iLine,
						})
					}
				}
			}
		} else {
			target, _ := params["target"].(string)
			if target == "" {
				target, _ = params["old_string"].(string)
			}
			if target == "" {
				target, _ = params["old_text"].(string)
			}
			repl, _ := params["replacement"].(string)
			if repl == "" {
				repl, _ = params["new_string"].(string)
			}
			if repl == "" {
				repl, _ = params["new_text"].(string)
			}
			sLine := toInt(params["start_line"], 0)
			eLine := toInt(params["end_line"], 0)
			iLine := toInt(params["insert_line"], -1)
			if iLine == -1 {
				iLine = toInt(params["line_number"], -1)
			}
			if target != "" || repl != "" || iLine >= 0 || (sLine > 0 && eLine >= sLine) {
				edits = append(edits, editOp{
					oldText:    target,
					newText:    repl,
					startLine:  sLine,
					endLine:    eLine,
					insertLine: iLine,
				})
			}
		}

		if len(edits) == 0 {
			writeToolError(w, "No valid edits provided")
			return
		}

		// Harness Guardrail: Reject excessively large edit chunks early to prevent wasted generation time and errors
		for idx, ed := range edits {
			oldLines := countEditLines(ed.oldText)
			newLines := countEditLines(ed.newText)
			lineRange := 0
			if ed.startLine > 0 && ed.endLine >= ed.startLine {
				lineRange = ed.endLine - ed.startLine + 1
			}

			maxLines := oldLines
			if newLines > maxLines {
				maxLines = newLines
			}
			if lineRange > maxLines {
				maxLines = lineRange
			}

			maxBytes := len(ed.oldText)
			if len(ed.newText) > maxBytes {
				maxBytes = len(ed.newText)
			}

			if maxLines > MaxEditChunkLines || maxBytes > MaxEditChunkBytes {
				writeToolError(w, fmt.Sprintf("Guardrail violation: Edit #%d chunk is too big (%d lines, %d bytes; max allowed is %d lines / %d bytes). You MUST edit in small, focused chunks. Break this change into smaller, targeted edits to ensure precision and avoid wasting generation time.", idx+1, maxLines, maxBytes, MaxEditChunkLines, MaxEditChunkBytes))
				return
			}
		}

		type validatedChunk struct {
			start   int
			end     int
			oldText string
			newText string
			origIdx int
		}

		var validated []validatedChunk

		for idx, ed := range edits {
			var match chunkMatch
			var diag string

			if ed.insertLine >= 0 {
				offset := mapInsertLineToOffset(content, ed.insertLine)
				insText := ed.newText
				if !strings.HasSuffix(insText, "\n") && offset < len(content) {
					insText += "\n"
				}
				match = chunkMatch{
					start:     offset,
					end:       offset,
					matched:   true,
					count:     1,
					startLine: ed.insertLine,
				}
				ed.newText = insText
			} else if ed.startLine > 0 && ed.endLine >= ed.startLine && strings.TrimSpace(ed.oldText) == "" {
				sByte, eByte, ok := mapLinesToByteSpan(content, ed.startLine-1, ed.endLine)
				if !ok {
					writeToolError(w, fmt.Sprintf("Edit #%d failed: line range %d-%d exceeds file bounds", idx+1, ed.startLine, ed.endLine))
					return
				}
				match = chunkMatch{
					start:     sByte,
					end:       eByte,
					matched:   true,
					count:     1,
					startLine: ed.startLine,
				}
			} else if ed.startLine > 0 && ed.endLine >= ed.startLine && strings.TrimSpace(ed.oldText) != "" {
				// Line-bounded search: try exact line window first
				exactStart := ed.startLine - 1
				if exactStart < 0 {
					exactStart = 0
				}
				exactEnd := ed.endLine
				sByte, eByte, ok := mapLinesToByteSpan(content, exactStart, exactEnd)
				if ok {
					sliceContent := content[sByte:eByte]
					sliceMatch, _ := locateEditChunk(sliceContent, ed.oldText, filepath.Base(pathParam))
					if sliceMatch.matched {
						match = chunkMatch{
							start:     sByte + sliceMatch.start,
							end:       sByte + sliceMatch.end,
							matched:   true,
							count:     1,
							startLine: ed.startLine,
						}
					}
				}
				// If not matched in exact window, try with 1-line buffer
				if !match.matched {
					bufStart := ed.startLine - 2
					if bufStart < 0 {
						bufStart = 0
					}
					bufEnd := ed.endLine + 1
					sByte, eByte, ok := mapLinesToByteSpan(content, bufStart, bufEnd)
					if ok {
						sliceContent := content[sByte:eByte]
						sliceMatch, _ := locateEditChunk(sliceContent, ed.oldText, filepath.Base(pathParam))
						if sliceMatch.matched {
							match = chunkMatch{
								start:     sByte + sliceMatch.start,
								end:       sByte + sliceMatch.end,
								matched:   true,
								count:     1,
								startLine: ed.startLine,
							}
						}
					}
				}
				if !match.matched {
					// Fallback to full file search
					match, diag = locateEditChunk(content, ed.oldText, filepath.Base(pathParam))
				}
			} else {
				if strings.TrimSpace(ed.oldText) == "" {
					writeToolError(w, fmt.Sprintf("Edit #%d failed: old_text cannot be empty when no line numbers are specified", idx+1))
					return
				}
				match, diag = locateEditChunk(content, ed.oldText, filepath.Base(pathParam))
			}

			if !match.matched {
				writeToolError(w, fmt.Sprintf("Edit #%d failed: %s\n\n[CRITICAL AGENT INSTRUCTION]\nDO NOT rewrite this whole file using write_file! Overwriting existing files wipes existing code.\nInstead:\n1. Run read_file(path=\"%s\") around the reported line to see the exact current text and line numbers.\n2. Submit a single focused edit_file call using either the exact lines or start_line/end_line.", idx+1, diag, filepath.ToSlash(pathParam)))
				return
			}

			// Overlap check against previously validated chunks
			for _, v := range validated {
				if match.start == match.end && v.start == v.end && match.start == v.start {
					// identical insertion point
				} else if !(match.end <= v.start || match.start >= v.end) {
					writeToolError(w, fmt.Sprintf("Edit #%d overlaps with Edit #%d in the same file. Please merge them or edit non-overlapping chunks.", idx+1, v.origIdx+1))
					return
				}
			}

			matchedNew := alignIndentation(ed.newText, content)
			if strings.Contains(content, "\r\n") && !strings.Contains(matchedNew, "\r\n") {
				matchedNew = normalizeToCRLF(matchedNew)
			}

			validated = append(validated, validatedChunk{
				start:   match.start,
				end:     match.end,
				oldText: ed.oldText,
				newText: matchedNew,
				origIdx: idx,
			})
		}

		// Sort validated chunks by start position descending (bottom to top)
		// This guarantees that replacing lower chunks doesn't shift byte indices of higher chunks!
		sort.Slice(validated, func(i, j int) bool {
			return validated[i].start > validated[j].start
		})

		// Atomically apply all replacements in memory
		newContent := content
		for _, v := range validated {
			newContent = newContent[:v.start] + v.newText + newContent[v.end:]
		}

		// Harness tool.execute.after: Syntax Verification Guardrail with Auto-Rollback
		origSyntaxErr := validateFileSyntax(targetPath, content)
		if origSyntaxErr == nil {
			if newSyntaxErr := validateFileSyntax(targetPath, newContent); newSyntaxErr != nil {
				errLine := strings.Count(content[:validated[len(validated)-1].start], "\n") + 1
				origWindow := formatNumberedWindow(content, errLine-10, errLine+15)
				writeToolError(w, fmt.Sprintf("Guardrail rejection: Applying this edit would introduce a syntax error in '%s':\n%v\n\n[FILE PRESERVED: Changes were NOT written to disk. The original file remains intact.]\nOriginal lines around line %d:\n%s\n\nFix the unbalanced braces/parentheses/indentation against these exact original lines and try again.", filepath.ToSlash(pathParam), newSyntaxErr, errLine, origWindow))
				return
			}
		}

		if err := os.WriteFile(targetPath, []byte(newContent), 0644); err != nil {
			writeToolError(w, fmt.Sprintf("Failed to save edited file: %v", err))
			return
		}
		observeFile(targetPath, []byte(newContent))
		firstV := validated[len(validated)-1]
		editStartLine := strings.Count(newContent[:firstV.start], "\n") + 1
		editEndLine := editStartLine + strings.Count(firstV.newText, "\n")
		if editEndLine-editStartLine > 20 {
			editEndLine = editStartLine + 20
		}
		updatedWindow := formatNumberedWindow(newContent, editStartLine-3, editEndLine+3)
		writeToolPlainText(w, fmt.Sprintf("Successfully applied %d edit(s) to %s\nUpdated lines:\n%s", len(validated), filepath.ToSlash(pathParam), updatedWindow))

	case "file_glob_search":
		pathParam, _ := params["path"].(string)
		targetPath := resolvePath(pathParam, resolvedCwd)
		if !isInsideDir(targetPath, resolvedCwd) {
			writeToolError(w, fmt.Sprintf("Sandbox violation: Path '%s' is outside working directory '%s'", pathParam, resolvedCwd))
			return
		}
		include, _ := params["include"].(string)
		exclude, _ := params["exclude"].(string)
		entryType, _ := params["type"].(string)
		if entryType == "" {
			entryType = "file"
		}
		limit := toInt(params["limit"], 100)
		maxDepth := toInt(params["max_depth"], 0)

		type globEntry struct {
			Path string `json:"path"`
			Type string `json:"type"`
		}
		var structuredEntries []globEntry
		var results []string

		_ = filepath.WalkDir(targetPath, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			name := d.Name()

			if p != targetPath && maxDepth > 0 {
				rel, _ := filepath.Rel(targetPath, p)
				depth := strings.Count(filepath.ToSlash(rel), "/") + 1
				if depth > maxDepth {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}

			if d.IsDir() {
				if commonSkipDirs[name] || (strings.HasPrefix(name, ".") && name != ".") {
					return filepath.SkipDir
				}
				if entryType == "dir" || entryType == "all" {
					rel, _ := filepath.Rel(targetPath, p)
					slashRel := filepath.ToSlash(rel)
					if rel != "." && matchGlob(slashRel, include) && (exclude == "" || !matchGlob(slashRel, exclude)) {
						results = append(results, slashRel+"/")
						structuredEntries = append(structuredEntries, globEntry{
							Path: slashRel,
							Type: "dir",
						})
					}
				}
				return nil
			}

			if entryType == "dir" {
				return nil
			}

			rel, _ := filepath.Rel(targetPath, p)
			slashRel := filepath.ToSlash(rel)
			if matchGlob(slashRel, include) && (exclude == "" || !matchGlob(slashRel, exclude)) {
				results = append(results, slashRel)
				structuredEntries = append(structuredEntries, globEntry{
					Path: slashRel,
					Type: "file",
				})
				if len(results) >= limit {
					return filepath.SkipAll
				}
			}
			return nil
		})

		var sb strings.Builder
		for _, r := range results {
			sb.WriteString(r)
			sb.WriteByte('\n')
		}
		sb.WriteString(fmt.Sprintf("\n---\nTotal matches: %d\n", len(results)))

		writeToolJSON(w, map[string]interface{}{
			"base":                filepath.ToSlash(targetPath),
			"entries":             structuredEntries,
			"plain_text_response": sb.String(),
		})

	case "grep_search":
		pathParam, _ := params["path"].(string)
		pattern, _ := params["pattern"].(string)
		include, _ := params["include"].(string)
		exclude, _ := params["exclude"].(string)
		literal, _ := params["literal"].(bool)
		ignoreCase, _ := params["ignore_case"].(bool)

		if pattern == "" {
			writeToolError(w, "pattern is required")
			return
		}

		searchPath := resolvePath(pathParam, resolvedCwd)
		if !isInsideDir(searchPath, resolvedCwd) {
			writeToolError(w, fmt.Sprintf("Sandbox violation: Path '%s' is outside working directory '%s'", pathParam, resolvedCwd))
			return
		}
		var matchFn func(line string) bool
		if literal {
			if ignoreCase {
				lp := strings.ToLower(pattern)
				matchFn = func(line string) bool { return strings.Contains(strings.ToLower(line), lp) }
			} else {
				matchFn = func(line string) bool { return strings.Contains(line, pattern) }
			}
		} else {
			rp := pattern
			if ignoreCase && !strings.HasPrefix(pattern, "(?i)") {
				rp = "(?i)" + pattern
			}
			re, err := regexp.Compile(rp)
			if err != nil {
				lp := strings.ToLower(pattern)
				matchFn = func(line string) bool { return strings.Contains(strings.ToLower(line), lp) }
			} else {
				matchFn = func(line string) bool { return re.MatchString(line) }
			}
		}

		fi, err := os.Stat(searchPath)
		if err != nil {
			writeToolError(w, fmt.Sprintf("Error opening path: %v", err))
			return
		}

		const maxMatches = 100
		var matches []string
		total := 0
		truncated := false

		searchFile := func(filePath string, relPath string) error {
			if isBinary(filePath) {
				return nil
			}
			f, err := os.Open(filePath)
			if err != nil {
				return nil
			}
			defer f.Close()

			scanner := bufio.NewScanner(f)
			const maxGrepLineChars = 2000
			ln := 0
			for scanner.Scan() {
				ln++
				line := scanner.Text()
				if matchFn(line) {
					total++
					if len(matches) < maxMatches {
						if len(line) > maxGrepLineChars {
							line = line[:maxGrepLineChars] + "... [truncated]"
						}
						matches = append(matches, fmt.Sprintf("%s:%d: %s", filepath.ToSlash(relPath), ln, line))
					} else {
						truncated = true
					}
				}
			}
			if err := scanner.Err(); err != nil {
				return err
			}
			return nil
		}

		if !fi.IsDir() {
			_ = searchFile(searchPath, filepath.Base(searchPath))
		} else {
			_ = filepath.WalkDir(searchPath, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				name := d.Name()
				if d.IsDir() {
					if commonSkipDirs[name] || (strings.HasPrefix(name, ".") && name != ".") {
						return filepath.SkipDir
					}
					return nil
				}
				rel, _ := filepath.Rel(searchPath, p)
				slashRel := filepath.ToSlash(rel)
				if exclude != "" && matchGlob(slashRel, exclude) {
					return nil
				}
				if include != "" && !matchGlob(slashRel, include) {
					return nil
				}
				_ = searchFile(p, slashRel)
				return nil
			})
		}

		var sb strings.Builder
		for _, m := range matches {
			sb.WriteString(m)
			sb.WriteByte('\n')
		}
		if truncated {
			sb.WriteString(fmt.Sprintf("\n[Search truncated at %d matches to prevent context overflow]\n", maxMatches))
		}
		sb.WriteString(fmt.Sprintf("\n---\nTotal matches: %d\n", total))
		writeToolPlainText(w, sb.String())

	case "exec_shell_command":
		cmdStr, _ := params["command"].(string)
		if cmdStr == "" {
			writeToolError(w, "command parameter is required")
			return
		}
		cmdStr = stripRedundantWorkspaceCd(cmdStr, resolvedCwd)
		if err := validateShellSafety(cmdStr); err != nil {
			writeToolError(w, fmt.Sprintf("Sandbox violation: %v", err))
			return
		}
		timeoutSec := toInt(params["timeout"], 60)
		if timeoutSec > 300 {
			timeoutSec = 300
		} else if timeoutSec <= 0 {
			timeoutSec = 60
		}

		baseCtx := context.Background()
		if r != nil {
			baseCtx = r.Context()
		}
		ctx, cancel := context.WithTimeout(baseCtx, time.Duration(timeoutSec)*time.Second)
		defer cancel()

		cmd := buildShellCommand(ctx, cmdStr, resolvedCwd)

		if stream {
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			flusher.Flush()

			pr, pw := io.Pipe()
			cmd.Stdout = pw
			cmd.Stderr = pw

			if err := cmd.Start(); err != nil {
				pw.Close()
				pr.Close()
				sendSSEEvent(w, flusher, map[string]interface{}{"done": true, "error": fmt.Sprintf("%s\n%s", err.Error(), shellWindowsBashErrorTip)})
				return
			}

			go func() {
				_ = cmd.Wait()
				_ = pw.Close()
			}()

			buf := make([]byte, 1024)
			var sseOut strings.Builder
			for {
				n, readErr := pr.Read(buf)
				if n > 0 {
					chunkStr := string(buf[:n])
					if sseOut.Len() < 8192 {
						sseOut.WriteString(chunkStr)
					}
					sendSSEEvent(w, flusher, map[string]interface{}{
						"chunk": chunkStr,
						"done":  false,
					})
				}
				if readErr != nil {
					break
				}
			}

			exitCode := 0
			if cmd.ProcessState != nil {
				exitCode = cmd.ProcessState.ExitCode()
			}
			if exitCode != 0 && shouldShowShellEnvTip(sseOut.String()) {
				sendSSEEvent(w, flusher, map[string]interface{}{
					"chunk": fmt.Sprintf("\n%s\n", shellWindowsBashErrorTip),
					"done":  false,
				})
			}
			sendSSEEvent(w, flusher, map[string]interface{}{
				"done":      true,
				"exit_code": exitCode,
			})
			return
		}

		// Non-streaming execution
		combinedOut, err := cmd.CombinedOutput()
		exitCode := 0
		if err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = -1
			}
		}
		outText := pruneHeadTail(string(combinedOut), 12000, 4000, 6000)
		if exitCode != 0 {
			if shouldShowShellEnvTip(outText) {
				outText = fmt.Sprintf("%s\n[exit code: %d]\n%s", strings.TrimRight(outText, "\r\n"), exitCode, shellWindowsBashErrorTip)
			} else {
				outText = fmt.Sprintf("%s\n[exit code: %d]", strings.TrimRight(outText, "\r\n"), exitCode)
			}
		}
		writeToolPlainText(w, outText)

	case "record_experience":
		cue, _ := params["cue"].(string)
		lesson, _ := params["lesson"].(string)
		if strings.TrimSpace(cue) == "" || strings.TrimSpace(lesson) == "" {
			writeToolError(w, "Both 'cue' and 'lesson' are required parameters for record_experience")
			return
		}
		evidence, _ := params["evidence"].(string)
		category, _ := params["category"].(string)
		if category == "" {
			category = "general"
		}
		confidence, _ := params["confidence"].(string)
		if confidence == "" {
			confidence = "high"
		}

		storage := GetGlobalStorage()
		if storage == nil {
			writeToolError(w, "Workspace storage not initialized")
			return
		}

		wsName := storage.ResolveWorkspaceNameForCwd(resolvedCwd)
		exp := ExperienceEntry{
			Cue:        strings.TrimSpace(cue),
			Lesson:     strings.TrimSpace(lesson),
			Evidence:   strings.TrimSpace(evidence),
			Category:   strings.TrimSpace(category),
			Confidence: strings.TrimSpace(confidence),
		}
		if err := storage.SaveExperience(wsName, exp); err != nil {
			writeToolError(w, fmt.Sprintf("Failed to save experience: %v", err))
			return
		}
		writeToolJSON(w, map[string]interface{}{
			"success":   true,
			"workspace": wsName,
			"message":   fmt.Sprintf("Experience recorded successfully for workspace '%s': %s", wsName, exp.Lesson),
		})
		return

	case "list_experiences":
		storage := GetGlobalStorage()
		if storage == nil {
			writeToolError(w, "Workspace storage not initialized")
			return
		}
		wsName := storage.ResolveWorkspaceNameForCwd(resolvedCwd)
		exps, err := storage.GetExperiences(wsName)
		if err != nil {
			writeToolError(w, fmt.Sprintf("Failed to retrieve experiences: %v", err))
			return
		}
		categoryFilter, _ := params["category"].(string)
		var filtered []ExperienceEntry
		for _, e := range exps {
			if categoryFilter == "" || strings.EqualFold(e.Category, categoryFilter) {
				filtered = append(filtered, e)
			}
		}
		writeToolJSON(w, map[string]interface{}{
			"workspace":   wsName,
			"count":       len(filtered),
			"experiences": filtered,
		})
		return

	case "todo_write":
		rawTodos, ok := params["todos"].([]interface{})
		if !ok {
			writeToolError(w, "todos array parameter is required")
			return
		}
		var sb strings.Builder
		seen := map[string]bool{}
		inProgress := 0
		for idx, item := range rawTodos {
			m, ok := item.(map[string]interface{})
			if !ok {
				writeToolError(w, fmt.Sprintf("todos[%d] must be an object", idx))
				return
			}
			content, _ := m["content"].(string)
			content = strings.TrimSpace(content)
			if content == "" {
				writeToolError(w, fmt.Sprintf("todos[%d].content must be a non-empty string", idx))
				return
			}
			if seen[content] {
				writeToolError(w, fmt.Sprintf("todos[%d].content duplicates %q", idx, content))
				return
			}
			seen[content] = true
			status, _ := m["status"].(string)
			switch status {
			case "pending", "completed":
			case "in_progress":
				inProgress++
			default:
				writeToolError(w, fmt.Sprintf("todos[%d].status must be pending, in_progress, or completed", idx))
				return
			}
			sb.WriteString(fmt.Sprintf("- [%s] %s\n", status, content))
		}
		if inProgress > 1 {
			writeToolError(w, fmt.Sprintf("at most one todo may be in_progress at a time (got %d)", inProgress))
			return
		}
		writeToolPlainText(w, fmt.Sprintf("Updated todo list (%d items):\n%s", len(rawTodos), strings.TrimRight(sb.String(), "\n")))
		return

	default:
		writeToolError(w, fmt.Sprintf("Unknown tool: %s", toolName))
	}
}

func sendSSEEvent(w http.ResponseWriter, flusher http.Flusher, data interface{}) {
	b, _ := json.Marshal(data)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", string(b))
	flusher.Flush()
}

var redundantCdPrefixRe = regexp.MustCompile(`(?s)^\s*cd\s+(?:"([^"]+)"|'([^']+)'|(\S+))\s*(?:&&|;)\s*(.+)$`)

func normalizeMsysPath(p string) string {
	s := strings.TrimRight(strings.ReplaceAll(strings.ToLower(p), "\\", "/"), "/")
	if len(s) >= 3 && s[0] == '/' && s[1] >= 'a' && s[1] <= 'z' && s[2] == '/' {
		s = s[1:2] + ":" + s[2:]
	}
	return s
}

// stripRedundantWorkspaceCd removes a leading `cd <workspaceRoot> && ` (or `;`)
// so unquoted Windows backslashes or MSYS /c/... paths in Git Bash don't fail when already in resolvedCwd.
func stripRedundantWorkspaceCd(cmd, resolvedCwd string) string {
	m := redundantCdPrefixRe.FindStringSubmatch(cmd)
	if m == nil {
		return cmd
	}
	target := m[1]
	if target == "" {
		target = m[2]
	}
	if target == "" {
		target = m[3]
	}
	normTarget := normalizeMsysPath(target)
	normCwd := normalizeMsysPath(resolvedCwd)
	if normTarget == "." || (normCwd != "" && normTarget == normCwd) {
		return m[4]
	}
	return cmd
}
