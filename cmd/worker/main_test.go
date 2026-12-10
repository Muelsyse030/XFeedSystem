package main

import (
	"strings"
	"testing"

	"XFeedSystem/internal/model"
	"XFeedSystem/internal/service"
)

func TestEnrichNotePlainTextNormalizesWhitespace(t *testing.T) {
	note := model.Note{
		Content:       "  Weekend\n\ntrip\tnotes ",
		ContentFormat: service.ContentFormatPlain,
	}

	result, err := enrichNote(&note)
	if err != nil {
		t.Fatalf("enrichNote returned error: %v", err)
	}
	if result == nil {
		t.Fatal("enrichNote returned a nil result without an error")
	}
	if result.Summary != "Weekend trip notes" {
		t.Fatalf("summary = %q, want normalized plain text", result.Summary)
	}
	if len(result.Tags) != 1 || result.Tags[0] != "mock" {
		t.Fatalf("tags = %#v, want [mock]", result.Tags)
	}
	if result.QualityScore != 50 {
		t.Fatalf("quality score = %v, want 50", result.QualityScore)
	}
}

func TestEnrichNoteRichTextStripsTagsAndUnescapesEntities(t *testing.T) {
	note := model.Note{
		Content:       "<p>Tea &amp; cake</p><p>nice</p>",
		ContentFormat: service.ContentFormatRich,
	}

	result, err := enrichNote(&note)
	if err != nil {
		t.Fatalf("enrichNote returned error: %v", err)
	}
	if result == nil {
		t.Fatal("enrichNote returned a nil result without an error")
	}
	if result.Summary != "Tea & cake nice" {
		t.Fatalf("summary = %q, want stripped and unescaped text", result.Summary)
	}
}

func TestEnrichNoteSummaryTruncatesUnicodeToFiftyRunes(t *testing.T) {
	note := model.Note{
		Content:       strings.Repeat("\u4e2d", 80),
		ContentFormat: service.ContentFormatPlain,
	}

	result, err := enrichNote(&note)
	if err != nil {
		t.Fatalf("enrichNote returned error: %v", err)
	}
	if result == nil {
		t.Fatal("enrichNote returned a nil result without an error")
	}
	if got := len([]rune(result.Summary)); got != 50 {
		t.Fatalf("summary rune count = %d, want 50", got)
	}
	if !strings.HasSuffix(result.Summary, "...") {
		t.Fatalf("summary = %q, want ellipsis suffix", result.Summary)
	}
}

func TestEnrichNoteRejectsEmptyContentAfterNormalization(t *testing.T) {
	cases := []model.Note{
		{Content: " \n\t ", ContentFormat: service.ContentFormatPlain},
		{Content: "<p><br></p>", ContentFormat: service.ContentFormatRich},
	}

	for _, note := range cases {
		if _, err := enrichNote(&note); err == nil {
			t.Errorf("enrichNote(%q) returned no error for empty normalized content", note.Content)
		}
	}
}
