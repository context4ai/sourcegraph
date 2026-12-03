package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/wasmplugin"
)

func encodeRead(t *testing.T, v any) []byte {
	t.Helper()
	var b bytes.Buffer
	if e := json.NewEncoder(&b).Encode(v); e != nil {
		t.Fatal(e)
	}
	return b.Bytes()
}

func httpReadFixture(t *testing.T) (*Service, string) {
	enabled := defaultPluginFixture(t, true, "read", "read_many")
	s, _, _, sha := readManyFixture(t, map[string]string{
		"a/fixture.sourcegraph.wasm": enabled, "a/doc.md": "one\ntwo\nthree\n",
		"a/off/fixture.sourcegraph.wasm": defaultPluginFixture(t, false, "read", "read_many"), "a/off/doc.md": "off\n",
		"b/doc.md": "outside\n",
	})
	setupPlugins(t, s)
	return s, sha
}

func TestHTTPReadWithoutPluginFieldsIsUnchanged(t *testing.T) {
	s, sha := httpReadFixture(t)
	ctx := context.Background()
	plain, e := s.Read(ctx, "org/repo", contract.ReadRequest{Revision: sha, Path: "a/doc.md", StartLine: 1, EndLine: 2})
	if e != nil {
		t.Fatal(e)
	}
	want := encodeRead(t, plain)
	empty := []contract.ReadPlugin{}
	for _, q := range []contract.PluginReadRequest{{}, {PluginMode: "off"}, {Plugins: &empty}, {PluginMode: "auto", Plugins: &empty}} {
		q.Revision, q.Path, q.StartLine, q.EndLine = sha, "a/doc.md", 1, 2
		got, e := s.ReadHTTP(ctx, "org/repo", q)
		if e != nil || !bytes.Equal(encodeRead(t, got), want) {
			t.Fatalf("%+v: %s %v", q, encodeRead(t, got), e)
		}
	}
}

func TestHTTPReadAutoAndExplicitPlugins(t *testing.T) {
	s, sha := httpReadFixture(t)
	ctx := context.Background()
	// auto selects the default_enabled plugin; this guest echoes its input
	// without args, which proves it ran and reports a protocol diagnostic.
	q := contract.PluginReadRequest{Revision: sha, Path: "a/doc.md", StartLine: 1, EndLine: 2, PluginMode: "auto"}
	got, e := s.ReadHTTP(ctx, "org/repo", q)
	read, ok := got.(PluginRead)
	if e != nil || !ok || len(read.Attachments) != 0 || len(read.PluginDiagnostics) != 1 || read.PluginDiagnostics[0].Code != "PLUGIN_PROTOCOL_ERROR" {
		t.Fatalf("auto: %s %v", encodeRead(t, got), e)
	}
	// The body and continuation fields are those of the plain read.
	plain, _ := s.Read(ctx, "org/repo", contract.ReadRequest{Revision: sha, Path: "a/doc.md", StartLine: 1, EndLine: 2})
	if !bytes.Equal(encodeRead(t, read.File), encodeRead(t, plain)) || *read.NextStartLine != 3 {
		t.Fatalf("body changed: %+v", read.File)
	}
	attach := []contract.ReadPlugin{{Name: "fixture", Args: map[string]any{"action": "attachments"}}}
	got, e = s.ReadHTTP(ctx, "org/repo", contract.PluginReadRequest{Revision: sha, Path: "a/doc.md", StartLine: 1, EndLine: 2, Plugins: &attach})
	if body := string(encodeRead(t, got)); e != nil || !strings.Contains(body, `"HasMore":true,"IsLFSPointer":false,"Attachments":[{"Plugin":"fixture","Text":"references: fixture-evidence"}]}`) {
		t.Fatal(body, e)
	}
	// Explicit plugins win over PluginMode and run a plugin that is not default_enabled.
	explicit := []contract.ReadPlugin{{Name: "fixture", Args: map[string]any{"action": "attachments"}}}
	got, e = s.ReadHTTP(ctx, "org/repo", contract.PluginReadRequest{Revision: sha, Path: "a/off/doc.md", StartLine: 1, EndLine: 1, PluginMode: "off", Plugins: &explicit})
	if read, ok := got.(PluginRead); e != nil || !ok || len(read.Attachments) != 1 || read.Content != "off\n" {
		t.Fatalf("explicit: %s %v", encodeRead(t, got), e)
	}
}

