package main

import (
	"strings"
	"testing"
)

func TestBuildFileOutlineMultiLanguage(t *testing.T) {
	t.Run("Go", func(t *testing.T) {
		src := `package main

type Server struct {
	Port int
}

func (s *Server) Start() error {
	return nil
}
`
		out := buildFileOutline("server.go", src)
		if !strings.Contains(out, "struct") || !strings.Contains(out, "Server") {
			t.Fatalf("expected struct Server in Go outline, got:\n%s", out)
		}
		if !strings.Contains(out, "(*Server) Start()") {
			t.Fatalf("expected (*Server) Start() in Go outline, got:\n%s", out)
		}
	})

	t.Run("Python", func(t *testing.T) {
		src := `class MountParser:
    def parse(self, line):
        return line

async def run_mount():
    pass
`
		out := buildFileOutline("mount_facts.py", src)
		if !strings.Contains(out, "L1-3") || !strings.Contains(out, "MountParser") {
			t.Fatalf("expected L1-3 MountParser in Python outline, got:\n%s", out)
		}
		if !strings.Contains(out, "async def") || !strings.Contains(out, "run_mount()") {
			t.Fatalf("expected async def run_mount() in Python outline, got:\n%s", out)
		}
	})

	t.Run("JavaScript/TypeScript", func(t *testing.T) {
		src := `export class CoverManager {
	async removeCover(id: string) {
		return true;
	}
}

export const helper = (x: number) => {
	return x + 1;
};
`
		out := buildFileOutline("cover.ts", src)
		if !strings.Contains(out, "L1-5") || !strings.Contains(out, "CoverManager") {
			t.Fatalf("expected L1-5 CoverManager in TS outline, got:\n%s", out)
		}
		if !strings.Contains(out, "removeCover()") || !strings.Contains(out, "helper()") {
			t.Fatalf("expected removeCover() and helper() in TS outline, got:\n%s", out)
		}
	})

	t.Run("MarkdownAndYAML", func(t *testing.T) {
		md := "# Title\n\n```bash\n# comment\n```\n\n## Details\n"
		mdOut := buildFileOutline("README.md", md)
		if !strings.Contains(mdOut, "L1") || !strings.Contains(mdOut, "Title") || !strings.Contains(mdOut, "Details") {
			t.Fatalf("unexpected Markdown outline:\n%s", mdOut)
		}
		if strings.Contains(mdOut, "comment") {
			t.Fatalf("code fence comment should not be parsed as heading:\n%s", mdOut)
		}

		yml := "name: app\njobs:\n  build:\n    runs-on: windows\n"
		ymlOut := buildFileOutline("ci.yml", yml)
		if !strings.Contains(ymlOut, "name") || !strings.Contains(ymlOut, "jobs") {
			t.Fatalf("unexpected YAML outline:\n%s", ymlOut)
		}
	})
}
