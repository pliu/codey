package main

import (
	"os"
	"testing"
)

func TestPRReviewTrigger(t *testing.T) {
	t.Run("defaults to conventional command", func(t *testing.T) {
		old, wasSet := os.LookupEnv("PR_REVIEW_TRIGGER")
		if err := os.Unsetenv("PR_REVIEW_TRIGGER"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if wasSet {
				_ = os.Setenv("PR_REVIEW_TRIGGER", old)
			} else {
				_ = os.Unsetenv("PR_REVIEW_TRIGGER")
			}
		})

		if got := prReviewTrigger(); got != "/codey review" {
			t.Fatalf("prReviewTrigger() = %q, want %q", got, "/codey review")
		}
	})

	t.Run("allows override", func(t *testing.T) {
		t.Setenv("PR_REVIEW_TRIGGER", "/bot inspect")
		if got := prReviewTrigger(); got != "/bot inspect" {
			t.Fatalf("prReviewTrigger() = %q, want %q", got, "/bot inspect")
		}
	})

	t.Run("explicit empty disables", func(t *testing.T) {
		t.Setenv("PR_REVIEW_TRIGGER", "")
		if got := prReviewTrigger(); got != "" {
			t.Fatalf("prReviewTrigger() = %q, want empty", got)
		}
	})
}