func TestHTTPReadPluginScope(t *testing.T) {
	s, sha := httpReadFixture(t)
	ctx := context.Background()
	// Outside every plugin root, and under a disabled child that shadows its
	// enabled parent: auto runs nothing and the body is the plain read.
	for _, p := range []string{"b/doc.md", "a/off/doc.md"} {
		got, e := s.ReadHTTP(ctx, "org/repo", contract.PluginReadRequest{Revision: sha, Path: p, StartLine: 1, EndLine: 1, PluginMode: "auto"})
		if _, plain := got.(gitstore.File); e != nil || !plain {
			t.Fatalf("%s: %s %v", p, encodeRead(t, got), e)
		}
	}
	// An explicit plugin with no plugin for the file reports, keeping the body.
	explicit := []contract.ReadPlugin{{Name: "fixture"}}
	got, e := s.ReadHTTP(ctx, "org/repo", contract.PluginReadRequest{Revision: sha, Path: "b/doc.md", StartLine: 1, EndLine: 1, Plugins: &explicit})
	if read, ok := got.(PluginRead); e != nil || !ok || read.Content != "outside\n" || len(read.PluginDiagnostics) != 1 || read.PluginDiagnostics[0].Code != "PLUGIN_FILE_NOT_FOUND" {
		t.Fatalf("scope: %s %v", encodeRead(t, got), e)
	}
}

func TestHTTPReadPluginFailureKeepsBody(t *testing.T) {
	s, sha := httpReadFixture(t)
	explicit := []contract.ReadPlugin{{Name: "fixture", Args: map[string]any{"action": "trap"}}}
	got, e := s.ReadHTTP(context.Background(), "org/repo", contract.PluginReadRequest{Revision: sha, Path: "a/doc.md", StartLine: 1, EndLine: 3, Plugins: &explicit})
	read, ok := got.(PluginRead)
	if e != nil || !ok || read.Content != "one\ntwo\nthree\n" || len(read.Attachments) != 0 || len(read.PluginDiagnostics) == 0 || read.PluginDiagnostics[0].Code == "" {
		t.Fatalf("%s %v", encodeRead(t, got), e)
	}
}

func TestHTTPReadInvalidPlugins(t *testing.T) {
	s, sha := httpReadFixture(t)
	many := []contract.ReadPlugin{}
	for _, n := range "abcdefghijklmnopq" {
		many = append(many, contract.ReadPlugin{Name: string(n)})
	}
	for _, q := range []contract.PluginReadRequest{
		{PluginMode: "on"},
		{Plugins: &[]contract.ReadPlugin{{Name: "Bad_Name"}}},
		{Plugins: &[]contract.ReadPlugin{{Name: "x"}, {Name: "x"}}},
		{Plugins: &[]contract.ReadPlugin{{Name: ""}}},
		{Plugins: &many},
	} {
		q.Revision, q.Path, q.StartLine, q.EndLine = sha, "a/doc.md", 1, 1
		_, e := s.ReadHTTP(context.Background(), "org/repo", q)
		var ce *contract.Error
		if !errors.As(e, &ce) || ce.Code != "INVALID_PLUGINS" || ce.HTTPStatus != 400 {
			t.Fatalf("%+v: %v", q, e)
		}
	}
}

func TestHTTPReadAttachmentShapeAndDiagnosticsBudget(t *testing.T) {
	issues := []wasmplugin.Issue{}
	for i := 0; i < 400; i++ {
		issues = append(issues, wasmplugin.Issue{Code: "PLUGIN_PROTOCOL_ERROR", Message: strings.Repeat("m", 100)})
	}
	got := pluginRead(gitstore.File{Path: "doc.md"}, EnhancedRead{Attachments: []PluginAttachment{{Plugin: "p", ItemID: "read-0", Text: "item"}, {Plugin: "p", Text: "batch"}}, Issues: issues})
	read := got.(PluginRead)
	last := read.PluginDiagnostics[len(read.PluginDiagnostics)-1]
	if read.Attachments[0].Batch || !read.Attachments[1].Batch || last.Code != "PLUGIN_DIAGNOSTICS_OMITTED" || len(read.PluginDiagnostics) > 200 {
		t.Fatalf("%+v %+v", read.Attachments, last)
	}
	if body := string(encodeRead(t, got)); !strings.Contains(body, `{"Plugin":"p","Text":"batch","Batch":true}`) {
		t.Fatal(body)
	}
}
