package httpserver

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/service"
)

func TestCapabilitiesDeclareRemoteReadOperations(t *testing.T) {
	admin := hexID("admin")[:24]
	s := newSite(t, map[string]string{"alice": admin}, admin)
	code, body := s.call(admin, "GET", "/sourcegraph/v1/capabilities", "")
	ops, _ := body["Operations"].([]any)
	if code != 200 || len(ops) == 0 {
		t.Fatalf("%d %v", code, body)
	}
	var names []string
	for _, op := range ops {
		names = append(names, op.(string))
	}
	got := strings.Join(names, ",")
	for _, op := range []string{"diff-metadata", "blob", "blobs", "scope-availability", "directories", "prepare-content", "search", "read", "diff", "prepare"} {
		if !strings.Contains(","+got+",", ","+op+",") {
			t.Errorf("missing %s in %s", op, got)
		}
	}
}

func TestRawResponses(t *testing.T) {
	w := httptest.NewRecorder()
	writeRawFile(w, gitstore.RawFile{Path: "a", Commit: strings.Repeat("c", 40), BlobOID: strings.Repeat("b", 40), Kind: "symlink", Data: []byte("target\x00\xff")})
	if w.Header().Get("Content-Type") != "application/octet-stream" || w.Header().Get("X-Sourcegraph-Kind") != "symlink" || w.Header().Get("X-Sourcegraph-Blob-OID") != strings.Repeat("b", 40) || w.Header().Get("X-Sourcegraph-Commit") != strings.Repeat("c", 40) || w.Body.String() != "target\x00\xff" || w.Header().Get("Content-Length") != "8" || w.Header().Get("X-Sourcegraph-Content-Type") != "application/octet-stream" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("raw file: %v %q", w.Header(), w.Body.String())
	}
	w = httptest.NewRecorder()
	writeRawFrames(w, "c1", []service.RawItem{
		{RawFile: gitstore.RawFile{Path: "x", Kind: "file", BlobOID: "o1", Data: []byte("a\nb")}},
		{RawFile: gitstore.RawFile{Path: "y"}, Err: &contract.Error{Code: "FILE_NOT_FOUND", Message: "m"}},
		{RawFile: gitstore.RawFile{Path: "z", Kind: "file", BlobOID: "o2", Data: []byte{}}},
	})
	if w.Header().Get("Content-Type") != RawFramesContentType || w.Header().Get("X-Sourcegraph-Content-Type") != RawFramesContentType || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal(w.Header())
	}
	r := bufio.NewReader(w.Body)
	line := func() map[string]any {
		b, err := r.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]any
		json.Unmarshal(b, &v)
		return v
	}
	if h := line(); h["Commit"] != "c1" || h["Count"] != float64(3) {
		t.Fatal(h)
	}
	if h := line(); h["Path"] != "x" || h["Size"] != float64(3) {
		t.Fatal(h)
	}
	data := make([]byte, 3)
	io.ReadFull(r, data)
	if string(data) != "a\nb" {
		t.Fatalf("%q", data)
	}
	if h := line(); h["Error"].(map[string]any)["Code"] != "FILE_NOT_FOUND" {
		t.Fatal(h)
	}
	if h := line(); h["Path"] != "z" || h["Size"] != float64(0) {
		t.Fatal(h)
	}
	if rest, _ := io.ReadAll(r); len(rest) != 0 {
		t.Fatalf("trailing %q", rest)
	}
}

func TestNewReadRoutesUseRetrievalAuthentication(t *testing.T) {
	for _, path := range []string{"/v1/repo/blob", "/v1/repo/blobs", "/v1/repo/scope-availability", "/v1/repo/directories"} {
		r := httptest.NewRequest("POST", "/sourcegraph"+path, nil)
		if !retrievalRoute(r) || !publicRead(r) {
			t.Errorf("%s: retrieval=%v public=%v", path, retrievalRoute(r), publicRead(r))
		}
	}
}
