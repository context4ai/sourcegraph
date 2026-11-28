package httpserver

import (
	"fmt"
	"testing"

	"github.com/context4ai/sourcegraph/internal/querylog"
)

func TestQueryErrorPage(t *testing.T) {
	var rows []querylog.Entry
	for i := 0; i < 7; i++ {
		repo := "a/x"
		if i%2 == 1 {
			repo = "b/y"
		}
		rows = append(rows, querylog.Entry{ID: fmt.Sprint("e", i), Repository: repo, Context: "secret"})
	}
	page, err := queryErrorPage(rows, "a/x", "", "2")
	if err != nil {
		t.Fatal(err)
	}
	items := page["items"].([]querylog.Entry)
	if len(items) != 2 || items[0].ID != "e0" || items[1].ID != "e2" || page["total"] != 4 || page["next_cursor"] != "e2" || items[0].Context != "" {
		t.Fatalf("first page %+v", page)
	}
	page, _ = queryErrorPage(rows, "a/x", "e2", "2")
	items = page["items"].([]querylog.Entry)
	if len(items) != 2 || items[0].ID != "e4" || items[1].ID != "e6" || page["next_cursor"] != "" {
		t.Fatalf("second page %+v", page)
	}
	if _, err = queryErrorPage(rows, "a/x", "e1", ""); err == nil {
		t.Fatal("a cursor outside the filter was accepted")
	}
	if _, err = queryErrorPage(rows, "", "", "101"); err == nil {
		t.Fatal("limit 101 was accepted")
	}
	if page, _ = queryErrorPage(rows, "", "", ""); page["total"] != 7 || len(page["items"].([]querylog.Entry)) != 7 {
		t.Fatalf("unfiltered %+v", page)
	}
}
