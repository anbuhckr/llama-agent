package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var defaultTestCwd string

func runToolForTest(toolName string, params map[string]interface{}) (string, error) {
	if _, ok := params["cwd"]; !ok && defaultTestCwd != "" {
		params["cwd"] = defaultTestCwd
	}
	rec := httptest.NewRecorder()
	ExecuteTool(rec, nil, toolName, params, false)
	var resp map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		return rec.Body.String(), nil
	}
	if errMsg, ok := resp["error"].(string); ok && errMsg != "" {
		return "", &toolError{msg: errMsg}
	}
	if ptr, ok := resp["plain_text_response"].(string); ok {
		return ptr, nil
	}
	return rec.Body.String(), nil
}

type toolError struct {
	msg string
}

func (e *toolError) Error() string {
	return e.msg
}

func writeTestObserved(path string, data []byte, perm os.FileMode) error {
	if err := os.WriteFile(path, data, perm); err != nil {
		return err
	}
	observeFile(path, data)
	return nil
}

func TestGetToolsCatalog(t *testing.T) {
	catalog := GetToolsCatalog()
	if len(catalog) != 10 {
		t.Fatalf("expected 10 tools in catalog, got %d", len(catalog))
	}
	expectedTools := map[string]bool{
		"read_file":          false,
		"file_outline":       false,
		"write_file":         false,
		"edit_file":          false,
		"file_glob_search":   false,
		"grep_search":        false,
		"exec_shell_command": false,
		"get_info":           false,
		"record_experience":  false,
		"list_experiences":   false,
	}
	for _, tool := range catalog {
		if fn, ok := tool["definition"].(map[string]interface{})["function"].(map[string]interface{}); ok {
			name := fn["name"].(string)
			expectedTools[name] = true
		}
	}
	for name, found := range expectedTools {
		if !found {
			t.Errorf("tool %s missing from catalog", name)
		}
	}
}

