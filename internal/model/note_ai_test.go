package model

import "testing"

func TestNoteVisibility(t *testing.T) {
	cases := []struct {
		name string
		note Note
		user int64
		want bool
	}{
		{"legacy public", Note{Status: NoteStatusPublished, AIStatus: NoteAIStatusLegacy, AuthorID: 1}, 2, true},
		{"passed public", Note{Status: NoteStatusPublished, AIStatus: NoteAIStatusPassed, AuthorID: 1}, 2, true},
		{"degraded public", Note{Status: NoteStatusPublished, AIStatus: NoteAIStatusDegraded, AuthorID: 1}, 2, true},
		{"pending author", Note{Status: NoteStatusPublished, AIStatus: NoteAIStatusPending, AuthorID: 1}, 1, true},
		{"pending private", Note{Status: NoteStatusPublished, AIStatus: NoteAIStatusPending, AuthorID: 1}, 2, false},
		{"rejected private", Note{Status: NoteStatusPublished, AIStatus: NoteAIStatusRejected, AuthorID: 1}, 2, false},
		{"deleted even for author", Note{Status: NoteStatusDeleted, AIStatus: NoteAIStatusPending, AuthorID: 1}, 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.note.CanView(tc.user); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}
