package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/service"
	"github.com/context4ai/sourcegraph/internal/wasmplugin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestReadReadableWirePreservesRawContent(t *testing.T) {
	raw := "第一行\r\n\"quoted\" \\ path\n🙂 tail"
	file := gitstore.File{Path: "src/中文.go", Commit: strings.Repeat("a", 40), BlobOID: strings.Repeat("b", 40), Kind: "file", Encoding: "utf-8", Content: raw, ReturnedStartLine: ptr(7), ReturnedEndLine: ptr(9), NextStartLine: ptr(10), HasMore: ptr(true)}
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	register(server, "read", "test", func(context.Context, readInput) (any, error) { return file, nil })
	session, ctx := connectTest(t, mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "read", Arguments: map[string]any{"repo": "org/repo", "revision": file.Commit, "path": file.Path, "start_line": 7, "end_line": 9}})
	if err != nil || result.IsError {
		t.Fatalf("read: %v %#v", err, result)
	}
	if result.StructuredContent != nil {
		t.Fatal("unexpected structured output")
	}

	text := result.Content[0].(*mcp.TextContent).Text
	for _, want := range []string{"org/repo", file.Commit, file.Path, "7: 第一行\r\n", "8: \"quoted\" \\ path\n", "9: 🙂 tail\n", "NextStartLine: 10"} {
		if !strings.Contains(text, want) {
			t.Errorf("read view missing %q", want)
		}
	}
	if strings.Contains(text, "10: ") {
		t.Fatal("invented trailing line")
	}
}

func TestReadViewEmptyLFSAndLimits(t *testing.T) {
	empty := readText(readHint{repo: "org/repo"}, gitstore.File{Path: "empty", HasMore: ptr(false)})
	if strings.Contains(empty, "1: ") || !strings.Contains(empty, "No text lines") {
		t.Fatal(empty)
	}
	lfs := readText(readHint{repo: "org/repo"}, gitstore.File{Path: "asset", IsLFSPointer: true, Content: "pointer\n", ReturnedStartLine: ptr(1), ReturnedEndLine: ptr(1), HasMore: ptr(false)})
	if !strings.Contains(lfs, "LFS pointer") || strings.Contains(lfs, "2: ") {
		t.Fatal(lfs)
	}
	file := gitstore.File{Content: strings.Repeat("🙂", readTextLimit), ReturnedStartLine: ptr(1), ReturnedEndLine: ptr(1)}
	text := readText(readHint{repo: "org/repo"}, file)
	if len(text) > readTextLimit || !strings.Contains(text, "TextTruncated: true") || strings.Contains(text, "1: ") {
		t.Fatal("display budget must omit complete lines")
	}
}

func TestRecoveryHintsByConnection(t *testing.T) {
	for _, canPrepare := range []bool{false, true} {
		for _, code := range []string{"INDEX_NOT_READY", "CONTENT_NOT_READY", "SCOPE_NOT_READY", "BRANCH_NOT_OBSERVED", "REVISION_NOT_ELIGIBLE"} {
			gotCode, msg := publicError(contract.Fail(code, "Prepare now.", 409), canPrepare)
			if gotCode != code {
				t.Fatal(gotCode)
			}
			if canPrepare != strings.Contains(msg, "use prepare with") {
				t.Errorf("canPrepare=%v %s: %s", canPrepare, code, msg)
			}
			if !canPrepare && !strings.Contains(msg, "read-only") {
				t.Fatal(msg)
			}
		}
	}
}