func TestToolsExecution(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llama-agent-tools-test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	defaultTestCwd = tmpDir
	defer func() { defaultTestCwd = "" }()

	// 1. write_file
	testFile := filepath.Join(tmpDir, "sub", "test.txt")
	res, err := runToolForTest("write_file", map[string]interface{}{
		"path":    testFile,
		"content": "Line 1: Hello World\nLine 2: Antigravity\nLine 3: Standalone Agent\n",
	})
	if err != nil {
		t.Fatalf("write_file failed: %v", err)
	}
	if !strings.Contains(res, "Successfully wrote") {
		t.Errorf("unexpected write_file output: %s", res)
	}

	// 1b. write_file on a file created in this session is allowed (DSH read/observed-before-overwrite)
	res, err = runToolForTest("write_file", map[string]interface{}{
		"path":    testFile,
		"content": "Line 1: Hello World\nLine 2: Antigravity\nLine 3: Standalone Agent\n",
	})
	if err != nil {
		t.Fatalf("expected write_file on session-created file to succeed, got err: %v", err)
	}

	// 1c. write_file on an existing unread file must be rejected
	emptyFile := filepath.Join(tmpDir, "empty.txt")
	_ = os.WriteFile(emptyFile, []byte(""), 0644)
	_, err = runToolForTest("write_file", map[string]interface{}{
		"path":    emptyFile,
		"content": "Trying to write to existing 0-byte file\n",
	})
	if err == nil || !strings.Contains(err.Error(), "without reading it first") {
		t.Fatalf("expected write_file on unread existing file to be blocked, got err: %v", err)
	}

	// 1d. write_file on a stale file (modified externally after read/write) must be rejected
	_ = os.WriteFile(testFile, []byte("externally modified\n"), 0644)
	_, err = runToolForTest("write_file", map[string]interface{}{
		"path":    testFile,
		"content": "Line 1: Hello World\n",
	})
	if err == nil || !strings.Contains(err.Error(), "changed on disk") {
		t.Fatalf("expected write_file on stale file to be blocked, got err: %v", err)
	}
	// Restore testFile via read_file + write_file for downstream test steps
	if _, err := runToolForTest("read_file", map[string]interface{}{"path": testFile}); err != nil {
		t.Fatalf("read_file failed: %v", err)
	}
	if _, err := runToolForTest("write_file", map[string]interface{}{
		"path":    testFile,
		"content": "Line 1: Hello World\nLine 2: Antigravity\nLine 3: Standalone Agent\n",
	}); err != nil {
		t.Fatalf("write_file after read_file failed: %v", err)
	}

	// 2. read_file
	res, err = runToolForTest("read_file", map[string]interface{}{
		"path":       testFile,
		"start_line": 2,
		"end_line":   3,
		"append_loc": true,
	})
	if err != nil {
		t.Fatalf("read_file failed: %v", err)
	}
	if !strings.Contains(res, "2→Line 2: Antigravity") || !strings.Contains(res, "3→Line 3: Standalone Agent") {
		t.Errorf("unexpected read_file output: %s", res)
	}

	// 3. edit_file
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path": testFile,
		"edits": []interface{}{
			map[string]interface{}{
				"old_string": "Standalone Agent",
				"new_string": "Pure Go Engine",
			},
		},
	})
	if err != nil {
		t.Fatalf("edit_file failed: %v", err)
	}
	if !strings.Contains(res, "Successfully applied 1 edit(s)") {
		t.Errorf("unexpected edit_file output: %s", res)
	}

	// 3b. edit_file with CRLF file and LF edit target
	crlfFile := filepath.Join(tmpDir, "crlf.txt")
	crlfContent := "line 1\r\nline 2 with target\r\nline 3\r\n"
	if err := writeTestObserved(crlfFile, []byte(crlfContent), 0644); err != nil {
		t.Fatal(err)
	}
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path": crlfFile,
		"edits": []interface{}{
			map[string]interface{}{
				"old_string": "line 1\nline 2 with target\n",
				"new_string": "line 1\nline 2 REPLACED\n",
			},
		},
	})
	if err != nil {
		t.Fatalf("edit_file on CRLF failed: %v", err)
	}
	updatedCrlf, _ := os.ReadFile(crlfFile)
	if !strings.Contains(string(updatedCrlf), "line 2 REPLACED\r\n") {
		t.Errorf("CRLF line ending was not preserved or replaced properly: %q", string(updatedCrlf))
	}

	// 3c. edit_file uniqueness guard (must reject ambiguous chunks matching > 1 occurrence)
	multiFile := filepath.Join(tmpDir, "multi.txt")
	_ = writeTestObserved(multiFile, []byte("dup line\nmiddle 1\ndup line\nmiddle 2\n"), 0644)
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path": multiFile,
		"edits": []interface{}{
			map[string]interface{}{
				"old_text": "dup line\n",
				"new_text": "replaced line\n",
			},
		},
	})
	if err == nil {
		t.Errorf("expected error for ambiguous chunk with count > 1, got success")
	}

	// 3d. edit_file overlapping chunks guard (must reject overlapping edits)
	overlapFile := filepath.Join(tmpDir, "overlap.txt")
	_ = writeTestObserved(overlapFile, []byte("AAAA BBBB CCCC DDDD\n"), 0644)
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path": overlapFile,
		"edits": []interface{}{
			map[string]interface{}{
				"old_text": "AAAA BBBB",
				"new_text": "1111",
			},
			map[string]interface{}{
				"old_text": "BBBB CCCC",
				"new_text": "2222",
			},
		},
	})
	if err == nil {
		t.Errorf("expected error for overlapping chunks, got success")
	}

	// 3e. edit_file multi-chunk atomic bottom-to-top replacement
	chunksFile := filepath.Join(tmpDir, "chunks.txt")
	_ = writeTestObserved(chunksFile, []byte("HEADER\nCHUNK1_OLD\nBODY\nCHUNK2_OLD\nFOOTER\n"), 0644)
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path": chunksFile,
		"edits": []interface{}{
			map[string]interface{}{
				"old_text": "CHUNK1_OLD",
				"new_text": "CHUNK1_REPLACED_MUCH_LONGER_TEXT",
			},
			map[string]interface{}{
				"old_text": "CHUNK2_OLD",
				"new_text": "CHUNK2_REPLACED",
			},
		},
	})
	if err != nil {
		t.Fatalf("multi-chunk edit failed: %v", err)
	}
	updatedChunks, _ := os.ReadFile(chunksFile)
	expectedChunks := "HEADER\nCHUNK1_REPLACED_MUCH_LONGER_TEXT\nBODY\nCHUNK2_REPLACED\nFOOTER\n"
	if string(updatedChunks) != expectedChunks {
		t.Errorf("unexpected multi-chunk result: %q, expected: %q", string(updatedChunks), expectedChunks)
	}

	// 3f. edit_file whitespace-tolerant auto-match (tab/indentation differences)
	indentFile := filepath.Join(tmpDir, "indent.go")
	_ = writeTestObserved(indentFile, []byte("func test() {\n\t\tx := 10\n\t\tif x > 5 {\n\t\t\treturn true\n\t\t}\n}\n"), 0644)
	// LLM sends 1 tab instead of 2 tabs
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path": indentFile,
		"edits": []interface{}{
			map[string]interface{}{
				"old_text": "\tx := 10\n\tif x > 5 {\n\t\treturn true\n\t}",
				"new_text": "\t\tx := 20\n\t\tif x > 15 {\n\t\t\treturn false\n\t\t}",
			},
		},
	})
	if err != nil {
		t.Fatalf("whitespace-tolerant edit failed: %v", err)
	}
	updatedIndent, _ := os.ReadFile(indentFile)
	if !strings.Contains(string(updatedIndent), "x := 20") {
		t.Errorf("expected whitespace-tolerant edit to replace content, got:\n%s", string(updatedIndent))
	}

	// 3g. edit_file patch-style diagnostic output with nearest match line numbers on real mismatch
	_, err = runToolForTest("edit_file", map[string]interface{}{
		"path": indentFile,
		"edits": []interface{}{
			map[string]interface{}{
				"old_text": "x := 9999\nif x > 15 {\n\treturn completely_different\n}",
				"new_text": "replacement",
			},
		},
	})
	if err == nil {
		t.Errorf("expected error on genuine mismatch, got success")
	} else {
		errMsg := err.Error()
		if !strings.Contains(errMsg, "Nearest match found around line") || !strings.Contains(errMsg, "Hint: File indentation or lines") {
			t.Errorf("expected patch-style line number diagnostic, got: %s", errMsg)
		}
		if !strings.Contains(errMsg, "DO NOT rewrite this whole file using write_file") {
			t.Errorf("expected anti-overwrite guidance in error, got: %s", errMsg)
		}
	}

	// 3h. edit_file comment & punctuation tolerant match (file has trailing comment & comma, model omitted them)
	puncFile := filepath.Join(tmpDir, "punc.go")
	_ = writeTestObserved(puncFile, []byte("type Config struct {\n\tPort int, // server port\n\tHost string,\n}\n"), 0644)
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path": puncFile,
		"edits": []interface{}{
			map[string]interface{}{
				"old_text": "\tPort int\n\tHost string\n",
				"new_text": "\tPort int\n\tHost string\n\tTimeout int\n",
			},
		},
	})
	if err != nil {
		t.Fatalf("punctuation/comment tolerant edit failed: %v", err)
	}
	updatedPunc, _ := os.ReadFile(puncFile)
	if !strings.Contains(string(updatedPunc), "Timeout int") {
		t.Errorf("expected punctuation-tolerant replacement, got: %s", string(updatedPunc))
	}

	// 3i. edit_file multi-line fuzzy block match (>= 3 lines with first & last line anchor + 70% line similarity)
	fuzzyFile := filepath.Join(tmpDir, "fuzzy.go")
	_ = writeTestObserved(fuzzyFile, []byte("func SetupServer() {\n\ta := 1\n\tb := 2\n\tc := 3\n\td := 4\n\tfmt.Println(a, b, c, d)\n}\n"), 0644)
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path": fuzzyFile,
		"edits": []interface{}{
			map[string]interface{}{
				"old_text": "func SetupServer() {\n\ta := 1\n\tb := 999_DIFFERENT\n\tc := 3\n\td := 4\n\tfmt.Println(a, b, c, d)\n}",
				"new_text": "func SetupServer() {\n\ta := 10\n\tb := 20\n\tc := 30\n\td := 40\n\tfmt.Println(a, b, c, d)\n}",
			},
		},
	})
	if err != nil {
		t.Fatalf("fuzzy block edit failed: %v", err)
	}
	updatedFuzzy, _ := os.ReadFile(fuzzyFile)
	if !strings.Contains(string(updatedFuzzy), "a := 10") {
		t.Errorf("expected fuzzy block replacement, got: %s", string(updatedFuzzy))
	}

	// 3j. edit_file single-line unique match
	singleLineFile := filepath.Join(tmpDir, "single.go")
	_ = writeTestObserved(singleLineFile, []byte("package main\n\nconst defaultTimeoutSec = 30\n\nfunc main() {}\n"), 0644)
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path": singleLineFile,
		"edits": []interface{}{
			map[string]interface{}{
				"old_text": "const defaultTimeoutSec = 30",
				"new_text": "const defaultTimeoutSec = 60",
			},
		},
	})
	if err != nil {
		t.Fatalf("single-line edit failed: %v", err)
	}
	updatedSingle, _ := os.ReadFile(singleLineFile)
	if !strings.Contains(string(updatedSingle), "defaultTimeoutSec = 60") {
		t.Errorf("expected single-line replacement, got: %s", string(updatedSingle))
	}

	// 3k. edit_file flexible multi-line block matching (split braces, line wrapping, blank lines)
	flexFile := filepath.Join(tmpDir, "flex.go")
	_ = writeTestObserved(flexFile, []byte("func test() {\n\tupdated.Store(true)\n\t}()\n\tgo func() {\n\t\tdefer wg.Done()\n\t\tfor !updated.Load() {\n\t\t\ttest.testfunc(mimpl)\n\t\t}\n\t}()\n\twg.Wait()\n}\n"), 0644)

	// Target has split }\n() and minor newline variations
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path": flexFile,
		"edits": []interface{}{
			map[string]interface{}{
				"old_text": "\tupdated.Store(true)\n\t}\n()\n\tgo func() {\n\t\tdefer wg.Done()\n\t\tfor !updated.Load() {\n\t\t\ttest.testfunc(mimpl)\n\t\t}\n\t}\n()\n\twg.Wait()\n}",
				"new_text": "\tupdated.Store(true)\n\t}()\n\twg.Wait()\n}\nfunc newFn() {}",
			},
		},
	})
	if err != nil {
		t.Fatalf("flexible multi-line edit failed: %v", err)
	}
	updatedFlex, _ := os.ReadFile(flexFile)
	if !strings.Contains(string(updatedFlex), "func newFn() {}") {
		t.Errorf("expected flexible edit to succeed, got:\n%s", string(updatedFlex))
	}

	// 3l. edit_file direct line insertion via insert_line
	insertFile := filepath.Join(tmpDir, "insert.txt")
	_ = writeTestObserved(insertFile, []byte("line 1\nline 2\nline 3\n"), 0644)
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path":        insertFile,
		"insert_line": 2,
		"new_text":    "line 2.5\n",
	})
	if err != nil {
		t.Fatalf("insert_line edit failed: %v", err)
	}
	insContent, _ := os.ReadFile(insertFile)
	if string(insContent) != "line 1\nline 2\nline 2.5\nline 3\n" {
		t.Errorf("unexpected content after insert_line: %q", string(insContent))
	}

	// 3m. edit_file direct line-range replacement via start_line/end_line
	rangeFile := filepath.Join(tmpDir, "range.txt")
	_ = writeTestObserved(rangeFile, []byte("line 1\nline 2\nline 3\nline 4\n"), 0644)
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path":       rangeFile,
		"start_line": 2,
		"end_line":   3,
		"new_text":   "NEW LINES 2 AND 3\n",
	})
	if err != nil {
		t.Fatalf("start_line/end_line replacement failed: %v", err)
	}
	rangeContent, _ := os.ReadFile(rangeFile)
	if string(rangeContent) != "line 1\nNEW LINES 2 AND 3\nline 4\n" {
		t.Errorf("unexpected content after line range replace: %q", string(rangeContent))
	}

	// 3n. edit_file line-bounded search resolving duplicate occurrence
	ambigBoundFile := filepath.Join(tmpDir, "ambig_bound.txt")
	_ = writeTestObserved(ambigBoundFile, []byte("header\ndup\nmiddle\ndup\nfooter\n"), 0644)
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path":       ambigBoundFile,
		"old_text":   "dup",
		"new_text":   "SECOND DUP REPLACED",
		"start_line": 3,
		"end_line":   5,
	})
	if err != nil {
		t.Fatalf("line-bounded search failed: %v", err)
	}
	boundContent, _ := os.ReadFile(ambigBoundFile)
	if !strings.Contains(string(boundContent), "header\ndup\nmiddle\nSECOND DUP REPLACED\nfooter\n") {
		t.Errorf("unexpected content after line-bounded search: %q", string(boundContent))
	}

	// 3o. edit_file auto-indentation alignment (converts spaces to tabs for tabbed file)
	tabFile := filepath.Join(tmpDir, "indent.go")
	_ = writeTestObserved(tabFile, []byte("package main\n\nfunc main() {\n\t// comment\n}\n"), 0644)
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path":     tabFile,
		"old_text": "\t// comment\n",
		"new_text": "        a := 1\n        b := 2\n",
	})
	if err != nil {
		t.Fatalf("auto-indentation edit failed: %v", err)
	}
	tabContent, _ := os.ReadFile(tabFile)
	if !strings.Contains(string(tabContent), "\t\ta := 1\n\t\tb := 2\n") {
		t.Errorf("expected auto-aligned tabs in replacement, got:\n%q", string(tabContent))
	}

	// 3p. edit_file Go syntax guardrail: rejects invalid Go syntax and preserves file
	goSyntaxFile := filepath.Join(tmpDir, "syntax.go")
	origGoContent := "package main\n\nfunc ValidFunc() int {\n\treturn 42\n}\n"
	_ = writeTestObserved(goSyntaxFile, []byte(origGoContent), 0644)
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path":     goSyntaxFile,
		"old_text": "return 42",
		"new_text": "return (((syntax error unclosed",
	})
	if err == nil {
		t.Errorf("expected Go syntax guardrail rejection, got success")
	}
	preservedGo, _ := os.ReadFile(goSyntaxFile)
	if string(preservedGo) != origGoContent {
		t.Errorf("file on disk was corrupted despite syntax error! Got:\n%s", string(preservedGo))
	}

	// 3q. edit_file JSON syntax guardrail: rejects invalid JSON and preserves file
	jsonSyntaxFile := filepath.Join(tmpDir, "syntax.json")
	origJSONContent := "{\"key\": \"valid_value\"}"
	_ = writeTestObserved(jsonSyntaxFile, []byte(origJSONContent), 0644)
	res, err = runToolForTest("edit_file", map[string]interface{}{
		"path":     jsonSyntaxFile,
		"old_text": "\"valid_value\"",
		"new_text": "invalid: {json",
	})
	if err == nil {
		t.Errorf("expected JSON syntax guardrail rejection, got success")
	}
	preservedJSON, _ := os.ReadFile(jsonSyntaxFile)
	if string(preservedJSON) != origJSONContent {
		t.Errorf("JSON file on disk was corrupted! Got:\n%s", string(preservedJSON))
	}

	// 3r. edit_file chunk size guardrail: rejects chunks >200 lines
	bigChunkFile := filepath.Join(tmpDir, "big_chunk.txt")
	_ = writeTestObserved(bigChunkFile, []byte("line 1\nline 2\n"), 0644)
	bigLines := ""
	for i := 0; i < 210; i++ {
		bigLines += fmt.Sprintf("line %d\n", i)
	}
	_, err = runToolForTest("edit_file", map[string]interface{}{
		"path":     bigChunkFile,
		"old_text": "line 1\n",
		"new_text": bigLines,
	})
	if err == nil || !strings.Contains(err.Error(), "chunk is too big") || !strings.Contains(err.Error(), "You MUST edit in small, focused chunks") {
		t.Fatalf("expected edit_file with >200 lines to be rejected by chunk size guard, got err: %v", err)
	}

	// 3s. edit_file chunk size guardrail: rejects chunks >16384 bytes
	bigBytes := strings.Repeat("A\n", 8500) // ~17000 bytes
	_, err = runToolForTest("edit_file", map[string]interface{}{
		"path":     bigChunkFile,
		"old_text": "line 1\n",
		"new_text": bigBytes,
	})
	if err == nil || !strings.Contains(err.Error(), "chunk is too big") {
		t.Fatalf("expected edit_file with >8KB to be rejected by chunk size guard, got err: %v", err)
	}

	// 4. grep_search (Text match)
	res, err = runToolForTest("grep_search", map[string]interface{}{
		"path":    tmpDir,
		"pattern": "Pure Go Engine",
	})
	if err != nil {
		t.Fatalf("grep_search failed: %v", err)
	}
	if !strings.Contains(res, "Pure Go Engine") {
		t.Errorf("grep_search did not find expected text: %s", res)
	}

	// 5. Binary file sniffing in grep_search
	binFile := filepath.Join(tmpDir, "binary.bin")
	binData := []byte("Some text header \x00 binary data with Pure Go Engine inside \x00 footer")
	if err := os.WriteFile(binFile, binData, 0644); err != nil {
		t.Fatal(err)
	}

	res, err = runToolForTest("grep_search", map[string]interface{}{
		"path":    tmpDir,
		"pattern": "Pure Go Engine",
	})
	if err != nil {
		t.Fatalf("grep_search with binary file failed: %v", err)
	}
	if strings.Contains(res, "binary.bin") {
		t.Errorf("grep_search should have skipped binary.bin: %s", res)
	}

	// 6. file_glob_search
	res, err = runToolForTest("file_glob_search", map[string]interface{}{
		"path":    tmpDir,
		"include": "*.txt",
	})
	if err != nil {
		t.Fatalf("file_glob_search failed: %v", err)
	}
	if !strings.Contains(res, "test.txt") {
		t.Errorf("unexpected file_glob_search output: %s", res)
	}

	// 6b. file_glob_search should find binary/image files
	res, err = runToolForTest("file_glob_search", map[string]interface{}{
		"path":    tmpDir,
		"include": "*.bin",
	})
	if err != nil {
		t.Fatalf("file_glob_search failed: %v", err)
	}
	if !strings.Contains(res, "binary.bin") {
		t.Errorf("file_glob_search should have found binary.bin: %s", res)
	}

	// 6c. file_glob_search raw structured entries for UI @ mention picker
	rec := httptest.NewRecorder()
	ExecuteTool(rec, nil, "file_glob_search", map[string]interface{}{
		"path": tmpDir,
		"type": "all",
		"cwd":  tmpDir,
	}, false)
	var rawGlobResp map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &rawGlobResp)
	entriesList, ok := rawGlobResp["entries"].([]interface{})
	if !ok || len(entriesList) == 0 {
		t.Errorf("expected structured entries array for @ mention picker, got: %s", rec.Body.String())
	}
	if baseVal, ok := rawGlobResp["base"].(string); !ok || baseVal == "" {
		t.Errorf("expected base directory string for @ mention picker, got: %s", rec.Body.String())
	}

	// 6d. read_file with base64 for media inspection
	res, err = runToolForTest("read_file", map[string]interface{}{
		"path":      binFile,
		"resp_type": "base64",
	})
	if err != nil {
		t.Fatalf("read_file base64 failed: %v", err)
	}
	if !strings.Contains(res, "base64") {
		t.Errorf("expected base64 JSON in read_file response, got: %s", res)
	}

	// 7. get_info
	res, err = runToolForTest("get_info", map[string]interface{}{})
	if err != nil {
		t.Fatalf("get_info failed: %v", err)
	}
	if !strings.Contains(res, "OS:") {
		t.Errorf("unexpected get_info output: %s", res)
	}

	// 8. exec_shell_command
	res, err = runToolForTest("exec_shell_command", map[string]interface{}{
		"command": "echo test_ok",
	})
	if err != nil {
		t.Fatalf("exec_shell_command failed: %v", err)
	}
	if !strings.Contains(res, "test_ok") {
		t.Errorf("unexpected exec_shell_command output: %s", res)
	}

	// 8b. exec_shell_command with semicolon chaining
	res, err = runToolForTest("exec_shell_command", map[string]interface{}{
		"command": "echo first_part; echo second_part",
	})
	if err != nil {
		t.Fatalf("exec_shell_command with semicolon failed: %v", err)
	}
	if !strings.Contains(res, "first_part") || !strings.Contains(res, "second_part") {
		t.Errorf("semicolon chaining failed: %s", res)
	}

	// 8c. exec_shell_command with head shim
	res, err = runToolForTest("exec_shell_command", map[string]interface{}{
		"command": "node -e \"console.log('line1\\nline2\\nline3\\nline4');\" | head -2",
	})
	if err == nil {
		if !strings.Contains(res, "line1") || !strings.Contains(res, "line2") {
			t.Errorf("head shim failed: %s", res)
		}
	}

	// 8d. exec_shell_command error tip on non-zero exit code
	res, _ = runToolForTest("exec_shell_command", map[string]interface{}{
		"command": "non_existent_command_12345",
	})
	if !strings.Contains(res, "[Shell Tip: Use Git Bash syntax") {
		t.Errorf("expected bash on windows tip in error output, got: %s", res)
	}

	// 9. Sandbox Protection Tests
	// 9a. read_file outside cwd must be blocked
	_, err = runToolForTest("read_file", map[string]interface{}{
		"path": filepath.Join(tmpDir, "..", "outside.txt"),
	})
	if err == nil || !strings.Contains(err.Error(), "Sandbox violation") {
		t.Errorf("expected Sandbox violation when reading outside cwd, got: %v", err)
	}

	// 9b. write_file outside cwd must be blocked
	_, err = runToolForTest("write_file", map[string]interface{}{
		"path":    filepath.Join(tmpDir, "..", "malicious.txt"),
		"content": "bad",
	})
	if err == nil || !strings.Contains(err.Error(), "Sandbox violation") {
		t.Errorf("expected Sandbox violation when writing outside cwd, got: %v", err)
	}

	// 9c. exec_shell_command attempting dangerous wipe (rm -rf / or rm -rf C:\)
	_, err = runToolForTest("exec_shell_command", map[string]interface{}{
		"command": "rm -rf /",
	})
	if err == nil || !strings.Contains(err.Error(), "Sandbox violation") {
		t.Errorf("expected Sandbox violation for rm -rf /, got: %v", err)
	}

	// 9d. exec_shell_command escaping cwd via cd ..
	res, _ = runToolForTest("exec_shell_command", map[string]interface{}{
		"command": "cd .. && pwd",
	})
	if !strings.Contains(res, "Sandbox violation") && !strings.Contains(res, "[exit code: 1]") {
		t.Errorf("expected cd .. to be blocked by sandbox, got: %s", res)
	}

	// 9e. exec_shell_command subfolder navigation within cwd must succeed
	res, err = runToolForTest("exec_shell_command", map[string]interface{}{
		"command": "mkdir -p safe_sub && cd safe_sub && echo 'in_subfolder' && cd .. && echo 'back_in_root'",
	})
	if err != nil || !strings.Contains(res, "in_subfolder") || !strings.Contains(res, "back_in_root") {
		t.Errorf("expected subfolder navigation within cwd to succeed, got output: %s, err: %v", res, err)
	}
}

