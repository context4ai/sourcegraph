package httpserver

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/config"
)

func TestForwardHosts(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Seen", r.Method+" "+r.Host+" "+r.URL.RequestURI()+" "+string(body)+" origin="+r.Header.Get("Origin")+" xfh="+r.Header.Get("X-Forwarded-Host")+" auth="+r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "https://"+r.Host+"/repo?x=1", http.StatusFound)
		case "/cookie":
			w.Header().Add("Set-Cookie", "sid=1; Path=/; Domain="+strings.Split(r.Host, ":")[0]+"; HttpOnly")
			w.Header().Add("Set-Cookie", "other=2; Domain=example.com")
		case "/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte("data: first\n\n"))
			w.(http.Flusher).Flush()
			time.Sleep(300 * time.Millisecond)
			w.Write([]byte("data: second\n\n"))
		}
	}))
	defer upstream.Close()
	old := forwardTransport
	forwardTransport = upstream.Client().Transport
	defer func() { forwardTransport = old }()

	local := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("local")) })
	h := ForwardHosts([]config.ForwardHost{{Host: "second.example.com", Upstream: upstream.URL}}, local)
	front := httptest.NewServer(h)
	defer front.Close()
	upHost := strings.TrimPrefix(upstream.URL, "https://")

	do := func(method, host, path, body string, hdr map[string]string) *http.Response {
		req, _ := http.NewRequest(method, front.URL+path, strings.NewReader(body))
		req.Host = host
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	r := do("POST", "Second.example.com", "/mcp?a=b", "payload", map[string]string{"Origin": "https://second.example.com", "Authorization": "Bearer t"})
	want := "POST " + upHost + " /mcp?a=b payload origin=" + upstream.URL + " xfh=Second.example.com auth=Bearer t"
	if got := r.Header.Get("X-Seen"); got != want {
		t.Fatalf("forwarded request\n got %q\nwant %q", got, want)
	}
	if r = do("GET", "site.example.com", "/mcp", "", nil); r.Header.Get("X-Seen") != "" {
		t.Fatal("another host was forwarded")
	} else if b, _ := io.ReadAll(r.Body); string(b) != "local" {
		t.Fatalf("other host: %q", b)
	}
	if loc := do("GET", "second.example.com", "/redirect", "", nil).Header.Get("Location"); loc != "https://second.example.com/repo?x=1" {
		t.Fatalf("Location %q", loc)
	}
	cookies := do("GET", "second.example.com", "/cookie", "", nil).Header.Values("Set-Cookie")
	if len(cookies) != 2 || cookies[0] != "sid=1; Path=/; HttpOnly" || cookies[1] != "other=2; Domain=example.com" {
		t.Fatalf("cookies %q", cookies)
	}
	start := time.Now()
	resp := do("GET", "second.example.com", "/stream", "", nil)
	line, _ := bufio.NewReader(resp.Body).ReadString('\n')
	if line != "data: first\n" || time.Since(start) > 250*time.Millisecond {
		t.Fatalf("stream not flushed: %q after %s", line, time.Since(start))
	}
	resp.Body.Close()
}

func TestValidateForwardHosts(t *testing.T) {
	ok := config.Defaults()
	ok.DataRoot = t.TempDir()
	ok.ForwardHosts = []config.ForwardHost{{Host: "second.example.com", Upstream: "https://sourcegraph.example.com"}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []config.ForwardHost{
		{Host: "Second.example.com", Upstream: "https://sourcegraph.example.com"},
		{Host: "second.example.com:443", Upstream: "https://sourcegraph.example.com"},
		{Host: "second.example.com", Upstream: "http://sourcegraph.example.com"},
		{Host: "second.example.com", Upstream: "https://sourcegraph.example.com/x"},
		{Host: "second.example.com", Upstream: "https://second.example.com"},
	} {
		c := ok
		c.ForwardHosts = []config.ForwardHost{bad}
		if c.Validate() == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}
