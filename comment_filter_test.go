package main

import (
	"strings"
	"testing"
)

func TestStripCodeComments_GoPreservesStringsURLsAndDirectives(t *testing.T) {
	src := `//go:build windows
// +build windows

package main

// regular comment should be removed
/* block comment
   spanning lines */
func fetch() string {
	url := "https://example.com/api/v1" // inline comment
	raw := ` + "`http://127.0.0.1:8080 // not a comment`" + `
	return url + raw
}
`
	got := stripCodeComments("main.go", src)
	if !strings.Contains(got, "//go:build windows") {
		t.Fatalf("expected //go:build directive preserved, got:\n%s", got)
	}
	if !strings.Contains(got, "// +build windows") {
		t.Fatalf("expected // +build directive preserved, got:\n%s", got)
	}
	if !strings.Contains(got, `"https://example.com/api/v1"`) {
		t.Fatalf("expected https:// URL preserved, got:\n%s", got)
	}
	if !strings.Contains(got, "`http://127.0.0.1:8080 // not a comment`") {
		t.Fatalf("expected raw string preserved, got:\n%s", got)
	}
	if strings.Contains(got, "regular comment") || strings.Contains(got, "block comment") || strings.Contains(got, "inline comment") {
		t.Fatalf("expected comments stripped, got:\n%s", got)
	}
}

func TestStripCodeComments_JSTSPreservesURLsRegexAndTemplates(t *testing.T) {
	src := `// Top comment
/**
 * JSDoc comment
 */
const api = "https://api.example.com/v1"; // trailing comment
const tpl = ` + "`https://${host}/path`" + `;
const re = /https?:\/\/[^/\s]+/gi; // regex with //
const div = a / b; // division
`
	got := stripCodeComments("app.ts", src)
	if !strings.Contains(got, `"https://api.example.com/v1"`) {
		t.Fatalf("expected URL string preserved, got:\n%s", got)
	}
	if !strings.Contains(got, "`https://${host}/path`") {
		t.Fatalf("expected template literal preserved, got:\n%s", got)
	}
	if !strings.Contains(got, `/https?:\/\/[^/\s]+/gi;`) {
		t.Fatalf("expected regex literal preserved, got:\n%s", got)
	}
	if !strings.Contains(got, `const div = a / b;`) {
		t.Fatalf("expected division preserved, got:\n%s", got)
	}
	if strings.Contains(got, "Top comment") || strings.Contains(got, "JSDoc") || strings.Contains(got, "trailing comment") || strings.Contains(got, "regex with") {
		t.Fatalf("expected comments stripped, got:\n%s", got)
	}
}

func TestStripCodeComments_HTMLScriptStyleAndImportMap(t *testing.T) {
	src := `<!DOCTYPE html>
<html>
<!-- page comment -->
<head>
<style>
/* css comment */
body { background: #112233 url(https://cdn.example.com/bg.png); }
</style>
<script type="importmap">
{
  "imports": {
    "three": "https://unpkg.com/three@0.160.0/build/three.module.js"
  }
}
</script>
</head>
<body>
<script type="module">
// init scene
const endpoint = "https://example.com"; /* inline */
</script>
</body>
</html>
`
	got := stripCodeComments("game.html", src)
	if !strings.Contains(got, "<!DOCTYPE html>") {
		t.Fatalf("expected DOCTYPE preserved, got:\n%s", got)
	}
	if !strings.Contains(got, "background: #112233 url(https://cdn.example.com/bg.png);") {
		t.Fatalf("expected CSS url(https://...) and #hex preserved, got:\n%s", got)
	}
	if !strings.Contains(got, `"https://unpkg.com/three@0.160.0/build/three.module.js"`) {
		t.Fatalf("expected importmap URL preserved, got:\n%s", got)
	}
	if !strings.Contains(got, `const endpoint = "https://example.com";`) {
		t.Fatalf("expected script URL preserved, got:\n%s", got)
	}
	if strings.Contains(got, "page comment") || strings.Contains(got, "css comment") || strings.Contains(got, "init scene") || strings.Contains(got, "inline") {
		t.Fatalf("expected HTML/CSS/JS comments stripped, got:\n%s", got)
	}
}

func TestStripCodeComments_PythonPreservesShebangStringsAndStripsDocstrings(t *testing.T) {
	src := `#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Module docstring to strip."""

# normal comment
def greet(name: str) -> str:
    """Function docstring."""
    url = "https://example.com/#section"  # inline comment
    msg = """Multiline value
# not a comment"""
    return f"{url} {msg} {name}"
`
	got := stripCodeComments("script.py", src)
	if !strings.Contains(got, "#!/usr/bin/env python3") {
		t.Fatalf("expected shebang preserved, got:\n%s", got)
	}
	if !strings.Contains(got, "# -*- coding: utf-8 -*-") {
		t.Fatalf("expected encoding cookie preserved, got:\n%s", got)
	}
	if !strings.Contains(got, `"https://example.com/#section"`) {
		t.Fatalf("expected URL with # preserved, got:\n%s", got)
	}
	if !strings.Contains(got, "# not a comment") {
		t.Fatalf("expected # inside triple-quoted string value preserved, got:\n%s", got)
	}
	if strings.Contains(got, "Module docstring") || strings.Contains(got, "Function docstring") || strings.Contains(got, "normal comment") || strings.Contains(got, "inline comment") {
		t.Fatalf("expected comments and docstrings stripped, got:\n%s", got)
	}
}

func TestStripCodeComments_ShellPreservesSpecialVarsAndShebang(t *testing.T) {
	src := `#!/usr/bin/env bash
# comment line
count=$#
len=${#MY_VAR}
echo "https://example.com/#anchor" # trailing comment
`
	got := stripCodeComments("run.sh", src)
	if !strings.Contains(got, "#!/usr/bin/env bash") || !strings.Contains(got, "count=$#") || !strings.Contains(got, "len=${#MY_VAR}") || !strings.Contains(got, `"https://example.com/#anchor"`) {
		t.Fatalf("expected shell special vars and URL preserved, got:\n%s", got)
	}
	if strings.Contains(got, "comment line") || strings.Contains(got, "trailing comment") {
		t.Fatalf("expected shell comments stripped, got:\n%s", got)
	}
}

func TestStripCodeComments_SkipsMarkdownAndText(t *testing.T) {
	md := "# Heading\n<!-- note -->\nhttps://example.com\n"
	if got := stripCodeComments("README.md", md); got != md {
		t.Fatalf("expected markdown untouched, got:\n%s", got)
	}
}
