package httpserver

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fixedRouter struct {
	address string
	self    bool
}

func (f fixedRouter) Route(string) (string, bool) { return f.address, f.self }

func TestForwardToOwnerOneHop(t *testing.T) {
	token := strings.Repeat("t", 40)
	var ownerSaw string
	owner := httptest.NewServer(ForwardToOwner(fixedRouter{address: "127.0.0.1:1"}, token, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ownerSaw = r.Method + " " + r.URL.Path + " " + string(b)
		w.Write([]byte("owner"))
	})))
	defer owner.Close()
	local := false
	entry := httptest.NewServer(ForwardToOwner(fixedRouter{address: strings.TrimPrefix(owner.URL, "http://")}, token, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		local = true
		w.Write([]byte("local"))
	})))
	defer entry.Close()
	resp, err := http.Post(entry.URL+Prefix+"/api/admin/v1/repo/cleanup?repo=org/app", "application/json", strings.NewReader(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	// The owner's own router points elsewhere, but the signed hop executes locally.
	if string(b) != "owner" || local || ownerSaw != "POST "+Prefix+"/api/admin/v1/repo/cleanup {\"a\":1}" {
		t.Fatalf("got %q local=%v owner=%q", b, local, ownerSaw)
	}
	// A forged hop header is ignored (and the request forwarded as usual).
	req, _ := http.NewRequest("POST", entry.URL+Prefix+"/api/admin/v1/repo/cleanup?repo=org/app", strings.NewReader(`{}`))
	req.Header.Set(hopHeader, "1.deadbeef")
	resp, _ = http.DefaultClient.Do(req)
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "owner" {
		t.Fatalf("forged hop: %q", b)
	}
	// Unreachable owner: refused, never handled by another instance.
	ranLocally := false
	down := httptest.NewServer(ForwardToOwner(fixedRouter{address: "127.0.0.1:1"}, token, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { ranLocally = true })))
	defer down.Close()
	resp, _ = http.Post(down.URL+Prefix+"/api/admin/v1/repo/delete?repo=org/app", "application/json", strings.NewReader(`{"x":2}`))
	resp.Body.Close()
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") == "" || ranLocally {
		t.Fatalf("unreachable owner: %d local=%v", resp.StatusCode, ranLocally)
	}
}