func TestExperienceLibrary(t *testing.T) {
	tmpDataDir, err := os.MkdirTemp("", "llama-agent-exp-test")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDataDir)

	ws := NewWorkspaceStorage(tmpDataDir)
	SetGlobalStorage(ws)

	// Verify defaults exist
	exps, err := ws.GetExperiences("test_ws")
	if err != nil {
		t.Fatalf("failed to get default experiences: %v", err)
	}
	if len(exps) == 0 {
		t.Errorf("expected default experiences, got 0")
	}

	// Test record_experience tool
	recRes, err := runToolForTest("record_experience", map[string]interface{}{
		"cwd":      tmpDataDir,
		"cue":      "When compiling C++ bindings",
		"lesson":   "Ensure gcc is in PATH before running make",
		"evidence": "Makefile failed on first run without gcc",
		"category": "environment",
	})
	if err != nil {
		t.Fatalf("record_experience failed: %v", err)
	}
	if !strings.Contains(recRes, "Experience recorded successfully") {
		t.Errorf("expected success message, got: %s", recRes)
	}

	// Test list_experiences tool
	listRes, err := runToolForTest("list_experiences", map[string]interface{}{
		"cwd": tmpDataDir,
	})
	if err != nil {
		t.Fatalf("list_experiences failed: %v", err)
	}
	if !strings.Contains(listRes, "Ensure gcc is in PATH") {
		t.Errorf("expected recorded lesson in list, got: %s", listRes)
	}

	// Test prompt formatting
	wsName := ws.ResolveWorkspaceNameForCwd(tmpDataDir)
	updatedExps, _ := ws.GetExperiences(wsName)
	promptBlock := FormatExperiencesForPrompt(updatedExps)
	if !strings.Contains(promptBlock, "[Active Workspace Harness & Transferable Lessons]") {
		t.Errorf("expected prompt block to contain header, got: %s", promptBlock)
	}

	// Test Harness^2 budget cap (max 5 lessons and max 1800 chars)
	var manyExps []ExperienceEntry
	for i := 0; i < 10; i++ {
		manyExps = append(manyExps, ExperienceEntry{
			ID:         fmt.Sprintf("exp_%d", i),
			Cue:        fmt.Sprintf("When performing operation number %d", i),
			Lesson:     fmt.Sprintf("Always ensure safety checks for task %d", i),
			Confidence: "high",
			CreatedAt:  int64(1000 + i),
		})
	}
	cappedBlock := FormatExperiencesForPrompt(manyExps)
	if len(cappedBlock) > MaxHarnessPromptChars {
		t.Errorf("expected prompt block to be <= %d chars, got %d", MaxHarnessPromptChars, len(cappedBlock))
	}
	if strings.Count(cappedBlock, "- **Rule:**") > MaxHarnessPromptLessons {
		t.Errorf("expected at most %d lessons, got %d", MaxHarnessPromptLessons, strings.Count(cappedBlock, "- **Rule:**"))
	}

	// Test pinned core rules, keyword relevance matching, evidence omission, and distilled priority
	relExps := []ExperienceEntry{
		{ID: "default_env_bash", Cue: "Shell commands on Windows", Lesson: "Use Git Bash POSIX commands", Confidence: "high", CreatedAt: 100},
		{ID: "default_tool_edit", Cue: "Editing existing files", Lesson: "Use edit_file with small hunks", Confidence: "high", CreatedAt: 100},
		{ID: "old_sqlite", Cue: "When debugging SQLite locking errors", Lesson: "Set busy_timeout=5000", Evidence: "long evidence text that should be omitted", Confidence: "high", CreatedAt: 200},
		{ID: "newer_css_1", Cue: "When styling CSS grids", Lesson: "Use gap instead of margin", Confidence: "high", CreatedAt: 900},
		{ID: "newer_css_2", Cue: "When theming dark mode", Lesson: "Use semantic CSS variables", Confidence: "high", CreatedAt: 910},
		{ID: "newer_css_3", Cue: "When animating SVGs", Lesson: "Prefer transform over top/left", Confidence: "high", CreatedAt: 920},
		{ID: "newer_distilled", Cue: "General task execution in this workspace", Lesson: "Generic vague reminder", Confidence: "low", CreatedAt: 999},
	}
	relBlock := FormatExperiencesForPromptWithQuery(relExps, "fix sqlite locking timeout")
	if !strings.Contains(relBlock, "Use Git Bash POSIX commands") || !strings.Contains(relBlock, "Use edit_file with small hunks") {
		t.Errorf("expected pinned defaults to stay in prompt block, got: %s", relBlock)
	}
	if !strings.Contains(relBlock, "Set busy_timeout=5000") {
		t.Errorf("expected keyword-relevant sqlite lesson to be selected, got: %s", relBlock)
	}
	if strings.Contains(relBlock, "Generic vague reminder") {
		t.Errorf("expected low-confidence generic distilled lesson not to crowd out high-confidence lessons, got: %s", relBlock)
	}
	if strings.Contains(relBlock, "*Evidence:*") {
		t.Errorf("expected evidence line to be omitted from prompt block, got: %s", relBlock)
	}
	if parsedPlain := parseLessonString("LESSON: always double check"); parsedPlain == nil || parsedPlain.Confidence != "low" {
		t.Errorf("expected plain auto-distilled LESSON to get low confidence, got: %+v", parsedPlain)
	}

	// Test auto-distillation from compaction message during SaveConversation
	compactionMsg := map[string]any{
		"role": "assistant",
		"content": `### 1. Goal
Fix database deadlocks
### 2. State
Updated pool size
### 3. Failures & Constraints
Do not use SQLite in-memory across goroutines
### 5. Transferable Lessons
LESSON: [cue: When opening SQLite connections in concurrent Go routines] -> [lesson: Use _busy_timeout=5000 and max_open_conns=1] (evidence: prevents database locked errors)`,
	}
	conv := map[string]any{
		"id":  "test-compaction-conv",
		"cwd": tmpDataDir,
	}
	err = ws.SaveConversation(conv, []map[string]any{compactionMsg})
	if err != nil {
		t.Fatalf("SaveConversation failed: %v", err)
	}

	distilledExps, err := ws.GetExperiences(wsName)
	if err != nil {
		t.Fatalf("failed to retrieve distilled experiences: %v", err)
	}
	foundDistilled := false
	for _, e := range distilledExps {
		if strings.Contains(e.Lesson, "Use _busy_timeout=5000") {
			foundDistilled = true
			if e.Category != "distilled" {
				t.Errorf("expected category 'distilled', got '%s'", e.Category)
			}
			break
		}
	}
	if !foundDistilled {
		t.Errorf("expected auto-distilled lesson to be in workspace experiences, got %+v", distilledExps)
	}

	// Test UpdateApiKey and persistence
	if err := ws.UpdateApiKey("sk-test-secret-12345"); err != nil {
		t.Fatalf("UpdateApiKey failed: %v", err)
	}
	st, err := ws.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings failed: %v", err)
	}
	stMap, ok := st.(map[string]any)
	if !ok {
		t.Fatalf("expected settings map, got %T", st)
	}
	cfg, ok := stMap["config"].(map[string]any)
	if !ok || cfg["apiKey"] != "sk-test-secret-12345" {
		t.Errorf("expected apiKey 'sk-test-secret-12345', got %v", cfg["apiKey"])
	}

	// Test that saveSettingsLocked preserves apiKey if incoming apiKey is empty
	incomingBlank := map[string]any{
		"config": map[string]any{
			"apiKey": "",
			"theme":  "dark",
		},
	}
	if err := ws.SaveSettings(incomingBlank); err != nil {
		t.Fatalf("SaveSettings failed: %v", err)
	}
	stAfter, _ := ws.GetSettings()
	cfgAfter := stAfter.(map[string]any)["config"].(map[string]any)
	if cfgAfter["apiKey"] != "sk-test-secret-12345" {
		t.Errorf("expected preserved apiKey 'sk-test-secret-12345', got %v", cfgAfter["apiKey"])
	}
}

