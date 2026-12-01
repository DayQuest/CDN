package handlers

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dayquest/cdn/internal/database"
	"github.com/gorilla/mux"
)

type fakeStatusLookup struct {
	status database.VideoStatus
	err    error
	gotKey string
}

func (f *fakeStatusLookup) GetVideoStatus(videoKey string) (database.VideoStatus, error) {
	f.gotKey = videoKey
	return f.status, f.err
}

func TestIsPubliclyStreamableOnlyForActiveVideos(t *testing.T) {
	cases := []struct {
		name   string
		status database.VideoStatus
		err    error
		want   bool
	}{
		{"active (ACTIVE)", database.StatusCompleted, nil, true},
		{"hidden/blocked/deleted map to failed", database.StatusFailed, nil, false},
		{"still processing", database.StatusProcessing, nil, false},
		{"unknown status", database.StatusUnknown, nil, false},
		{"lookup error fails closed", database.StatusCompleted, errors.New("db down"), false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lookup := &fakeStatusLookup{status: tc.status, err: tc.err}
			h := &VideoHandler{db: lookup}

			if got := h.isPubliclyStreamable("abc.mp4"); got != tc.want {
				t.Fatalf("isPubliclyStreamable = %v, want %v", got, tc.want)
			}
			if lookup.gotKey != "abc" {
				t.Fatalf("lookup key = %q, want %q (.mp4 suffix trimmed)", lookup.gotKey, "abc")
			}
		})
	}
}

func TestIsPubliclyStreamableLooksUpTheIdForAnyExtension(t *testing.T) {
	// iPhone uploads are .mov; the status lookup must still use the bare id.
	for _, name := range []string{"abc.mov", "abc.mp4", "abc"} {
		lookup := &fakeStatusLookup{status: database.StatusCompleted}
		h := &VideoHandler{db: lookup}

		if !h.isPubliclyStreamable(name) {
			t.Fatalf("%s: expected ACTIVE video to be streamable", name)
		}
		if lookup.gotKey != "abc" {
			t.Fatalf("%s: lookup key = %q, want abc", name, lookup.gotKey)
		}
	}
}

func TestIsPubliclyStreamableWithoutDatabaseFailsClosed(t *testing.T) {
	h := NewVideoHandler(nil, nil, nil)
	if h.isPubliclyStreamable("abc.mp4") {
		t.Fatal("expected no streaming without a status database")
	}
}

func TestStreamVideoReturns404ForHiddenVideo(t *testing.T) {
	// Storage is nil on purpose: the moderation gate must answer before any
	// storage access, so a hidden video never reaches the streaming code.
	h := &VideoHandler{db: &fakeStatusLookup{status: database.StatusFailed}}

	req := httptest.NewRequest(http.MethodGet, "/video/abc.mp4", nil)
	req = mux.SetURLVars(req, map[string]string{"video": "abc.mp4"})
	rec := httptest.NewRecorder()

	h.StreamVideo(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}