func TestReadManyWirePartialAndHints(t *testing.T) {
	original := service.ReadManyResult{Repository: "org/repo", Commit: strings.Repeat("c", 40), ReturnedBytes: 3, ReturnedLines: 1, Items: []service.ReadManyItem{
		{Request: contract.ReadItemRequest{Path: "ok", StartLine: 1, EndLine: 3}, File: &gitstore.File{Path: "ok", Commit: strings.Repeat("c", 40), Content: "ok\n", ReturnedStartLine: ptr(1), ReturnedEndLine: ptr(1), NextStartLine: ptr(2), HasMore: ptr(true), Truncated: true}, Error: &service.ReadManyError{Code: "READ_BUDGET_EXCEEDED", Message: "Continue from NextStartLine."}},
		{Request: contract.ReadItemRequest{Path: "missing", StartLine: 1, EndLine: 2}, Error: &service.ReadManyError{Code: "CONTENT_NOT_READY", Message: "Prepare group first."}},
		{Request: contract.ReadItemRequest{Path: "timed-out", StartLine: 1, EndLine: 2}, Error: &service.ReadManyError{Code: "READ_TIMEOUT", Message: "Batch deadline reached."}},
	}}
	calls := 0
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	register(server, "read_many", "test", func(context.Context, readManyInput) (any, error) { calls++; return original, nil })
	session, ctx := connectTest(t, mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	args := map[string]any{"repo": "org/repo", "files": []map[string]any{{"path": "ok", "start_line": 1, "end_line": 3}, {"path": "missing", "start_line": 1, "end_line": 2}, {"path": "timed-out", "start_line": 1, "end_line": 2}}}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "read_many", Arguments: args})
	if err != nil || result.IsError {
		t.Fatalf("mixed result: %v %#v", err, result)
	}
	if result.StructuredContent != nil || len(result.Content) != 3 {
		t.Fatal("expected three content-only item blocks")
	}
	if !strings.Contains(result.Content[1].(*mcp.TextContent).Text, "read-only") {
		t.Fatal("missing recovery hint")
	}

	if original.Items[1].Error.Message != "Prepare group first." {
		t.Fatal("mutated Service result")
	}
	text := ""
	for _, block := range result.Content {
		text += block.(*mcp.TextContent).Text
	}
	if !strings.Contains(text, "1: ok\n") || !strings.Contains(text, "CONTENT_NOT_READY") || !strings.Contains(text, "NextStartLine: 2") || !strings.Contains(text, "READ_TIMEOUT") {
		t.Fatal(text)
	}
	// Invalid batch size is rejected by the actual SDK before invoking a read.
	args["files"] = []any{}
	bad, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "read_many", Arguments: args})
	if err == nil && (bad == nil || !bad.IsError) {
		t.Fatal("empty batch accepted")
	}
	if calls != 1 {
		t.Fatal("invalid batch reached handler")
	}
}

// hintArgs extracts the JSON arguments of the first "<label> read {...}" line.
func hintArgs(t *testing.T, text, label string) map[string]any {
	t.Helper()
	_, rest, found := strings.Cut(text, label+" read ")
	if !found {
		t.Fatalf("no %s in:\n%s", label, text)
	}
	line, _, _ := strings.Cut(rest, "\n")
	args := map[string]any{}
	if err := json.Unmarshal([]byte(line), &args); err != nil {
		t.Fatalf("%s is not JSON: %s", label, line)
	}
	return args
}