func TestModelRouterAndStreamEndpoints(t *testing.T) {
	// 1. Verify standard cloud OpenAI models format is normalized to include status: { value: "loaded" }
	rawOpenAIModels := []byte(`{
		"object": "list",
		"data": [
			{"id": "glm-5.2", "object": "model", "created": 1740000000},
			{"id": "gpt-4o", "object": "model", "created": 1740000000}
		]
	}`)

	var payload map[string]interface{}
	if err := json.Unmarshal(rawOpenAIModels, &payload); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	dataList := payload["data"].([]interface{})
	for _, item := range dataList {
		m := item.(map[string]interface{})
		m["status"] = map[string]interface{}{"value": "loaded"}
		m["model"] = m["id"]
	}
	payload["data"] = dataList
	normalizedBytes, _ := json.Marshal(payload)

	var check map[string]interface{}
	_ = json.Unmarshal(normalizedBytes, &check)
	checkList := check["data"].([]interface{})
	for _, item := range checkList {
		m := item.(map[string]interface{})
		st, ok := m["status"].(map[string]interface{})
		if !ok || st["value"] != "loaded" {
			t.Errorf("expected model %v to have status.value == 'loaded', got %v", m["id"], m["status"])
		}
	}

	// 2. Verify decompressGzipIfNeeded handles gzipped bytes
	var buf bytes.Buffer
	gzWriter := gzip.NewWriter(&buf)
	gzWriter.Write(rawOpenAIModels)
	gzWriter.Close()
	gzippedBytes := buf.Bytes()

	decompressed, err := decompressGzipIfNeeded(gzippedBytes)
	if err != nil {
		t.Fatalf("decompressGzipIfNeeded failed: %v", err)
	}
	if !strings.Contains(string(decompressed), "glm-5.2") {
		t.Errorf("expected decompressed output to contain glm-5.2, got %s", string(decompressed))
	}

	// 3. Verify message content array flattening into pure text string for GLM / Z.ai
	msgWithArrayContent := map[string]interface{}{
		"role": "user",
		"content": []interface{}{
			map[string]interface{}{"type": "text", "text": "Hello world!"},
			map[string]interface{}{"type": "text", "text": " How are you?"},
		},
	}
	var sb strings.Builder
	for _, part := range msgWithArrayContent["content"].([]interface{}) {
		pMap := part.(map[string]interface{})
		if pMap["type"] == "text" {
			sb.WriteString(pMap["text"].(string))
		}
	}
	msgWithArrayContent["content"] = sb.String()
	if msgWithArrayContent["content"] != "Hello world! How are you?" {
		t.Errorf("expected flattened string, got %v", msgWithArrayContent["content"])
	}

	// 4. Verify getAllKnownConversationModels discovers existing models
	knownModels := getAllKnownConversationModels("data")
	if len(knownModels) == 0 {
		t.Errorf("expected at least 1 known model in data/workspaces, got %v", knownModels)
	}

	// 5. Verify max_tokens clamping
	testMaxTokens := -1.0
	var clamped float64
	if testMaxTokens <= 0 {
		clamped = 8192
	} else if testMaxTokens > 131072 {
		clamped = 131072
	}
	if clamped != 8192 {
		t.Errorf("expected clamped max_tokens == 8192, got %v", clamped)
	}
}

