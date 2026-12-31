package adapter

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
)

func TestSingleFileRetryAfterRestart(t *testing.T) {
	for _, tc := range []struct {
		name            string
		tail            io.Reader
		wantSubmissions int32
	}{
		{"extra bytes", strings.NewReader("extra"), 2},
		{"missing EOF", iotest.ErrReader(io.ErrUnexpectedEOF), 2},
		{"probe failed after clean EOF", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, p, _ := fixture(t)
				id := addJob(t, a)
				q := a.Queue
				transport, validate := q.client.Transport, q.validate
				q.validate = nil
				if tc.tail == nil {
					q.validate = func(context.Context, string, string) error { return fail("probe unavailable") }
				} else {
					// The first read fills the file exactly. Only the next read fails.
					prefix := bytes.Repeat([]byte("!"), len(testData))
					q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
						resp := responseFor(nil, http.StatusOK, nil)
						resp.ContentLength = -1
						resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(prefix), tc.tail))
						return resp, nil
					})
				}
				q.Process(t.Context(), id)
				if j := job(t, a, id); j.Status != "Failed" || p.resolves.Load() != 1 {
					t.Fatal(j.Status, j.Error, p.resolves.Load())
				}
				reopenStore(t, a)
				q.client.Transport, q.validate = transport, validate
				wantBytes := int64(len(testData))
				if tc.tail == nil {
					wantBytes = 0
					if err := q.Action(id, "retry", false); err != nil {
						t.Fatal(err)
					}
				} else {
					approveRetry(t, a, id)
				}
				if got := job(t, a, id).queuedBytes(); got != wantBytes {
					t.Fatalf("queued bytes %d, want %d", got, wantBytes)
				}
				q.Process(t.Context(), id)
				if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != tc.wantSubmissions {
					t.Fatalf("status %s, error %q, submissions %d, want %d", j.Status, j.Error, p.resolves.Load(), tc.wantSubmissions)
				}
				dir, err := q.Folder(id)
				if err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(filepath.Join(dir, testName))
				if err != nil || !bytes.Equal(got, testData) {
					t.Fatalf("unexpected published bytes, read error %v", err)
				}
			})
		})
	}
}