func TestReadTextGivesNextCall(t *testing.T) {
	sha, served := strings.Repeat("a", 40), strings.Repeat("b", 40)
	partial := func(path string) gitstore.File {
		return gitstore.File{Path: path, Commit: sha, Content: "x\n", ReturnedStartLine: ptr(2000), ReturnedEndLine: ptr(2000), NextStartLine: ptr(2001), HasMore: ptr(true), Truncated: true}
	}
	text := readText(readHint{repo: "org/repo", end: 9000}, partial("src/a&b.go"))
	if want := `Next call: read {"repo":"org/repo","revision":"` + sha + `","path":"src/a&b.go","start_line":2001,"end_line":4000}`; !strings.Contains(text, want) {
		t.Fatal(text)
	}
	// The continuation stays within the requested range.
	if args := hintArgs(t, readText(readHint{repo: "org/repo", end: 2500}, partial("a")), "Next call:"); args["end_line"] != float64(2500) {
		t.Fatal(args)
	}
	// Quotes, backslashes and Unicode survive as one JSON string.
	odd := `dir/"q" \ 中文🙂.go`
	if args := hintArgs(t, readText(readHint{repo: "org/repo", end: 9000}, partial(odd)), "Next call:"); args["path"] != odd {
		t.Fatal(args)
	}
	// An explicit plugins value is carried; an omitted one is not.
	if args := hintArgs(t, readText(readHint{repo: "org/repo", end: 9000, plugins: []wasmplugin.Request{}}, partial("a")), "Next call:"); fmt.Sprint(args["plugins"]) != "[]" {
		t.Fatal(args)
	}
	if args := hintArgs(t, readText(readHint{repo: "org/repo", end: 9000, plugins: []wasmplugin.Request{{Name: "context-evidence"}}}, partial("a")), "Next call:"); fmt.Sprint(args["plugins"]) != "[map[name:context-evidence]]" {
		t.Fatal(args)
	}
	if args := hintArgs(t, text, "Next call:"); args["plugins"] != nil {
		t.Fatal(args)
	}
	// A branch answered from an older head continues at the served commit.
	servedFile := partial("a")
	servedFile.Commit, servedFile.ServedHead = served, &contract.ServedHead{Branch: "main", Latest: sha, Served: served}
	if args := hintArgs(t, readText(readHint{repo: "org/repo", end: 9000}, servedFile), "Next call:"); args["revision"] != served {
		t.Fatal(args)
	}
	// An invalid NextStartLine never yields a call, even with an unbounded end.
	bad := partial("a")
	bad.NextStartLine = ptr(-5)
	if text := readText(readHint{repo: "org/repo", end: int(^uint(0) >> 1)}, bad); strings.Contains(text, "Next call") {
		t.Fatal(text)
	}
	// A satisfied request only says where the file continues.
	done := readText(readHint{repo: "org/repo", end: 500}, gitstore.File{Path: "a", Commit: sha, Content: "x\n", ReturnedStartLine: ptr(500), ReturnedEndLine: ptr(500), NextStartLine: ptr(501), HasMore: ptr(true)})
	if strings.Contains(done, "Next call") || !strings.Contains(done, "the file continues from line 501") {
		t.Fatal(done)
	}
	if eof := readText(readHint{repo: "org/repo", end: 9000}, gitstore.File{Path: "a", Commit: sha, Content: "x\n", ReturnedStartLine: ptr(1), ReturnedEndLine: ptr(1), HasMore: ptr(false)}); strings.Contains(eof, "Next call") || strings.Contains(eof, "continues") {
		t.Fatal(eof)
	}
	batch := service.ReadManyResult{Repository: "org/repo", Commit: sha, Items: []service.ReadManyItem{
		{Request: contract.ReadItemRequest{Path: "a", StartLine: 1, EndLine: 300}, File: &gitstore.File{Path: "a", Commit: sha, Content: "x\n", ReturnedStartLine: ptr(1), ReturnedEndLine: ptr(1), NextStartLine: ptr(2), HasMore: ptr(true), Truncated: true}, Error: &service.ReadManyError{Code: "READ_BUDGET_EXCEEDED", Message: "Batch content budget reached."}},
		{Request: contract.ReadItemRequest{Path: "b", StartLine: 5, EndLine: 80}, Error: &service.ReadManyError{Code: "READ_BUDGET_EXCEEDED", Message: "Batch content budget reached."}},
		{Request: contract.ReadItemRequest{Path: "c", StartLine: 1, EndLine: 2}, Error: &service.ReadManyError{Code: "FILE_NOT_FOUND", Message: "Missing."}},
		{Request: contract.ReadItemRequest{Path: "d", StartLine: 0, EndLine: 2}, Error: &service.ReadManyError{Code: "READ_BUDGET_EXCEEDED", Message: "Batch content budget reached."}},
	}}
	blocks := readManyBlocks(batch, []wasmplugin.Request{})
	if !strings.Contains(blocks[0], `Next call: read {"repo":"org/repo","revision":"`+sha+`","path":"a","start_line":2,"end_line":300,"plugins":[]}`) {
		t.Fatal(blocks[0])
	}
	if !strings.Contains(blocks[1], `Retry call: read {"repo":"org/repo","revision":"`+sha+`","path":"b","start_line":5,"end_line":80,"plugins":[]}`) {
		t.Fatal(blocks[1])
	}
	if strings.Contains(blocks[2], "call: read") || strings.Contains(blocks[3], "call: read") {
		t.Fatal(blocks[2] + blocks[3])
	}
}