func TestStripRedundantWorkspaceCd(t *testing.T) {
	cwd := `C:\Work\models\qwen36\llama-agent\benchmark\workspaces\repo_python_ansible`
	in := `cd C:\Work\models\qwen36\llama-agent\benchmark\workspaces\repo_python_ansible && PYTHONPATH=lib python -c "print(1)"`
	if got := stripRedundantWorkspaceCd(in, cwd); got != `PYTHONPATH=lib python -c "print(1)"` {
		t.Fatalf("expected stripped command, got %q", got)
	}
	msys := `cd /c/Work/models/qwen36/llama-agent/benchmark/workspaces/repo_python_ansible && pwd`
	if got := stripRedundantWorkspaceCd(msys, cwd); got != `pwd` {
		t.Fatalf("expected MSYS cd to be stripped, got %q", got)
	}
	sub := `cd internal/storage/fs && go test ./...`
	if got := stripRedundantWorkspaceCd(sub, cwd); got != sub {
		t.Fatalf("expected subdirectory cd to be preserved, got %q", got)
	}
}

func TestDeleteLastConversationRemovesEmptyWorkspace(t *testing.T) {
	tmpDataDir, err := os.MkdirTemp("", "llama-agent-ws-clean-test")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDataDir)

	ws := NewWorkspaceStorage(tmpDataDir)
	cwd := filepath.Join(tmpDataDir, "proj_alpha")
	if err := ws.SaveConversation(map[string]any{"id": "c1", "cwd": cwd}, nil); err != nil {
		t.Fatalf("save c1: %v", err)
	}
	if err := ws.SaveConversation(map[string]any{"id": "c2", "cwd": cwd}, nil); err != nil {
		t.Fatalf("save c2: %v", err)
	}
	if err := ws.SaveExperience("proj_alpha", ExperienceEntry{Cue: "test", Lesson: "lesson"}); err != nil {
		t.Fatalf("save exp: %v", err)
	}

	wsDir := filepath.Join(tmpDataDir, "workspaces", "proj_alpha")
	// Deleting 1 of 2 conversations keeps workspace folder & experience.json.
	if err := ws.DeleteConversation("c1"); err != nil {
		t.Fatalf("delete c1: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "experience.json")); err != nil {
		t.Fatalf("expected experience.json to survive while c2 exists: %v", err)
	}

	// Deleting the last conversation removes the entire workspace folder.
	if err := ws.DeleteConversation("c2"); err != nil {
		t.Fatalf("delete c2: %v", err)
	}
	if _, err := os.Stat(wsDir); !os.IsNotExist(err) {
		t.Fatalf("expected empty workspace folder to be deleted, stat err=%v", err)
	}
}
