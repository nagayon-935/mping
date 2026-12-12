package web

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type failingBody struct{ r io.Reader }

func (b failingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		return n, errors.New("connection reset")
	}
	return n, err
}
func (failingBody) Close() error { return nil }

func TestSnapshotFetcherDiscardsPartialBodyAndETag(t *testing.T) {
	calls := 0
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Etag": {`"v1"`}},
				Body: failingBody{strings.NewReader(`{"partial":`)},
			}, nil
		}
		if got := r.Header.Get("If-None-Match"); got != "" {
			t.Errorf("If-None-Match = %q after a failed read, want none", got)
		}
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Etag": {`"v2"`}},
			Body: io.NopCloser(strings.NewReader(`{"ok":true}`)),
		}, nil
	})
	f := &snapshotFetcher{client: &http.Client{Transport: rt}, minAge: time.Nanosecond}

	if _, tag, err := f.get(true); err == nil || tag != "" {
		t.Fatalf("first get = tag %q err %v, want error and empty tag", tag, err)
	}
	body, tag, err := f.get(true)
	if err != nil || string(body) != `{"ok":true}` || tag != `"v2"` {
		t.Fatalf("second get = %q %q %v", body, tag, err)
	}
}
