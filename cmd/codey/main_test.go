package main

import (
	"os"
	"testing"
)

func TestMaxConsecutiveErrors(t *testing.T) {
	t.Run("defaults to one", func(t *testing.T) {
		t.Setenv("MAX_CONSECUTIVE_ERRORS", "")
		if got := envInt("MAX_CONSECUTIVE_ERRORS", 1); got != 1 {
			t.Fatalf("envInt(MAX_CONSECUTIVE_ERRORS, 1) = %d, want 1", got)
		}
	})

	t.Run("allows override", func(t *testing.T) {
		t.Setenv("MAX_CONSECUTIVE_ERRORS", "3")
		if got := envInt("MAX_CONSECUTIVE_ERRORS", 1); got != 3 {
			t.Fatalf("envInt(MAX_CONSECUTIVE_ERRORS, 1) = %d, want 3", got)
		}
	})
}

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

func TestPRCommentUsers(t *testing.T) {
	t.Run("unset allows all users", func(t *testing.T) {
		old, wasSet := os.LookupEnv("PR_COMMENT_USERS")
		if err := os.Unsetenv("PR_COMMENT_USERS"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if wasSet {
				_ = os.Setenv("PR_COMMENT_USERS", old)
			} else {
				_ = os.Unsetenv("PR_COMMENT_USERS")
			}
		})

		if got := prCommentUsers(); got != nil {
			t.Fatalf("prCommentUsers() = %v, want nil", got)
		}
	})

	t.Run("parses comma-separated users", func(t *testing.T) {
		t.Setenv("PR_COMMENT_USERS", " @ALICE, bob ,,carol, alice ")
		got := prCommentUsers()
		if got == nil {
			t.Fatal("prCommentUsers() = nil, want configured users")
		}
		_, alice := got["alice"]
		_, bob := got["bob"]
		_, carol := got["carol"]
		if len(got) != 3 || !alice || !bob || !carol {
			t.Fatalf("prCommentUsers() = %v, want alice, bob, and carol", got)
		}
	})

	t.Run("explicit empty allows no users", func(t *testing.T) {
		t.Setenv("PR_COMMENT_USERS", "")
		if got := prCommentUsers(); got == nil || len(got) != 0 {
			t.Fatalf("prCommentUsers() = %#v, want non-nil empty set", got)
		}
	})
}
