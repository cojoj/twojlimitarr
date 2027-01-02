package upstream

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBoundedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/good":
			fmt.Fprint(w, "[1]")
		case "/large":
			fmt.Fprint(w, "[1] ")
		case "/bad":
			fmt.Fprint(w, "{")
		case "/limited":
			w.WriteHeader(429)
			fmt.Fprint(w, "private")
		case "/redirect":
			http.Redirect(w, r, "/good", 307)
		default:
			t.Error("unexpected request")
		}
	}))
	defer srv.Close()
	c := NewClient()
	for _, path := range []string{"good", "large", "bad", "limited", "redirect"} {
		var data []int
		err := RequestJSON(t.Context(), "test", c, http.MethodGet, srv.URL+"/"+path+"?q=private", nil, "", &data, 3)
		if path == "good" {
			if err != nil || len(data) != 1 || data[0] != 1 {
				t.Fatal(data, err)
			}
			continue
		}
		if err == nil || strings.Contains(err.Error(), "private") || len(data) != 0 {
			t.Fatal(path, err)
		}
		var status *HTTPError
		if path == "limited" && (!errors.As(err, &status) || status.Status != 429) {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out any
	if err := RequestJSON(ctx, "test", c, http.MethodGet, srv.URL+"/good", nil, "", &out, 3); err == nil {
		t.Fatal("canceled request succeeded")
	}
	if got := Printable("one\r\ntwo", 4); got != "onet..." {
		t.Fatal(got)
	}
}
