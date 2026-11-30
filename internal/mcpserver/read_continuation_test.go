package mcpserver

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/service"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The Next call printed by read is fed back unchanged through the real MCP
// handler, Service and Git store, and finishes the requested range.
func TestReadNextCallRoundTrip(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bare, err := gitstore.RepositoryDir(root, "org/repo")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(bare, 0750); err != nil {
		t.Fatal(err)
	}
	git := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"--git-dir=" + bare}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_INDEX_FILE="+filepath.Join(root, "index"), "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.test", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.test")
		cmd.Stdin = strings.NewReader(input)
		data, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, data)
		}
		return strings.TrimSpace(string(data))
	}
	git("", "init", "--bare")
	var long strings.Builder
	for n := 1; n <= 2600; n++ {
		fmt.Fprintf(&long, "row %d\n", n)
	}
	// Paths reject backslashes (see ValidatePath); the hint encoding of those
	// is covered in TestReadTextGivesNextCall.
	odd := `dir/"q" 'x' 中文🙂.txt`
	for path, entry := range map[string][2]string{"long.txt": {"100644", long.String()}, odd: {"100644", long.String()}, "alias.txt": {"120000", "long.txt"}} {
		oid := git(entry[1], "hash-object", "-w", "--stdin")
		git("", "update-index", "--add", "--cacheinfo", entry[0]+","+oid+","+path)
	}
	sha := git("", "commit-tree", git("", "write-tree"), "-m", "fixture")
	git("", "update-ref", "refs/heads/main", sha)
	store, err := gitstore.New(root)
	if err != nil {
		t.Fatal(err)
	}
	s := &service.Service{Root: root, Git: store, DB: pluginWireStore{repo: control.Repository{Name: "org/repo", Enabled: true, Policy: control.Policy{Branches: []string{"main"}}, Heads: map[string]string{"main": sha}, Versions: []control.Version{{Commit: sha, Generation: 1}}}}}
	session, ctx := connectTest(t, New(s))
	read := func(args map[string]any) string {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "read", Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("read %v: %v %+v", args, err, res)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
	for _, tc := range []struct{ path, canonical string }{{"alias.txt", "long.txt"}, {odd, odd}} {
		first := read(map[string]any{"repo": "org/repo", "revision": "main", "path": tc.path, "end_line": 2600, "plugins": []any{}})
		if !strings.Contains(first, "2000: row 2000\n") || strings.Contains(first, "2001: ") {
			t.Fatalf("%s first page:\n%.300s", tc.path, first)
		}
		args := hintArgs(t, first, "Next call:")
		if args["path"] != tc.canonical || args["revision"] != sha || args["start_line"] != float64(2001) || args["end_line"] != float64(2600) || fmt.Sprint(args["plugins"]) != "[]" {
			t.Fatal(args)
		}
		raw, _ := json.Marshal(args)
		var again map[string]any
		_ = json.Unmarshal(raw, &again)
		rest := read(again)
		if !strings.Contains(rest, "2001: row 2001\n") || !strings.Contains(rest, "2600: row 2600\n") || strings.Contains(rest, "Next call") || strings.Contains(rest, "continues") {
			t.Fatalf("%s continuation:\n%.300s", tc.path, rest)
		}
	}
	// An omitted end reads 500 lines and only notes where the file continues.
	if text := read(map[string]any{"repo": "org/repo", "path": "long.txt"}); !strings.Contains(text, "500: row 500\n") || strings.Contains(text, "501: ") || strings.Contains(text, "Next call") || !strings.Contains(text, "continues from line 501") {
		t.Fatalf("default range:\n%.300s", text)
	}
}
